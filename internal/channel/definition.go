// Package channel parses, validates and resolves channel definitions.
//
// A definition is a versioned JSON document (schema 1). Parse rejects unknown
// fields and trailing data; Validate checks it without the catalog; Resolve
// turns its pools into catalog members.
//
//	{
//	  "schema": 1, "key": "kids", "name": "Kids", "number": 6,
//	  "timezone": "America/New_York",
//	  "require": {"kinds": ["episode"], "aired": {"to": 2004}},
//	  "pools": {"toons": {"include": [{"title": "Some Show", "year": 1993}]}},
//	  "templates": {"weekday": [{"start": "00:00", "end": "24:00", "pool": "toons"}]},
//	  "days": {"mon": ["weekday"], ..., "sun": [{"start": "00:00", "end": "24:00", "off_air": true}]}
//	}
//
// Each day is a list of template names and blocks. Together they must tile
// 00:00–24:00 in half-hour steps with no gaps or overlaps. Off-air blocks start
// and end on the hour. Seasons replace blocks on dates each year (for example
// "December 1 - December 25"); hours a season leaves out keep the regular
// schedule, and seasons' dates must not overlap.
package channel

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/cruno91/cablebox/internal/catalog"
)

// Schema is the definition schema version this package reads.
const Schema = 1

// Days are the day keys, Monday first.
var Days = []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}

// Definition is a channel definition.
type Definition struct {
	Schema    int                `json:"schema"`
	Key       string             `json:"key"`
	Name      string             `json:"name"`
	Number    int                `json:"number"`
	Timezone  string             `json:"timezone"`
	Note      string             `json:"note,omitempty"`
	Require   *Require           `json:"require,omitempty"`
	Pools     map[string]*Pool   `json:"pools"`
	Templates map[string][]Entry `json:"templates,omitempty"`
	Days      map[string][]Entry `json:"days"`
	Seasons   []Season           `json:"seasons,omitempty"`
}

// Season overrides blocks of the regular schedule on dates each year. Hours
// it doesn't schedule keep the regular schedule.
type Season struct {
	Name  string             `json:"name"`
	Dates string             `json:"dates"` // "October 25 - October 31", "December 24"; may wrap the year
	Note  string             `json:"note,omitempty"`
	Days  map[string][]Entry `json:"days"` // any subset of Days
}

// Pool is a set of episodes and movies. Members are the included items plus
// the items Match selects from the whole catalog, minus excluded items, all
// subject to Require. Includes bypass Match, never Require or availability.
type Pool struct {
	Title   string   `json:"title,omitempty"`
	Note    string   `json:"note,omitempty"`
	Include []Ref    `json:"include,omitempty"`
	Match   *Match   `json:"match,omitempty"`
	Require *Require `json:"require,omitempty"`
	Exclude []Ref    `json:"exclude,omitempty"`
}

// Match selects items from the whole catalog by theme.
type Match struct {
	Genres []string `json:"genres,omitempty"` // any of, direct or inherited
	Years  *Range   `json:"years,omitempty"`  // production year (the show's, for episodes)
}

// Require constrains every member. In a pool, each set field replaces the
// channel's.
type Require struct {
	Kinds     []string `json:"kinds,omitempty"`     // "episode", "movie"
	Premiered *Range   `json:"premiered,omitempty"` // production year (the show's, for episodes); unknown passes
	Aired     *Range   `json:"aired,omitempty"`     // air year; items without one pass
	Minutes   *Range   `json:"minutes,omitempty"`   // runtime
	// Titles keeps items whose own title (the episode's, for episodes)
	// contains any of these as whole words, compared as NormalizeTitle; a
	// trailing "s" is allowed ("santa" matches "Santa's", not "Santalune").
	Titles []string `json:"titles,omitempty"`
}

// Range is inclusive. Zero bounds are open.
type Range struct {
	From int `json:"from,omitempty"`
	To   int `json:"to,omitempty"`
}

// Contains reports whether v is in r. A nil range contains everything.
func (r *Range) Contains(v int) bool {
	return r == nil || ((r.From == 0 || v >= r.From) && (r.To == 0 || v <= r.To))
}

