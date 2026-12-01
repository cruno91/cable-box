package fs42

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/cruno91/cablebox/internal/channel"
)

// FillerPlan assigns real commercials and bumps to a channel. Default
// applies to the whole station (and fallback fill); Pools override it per
// pool through tag_overrides.
type FillerPlan struct {
	CommercialFree bool                 `json:"commercial_free"`
	Default        FillerSet            `json:"default"`
	Pools          map[string]FillerSet `json:"pools,omitempty"`
}

// FillerSet is the ads (commercials and trailers) and bumps for a station or
// a pool. An empty list keeps the station's.
type FillerSet struct {
	Ads   []Clip `json:"ads,omitempty"`
	Bumps []Clip `json:"bumps,omitempty"`
}

// Clip is one filler file on the Pi. Hints limit when it can play; clips
// with hints are linked into a subdirectory named in meta_hints.
type Clip struct {
	Path      string `json:"path"`
	DateRange string `json:"date_range,omitempty"` // "Month D - Month D"
	DayPart   string `json:"day_part,omitempty"`   // an FS42 default day part
}

var (
	dayParts    = []string{"morning", "daytime", "prime", "late", "overnight"}
	fillerDirRE = regexp.MustCompile(`^(ads|bumps)-[0-9]+$`)
)

func (c Clip) hinted() bool { return c.DateRange != "" || c.DayPart != "" }

// fillerDirs links each distinct clip set once, as <kind>-N with hinted
// clips in <kind>-N/hM subdirectories.
type fillerDirs struct {
	content string
	links   []Link
	hints   []map[string]any
	bySig   map[string]string
	count   map[string]int
}

func (f *fillerDirs) dir(kind string, clips []Clip) (string, error) {
	sorted := slices.Clone(clips)
	slices.SortFunc(sorted, func(a, b Clip) int {
		return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.DateRange, b.DateRange), cmp.Compare(a.DayPart, b.DayPart))
	})
	sig, _ := json.Marshal(sorted)
	key := kind + string(sig)
	if d, ok := f.bySig[key]; ok {
		return d, nil
	}
	f.count[kind]++
	name := fmt.Sprintf("%s-%d", kind, f.count[kind])
	type group struct{ dateRange, dayPart string }
	sub := map[group]string{}
	paths := map[string]bool{}
	names := map[string]bool{}
	for _, c := range sorted {
		if err := c.check(); err != nil {
			return "", err
		}
		base := path.Base(c.Path)
		if paths[c.Path] || names[base] {
			return "", fmt.Errorf("filler %q: listed twice or file name not unique in its set", c.Path)
		}
		paths[c.Path], names[base] = true, true
		dir := name
		if c.hinted() {
			g := group{c.DateRange, c.DayPart}
			if sub[g] == "" {
				sub[g] = fmt.Sprintf("%s/h%d", name, len(sub)+1)
				h := map[string]any{"tags": []string{f.content + "/" + sub[g]}}
				if c.DateRange != "" {
					h["date_range"] = c.DateRange
				}
				if c.DayPart != "" {
					h["day_part"] = c.DayPart
				}
				f.hints = append(f.hints, h)
			}
			dir = sub[g]
		}
		f.links = append(f.links, Link{dir, base, c.Path})
	}
	f.bySig[key] = name
	return name, nil
}

func (c Clip) check() error {
	if !strings.HasPrefix(c.Path, "/") || path.Clean(c.Path) != c.Path || path.Base(c.Path) == "/" {
		return fmt.Errorf("filler %q: want a clean absolute file path", c.Path)
	}
	if c.DateRange != "" {
		if _, err := channel.SeasonDates(c.DateRange); err != nil || !strings.Contains(c.DateRange, " - ") {
			return fmt.Errorf("filler %q: date_range %q: want \"Month D - Month D\"", c.Path, c.DateRange)
		}
	}
	if c.DayPart != "" && !slices.Contains(dayParts, c.DayPart) {
		return fmt.Errorf("filler %q: day_part %q: want one of %v", c.Path, c.DayPart, dayParts)
	}
	return nil
}

// applyPlan adds a filler plan's links and station settings. It returns the
// station bump files for the fallback tag, or nil to use the synthetic filler.
func applyPlan(conf map[string]any, st *Station, res *channel.Resolution, p *FillerPlan, contentDir string) ([]Clip, error) {
	f := &fillerDirs{content: contentDir, bySig: map[string]string{}, count: map[string]int{}}
	unhinted := func(cs []Clip) []Clip {
		return slices.DeleteFunc(slices.Clone(cs), Clip.hinted)
	}
	var fill []Clip
	if len(p.Default.Bumps) > 0 {
		if fill = unhinted(p.Default.Bumps); len(fill) == 0 {
			return nil, fmt.Errorf("fs42: %s: default bumps all have hints; some must always be playable", res.Key)
		}
		d, err := f.dir("bumps", p.Default.Bumps)
		if err != nil {
			return nil, fmt.Errorf("fs42: %s: %w", res.Key, err)
		}
		conf["bump_dir"] = d
	}
	conf["commercial_free"] = p.CommercialFree
	if p.CommercialFree && (len(p.Default.Ads) > 0 || slices.ContainsFunc(slices.Collect(maps.Values(p.Pools)),
		func(s FillerSet) bool { return len(s.Ads) > 0 })) {
		return nil, fmt.Errorf("fs42: %s: ads on a commercial-free channel", res.Key)
	}
	if !p.CommercialFree {
		if len(unhinted(p.Default.Ads)) == 0 {
			return nil, fmt.Errorf("fs42: %s: default ads must include some without hints", res.Key)
		}
		d, err := f.dir("ads", p.Default.Ads)
		if err != nil {
			return nil, fmt.Errorf("fs42: %s: %w", res.Key, err)
		}
		conf["commercial_dir"] = d
	}
	overrides := map[string]any{}
	for _, pool := range slices.Sorted(maps.Keys(p.Pools)) {
		if _, ok := res.Pools[pool]; !ok {
			return nil, fmt.Errorf("fs42: %s: filler plan names unknown pool %q", res.Key, pool)
		}
		s, o := p.Pools[pool], map[string]any{}
		for _, k := range []struct {
			kind, key string
			clips     []Clip
		}{{"ads", "commercial_dir", s.Ads}, {"bumps", "bump_dir", s.Bumps}} {
			if len(k.clips) == 0 {
				continue
			}
			d, err := f.dir(k.kind, k.clips)
			if err != nil {
				return nil, fmt.Errorf("fs42: %s pool %s: %w", res.Key, pool, err)
			}
			o[k.key] = d
		}
		if len(o) > 0 {
			overrides[pool] = o
		}
	}
	if len(overrides) > 0 {
		conf["tag_overrides"] = overrides
	}
	if len(f.hints) > 0 {
		conf["meta_hints"] = f.hints
	}
	st.Links = append(st.Links, f.links...)
	return fill, nil
}
