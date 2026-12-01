package linktree_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cruno91/cablebox/internal/linktree"
)

func TestBuild(t *testing.T) {
	tmp := t.TempDir()
	nas := filepath.Join(tmp, "nas")
	outside := filepath.Join(tmp, "outside")
	for _, d := range []string{nas + "/TV/Show", outside, nas + "/dir.mkv"} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p string) {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(nas + "/TV/Show/e1.MKV")
	write(nas + "/TV/Show/e2.avi")
	write(outside + "/secret.mkv")
	write(nas + "/locked.mkv")
	os.Chmod(nas+"/locked.mkv", 0)
	if err := os.Symlink(outside+"/secret.mkv", nas+"/escape.mkv"); err != nil {
		t.Fatal(err)
	}
	mountinfo := filepath.Join(tmp, "mountinfo")
	os.WriteFile(mountinfo, []byte("36 35 0:31 / "+strings.ReplaceAll(nas, " ", `\040`)+" ro - cifs //x/y ro\n"), 0o644)

	root := filepath.Join(tmp, "gen", "ch", "r1")
	plan := []linktree.Link{
		{"cartoons", "Show - S01E01 - Pilot--0123abcd.mkv", nas + "/TV/Show/e1.MKV"},
		{"cartoons", "Show - S01E02--0123abce.avi", nas + "/TV/Show/e2.avi"},
		{"cartoons", "Show - S01E02--0123abce.avi", nas + "/TV/Show/e2.avi"},
		{"cartoons", "missing--1.mkv", nas + "/TV/Show/e9.mkv"},
		{"cartoons", "escape--1.mkv", nas + "/escape.mkv"},
		{"cartoons", "outside--1.mkv", outside + "/secret.mkv"},
		{"cartoons", "dir--1.mkv", nas + "/dir.mkv"},
		{"cartoons", "upper--1.MKV", nas + "/TV/Show/e1.MKV"},
		{"cartoons", "../up--1.mkv", nas + "/TV/Show/e1.MKV"},
		{"Bad Dir", "x--1.mkv", nas + "/TV/Show/e1.MKV"},
		{"ads-1/h1/x", "x--1.mkv", nas + "/TV/Show/e1.MKV"},
		{"ads-1/h1", "sub--1.mkv", nas + "/TV/Show/e1.MKV"},
		{"cartoons", "rel--1.mkv", "TV/Show/e1.MKV"},
		{"cartoons", "dots--1.mkv", nas + "/TV/../TV/Show/e1.MKV"},
		{"cartoons", "locked--1.mkv", nas + "/locked.mkv"},
	}
	o := linktree.Options{Root: root, Allow: []string{nas}, Mounted: []string{nas}, MountInfo: mountinfo,
		Extensions: []string{"mkv", "avi"}}
	res, err := linktree.Build(plan, o)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"duplicate link", "target: no such file or directory", "target resolves outside the allowed roots",
		"target resolves outside the allowed roots", "target is not a regular file", "link extension not allowed",
		"bad link name", "bad directory name", "bad directory name", "target is not a clean absolute path", "target is not a clean absolute path",
		"target: not readable: permission denied"}
	if res.Created != 3 || len(res.Failed) != len(want) {
		t.Fatalf("result = %+v", res)
	}
	for i, f := range res.Failed {
		if f.Reason != want[i] {
			t.Errorf("failure %d (%s) = %q, want %q", i, f.Name, f.Reason, want[i])
		}
	}
	if got, err := os.Readlink(filepath.Join(root, "cartoons", plan[0].Name)); err != nil || got != plan[0].Target {
		t.Fatalf("link = %q, %v", got, err)
	}
	if _, err := os.Readlink(filepath.Join(root, "ads-1", "h1", "sub--1.mkv")); err != nil {
		t.Fatalf("subdirectory link: %v", err)
	}
	entries, _ := os.ReadDir(filepath.Join(root, "cartoons"))
	if len(entries) != 2 {
		t.Fatalf("%d entries", len(entries))
	}

	if _, err := linktree.Build(plan, o); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("rebuild: %v", err)
	}
	o.Root = filepath.Join(tmp, "gen", "ch", "r2")
	o.MountInfo = filepath.Join(tmp, "empty")
	os.WriteFile(o.MountInfo, nil, 0o644)
	if _, err := linktree.Build(plan, o); err == nil || !strings.Contains(err.Error(), "is not mounted") {
		t.Fatalf("unmounted: %v", err)
	}
	if _, err := os.Lstat(o.Root); !os.IsNotExist(err) {
		t.Fatal("root created despite unmounted NAS")
	}
}
