// Package fs42 compiles resolved channel definitions into FieldStation42
// station configs and link plans (rules in docs/fs42-integration.md).
//
// Each pool becomes one flat tag directory of file symlinks. Each hour slot
// is a two-position tag list, one per half hour, with max_duration per
// position set to the minutes left in that position's block: FS42 resumes
// mid-hour after content that ends on the half hour. Synthetic filler is
// linked into the bump directory and the fallback tag directory, so a
// remainder no pool member fits plays filler. A FillerPlan replaces it with
// real bumps and ads: one directory per distinct clip set, picked per pool
// through tag_overrides, with dated and day-part clips in subdirectories
// named in meta_hints. Seasons become week_overrides; an hour a season
// touches is emitted whole, the other half taken from the regular schedule.
package fs42

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/cruno91/cablebox/internal/channel"
	"github.com/cruno91/cablebox/internal/pathmap"
)

// Filler directories, relative to the content dir. Pools can't use these names.
const (
	BumpDir = "bump" // bump_dir
	FillDir = "fill" // fallback_tag
)

// Options control compilation.
type Options struct {
	// ContentDir is the absolute content root for this revision on the Pi.
	ContentDir string
	Mapper     *pathmap.Mapper
	// Sample keeps at most this many members per pool, chosen by hash of
	// channel key, pool and item, preferring members that fit the pool's
	// shortest block. 0 keeps all.
	Sample int
	// SeasonDates replaces a season's dates (testing a season out of
	// season). Replaced seasons come first, so they win any overlap.
	SeasonDates map[string]string
	// Filler lists absolute synthetic filler files on the Pi; at least one is
	// required. They are the bumps and fallback fill unless Plan has bumps.
	Filler []string
	// Plan assigns real ads and bumps; nil keeps the channel commercial-free
	// with only the synthetic filler.
	Plan *FillerPlan
}

// Link is one planned symlink: ContentDir/Dir/Name -> Target.
type Link struct {
	Dir    string `json:"dir"`
	Name   string `json:"name"`
	Target string `json:"target"`
}

// Station is a compiled channel.
type Station struct {
	Key         string          `json:"key"`
	NetworkName string          `json:"network_name"`
	Number      int             `json:"number"`
	Config      json.RawMessage `json:"config"` // {"station_conf": {...}}
	Links       []Link          `json:"links"`
	Members     int             `json:"members"` // before sampling
}

// ConfName is the base name of a channel's station config and link plan
// files, from its key. It marks the config as managed and never changes.
func ConfName(key string) string { return "cm_" + strings.ReplaceAll(key, "-", "_") }

var dayNames = map[string]string{"mon": "monday", "tue": "tuesday", "wed": "wednesday", "thu": "thursday",
	"fri": "friday", "sat": "saturday", "sun": "sunday"}

