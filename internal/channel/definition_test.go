package channel_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/cruno91/cablebox/internal/channel"
)

// def returns a valid definition built from JSON, with edit applied to the
// decoded map first.
func refs(rs ...map[string]any) []any {
	out := []any{}
	for _, r := range rs {
		out = append(out, r)
	}
	return out
}

func def(t *testing.T, edit func(m map[string]any)) *channel.Definition {
	t.Helper()
	m := map[string]any{}
	if err := json.Unmarshal([]byte(baseJSON), &m); err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		edit(m)
	}
	b, _ := json.Marshal(m)
	d, err := channel.Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

const baseJSON = `{
  "schema": 1, "key": "toons", "name": "Toons", "number": 6, "timezone": "America/New_York",
  "require": {"kinds": ["episode"], "aired": {"to": 2004}},
  "pools": {
    "cartoons": {"include": [{"title": "Cartoon A", "year": 1993}]},
    "sitcoms": {"include": [{"title": "Sitcom"}]}
  },
  "templates": {
    "day": [
      {"start": "00:00", "end": "06:00", "off_air": true},
      {"start": "06:00", "end": "15:30", "pool": "sitcoms"},
      {"start": "15:30", "end": "16:00", "pool": "cartoons"},
      {"start": "16:00", "end": "24:00", "pool": "sitcoms"}
    ]
  },
  "days": {"mon": ["day"], "tue": ["day"], "wed": ["day"], "thu": ["day"], "fri": ["day"],
    "sat": [{"start": "00:00", "end": "12:00", "pool": "cartoons"}, {"start": "12:00", "end": "24:00", "pool": "sitcoms"}],
    "sun": ["day"]}
}`