// Ref names a catalog item by GUID (a Plex GUID such as plex://show/..., or
// imdb://, tmdb://, tvdb://), or by title with an optional year and kind. A
// season ref adds Season to a show ref. Title is also kept as a label next to
// a GUID.
type Ref struct {
	GUID   string `json:"guid,omitempty"`
	Title  string `json:"title,omitempty"`
	Year   int    `json:"year,omitempty"`
	Kind   string `json:"kind,omitempty"` // "show" or "movie"; empty for either
	Season *int   `json:"season,omitempty"`
}

func (r Ref) String() string {
	var s string
	switch {
	case r.Title != "" && r.Year != 0:
		s = fmt.Sprintf("%q (%d)", r.Title, r.Year)
	case r.Title != "":
		s = strconv.Quote(r.Title)
	default:
		s = r.GUID
	}
	if r.Season != nil {
		s += fmt.Sprintf(" season %d", *r.Season)
	}
	return s
}

// Entry is a template name or a block.
type Entry struct {
	Template string
	Block    *Block
}

func (e Entry) MarshalJSON() ([]byte, error) {
	if e.Block != nil {
		return json.Marshal(e.Block)
	}
	return json.Marshal(e.Template)
}

func (e *Entry) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '"' {
		return json.Unmarshal(b, &e.Template)
	}
	var blk Block
	if err := strictDecode(b, &blk); err != nil {
		return err
	}
	e.Block = &blk
	return nil
}

// Block airs a pool, or nothing, from Start to End ("HH:MM", End may be
// "24:00").
type Block struct {
	Start  string `json:"start"`
	End    string `json:"end"`
	Pool   string `json:"pool,omitempty"`
	OffAir bool   `json:"off_air,omitempty"`
	Note   string `json:"note,omitempty"`
}

// Parse decodes a definition strictly: unknown fields and trailing data are
// errors. It does not validate.
func Parse(data []byte) (*Definition, error) {
	var d Definition
	if err := strictDecode(data, &d); err != nil {
		return nil, fmt.Errorf("channel: %w", err)
	}
	return &d, nil
}

func strictDecode(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing data after the definition")
	}
	return nil
}

// Problem is a validation or resolution finding at a JSON path.
type Problem struct {
	Path string `json:"path"`
	Msg  string `json:"message"`
}

func (p Problem) String() string { return p.Path + ": " + p.Msg }

// Problems is a list of problems; as an error it reports them all.
type Problems []Problem

func (ps Problems) Error() string {
	s := make([]string, len(ps))
	for i, p := range ps {
		s[i] = p.String()
	}
	return strings.Join(s, "; ")
}

var (
	keyRE  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	timeRE = regexp.MustCompile(`^([01][0-9]|2[0-4]):(00|30)$`)
	kinds  = []string{"episode", "movie"}
)

// SlotsPerDay is the number of half-hour slots in a day; slot 0 starts at
// 00:00.
const SlotsPerDay = 48

