// Command facilitator runs an x402 payment facilitator: it verifies payment
// signatures and settles them on-chain on behalf of resource servers.
//
// Configuration is entirely environment-driven; see .env.example and the README.
package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/joho/godotenv"

	"github.com/islu/x402-facilitator/internal/config"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "facilitator: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	// A missing .env is normal in container and CI deployments, where the
	// environment is injected directly.
	_ = godotenv.Load()

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	// Startup contacts every configured RPC endpoint, so bound it: an
	// unreachable endpoint should fail the boot instead of hanging forever.
	startupCtx, cancelStartup := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelStartup()

	app, cleanup, err := initializeApp(startupCtx, cfg)
	if err != nil {
		return err
	}
	defer cleanup()

	// Background workers stop when the process starts draining.
	workerCtx, stopWorkers := context.WithCancel(context.Background())
	defer stopWorkers()

	var workers sync.WaitGroup
	workers.Go(func() {
		app.Wallets.Watch(workerCtx, cfg.BalanceCheckInterval)
	})

	const readTimeout = 30 * time.Second
	server := &http.Server{
		Addr:    ":" + cfg.Port,
		Handler: app.Router,
		// Settlement waits on block inclusion, so the write deadline must clear
		// the settle timeout or gin would cut a settlement off mid-flight. It
		// starts once the headers are read, so it also covers reading the body
		// (bounded by ReadTimeout), which the settle timeout does not.
		// SettleDrain adds the time an EVM settlement whose receipt wait timed
		// out takes to learn its outcome.
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       readTimeout,
		WriteTimeout:      readTimeout + cfg.SettleDrain(),
		IdleTimeout:       120 * time.Second,
	}

	// Metrics live on their own port so wallet balances and traffic are not
	// readable by every caller; expose it to the scraper only.
	admin := &http.Server{
		Addr:              ":" + cfg.AdminPort,
		Handler:           app.Admin,
		ReadHeaderTimeout: 10 * time.Second,
	}

	serverErrors := make(chan error, 2)
	serve := func(s *http.Server) {
		if err := s.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErrors <- err
		}
	}
	app.Logger.Info("facilitator listening",
		"port", cfg.Port,
		"admin_port", cfg.AdminPort,
		"networks", cfg.Networks(),
		"rate_limit_per_minute", cfg.RateLimitPerMinute,
		"rate_limit_per_ip_per_minute", cfg.RateLimitPerIPPerMinute,
		"allowed_assets", len(cfg.AllowedAssets),
	)
	if cfg.ShutdownTimeout < cfg.SettleDrain() {
		// Not fatal: an orchestrator with a shorter grace period kills the
		// process first anyway, so refusing to boot would not buy the time.
		app.Logger.Warn("SHUTDOWN_TIMEOUT is shorter than a settlement can run: a shutdown can cut off a broadcast settlement before its outcome is reported",
			"shutdown_timeout", cfg.ShutdownTimeout.String(),
			"settle_drain", cfg.SettleDrain().String())
	}
	if len(cfg.AllowedAssets) == 0 {
		app.Logger.Warn("ALLOWED_ASSETS is empty: any token is settled, and the settlement wallet pays gas for it")
	}
	go serve(server)
	go serve(admin)

	shutdown := make(chan os.Signal, 1)
	signal.Notify(shutdown, os.Interrupt, syscall.SIGTERM)

	select {
	case err := <-serverErrors:
		return err
	case sig := <-shutdown:
		// In-flight settlements have already broadcast a transaction; draining
		// lets them report the hash back instead of leaving the resource server
		// unsure whether the payer was charged.
		app.Logger.Info("shutting down", "signal", sig.String(), "grace", cfg.ShutdownTimeout.String())

		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer cancel()

		if err := server.Shutdown(shutdownCtx); err != nil {
			app.Logger.Error("graceful shutdown failed, closing connections", "error", err)
			_ = server.Close()
		}
		// Metrics stay scrapeable while settlements drain, then go.
		_ = admin.Close()
		stopWorkers()
		workers.Wait()
		app.Logger.Info("shutdown complete")
		return nil
	}
}
