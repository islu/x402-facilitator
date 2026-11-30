package telemetry

import (
	"strings"
	"unicode"
)

// Length caps for caller-supplied text in logs. A request body may be 64 KiB,
// and one request writes several log lines; without a cap a caller decides how
// much log volume each request costs.
const (
	// maxLogValueLen fits any address, network or scheme a real payment uses.
	maxLogValueLen = 128
	// maxLogErrorLen keeps an RPC or mechanism error whole in practice, since
	// its detail is what the log is for.
	maxLogErrorLen = 2048
)

// logNewlines escapes line breaks. slog's handlers already quote or escape
// them, so this is defense in depth; strings.NewReplacer is also the form
// CodeQL's log-injection query recognizes as a sanitizer.
var logNewlines = strings.NewReplacer("\n", `\n`, "\r", `\r`)

// LogValue makes caller-supplied text safe to log: line breaks escaped, other
// control and invisible formatting characters (bidi overrides, zero-width
// spaces) dropped, and length capped. Use it for every value read from a
// request — payer, network, scheme, asset — before it reaches a logger.
func LogValue(s string) string {
	return sanitizeLog(s, maxLogValueLen)
}

// LogText is LogValue for free text such as an error message or a panic
// value, with a cap long enough to keep a mechanism's or RPC's detail. Such
// text can echo request fields back.
func LogText(s string) string {
	return sanitizeLog(s, maxLogErrorLen)
}

// LogError is LogText for an error.
func LogError(err error) string {
	return LogText(err.Error())
}

func sanitizeLog(s string, limit int) string {
	truncated := len(s) > limit
	if truncated {
		// Cut on a byte boundary, then drop a rune the cut split in half.
		s = strings.ToValidUTF8(s[:limit], "")
	}
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' {
			return r // escaped below, not dropped, so the log shows they were there
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
	s = logNewlines.Replace(s)
	if truncated {
		s += "…(truncated)"
	}
	return s
}
