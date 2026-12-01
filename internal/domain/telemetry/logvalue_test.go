package telemetry

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
)

func Test_LogValue(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "an address is unchanged", in: "0xabcdef0123456789012345678901234567890123", want: "0xabcdef0123456789012345678901234567890123"},
		{name: "a network is unchanged", in: "eip155:84532", want: "eip155:84532"},
		{name: "line breaks are escaped", in: "eip155:1\nlevel=ERROR msg=forged", want: `eip155:1\nlevel=ERROR msg=forged`},
		{name: "carriage returns are escaped", in: "a\r\nb", want: `a\r\nb`},
		{name: "other control characters are dropped", in: "a\x00b\x1bc\td", want: "abcd"},
		{name: "bidi overrides and zero-width characters are dropped", in: "0xab\u202ecd\u200bef", want: "0xabcdef"},
		{name: "empty stays empty", in: "", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, LogValue(tt.in))
		})
	}
}

func Test_Sanitize_truncates(t *testing.T) {
	tests := []struct {
		name     string
		sanitize func(string) string
		limit    int
		in       string
	}{
		{name: "a field", sanitize: LogValue, limit: maxLogValueLen, in: strings.Repeat("a", 64*1024)},
		// 3-byte runes, so the byte cap falls inside one.
		{name: "a multibyte rune split by the cap", sanitize: LogValue, limit: maxLogValueLen, in: strings.Repeat("界", 100)},
		{name: "free text gets the longer cap", sanitize: LogText, limit: maxLogErrorLen, in: strings.Repeat("e", 10*1024)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.sanitize(tt.in)
			assert.True(t, strings.HasSuffix(got, "…(truncated)"), "got %q", got)
			assert.LessOrEqual(t, len(got), tt.limit+len("…(truncated)"))
			assert.Greater(t, len(got), tt.limit-utf8.UTFMax, "the cap should keep up to limit bytes")
			assert.True(t, utf8.ValidString(got), "got %q", got)
		})
	}
}

func Test_LogError(t *testing.T) {
	assert.Equal(t, `asset "x\ny" rejected`, LogError(errors.New("asset \"x\ny\" rejected")))
}
