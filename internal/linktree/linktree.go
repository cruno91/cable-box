// Package linktree creates a channel revision's link tree on the Pi from a
// link plan, checking every target first (docs/ARCHITECTURE.md, "Path
// mapping"): a target must canonicalise to a readable regular file under an
// allowed root, and roots that must be mounts must appear in the mount table.
// A link that fails a check is reported and not created, so FS42 never sees
// a dangling link.
package linktree

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
)

// Link is one planned symlink: Root/Dir/Name -> Target. Dir is one name or
// two (name/name).
type Link struct {
	Dir    string `json:"dir"`
	Name   string `json:"name"`
	Target string `json:"target"`
}

// Options for Build.
type Options struct {
	Root       string   // created; must not exist
	Allow      []string // absolute roots targets must resolve under
	Mounted    []string // allowed roots that must be mount points
	Extensions []string // allowed link extensions, lowercase
	MountInfo  string   // mount table to read; default /proc/self/mountinfo
	Workers    int      // targets checked concurrently; default 8
}

// Failure is a link that wasn't created.
type Failure struct {
	Link
	Reason string `json:"reason"`
}

// Result of Build.
type Result struct {
	Created int       `json:"created"`
	Failed  []Failure `json:"failed"`
}

var dirRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}(/[a-z][a-z0-9-]{0,31})?$`)

// Build creates the tree. It returns an error, before creating anything, if
// the options or the mounts are wrong; per-link problems are in Result.
func Build(plan []Link, o Options) (Result, error) {
	res := Result{Failed: []Failure{}}
	if !filepath.IsAbs(o.Root) || filepath.Clean(o.Root) != o.Root {
		return res, fmt.Errorf("linktree: root must be a clean absolute path")
	}
	if _, err := os.Lstat(o.Root); !errors.Is(err, os.ErrNotExist) {
		return res, fmt.Errorf("linktree: %s already exists; trees are never rebuilt in place", o.Root)
	}
	if len(o.Allow) == 0 {
		return res, fmt.Errorf("linktree: no allowed roots")
	}
	allow := make([]string, len(o.Allow))
	for i, a := range o.Allow {
		c, err := filepath.EvalSymlinks(a)
		if err != nil || !filepath.IsAbs(a) {
			return res, fmt.Errorf("linktree: allowed root %s: %v", a, err)
		}
		allow[i] = c
	}
	if len(o.Mounted) > 0 {
		mounts, err := mountPoints(cmp.Or(o.MountInfo, "/proc/self/mountinfo"))
		if err != nil {
			return res, err
		}
		for _, m := range o.Mounted {
			if !slices.Contains(o.Allow, m) {
				return res, fmt.Errorf("linktree: %s must be mounted but isn't an allowed root", m)
			}
			if !slices.Contains(mounts, filepath.Clean(m)) {
				return res, fmt.Errorf("linktree: %s is not mounted", m)
			}
		}
	}

	// Names first (cheap, order-dependent), then targets concurrently: on a
	// slow network share each check costs several round trips.
	reasons := make([]string, len(plan))
	seen := map[string]bool{}
	for i, l := range plan {
		reasons[i] = checkName(l, o, seen)
	}
	work := make(chan int)
	var wg sync.WaitGroup
	for range max(1, cmp.Or(o.Workers, 8)) {
		wg.Go(func() {
			for i := range work {
				reasons[i] = checkTarget(plan[i].Target, allow)
			}
		})
	}
	for i := range plan {
		if reasons[i] == "" {
			work <- i
		}
	}
	close(work)
	wg.Wait()

	for i, l := range plan {
		if reasons[i] != "" {
			res.Failed = append(res.Failed, Failure{l, reasons[i]})
			continue
		}
		dir := filepath.Join(o.Root, l.Dir)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return res, err
		}
		if err := os.Symlink(l.Target, filepath.Join(dir, l.Name)); err != nil {
			return res, err
		}
		res.Created++
	}
	return res, nil
}

func checkName(l Link, o Options, seen map[string]bool) string {
	if !dirRE.MatchString(l.Dir) {
		return "bad directory name"
	}
	if l.Name == "" || l.Name == "." || l.Name == ".." || len(l.Name) > 255 ||
		strings.ContainsAny(l.Name, "/\x00") || strings.HasPrefix(l.Name, ".") {
		return "bad link name"
	}
	ext := l.Name[strings.LastIndexByte(l.Name, '.')+1:]
	if !strings.Contains(l.Name, ".") || !slices.Contains(o.Extensions, ext) {
		return "link extension not allowed"
	}
	if k := l.Dir + "/" + l.Name; seen[k] {
		return "duplicate link"
	} else {
		seen[k] = true
	}
	if !filepath.IsAbs(l.Target) || filepath.Clean(l.Target) != l.Target {
		return "target is not a clean absolute path"
	}
	return ""
}

func checkTarget(target string, allow []string) string {
	canon, err := filepath.EvalSymlinks(target)
	if err != nil {
		return "target: " + reason(err)
	}
	if !slices.ContainsFunc(allow, func(a string) bool { return canon == a || strings.HasPrefix(canon, a+"/") }) {
		return "target resolves outside the allowed roots"
	}
	fi, err := os.Stat(canon)
	if err != nil {
		return "target: " + reason(err)
	}
	if !fi.Mode().IsRegular() {
		return "target is not a regular file"
	}
	if err := syscall.Access(canon, 4 /* R_OK */); err != nil {
		return "target: not readable: " + err.Error()
	}
	return ""
}

func reason(err error) string {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}

// mountPoints reads mount points (field 5) from a mountinfo file.
func mountPoints(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("linktree: mount table: %w", err)
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fs := strings.Fields(sc.Text())
		if len(fs) > 4 {
			out = append(out, unescape(fs[4]))
		}
	}
	return out, sc.Err()
}

// unescape decodes mountinfo's octal escapes (\040 for space).
func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			var v int
			if _, err := fmt.Sscanf(s[i+1:i+4], "%03o", &v); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