// Compile compiles a resolution without errors.
func Compile(res *channel.Resolution, o Options) (*Station, error) {
	if len(res.Errors) > 0 {
		return nil, fmt.Errorf("fs42: %s has resolution errors", res.Key)
	}
	if !strings.HasPrefix(o.ContentDir, "/") {
		return nil, fmt.Errorf("fs42: content dir must be absolute")
	}
	if len(o.Filler) == 0 {
		return nil, fmt.Errorf("fs42: no filler: FS42 can't schedule without it")
	}
	for pool := range res.Pools {
		if pool == BumpDir || pool == FillDir || fillerDirRE.MatchString(pool) {
			return nil, fmt.Errorf("fs42: %s: pool name %q is reserved", res.Key, pool)
		}
	}
	d := res.Definition
	sched := d.Schedule()
	for name := range o.SeasonDates {
		if !slices.ContainsFunc(d.Seasons, func(s channel.Season) bool { return s.Name == name }) {
			return nil, fmt.Errorf("fs42: %s has no season %q", res.Key, name)
		}
	}

	st := &Station{Key: res.Key, NetworkName: res.Definition.Name, Number: res.Number}
	shortest := map[string]int{}
	for _, b := range sched {
		if b.Pool != "" && (shortest[b.Pool] == 0 || b.Minutes() < shortest[b.Pool]) {
			shortest[b.Pool] = b.Minutes()
		}
	}
	for _, pool := range slices.Sorted(maps.Keys(res.Pools)) {
		ms := res.Pools[pool].Members
		st.Members += len(ms)
		ms = sample(ms, o.Sample, res.Key+"/"+pool, int64(shortest[pool])*60_000)
		names := map[string]bool{}
		for _, m := range ms {
			r, err := o.Mapper.Map(m.SourceID, m.File)
			if err != nil {
				return nil, fmt.Errorf("fs42: %s pool %s: %w", res.Key, pool, err)
			}
			name := LinkName(m, r.Path)
			if names[name] {
				return nil, fmt.Errorf("fs42: %s pool %s: duplicate link name %q", res.Key, pool, name)
			}
			names[name] = true
			st.Links = append(st.Links, Link{Dir: pool, Name: name, Target: r.Path})
		}
	}
	fillNames := map[string]bool{}
	for _, f := range o.Filler {
		name := f[strings.LastIndexByte(f, '/')+1:]
		if !strings.HasPrefix(f, "/") || fillNames[name] {
			return nil, fmt.Errorf("fs42: filler %q: want an absolute path with a unique file name", f)
		}
		fillNames[name] = true
	}

	conf := map[string]any{
		"network_name": d.Name, "network_long_name": d.Name, "channel_number": d.Number,
		"network_type": "standard", "schedule_increment": 30, "break_strategy": "end", "commercial_free": true,
		"content_dir": o.ContentDir, "bump_dir": BumpDir, "fallback_tag": FillDir,
		"standby_image": "runtime/standby.png", "be_right_back_media": "runtime/brb.png",
	}
	var fillClips []Clip
	if o.Plan != nil {
		var err error
		if fillClips, err = applyPlan(conf, st, res, o.Plan, o.ContentDir); err != nil {
			return nil, err
		}
	}
	for _, f := range o.Filler {
		name := f[strings.LastIndexByte(f, '/')+1:]
		if conf["bump_dir"] == BumpDir {
			st.Links = append(st.Links, Link{BumpDir, name, f})
		}
		if fillClips == nil {
			st.Links = append(st.Links, Link{FillDir, name, f})
		}
	}
	for _, c := range fillClips {
		st.Links = append(st.Links, Link{FillDir, path.Base(c.Path), c.Path})
	}
	base := map[string]*[channel.SlotsPerDay]cell{}
	for _, day := range channel.Days {
		base[day] = &[channel.SlotsPerDay]cell{}
	}
	var seasons []channel.DayBlock
	for i, b := range sched {
		if b.Season != "" {
			seasons = append(seasons, b)
			continue
		}
		fill(base[b.Day], b, i)
	}
	for _, day := range channel.Days {
		conf[dayNames[day]] = hours(base[day], nil)
	}

	type override struct {
		key  string
		days map[string]any
	}
	var ovs []override
	for _, se := range d.Seasons {
		dates, moved := o.SeasonDates[se.Name]
		if !moved {
			dates = se.Dates
		}
		days := map[string]any{}
		for _, day := range channel.Days {
			merged := *base[day]
			touched := [24]bool{}
			for i, b := range seasons {
				if b.Season == se.Name && b.Day == day {
					fill(&merged, b, len(sched)+i)
					for s := b.From; s < b.To; s++ {
						touched[s/2] = true
					}
				}
			}
			if h := hours(&merged, &touched); len(h) > 0 {
				days[dayNames[day]] = h
			}
		}
		ov := override{dates, days}
		if moved {
			ovs = slices.Insert(ovs, 0, ov)
		} else {
			ovs = append(ovs, ov)
		}
	}
	if len(ovs) > 0 {
		// FS42 takes the first matching key in file order; json.Marshal sorts
		// map keys, so build the object by hand.
		var b strings.Builder
		b.WriteByte('{')
		for i, ov := range ovs {
			if i > 0 {
				b.WriteByte(',')
			}
			k, _ := json.Marshal(ov.key)
			v, err := json.Marshal(ov.days)
			if err != nil {
				return nil, err
			}
			b.Write(k)
			b.WriteByte(':')
			b.Write(v)
		}
		b.WriteByte('}')
		conf["week_overrides"] = json.RawMessage(b.String())
	}
	out, err := json.MarshalIndent(map[string]any{"station_conf": conf}, "", "  ")
	if err != nil {
		return nil, err
	}
	st.Config = out
	return st, nil
}