// Validate checks everything that doesn't need the catalog. It returns nil
// or Problems.
func (d *Definition) Validate() error {
	var ps Problems
	add := func(path, f string, a ...any) { ps = append(ps, Problem{path, fmt.Sprintf(f, a...)}) }

	if d.Schema != Schema {
		add("schema", "must be %d", Schema)
	}
	if !keyRE.MatchString(d.Key) {
		add("key", "must match %s", keyRE)
	}
	if strings.TrimSpace(d.Name) == "" {
		add("name", "required")
	} else if d.Name != strings.TrimSpace(d.Name) || utf8.RuneCountInString(d.Name) > 40 ||
		strings.ContainsFunc(d.Name, unicode.IsControl) {
		add("name", "must be at most 40 characters, without surrounding spaces or control characters")
	}
	if d.Number < 1 || d.Number > 999 {
		add("number", "must be 1–999")
	}
	if d.Timezone == "" || d.Timezone == "Local" {
		add("timezone", "required (IANA name)")
	} else if _, err := time.LoadLocation(d.Timezone); err != nil {
		add("timezone", "unknown zone %q", d.Timezone)
	}
	validateRequire(d.Require, "require", add)
	if len(d.Pools) == 0 {
		add("pools", "at least one pool is required")
	}
	for _, name := range sortedKeys(d.Pools) {
		p, path := d.Pools[name], "pools."+name
		if !keyRE.MatchString(name) {
			add(path, "pool names must match %s", keyRE)
		}
		if p == nil {
			add(path, "must be an object")
			continue
		}
		if len(p.Include) == 0 && p.Match == nil {
			add(path, "needs include or match")
		}
		for i, r := range p.Include {
			validateRef(r, fmt.Sprintf("%s.include[%d]", path, i), add)
		}
		for i, r := range p.Exclude {
			validateRef(r, fmt.Sprintf("%s.exclude[%d]", path, i), add)
		}
		if m := p.Match; m != nil {
			if len(m.Genres) == 0 && m.Years == nil {
				add(path+".match", "needs genres or years")
			}
			for i, g := range m.Genres {
				if strings.TrimSpace(g) == "" {
					add(fmt.Sprintf("%s.match.genres[%d]", path, i), "empty genre")
				}
			}
			validateRange(m.Years, path+".match.years", add)
		}
		validateRequire(p.Require, path+".require", add)
	}

	for _, name := range sortedKeys(d.Templates) {
		if !keyRE.MatchString(name) {
			add("templates."+name, "template names must match %s", keyRE)
		}
		for i, e := range d.Templates[name] {
			if e.Block == nil {
				add(fmt.Sprintf("templates.%s[%d]", name, i), "templates contain blocks only")
			}
		}
	}
	used := map[string]bool{}
	for k := range d.Days {
		if !slices.Contains(Days, k) {
			add("days."+k, "unknown day; use %s", strings.Join(Days, ", "))
		}
	}
	for _, day := range Days {
		entries, ok := d.Days[day]
		if !ok {
			add("days."+day, "missing; every day must be scheduled")
			continue
		}
		grid := d.validateDay(entries, "days."+day, used, add)
		for s := 0; s < SlotsPerDay; s++ {
			if !grid[s] {
				e := s
				for e < SlotsPerDay && !grid[e] {
					e++
				}
				add("days."+day, "nothing scheduled %s–%s", slotTime(s), slotTime(e))
				s = e
			}
		}
	}
	seasonDays := map[int]string{}
	for i, se := range d.Seasons {
		path := fmt.Sprintf("seasons[%d]", i)
		if !keyRE.MatchString(se.Name) {
			add(path+".name", "must match %s", keyRE)
		}
		for j := range i {
			if d.Seasons[j].Name == se.Name {
				add(path+".name", "duplicate season %q", se.Name)
			}
		}
		days, err := SeasonDates(se.Dates)
		if err != nil {
			add(path+".dates", "%v", err)
		}
		for _, yd := range days {
			if other, ok := seasonDays[yd]; ok {
				add(path+".dates", "overlaps season %q", other)
				break
			}
			seasonDays[yd] = se.Name
		}
		if len(se.Days) == 0 {
			add(path+".days", "schedules nothing")
		}
		for _, k := range sortedKeys(se.Days) {
			if !slices.Contains(Days, k) {
				add(path+".days."+k, "unknown day; use %s", strings.Join(Days, ", "))
				continue
			}
			d.validateDay(se.Days[k], path+".days."+k, used, add)
		}
	}
	for _, name := range sortedKeys(d.Pools) {
		if !used[name] {
			add("pools."+name, "not used by any block")
		}
	}
	if len(ps) == 0 {
		return nil
	}
	return ps
}

