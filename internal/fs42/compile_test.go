package fs42_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/cruno91/cablebox/internal/channel"
	"github.com/cruno91/cablebox/internal/fs42"
	"github.com/cruno91/cablebox/internal/pathmap"
)

const defJSON = `{
  "schema": 1, "key": "toons-east", "name": "Toons East", "number": 6, "timezone": "America/New_York",
  "pools": {"cartoons": {"include": [{"title": "x"}]}, "sitcoms": {"include": [{"title": "y"}]}},
  "templates": {"day": [
    {"start": "00:00", "end": "06:00", "off_air": true},
    {"start": "06:00", "end": "15:30", "pool": "sitcoms"},
    {"start": "15:30", "end": "16:00", "pool": "cartoons"},
    {"start": "16:00", "end": "24:00", "pool": "sitcoms"}]},
  "days": {"mon": ["day"], "tue": ["day"], "wed": ["day"], "thu": ["day"], "fri": ["day"], "sat": ["day"], "sun": ["day"]},
  "seasons": [
    {"name": "christmas", "dates": "December 1 - December 23", "days": {"fri": [{"start": "20:30", "end": "21:00", "pool": "cartoons"}]}},
    {"name": "summer", "dates": "June 21 - September 2", "days": {"mon": [{"start": "09:00", "end": "11:00", "pool": "cartoons"}]}}
  ]
}`

func member(id, show string, ep int, minutes int64, file string) channel.Member {
	s, e := 1, ep
	return channel.Member{ItemID: id, SourceID: "src", Kind: "episode", Title: fmt.Sprintf("Ep %d", ep), Show: show,
		Season: &s, Episode: &e, DurationMS: minutes * 60_000, File: file}
}

func resolution(t *testing.T) *channel.Resolution {
	t.Helper()
	d, err := channel.Parse([]byte(defJSON))
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	var sitcoms []channel.Member
	for i := range 10 {
		minutes := int64(22)
		if i%3 == 0 {
			minutes = 44
		}
		sitcoms = append(sitcoms, member(fmt.Sprintf("00000000-0000-0000-0000-%012d", i), "Sitcom", i+1, minutes, fmt.Sprintf(`X:\TV\Sitcom\e%d.MKV`, i)))
	}
	return &channel.Resolution{Key: d.Key, Name: d.Name, Number: d.Number, Definition: d, Pools: map[string]*channel.PoolResult{
		"cartoons": {Members: []channel.Member{member("aaaaaaaa-1111-0000-0000-000000000000", "Toon/Show", 1, 22, `X:\TV\Toon\e1.avi`)}},
		"sitcoms":  {Members: sitcoms},
	}}
}