// cell is one half-hour slot: the block (by index) that fills it, and where
// that block ends.
type cell struct {
	set    bool
	block  int
	pool   string
	offAir bool
	end    int // slot where the block ends in this grid (exclusive); set by hours
}

func fill(g *[channel.SlotsPerDay]cell, b channel.DayBlock, id int) {
	for s := b.From; s < b.To; s++ {
		g[s] = cell{set: true, block: id, pool: b.Pool, offAir: b.OffAir}
	}
}

// hours builds a day's hour slots. With only set, it emits only those hours.
func hours(g *[channel.SlotsPerDay]cell, only *[24]bool) map[string]any {
	// A block ends where the next one starts in this grid: a season block
	// can cut a regular block short.
	for s := channel.SlotsPerDay - 1; s >= 0; s-- {
		g[s].end = s + 1
		if s+1 < channel.SlotsPerDay && g[s+1].set && g[s+1].block == g[s].block {
			g[s].end = g[s+1].end
		}
	}
	out := map[string]any{}
	for h := range 24 {
		if only != nil && !only[h] {
			continue
		}
		a, b := g[2*h], g[2*h+1]
		if !a.set || a.offAir {
			continue // validation keeps off-air on whole hours
		}
		out[fmt.Sprint(h)] = map[string]any{"tags": []string{a.pool, b.pool},
			"max_duration": []int{(a.end - 2*h) * 30, (b.end - 2*h - 1) * 30}}
	}
	return out
}

func sample(ms []channel.Member, n int, seed string, fitMS int64) []channel.Member {
	if n <= 0 || len(ms) <= n {
		return ms
	}
	type keyed struct {
		k string
		m channel.Member
	}
	ks := make([]keyed, len(ms))
	for i, m := range ms {
		h := sha256.Sum256([]byte(seed + "/" + m.ItemID))
		ks[i] = keyed{hex.EncodeToString(h[:]), m}
	}
	fits := func(m channel.Member) bool { return m.DurationMS > 0 && m.DurationMS <= fitMS }
	slices.SortFunc(ks, func(a, b keyed) int {
		return cmp.Or(-cmpBool(fits(a.m), fits(b.m)), cmp.Compare(a.k, b.k))
	})
	out := make([]channel.Member, n)
	for i := range n {
		out[i] = ks[i].m
	}
	slices.SortFunc(out, func(a, b channel.Member) int { return cmp.Compare(a.ItemID, b.ItemID) })
	return out
}

func cmpBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}

// LinkName is "<title>--<id>.<ext>": the title FS42 shows on screen, eight
// hex digits of the item ID, and the target's extension in lowercase.
func LinkName(m channel.Member, target string) string {
	var title string
	switch {
	case m.Kind == "episode" && m.Season != nil && m.Episode != nil:
		title = fmt.Sprintf("%s - S%02dE%02d - %s", m.Show, *m.Season, *m.Episode, m.Title)
	case m.Kind == "episode":
		title = m.Show + " - " + m.Title
	case len(m.AirDate) >= 4:
		title = m.Title + " (" + m.AirDate[:4] + ")"
	default:
		title = m.Title
	}
	id := strings.ReplaceAll(m.ItemID, "-", "")
	if len(id) > 8 {
		id = id[:8]
	}
	ext := target[strings.LastIndexByte(target, '.')+1:]
	return clean(title, 200) + "--" + id + "." + strings.ToLower(ext)
}

// clean makes a title safe as one path component: no separators, control
// characters or leading dots, spaces collapsed, at most max bytes.
func clean(s string, max int) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		if r == '/' || r == '\\' || r == 0 || unicode.IsControl(r) || unicode.IsSpace(r) {
			space = true
			continue
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
		}
		space = false
		b.WriteRune(r)
	}
	t := strings.TrimLeft(b.String(), ".")
	for len(t) > max {
		_, size := utf8.DecodeLastRuneInString(t)
		t = t[:len(t)-size]
	}
	if t = strings.TrimSpace(t); t == "" {
		t = "untitled"
	}
	return t
}