func TestParseStrict(t *testing.T) {
	for name, in := range map[string]string{
		"unknown field":       `{"schema": 1, "colour": "red"}`,
		"unknown block field": `{"days": {"mon": [{"start": "00:00", "end": "24:00", "pool": "a", "sequence": "x"}]}}`,
		"trailing data":       `{"schema": 1} {"schema": 1}`,
		"not an object":       `[1]`,
	} {
		if _, err := channel.Parse([]byte(in)); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}

func TestValidateBase(t *testing.T) {
	d := def(t, nil)
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	s := d.Schedule()
	if len(s) != 6*4+2 || s[0].Day != "mon" || !s[0].OffAir || s[2].Start() != "15:30" || s[2].Minutes() != 30 {
		t.Fatalf("schedule = %+v", s)
	}
	if last := s[len(s)-1]; last.Day != "sun" || last.End() != "24:00" {
		t.Fatalf("last block = %+v", last)
	}
}

func TestValidateRejects(t *testing.T) {
	day := func(blocks ...map[string]any) []any {
		out := []any{}
		for _, b := range blocks {
			out = append(out, b)
		}
		return out
	}
	blk := func(start, end, pool string) map[string]any {
		if pool == "" {
			return map[string]any{"start": start, "end": end, "off_air": true}
		}
		return map[string]any{"start": start, "end": end, "pool": pool}
	}
	setSat := func(blocks ...map[string]any) func(m map[string]any) {
		return func(m map[string]any) { m["days"].(map[string]any)["sat"] = day(blocks...) }
	}
	cases := []struct {
		name string
		edit func(m map[string]any)
		want string // substring of one problem
	}{
		{"schema", func(m map[string]any) { m["schema"] = 2 }, "schema: must be 1"},
		{"key", func(m map[string]any) { m["key"] = "Bad Key" }, "key: must match"},
		{"name", func(m map[string]any) { m["name"] = " " }, "name: required"},
		{"name spaces", func(m map[string]any) { m["name"] = "ABC " }, "name: must be at most 40"},
		{"name control", func(m map[string]any) { m["name"] = "A\tB" }, "name: must be at most 40"},
		{"name long", func(m map[string]any) { m["name"] = strings.Repeat("x", 41) }, "name: must be at most 40"},
		{"number", func(m map[string]any) { m["number"] = 0 }, "number: must be"},
		{"timezone", func(m map[string]any) { m["timezone"] = "Mars/Base" }, "unknown zone"},
		{"no timezone", func(m map[string]any) { delete(m, "timezone") }, "timezone: required"},
		{"gap", setSat(blk("00:00", "12:00", "cartoons"), blk("13:00", "24:00", "sitcoms")), "days.sat: nothing scheduled 12:00–13:00"},
		{"overlap", setSat(blk("00:00", "12:30", "cartoons"), blk("12:00", "24:00", "sitcoms")), "overlaps"},
		{"start 24:00", setSat(blk("00:00", "24:00", "cartoons"), blk("24:00", "24:00", "sitcoms")), "start: must be"},
		{"quarter hour", setSat(blk("00:00", "12:15", "cartoons"), blk("12:15", "24:00", "sitcoms")), "end: must be"},
		{"backwards", setSat(blk("12:00", "06:00", "cartoons")), "end must be after start"},
		{"half-hour off air", setSat(blk("00:00", "06:30", ""), blk("06:30", "24:00", "sitcoms")), "off_air blocks start and end on the hour"},
		{"unknown pool", setSat(blk("00:00", "24:00", "news")), `unknown pool "news"`},
		{"no pool", setSat(map[string]any{"start": "00:00", "end": "24:00"}), "needs a pool or off_air"},
		{"pool and off air", setSat(map[string]any{"start": "00:00", "end": "24:00", "pool": "sitcoms", "off_air": true}), "off_air blocks have no pool"},
		{"unknown template", setSat(map[string]any{}), ""},
		{"missing day", func(m map[string]any) { delete(m["days"].(map[string]any), "sun") }, "days.sun: missing"},
		{"unknown day", func(m map[string]any) { m["days"].(map[string]any)["funday"] = []any{"day"} }, "unknown day"},
		{"unused pool", func(m map[string]any) {
			m["pools"].(map[string]any)["spare"] = map[string]any{"include": []any{map[string]any{"title": "x"}}}
		}, "pools.spare: not used"},
		{"empty pool", func(m map[string]any) { m["pools"].(map[string]any)["sitcoms"] = map[string]any{} }, "needs include or match"},
		{"empty ref", func(m map[string]any) {
			m["pools"].(map[string]any)["sitcoms"] = map[string]any{"include": []any{map[string]any{"year": 1990}}}
		}, "needs guid or title"},
		{"bad guid", func(m map[string]any) {
			m["pools"].(map[string]any)["sitcoms"] = map[string]any{"include": []any{map[string]any{"guid": "12345"}}}
		}, "scheme://id"},
		{"season on movie", func(m map[string]any) {
			m["pools"].(map[string]any)["sitcoms"] = map[string]any{"include": []any{map[string]any{"title": "x", "kind": "movie", "season": 1}}}
		}, "only for shows"},
		{"empty match", func(m map[string]any) {
			m["pools"].(map[string]any)["sitcoms"] = map[string]any{"match": map[string]any{}}
		}, "needs genres or years"},
		{"bad range", func(m map[string]any) {
			m["require"] = map[string]any{"aired": map[string]any{"from": 2004, "to": 1990}}
		}, "from is after to"},
		{"bad kind", func(m map[string]any) { m["require"] = map[string]any{"kinds": []any{"show"}} }, `must be "episode" or "movie"`},
		{"template with name", func(m map[string]any) { m["templates"].(map[string]any)["nested"] = []any{"day"} }, "templates contain blocks only"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.name == "unknown template" {
				c.edit = func(m map[string]any) { m["days"].(map[string]any)["sat"] = []any{"nope"} }
				c.want = `unknown template "nope"`
			}
			err := def(t, c.edit).Validate()
			var ps channel.Problems
			if !errors.As(err, &ps) {
				t.Fatalf("err = %v", err)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("problems = %v, want %q", ps, c.want)
			}
		})
	}
}

