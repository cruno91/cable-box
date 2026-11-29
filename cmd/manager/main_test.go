package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cruno91/cablebox/internal/db"
	"github.com/cruno91/cablebox/internal/db/dbtest"
	"github.com/cruno91/cablebox/internal/plex/plextest"
)

func TestSync(t *testing.T) {
	t.Setenv(db.EnvURL, dbtest.Empty(t))
	if err := migrate(); err != nil {
		t.Fatal(err)
	}
	s := plextest.New(t)
	s.AddSection(plextest.Section{Key: "1", Type: "movie", Title: "Films"})
	s.AddSection(plextest.Section{Key: "2", Type: "show", Title: "Shows"})
	s.Add("1", plextest.Item{RatingKey: "10", Type: "movie", Title: "A", Media: []plextest.Media{{ID: 1,
		Parts: []plextest.Part{{ID: 1, File: `X:\Films\a.mkv`}}}}})
	tokFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokFile, []byte("X-Plex-Token: "+plextest.Token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	args := []string{"-url", s.URL, "-token-file", tokFile, "-sections", "1", "-map", `windows:X:\=/mnt/nas`}
	if err := syncCmd(args, &out); err != nil {
		t.Fatalf("sync: %v\n%s", err, out.String())
	}
	var rep struct {
		Libraries []libraryOut
		Runs      []runOut
	}
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if len(rep.Libraries) != 2 || len(rep.Runs) != 1 || rep.Runs[0].State != "complete" || rep.Runs[0].Seen != 1 {
		t.Fatalf("report = %s", out.String())
	}
	if strings.Contains(out.String(), plextest.Token) {
		t.Fatal("token in output")
	}

	if err := syncCmd([]string{"-url", s.URL, "-token-file", tokFile, "-sections", "7"}, &out); err == nil ||
		!strings.Contains(err.Error(), "[7]") {
		t.Fatalf("unknown section: %v", err)
	}

	s.SetOmitTotalSize(true)
	out.Reset()
	if err := syncCmd([]string{"-url", s.URL, "-token-file", tokFile}, &out); err == nil ||
		!strings.Contains(err.Error(), "did not complete") {
		t.Fatalf("incomplete run: %v\n%s", err, out.String())
	}
}