// validateDay checks a day's entries and returns the slots they fill.
func (d *Definition) validateDay(entries []Entry, where string, used map[string]bool, add func(string, string, ...any)) [SlotsPerDay]bool {
	var grid [SlotsPerDay]bool
	var owner [SlotsPerDay]string
	for i, e := range entries {
		at := fmt.Sprintf("%s[%d]", where, i)
		blocks, ok := d.expand(e)
		if !ok {
			add(at, "unknown template %q", e.Template)
			continue
		}
		for j, b := range blocks {
			path := at
			if e.Block == nil {
				path = fmt.Sprintf("templates.%s[%d] (via %s)", e.Template, j, at)
			}
			if b == nil {
				continue
			}
			from, to, ok := validateBlock(b, path, d.Pools, add)
			if !ok {
				continue
			}
			if b.Pool != "" {
				used[b.Pool] = true
			}
			for s := from; s < to; s++ {
				if grid[s] {
					add(path, "overlaps %s at %s", owner[s], slotTime(s))
					break
				}
				grid[s], owner[s] = true, path
			}
		}
	}
	return grid
}

// expand returns an entry's blocks: the block, or a template's blocks.
func (d *Definition) expand(e Entry) ([]*Block, bool) {
	if e.Block != nil {
		return []*Block{e.Block}, true
	}
	t, ok := d.Templates[e.Template]
	if !ok {
		return nil, false
	}
	bs := make([]*Block, len(t))
	for i, te := range t {
		bs[i] = te.Block
	}
	return bs, true
}

// SeasonDates parses "Month D" or "Month D - Month D" (wrapping the year if
// the end is before the start) into day-of-year numbers of a non-leap year.
// February 29 is rejected: FS42 never matches it outside leap years.
func SeasonDates(s string) ([]int, error) {
	parts := strings.Split(s, " - ")
	if len(parts) > 2 || !seasonRE.MatchString(s) {
		return nil, fmt.Errorf(`want "Month D" or "Month D - Month D", got %q`, s)
	}
	var yd [2]int
	for i, p := range parts {
		t, err := time.Parse("January 2 2006", p+" 2001")
		if err != nil {
			return nil, fmt.Errorf("bad date %q", p)
		}
		yd[i] = t.YearDay()
	}
	if len(parts) == 1 {
		return []int{yd[0]}, nil
	}
	var out []int
	for d := yd[0]; ; d = d%365 + 1 {
		out = append(out, d)
		if d == yd[1] {
			return out, nil
		}
	}
}

var seasonRE = regexp.MustCompile(`^[A-Z][a-z]+ [0-3]?[0-9]( - [A-Z][a-z]+ [0-3]?[0-9])?$`)

func validateBlock(b *Block, path string, pools map[string]*Pool, add func(string, string, ...any)) (int, int, bool) {
	from, ok1 := parseTime(b.Start)
	to, ok2 := parseTime(b.End)
	if !ok1 || b.Start == "24:00" {
		add(path+".start", "must be HH:00 or HH:30 before 24:00")
	}
	if !ok2 {
		add(path+".end", "must be HH:00 or HH:30, up to 24:00")
	}
	if !ok1 || !ok2 || b.Start == "24:00" {
		return 0, 0, false
	}
	if to <= from {
		add(path, "end must be after start")
		return 0, 0, false
	}
	switch {
	case b.OffAir && b.Pool != "":
		add(path, "off_air blocks have no pool")
		return 0, 0, false
	case b.OffAir && (from%2 != 0 || to%2 != 0):
		add(path, "off_air blocks start and end on the hour")
	case !b.OffAir && b.Pool == "":
		add(path, "needs a pool or off_air")
		return 0, 0, false
	case !b.OffAir:
		if _, ok := pools[b.Pool]; !ok {
			add(path+".pool", "unknown pool %q", b.Pool)
		}
	}
	return from, to, true
}

func validateRef(r Ref, path string, add func(string, string, ...any)) {
	if r.GUID == "" && strings.TrimSpace(r.Title) == "" {
		add(path, "needs guid or title")
	}
	if r.GUID != "" && !strings.Contains(r.GUID, "://") {
		add(path+".guid", "must look like scheme://id")
	}
	if r.Kind != "" && r.Kind != "show" && r.Kind != "movie" {
		add(path+".kind", `must be "show" or "movie"`)
	}
	if r.Season != nil && (r.Kind == "movie" || *r.Season < 0) {
		add(path+".season", "only for shows, 0 or more")
	}
	if r.Year < 0 {
		add(path+".year", "must be positive")
	}
}

