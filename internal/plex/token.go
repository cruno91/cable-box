package plex

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
)

const redacted = "[REDACTED]"

// ErrInvalidToken reports a malformed token or token file. Its messages never
// contain token or file contents.
var ErrInvalidToken = errors.New("invalid plex token")

// Token is a Plex auth token. It formats, marshals and logs as [REDACTED].
// The value is held in a closure: fmt can't call methods on a Token in an
// unexported field and falls back to reflection, which prints a func only as
// an address.
type Token struct{ get func() string }

const maxTokenLen = 512

// ParseToken validates a raw token value.
func ParseToken(v string) (Token, error) {
	if v == "" || len(v) > maxTokenLen {
		return Token{}, fmt.Errorf("%w: length", ErrInvalidToken)
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-_.~+/=", c) >= 0
		if !ok {
			return Token{}, fmt.Errorf("%w: disallowed character at offset %d", ErrInvalidToken, i)
		}
	}
	return Token{get: func() string { return v }}, nil
}

// LoadTokenFile reads a token file. The file holds one non-comment line:
// either a curl header line "X-Plex-Token: <token>" or the bare token.
func LoadTokenFile(path string) (Token, error) {
	f, err := os.Open(path)
	if err != nil {
		return Token{}, fmt.Errorf("%w: open token file: %v", ErrInvalidToken, errors.Unwrap(err))
	}
	defer f.Close()
	const max = 4096
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return Token{}, fmt.Errorf("%w: read token file", ErrInvalidToken)
	}
	if len(b) > max {
		return Token{}, fmt.Errorf("%w: token file larger than %d bytes", ErrInvalidToken, max)
	}
	var val string
	n := 0
	for line := range bytes.Lines(b) {
		l := strings.TrimSpace(string(line))
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		n++
		if name, rest, ok := strings.Cut(l, ":"); ok && strings.EqualFold(strings.TrimSpace(name), "X-Plex-Token") {
			l = strings.TrimSpace(rest)
		}
		val = l
	}
	if n != 1 {
		return Token{}, fmt.Errorf("%w: token file must hold exactly one token line, found %d", ErrInvalidToken, n)
	}
	return ParseToken(val)
}

// IsZero reports whether t holds no token.
func (t Token) IsZero() bool { return t.get == nil }

func (t Token) value() string {
	if t.get == nil {
		return ""
	}
	return t.get()
}

func (t Token) String() string               { return redacted }
func (t Token) GoString() string             { return redacted }
func (t Token) Format(f fmt.State, _ rune)   { io.WriteString(f, redacted) }
func (t Token) MarshalText() ([]byte, error) { return []byte(redacted), nil }
func (t Token) LogValue() slog.Value         { return slog.StringValue(redacted) }