func mapper(t *testing.T) *pathmap.Mapper {
	m, err := pathmap.New([]pathmap.Mapping{{ID: "m", SourceID: "src", Style: pathmap.Windows, SourcePrefix: `X:\`,
		TargetRoot: "/mnt/nas-media", Enabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

type conf struct {
	StationConf map[string]json.RawMessage `json:"station_conf"`
}

func compile(t *testing.T, o fs42.Options) (*fs42.Station, conf) {
	t.Helper()
	o.Mapper = mapper(t)
	if o.Filler == nil {
		o.Filler = []string{"/filler/b1.mp4", "/filler/b2.mp4"}
	}
	if o.ContentDir == "" {
		o.ContentDir = "/gen/toons-east/r1"
	}
	st, err := fs42.Compile(resolution(t), o)
	if err != nil {
		t.Fatal(err)
	}
	var c conf
	if err := json.Unmarshal(st.Config, &c); err != nil {
		t.Fatal(err)
	}
	return st, c
}

func slots(t *testing.T, raw json.RawMessage) map[string]map[string]any {
	t.Helper()
	var m map[string]map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func js(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestCompileSlots(t *testing.T) {
	st, c := compile(t, fs42.Options{})
	if st.NetworkName != "cm_toons_east" || st.Number != 6 || st.Members != 11 {
		t.Fatalf("station = %+v", st)
	}
	for k, want := range map[string]string{"network_name": `"cm_toons_east"`, "network_long_name": `"Toons East"`,
		"channel_number": "6", "content_dir": `"/gen/toons-east/r1"`, "bump_dir": `"bump"`, "fallback_tag": `"fill"`, "commercial_free": "true"} {
		if got := string(c.StationConf[k]); got != want {
			t.Errorf("%s = %s, want %s", k, got, want)
		}
	}
	mon := slots(t, c.StationConf["monday"])
	if len(mon) != 18 {
		t.Fatalf("monday has %d hours, want 18 (00–05 off air)", len(mon))
	}
	for h, want := range map[string]string{
		"6":  `{"max_duration":[570,540],"tags":["sitcoms","sitcoms"]}`,
		"14": `{"max_duration":[90,60],"tags":["sitcoms","sitcoms"]}`,
		"15": `{"max_duration":[30,30],"tags":["sitcoms","cartoons"]}`,
		"16": `{"max_duration":[480,450],"tags":["sitcoms","sitcoms"]}`,
		"23": `{"max_duration":[60,30],"tags":["sitcoms","sitcoms"]}`,
	} {
		if got := js(mon[h]); got != want {
			t.Errorf("monday %s = %s, want %s", h, got, want)
		}
	}
}

func TestCompileSeasons(t *testing.T) {
	_, c := compile(t, fs42.Options{})
	raw := string(c.StationConf["week_overrides"])
	if strings.Index(raw, "December") > strings.Index(raw, "June") {
		t.Fatal("seasons out of definition order")
	}
	var wo map[string]map[string]map[string]any
	if err := json.Unmarshal(c.StationConf["week_overrides"], &wo); err != nil {
		t.Fatal(err)
	}
	fri := wo["December 1 - December 23"]["friday"]
	if len(wo["December 1 - December 23"]) != 1 || len(fri) != 1 ||
		js(fri["20"]) != `{"max_duration":[30,30],"tags":["sitcoms","cartoons"]}` {
		t.Fatalf("christmas = %v", wo["December 1 - December 23"])
	}
	mon := wo["June 21 - September 2"]["monday"]
	if len(mon) != 2 || js(mon["9"]) != `{"max_duration":[120,90],"tags":["cartoons","cartoons"]}` ||
		js(mon["10"]) != `{"max_duration":[60,30],"tags":["cartoons","cartoons"]}` {
		t.Fatalf("summer = %v", mon)
	}

	// A moved season comes first, so it wins over the other.
	_, c = compile(t, fs42.Options{SeasonDates: map[string]string{"summer": "December 2"}})
	var buf bytes.Buffer
	json.Compact(&buf, c.StationConf["week_overrides"])
	if raw = buf.String(); !strings.HasPrefix(raw, `{"December 2":`) {
		t.Fatalf("week_overrides = %s", raw)
	}
	if _, err := fs42.Compile(resolution(t), fs42.Options{ContentDir: "/x", Mapper: mapper(t),
		SeasonDates: map[string]string{"easter": "April 1"}}); err == nil {
		t.Fatal("unknown season accepted")
	}
}

func TestCompileLinks(t *testing.T) {
	st, _ := compile(t, fs42.Options{})
	if len(st.Links) != 15 {
		t.Fatalf("%d links", len(st.Links))
	}
	if js(st.Links[11:13]) != `[{"dir":"bump","name":"b1.mp4","target":"/filler/b1.mp4"},{"dir":"fill","name":"b1.mp4","target":"/filler/b1.mp4"}]` {
		t.Fatalf("filler links = %s", js(st.Links[11:]))
	}
	l := st.Links[0]
	if l.Dir != "cartoons" || l.Name != "Toon Show - S01E01 - Ep 1--aaaaaaaa.avi" || l.Target != "/mnt/nas-media/TV/Toon/e1.avi" {
		t.Fatalf("link = %+v", l)
	}
	if !strings.HasSuffix(st.Links[1].Name, ".mkv") || st.Links[1].Target != "/mnt/nas-media/TV/Sitcom/e0.MKV" {
		t.Fatalf("link = %+v", st.Links[1])
	}

	// Sampling is deterministic and prefers members that fit the pool's
	// shortest block (sitcoms: 60 minutes, so all fit; cartoons: one member).
	a, _ := compile(t, fs42.Options{Sample: 4})
	b, _ := compile(t, fs42.Options{Sample: 4})
	if len(a.Links) != 9 || js(a.Links) != js(b.Links) || a.Members != 11 {
		t.Fatalf("sample = %d links, deterministic %v", len(a.Links), js(a.Links) == js(b.Links))
	}
}

func TestCompileRejects(t *testing.T) {
	res := resolution(t)
	res.Errors = channel.Problems{{Path: "x", Msg: "y"}}
	if _, err := fs42.Compile(res, fs42.Options{ContentDir: "/x", Mapper: mapper(t)}); err == nil {
		t.Fatal("compiled a resolution with errors")
	}
	if _, err := fs42.Compile(resolution(t), fs42.Options{ContentDir: "rel", Mapper: mapper(t)}); err == nil {
		t.Fatal("relative content dir")
	}
	res = resolution(t)
	res.Pools["cartoons"].Members[0].File = `Y:\elsewhere.mkv`
	if _, err := fs42.Compile(res, fs42.Options{ContentDir: "/x", Mapper: mapper(t), Filler: []string{"/b.mp4"}}); err == nil {
		t.Fatal("unmapped file compiled")
	}
	for _, f := range [][]string{{}, {"rel.mp4"}, {"/a/b.mp4", "/c/b.mp4"}} {
		if _, err := fs42.Compile(resolution(t), fs42.Options{ContentDir: "/x", Mapper: mapper(t), Filler: f}); err == nil {
			t.Fatalf("filler %q accepted", f)
		}
	}
	res = resolution(t)
	res.Pools["fill"] = res.Pools["cartoons"]
	if _, err := fs42.Compile(res, fs42.Options{ContentDir: "/x", Mapper: mapper(t), Filler: []string{"/b.mp4"}}); err == nil {
		t.Fatal("reserved pool name accepted")
	}
}

func TestLinkName(t *testing.T) {
	long := strings.Repeat("é", 150)
	for _, c := range []struct {
		m    channel.Member
		want string
	}{
		{channel.Member{ItemID: "0123456789", Kind: "movie", Title: "Movie: Part\t2", AirDate: "1999-05-01"}, "Movie: Part 2 (1999)--01234567.mkv"},
		{channel.Member{ItemID: "ab", Kind: "episode", Title: "..Hidden/Name", Show: "Show"}, "Show - ..Hidden Name--ab.mkv"},
		{channel.Member{ItemID: "ab", Kind: "movie", Title: "..."}, "untitled--ab.mkv"},
		{channel.Member{ItemID: "ab", Kind: "movie", Title: long}, strings.Repeat("é", 100) + "--ab.mkv"},
	} {
		if got := fs42.LinkName(c.m, "/x/y.MKV"); got != c.want {
			t.Errorf("LinkName(%q) = %q, want %q", c.m.Title, got, c.want)
		}
	}
}

func TestCompilePlan(t *testing.T) {
	kids := []fs42.Clip{{Path: "/ads/cereal.mp4"}, {Path: "/ads/toy.mp4"}, {Path: "/ads/xmas-toy.mp4", DateRange: "November 20 - December 31"}}
	plan := &fs42.FillerPlan{
		Default: fs42.FillerSet{
			Ads:   []fs42.Clip{{Path: "/ads/car.mp4"}, {Path: "/ads/info.mp4", DayPart: "overnight"}, {Path: "/ads/xmas.mp4", DateRange: "November 20 - December 31"}},
			Bumps: []fs42.Clip{{Path: "/bumps/id.mp4"}, {Path: "/bumps/snow.mp4", DateRange: "December 1 - December 31"}},
		},
		Pools: map[string]fs42.FillerSet{
			"cartoons": {Ads: kids, Bumps: []fs42.Clip{{Path: "/bumps/toon.mp4"}}},
			"sitcoms":  {Ads: []fs42.Clip{kids[2], kids[1], kids[0]}},
		},
	}
	st, c := compile(t, fs42.Options{Plan: plan})
	for k, want := range map[string]string{
		"commercial_free": "false", "commercial_dir": `"ads-1"`, "bump_dir": `"bumps-1"`,
		"tag_overrides": `{"cartoons":{"bump_dir":"bumps-2","commercial_dir":"ads-2"},"sitcoms":{"commercial_dir":"ads-2"}}`,
		"meta_hints": `[{"date_range":"December 1 - December 31","tags":["/gen/toons-east/r1/bumps-1/h1"]},` +
			`{"day_part":"overnight","tags":["/gen/toons-east/r1/ads-1/h1"]},` +
			`{"date_range":"November 20 - December 31","tags":["/gen/toons-east/r1/ads-1/h2"]},` +
			`{"date_range":"November 20 - December 31","tags":["/gen/toons-east/r1/ads-2/h1"]}]`,
	} {
		var buf bytes.Buffer
		json.Compact(&buf, c.StationConf[k])
		if got := buf.String(); got != want {
			t.Errorf("%s = %s, want %s", k, got, want)
		}
	}
	var filler []string
	for _, l := range st.Links[11:] {
		filler = append(filler, l.Dir+"/"+l.Name)
	}
	if want := "bumps-1/id.mp4 bumps-1/h1/snow.mp4 ads-1/car.mp4 ads-1/h1/info.mp4 ads-1/h2/xmas.mp4 " +
		"ads-2/cereal.mp4 ads-2/toy.mp4 ads-2/h1/xmas-toy.mp4 bumps-2/toon.mp4 fill/id.mp4"; strings.Join(filler, " ") != want {
		t.Fatalf("filler links = %s", strings.Join(filler, " "))
	}

	// Without default bumps the synthetic filler stays the bump dir and fill.
	free := &fs42.FillerPlan{CommercialFree: true, Pools: map[string]fs42.FillerSet{"cartoons": {Bumps: []fs42.Clip{{Path: "/bumps/toon.mp4"}}}}}
	st, c = compile(t, fs42.Options{Plan: free})
	if string(c.StationConf["bump_dir"]) != `"bump"` || string(c.StationConf["commercial_free"]) != "true" || len(st.Links) != 16 {
		t.Fatalf("commercial-free plan: bump_dir %s, %d links", c.StationConf["bump_dir"], len(st.Links))
	}

	for name, p := range map[string]fs42.FillerPlan{
		"unknown pool":         {CommercialFree: true, Pools: map[string]fs42.FillerSet{"news": {Bumps: []fs42.Clip{{Path: "/b.mp4"}}}}},
		"no default ads":       {},
		"only hinted ads":      {Default: fs42.FillerSet{Ads: []fs42.Clip{{Path: "/a.mp4", DayPart: "late"}}}},
		"ads but free":         {CommercialFree: true, Pools: map[string]fs42.FillerSet{"cartoons": {Ads: []fs42.Clip{{Path: "/a.mp4"}}}}},
		"only hinted bumps":    {CommercialFree: true, Default: fs42.FillerSet{Bumps: []fs42.Clip{{Path: "/b.mp4", DayPart: "late"}}}},
		"bad day part":         {Default: fs42.FillerSet{Ads: []fs42.Clip{{Path: "/a.mp4"}, {Path: "/c.mp4", DayPart: "noon"}}}},
		"single date":          {Default: fs42.FillerSet{Ads: []fs42.Clip{{Path: "/a.mp4"}, {Path: "/c.mp4", DateRange: "May 1"}}}},
		"relative path":        {Default: fs42.FillerSet{Ads: []fs42.Clip{{Path: "a.mp4"}}}},
		"duplicate name":       {Default: fs42.FillerSet{Ads: []fs42.Clip{{Path: "/x/a.mp4"}, {Path: "/y/a.mp4"}}}},
		"same file, two hints": {Default: fs42.FillerSet{Ads: []fs42.Clip{{Path: "/a.mp4"}, {Path: "/a.mp4", DayPart: "late"}}}},
	} {
		o := fs42.Options{ContentDir: "/x", Mapper: mapper(t), Filler: []string{"/b1.mp4"}, Plan: &p}
		if _, err := fs42.Compile(resolution(t), o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	res := resolution(t)
	res.Pools["ads-1"] = res.Pools["cartoons"]
	if _, err := fs42.Compile(res, fs42.Options{ContentDir: "/x", Mapper: mapper(t), Filler: []string{"/b.mp4"}}); err == nil {
		t.Fatal("reserved pool name ads-1 accepted")
	}
}