func validateRequire(r *Require, path string, add func(string, string, ...any)) {
	if r == nil {
		return
	}
	for i, k := range r.Kinds {
		if !slices.Contains(kinds, k) {
			add(fmt.Sprintf("%s.kinds[%d]", path, i), `must be "episode" or "movie"`)
		}
	}
	validateRange(r.Premiered, path+".premiered", add)
	validateRange(r.Aired, path+".aired", add)
	validateRange(r.Minutes, path+".minutes", add)
	for i, t := range r.Titles {
		if catalog.NormalizeTitle(t) == "" {
			add(fmt.Sprintf("%s.titles[%d]", path, i), "empty after normalizing")
		}
	}
}

func validateRange(r *Range, path string, add func(string, string, ...any)) {
	if r == nil {
		return
	}
	if r.From < 0 || r.To < 0 {
		add(path, "bounds must be positive")
	}
	if r.From == 0 && r.To == 0 {
		add(path, "needs from or to")
	}
	if r.To != 0 && r.From > r.To {
		add(path, "from is after to")
	}
}

// parseTime returns the half-hour slot of "HH:MM".
func parseTime(s string) (int, bool) {
	m := timeRE.FindStringSubmatch(s)
	if m == nil || (m[1] == "24" && m[2] != "00") {
		return 0, false
	}
	h, _ := strconv.Atoi(m[1])
	n := h * 2
	if m[2] == "30" {
		n++
	}
	return n, true
}

func slotTime(s int) string { return fmt.Sprintf("%02d:%02d", s/2, s%2*30) }

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	return ks
}

// Effective returns the pool's requirements merged over the channel's.
func (d *Definition) Effective(p *Pool) Require {
	var r Require
	if d.Require != nil {
		r = *d.Require
	}
	if p.Require != nil {
		if p.Require.Kinds != nil {
			r.Kinds = p.Require.Kinds
		}
		if p.Require.Premiered != nil {
			r.Premiered = p.Require.Premiered
		}
		if p.Require.Aired != nil {
			r.Aired = p.Require.Aired
		}
		if p.Require.Titles != nil {
			r.Titles = p.Require.Titles
		}
		if p.Require.Minutes != nil {
			r.Minutes = p.Require.Minutes
		}
	}
	return r
}

// DayBlock is one block on one day, with half-hour slot bounds. Season
// blocks carry the season's name and dates.
type DayBlock struct {
	Day      string
	From, To int // slots; To is exclusive
	Pool     string
	OffAir   bool
	Note     string
	Season   string
	Dates    string
}

// Minutes is the block's length.
func (b DayBlock) Minutes() int { return (b.To - b.From) * 30 }

// Schedule expands a valid definition into blocks: the regular days, then
// each season's, each by day then start time.
func (d *Definition) Schedule() []DayBlock {
	out := d.days(d.Days, "", "")
	for _, se := range d.Seasons {
		out = append(out, d.days(se.Days, se.Name, se.Dates)...)
	}
	return out
}

func (d *Definition) days(m map[string][]Entry, season, dates string) []DayBlock {
	var out []DayBlock
	for _, day := range Days {
		var bs []DayBlock
		for _, e := range m[day] {
			blocks, _ := d.expand(e)
			for _, b := range blocks {
				from, _ := parseTime(b.Start)
				to, _ := parseTime(b.End)
				bs = append(bs, DayBlock{Day: day, From: from, To: to, Pool: b.Pool, OffAir: b.OffAir, Note: b.Note,
					Season: season, Dates: dates})
			}
		}
		slices.SortFunc(bs, func(a, b DayBlock) int { return a.From - b.From })
		out = append(out, bs...)
	}
	return out
}

// Start and End format a block's bounds as HH:MM.
func (b DayBlock) Start() string { return slotTime(b.From) }
func (b DayBlock) End() string   { return slotTime(b.To) }