func seasonDef(name, dates string, days map[string]any) map[string]any {
	return map[string]any{"name": name, "dates": dates, "days": days}
}

func evening(pool string) []any {
	return []any{map[string]any{"start": "20:00", "end": "21:00", "pool": pool}}
}

func TestSeasons(t *testing.T) {
	d := def(t, func(m map[string]any) {
		m["pools"].(map[string]any)["holiday"] = map[string]any{"include": refs(map[string]any{"title": "x"})}
		m["seasons"] = []any{
			seasonDef("winter", "December 20 - January 5", map[string]any{"fri": evening("holiday"), "sat": []any{"day"}}),
			seasonDef("summer", "June 21", map[string]any{"mon": evening("cartoons")}),
		}
	})
	if err := d.Validate(); err != nil {
		t.Fatal(err) // "holiday" is used only by a season
	}
	var n int
	for _, b := range d.Schedule() {
		if b.Season == "winter" {
			n++
			if b.Dates != "December 20 - January 5" {
				t.Fatal(b)
			}
		}
	}
	if n != 5 {
		t.Fatalf("winter blocks = %d, want 1 + the 4 of the day template", n)
	}
	if ds, err := channel.SeasonDates("December 20 - January 5"); err != nil || len(ds) != 17 || ds[0] != 354 || ds[16] != 5 {
		t.Fatalf("dates = %v, %v", ds, err)
	}
}

func TestSeasonsReject(t *testing.T) {
	set := func(ss ...map[string]any) func(m map[string]any) {
		return func(m map[string]any) {
			var l []any
			for _, s := range ss {
				l = append(l, s)
			}
			m["seasons"] = l
		}
	}
	mon := map[string]any{"mon": evening("cartoons")}
	for _, c := range []struct {
		name string
		edit func(m map[string]any)
		want string
	}{
		{"bad month", set(seasonDef("a", "Smarch 3", mon)), "bad date"},
		{"bad day", set(seasonDef("a", "December 32", mon)), "bad date"},
		{"leap day", set(seasonDef("a", "February 29", mon)), "bad date"},
		{"lowercase", set(seasonDef("a", "december 1", mon)), "want"},
		{"overlap", set(seasonDef("a", "December 1 - December 25", mon), seasonDef("b", "December 24 - January 2", mon)), `overlaps season "a"`},
		{"duplicate", set(seasonDef("a", "May 1", mon), seasonDef("a", "May 2", mon)), "duplicate season"},
		{"bad name", set(seasonDef("A B", "May 1", mon)), "name: must match"},
		{"no days", set(seasonDef("a", "May 1", map[string]any{})), "schedules nothing"},
		{"unknown day", set(seasonDef("a", "May 1", map[string]any{"monday": evening("cartoons")})), "unknown day"},
		{"unknown pool", set(seasonDef("a", "May 1", map[string]any{"mon": evening("news")})), `unknown pool "news"`},
		{"overlapping blocks", set(seasonDef("a", "May 1", map[string]any{"mon": append(evening("cartoons"),
			map[string]any{"start": "20:30", "end": "21:30", "pool": "sitcoms"})})), "overlaps"},
		{"bad titles", func(m map[string]any) { m["require"] = map[string]any{"titles": []any{"!!"}} }, "empty after normalizing"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := def(t, c.edit).Validate()
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}

func TestCheckLineup(t *testing.T) {
	a, b, c := def(t, nil), def(t, nil), def(t, func(m map[string]any) { m["key"] = "other"; m["number"] = 7; m["name"] = "Other" })
	if ps := channel.CheckLineup([]*channel.Definition{a, c}); len(ps) != 0 {
		t.Fatal(ps)
	}
	if ps := channel.CheckLineup([]*channel.Definition{a, b, c}); len(ps) != 3 {
		t.Fatalf("problems = %v, want key, number and name", ps)
	}
}
