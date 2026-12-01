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

func TestChannel(t *testing.T) {
	t.Setenv(db.EnvURL, dbtest.Empty(t))
	if err := migrate(); err != nil {
		t.Fatal(err)
	}
	s := plextest.New(t)
	s.AddSection(plextest.Section{Key: "2", Type: "show", Title: "Shows"})
	s.Add("2",
		plextest.Item{RatingKey: "20", Type: "show", Title: "Show", Year: 1995, GUID: "plex://show/20"},
		plextest.Item{RatingKey: "21", Type: "episode", Title: "Pilot", ParentRatingKey: "20", GrandparentRatingKey: "20",
			AirDate: "1995-01-01", DurationMS: 1_320_000, Media: []plextest.Media{{ID: 2,
				Parts: []plextest.Part{{ID: 2, File: `X:\TV\Show\s01e01.mkv`, DurationMS: 1_320_000}}}}})
	dir := t.TempDir()
	tokFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokFile, []byte(plextest.Token), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := syncCmd([]string{"-url", s.URL, "-token-file", tokFile, "-sections", "2", "-map", `windows:X:\=/mnt/nas`}, &out); err != nil {
		t.Fatalf("sync: %v\n%s", err, out.String())
	}
	write := func(name, title string) string {
		p := filepath.Join(dir, name)
		d := `{"schema": 1, "key": "` + strings.TrimSuffix(name, ".json") + `", "name": "Ch", "number": ` +
			map[string]string{"a.json": "3", "b.json": "3", "c.json": "4"}[name] + `, "timezone": "America/New_York",
			"pools": {"all": {"include": [{"title": "` + title + `"}]}},
			"days": {"mon": [{"start": "00:00", "end": "24:00", "pool": "all"}], "tue": [{"start": "00:00", "end": "24:00", "pool": "all"}],
			"wed": [{"start": "00:00", "end": "24:00", "pool": "all"}], "thu": [{"start": "00:00", "end": "24:00", "pool": "all"}],
			"fri": [{"start": "00:00", "end": "24:00", "pool": "all"}], "sat": [{"start": "00:00", "end": "24:00", "pool": "all"}],
			"sun": [{"start": "00:00", "end": "24:00", "off_air": true}]}}`
		if err := os.WriteFile(p, []byte(d), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	a, b, c := write("a.json", "Show"), write("b.json", "Show"), write("c.json", "Missing")

	out.Reset()
	if err := channelCmd([]string{"check", a}, &out); err != nil {
		t.Fatalf("check: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), `"members": 1`) || !strings.Contains(out.String(), `"digest": "sha256:`) {
		t.Fatal(out.String())
	}
	out.Reset()
	if err := channelCmd([]string{"check", a, b}, &out); err == nil || !strings.Contains(out.String(), "3 is used by") {
		t.Fatalf("lineup: %v\n%s", err, out.String())
	}
	out.Reset()
	if err := channelCmd([]string{"check", c}, &out); err == nil || !strings.Contains(out.String(), "not in the catalog") {
		t.Fatalf("missing title: %v\n%s", err, out.String())
	}
	for i, want := range []string{`"created": true`, `"created": false`} {
		out.Reset()
		if err := channelCmd([]string{"save", a}, &out); err != nil || !strings.Contains(out.String(), want) {
			t.Fatalf("save %d: %v\n%s", i, err, out.String())
		}
	}
	out.Reset()
	gen := filepath.Join(dir, "gen")
	if err := channelCmd([]string{"compile", "-out", gen, "-content-root", "/pi/gen", "-bump", "/pi/filler/b.mp4", a}, &out); err != nil {
		t.Fatalf("compile: %v\n%s", err, out.String())
	}
	conf, err := os.ReadFile(filepath.Join(gen, "cm_a.json"))
	if err != nil || !strings.Contains(string(conf), `"content_dir": "/pi/gen/a/`) {
		t.Fatalf("config: %v\n%s", err, conf)
	}
	plan, err := os.ReadFile(filepath.Join(gen, "cm_a.links.json"))
	if err != nil || !strings.Contains(string(plan), `"target": "/mnt/nas/TV/Show/s01e01.mkv"`) || !strings.Contains(string(plan), `"dir": "bump"`) {
		t.Fatalf("plan: %v\n%s", err, plan)
	}
	fp := filepath.Join(dir, "plan.json")
	os.WriteFile(fp, []byte(`{"channels": {"a": {"default": {"ads": [{"path": "/pi/ads/x.mp4"}]}}}}`), 0o644)
	if err := channelCmd([]string{"compile", "-out", gen, "-content-root", "/pi/gen", "-bump", "/b.mp4", "-filler-plan", fp, a}, &out); err != nil {
		t.Fatalf("compile with plan: %v", err)
	}
	if conf, _ = os.ReadFile(filepath.Join(gen, "cm_a.json")); !strings.Contains(string(conf), `"commercial_dir": "ads-1"`) {
		t.Fatalf("config with plan:\n%s", conf)
	}
	os.WriteFile(fp, []byte(`{"channels": {}, "extra": 1}`), 0o644)
	if err := channelCmd([]string{"compile", "-out", gen, "-content-root", "/pi/gen", "-bump", "/b.mp4", "-filler-plan", fp, a}, &out); err == nil {
		t.Fatal("unknown plan field accepted")
	}
	if err := channelCmd([]string{"compile", "-out", gen, "-content-root", "/pi/gen", "-bump", "/b.mp4", "-season", "xmas=December 1", a}, &out); err == nil {
		t.Fatal("unknown season accepted")
	}
	out.Reset()
	if err := channelCmd([]string{"find", "-kind", "show", "the show"}, &out); err != nil ||
		!strings.Contains(out.String(), `"guid": "plex://show/20"`) {
		t.Fatalf("find: %v\n%s", err, out.String())
	}
}
