package x402

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_pendingStore(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store := newPendingStore()
	store.now = func() time.Time { return now }

	require.NoError(t, store.Set(ctx, "sig", "0xdead"))

	// Past the SDK's five-minute default, a retry must still reconcile.
	now = now.Add(30 * time.Minute)
	hash, ok, err := store.Get(ctx, "sig")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "0xdead", hash)

	now = now.Add(pendingRetention)
	_, ok, _ = store.Get(ctx, "sig")
	assert.False(t, ok, "an entry past retention expires")

	require.NoError(t, store.Set(ctx, "sig", "0xbeef"))
	require.NoError(t, store.Delete(ctx, "sig"))
	_, ok, _ = store.Get(ctx, "sig")
	assert.False(t, ok, "a confirmed settlement is forgotten")
}
