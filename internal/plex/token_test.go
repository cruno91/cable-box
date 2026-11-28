package plex

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const secretVal = "s3cretTOKENvalue-xyz"

func TestParseToken(t *testing.T) {
	for _, bad := range []string{"", "has space", "new\nline", "colon:x", strings.Repeat("a", maxTokenLen+1), "tab\t"} {
		if _, err := ParseToken(bad); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("ParseToken(%q) err = %v, want ErrInvalidToken", bad, err)
		}
	}
	tok, err := ParseToken(secretVal)
	if err != nil || tok.value() != secretVal {
		t.Fatalf("ParseToken: %v", err)
	}
}

func TestLoadTokenFile(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ok := map[string]string{
		"header":  "X-Plex-Token: " + secretVal + "\n",
		"lower":   "x-plex-token:" + secretVal,
		"bare":    secretVal + "\n",
		"comment": "# plex\n\n" + secretVal + "\r\n",
	}
	for name, body := range ok {
		tok, err := LoadTokenFile(write(name, body))
		if err != nil || tok.value() != secretVal {
			t.Errorf("%s: got err %v", name, err)
		}
	}
	bad := map[string]string{
		"empty":    "",
		"two":      secretVal + "\n" + secretVal + "\n",
		"badchars": "X-Plex-Token: " + secretVal + " trailing\n",
		"big":      strings.Repeat("a", 5000),
	}
	for name, body := range bad {
		_, err := LoadTokenFile(write(name, body))
		if !errors.Is(err, ErrInvalidToken) {
			t.Errorf("%s: err = %v, want ErrInvalidToken", name, err)
		}
		if err != nil && strings.Contains(err.Error(), secretVal) {
			t.Errorf("%s: error leaks token: %v", name, err)
		}
	}
	if _, err := LoadTokenFile(filepath.Join(dir, "missing")); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("missing file: %v", err)
	}
}

func TestTokenNeverPrinted(t *testing.T) {
	tok, _ := ParseToken(secretVal)
	c, err := New("http://plex.invalid:32400", tok)
	if err != nil {
		t.Fatal(err)
	}
	holder := struct {
		Tok Token
		tok Token
	}{tok, tok}
	var out []string
	for _, f := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
		out = append(out, fmt.Sprintf(f, tok), fmt.Sprintf(f, holder), fmt.Sprintf(f, c), fmt.Sprintf(f, *c))
	}
	j, _ := json.Marshal(holder)
	out = append(out, string(j))
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "token", tok, "holder", holder)
	slog.New(slog.NewTextHandler(&buf, nil)).Info("x", "token", tok, "client", c)
	out = append(out, buf.String())
	for _, s := range out {
		if strings.Contains(s, secretVal) {
			t.Fatalf("token leaked: %s", s)
		}
	}
}
