package channel_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cruno91/cablebox/internal/catalog"
	"github.com/cruno91/cablebox/internal/channel"
	"github.com/cruno91/cablebox/internal/db/dbtest"
	"github.com/cruno91/cablebox/internal/plex"
	"github.com/cruno91/cablebox/internal/plex/plextest"
)

type fixture struct {
	ctx   context.Context
	pool  *pgxpool.Pool
	store *catalog.Store
	chans *channel.Store
	srv   *plextest.Server
	sy    *catalog.Syncer
	c     *plex.Client
	lib   catalog.Library
}

func ep(rk, season, show string, si, ei int, aired string, minutes int64, file string) plextest.Item {
	var id int64
	fmt.Sscan(rk, &id)
	return plextest.Item{RatingKey: rk, Type: "episode", Title: "Episode " + rk, AirDate: aired,
		ParentRatingKey: season, GrandparentRatingKey: show, ParentIndex: plextest.Ptr(si), Index: plextest.Ptr(ei),
		DurationMS: minutes * 60_000, Media: []plextest.Media{{ID: id, Container: "mkv", VideoCodec: "h264", Height: 480,
			Parts: []plextest.Part{{ID: id, File: file, Size: 1, DurationMS: minutes * 60_000}}}}}
}

var christmas = func() plextest.Item {
	e := ep("202", "21", "20", 1, 2, "2020-12-20", 22, "/tv/a2020/s1e2.mkv")
	e.Title = "A Very Merry Christmas Specials"
	return e
}()

func show(rk, title string, year int, genres ...string) plextest.Item {
	return plextest.Item{RatingKey: rk, Type: "show", Title: title, Year: year, GUID: "plex://show/" + rk, Genres: genres}
}

func season(rk, show string, n int) plextest.Item {
	return plextest.Item{RatingKey: rk, Type: "season", Title: fmt.Sprintf("Season %d", n), ParentRatingKey: show, Index: plextest.Ptr(n)}
}

// newFixture syncs a small TV and movie catalog:
//
//	Cartoon A (1993): s1 e1–e3 (22 min, 1993–94), s2 e1 (2006), s2 e2 (.iso)
//	Cartoon A (2020): s1 e1
//	Sitcom (1990, Comedy): s1 e1–e2 (22 min), s1 e3 (44 min, no air date)
//	Feature (1995 movie, Family): 95 min
func newFixture(t *testing.T) *fixture {
	pool := dbtest.Open(t)
	f := &fixture{ctx: context.Background(), pool: pool, store: catalog.NewStore(pool), chans: channel.NewStore(pool)}
	f.srv = plextest.New(t)
	tok, _ := plex.ParseToken(plextest.Token)
	var err error
	f.c, err = plex.New(f.srv.URL, tok, plex.WithRetry(1, time.Millisecond, time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	src, err := f.store.PutSource(f.ctx, catalog.Source{MachineIdentifier: "fixture-machine", Name: "fx", BaseURL: f.srv.URL, TokenRef: "/fixture/token"})
	if err != nil {
		t.Fatal(err)
	}
	f.srv.AddSection(plextest.Section{Key: "1", Type: "show", Title: "TV"})
	f.srv.AddSection(plextest.Section{Key: "2", Type: "movie", Title: "Movies"})
	f.srv.Add("1",
		show("10", "Cartoon A", 1993, "Animation", "Comedy"),
		season("11", "10", 1), season("12", "10", 2),
		ep("101", "11", "10", 1, 1, "1993-09-13", 22, "/tv/a/s1e1.mkv"),
		ep("102", "11", "10", 1, 2, "1993-09-14", 22, "/tv/a/s1e2.mkv"),
		ep("103", "11", "10", 1, 3, "1994-01-03", 22, "/tv/a/s1e3.avi"),
		ep("121", "12", "10", 2, 1, "2006-05-01", 22, "/tv/a/s2e1.mkv"),
		ep("122", "12", "10", 2, 2, "1995-05-01", 22, "/tv/a/s2e2.iso"),
		show("20", "Cartoon A (2020)", 2020, "Animation"),
		season("21", "20", 1),
		ep("201", "21", "20", 1, 1, "2020-01-01", 22, "/tv/a2020/s1e1.mkv"),
		christmas,
		show("30", "The Sitcom", 1990, "Comedy"),
		season("31", "30", 1),
		ep("301", "31", "30", 1, 1, "1990-09-01", 22, "/tv/s/e1.mkv"),
		ep("302", "31", "30", 1, 2, "1990-09-08", 22, "/tv/s/e2.mkv"),
		ep("303", "31", "30", 1, 3, "", 44, "/tv/s/e3.mkv"),
	)
	f.srv.Add("2", plextest.Item{RatingKey: "401", Type: "movie", Title: "Feature", Year: 1995, AirDate: "1995-06-01",
		GUID: "plex://movie/401", ExternalGUIDs: []string{"imdb://tt401"}, Genres: []string{"Family"}, DurationMS: 95 * 60_000,
		Media: []plextest.Media{{ID: 401, Container: "mp4", Height: 480,
			Parts: []plextest.Part{{ID: 401, File: "/movies/feature.mp4", Size: 1, DurationMS: 95 * 60_000}}}}})
	f.sy = &catalog.Syncer{Store: f.store}
	libs, err := f.sy.RefreshLibraries(f.ctx, f.c, src.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range libs {
		if err := f.store.SetLibraryEnabled(f.ctx, l.ID, true); err != nil {
			t.Fatal(err)
		}
		if l.SectionKey == "1" {
			f.lib = l
		}
	}
	f.resync(t)
	return f
}

func (f *fixture) resync(t *testing.T) {
	t.Helper()
	runs, err := f.sy.SyncSource(f.ctx, f.c, f.lib.SourceID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range runs {
		if r.State != catalog.Complete {
			t.Fatalf("run %+v", r)
		}
	}
}

func (f *fixture) resolve(t *testing.T, d *channel.Definition) *channel.Resolution {
	t.Helper()
	res, err := (&channel.Resolver{Store: f.store}).Resolve(f.ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func episodes(pr *channel.PoolResult) string {
	var s []string
	for _, m := range pr.Members {
		s = append(s, fmt.Sprintf("%s/%d.%d", m.Show, *m.Season, *m.Episode))
	}
	return strings.Join(s, " ")
}

func TestResolve(t *testing.T) {
	f := newFixture(t)
	res := f.resolve(t, def(t, nil))
	if len(res.Errors) != 0 {
		t.Fatalf("errors = %v", res.Errors)
	}
	// Cartoon A (1993): s2e1 aired after 2004, s2e2 is an .iso. Members are
	// ordered by catalog ID, so compare as a set.
	ca := res.Pools["cartoons"]
	if len(ca.Members) != 3 || ca.Filtered["aired"] != 1 || ca.NotSelectable[catalog.Unsupported] != 1 {
		t.Fatalf("cartoons = %s, filtered %v, not selectable %v", episodes(ca), ca.Filtered, ca.NotSelectable)
	}
	for _, m := range ca.Members {
		if m.Show != "Cartoon A" || *m.Season != 1 || m.File == "" || m.PartID == "" || m.DurationMS != 22*60_000 {
			t.Fatalf("member = %+v", m)
		}
	}
	if len(ca.Titles) != 1 || ca.Titles[0] != (channel.TitleCount{Title: "Cartoon A", Members: 3}) {
		t.Fatalf("titles = %+v", ca.Titles)
	}
	// "Sitcom" finds "The Sitcom"; e3 has no air date and passes, with a warning.
	sc := res.Pools["sitcoms"]
	if len(sc.Members) != 3 || sc.AiredUnknown != 1 {
		t.Fatalf("sitcoms = %s, aired unknown %d", episodes(sc), sc.AiredUnknown)
	}
	// Title refs are pinned to GUIDs; the input definition is untouched.
	if g := res.Definition.Pools["sitcoms"].Include[0].GUID; g != "plex://show/30" {
		t.Fatalf("pinned guid = %q", g)
	}
	if res.Definition.Pools["sitcoms"].Include[0].Title != "Sitcom" {
		t.Fatal("label changed")
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0].String(), "pools.sitcoms: 1 members have no air year") {
		t.Fatalf("warnings = %v", res.Warnings)
	}
	if !strings.HasPrefix(res.Digest, "sha256:") {
		t.Fatalf("digest = %q", res.Digest)
	}
}

func TestResolveDeterministic(t *testing.T) {
	f := newFixture(t)
	a, b := f.resolve(t, def(t, nil)), f.resolve(t, def(t, nil))
	if a.Digest != b.Digest {
		t.Fatal("digest differs between runs")
	}
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	if string(ja) != string(jb) {
		t.Fatal("resolution differs between runs")
	}
	// The pinned definition resolves to the same members and digest.
	c := f.resolve(t, a.Definition)
	if c.Digest != a.Digest {
		t.Fatal("pinned definition gives a different digest")
	}
	// A catalog change that changes membership changes the digest.
	f.srv.Remove("1", "102")
	f.resync(t)
	d := f.resolve(t, def(t, nil))
	if d.Digest == a.Digest || len(d.Pools["cartoons"].Members) != 2 {
		t.Fatalf("after removal: %d members, same digest %v", len(d.Pools["cartoons"].Members), d.Digest == a.Digest)
	}
	// So does the policy.
	e, err := (&channel.Resolver{Store: f.store, Policy: catalog.Policy{PreferHeight: 480}}).Resolve(f.ctx, def(t, nil))
	if err != nil || e.Digest == d.Digest {
		t.Fatalf("policy change: err %v, same digest %v", err, e.Digest == d.Digest)
	}
}

func setPool(name string, pool map[string]any) func(m map[string]any) {
	return func(m map[string]any) { m["pools"].(map[string]any)[name] = pool }
}

func TestResolveRefs(t *testing.T) {
	f := newFixture(t)
	cases := []struct {
		name    string
		pool    map[string]any
		members int
		errs    []string // substrings, in order
	}{
		{"ambiguous title", map[string]any{"include": refs(map[string]any{"title": "Cartoon A"})}, 0,
			[]string{`"Cartoon A": ambiguous: 2 matches`, "pools.cartoons: no members"}},
		{"year disambiguates", map[string]any{"include": refs(map[string]any{"title": "cartoon a", "year": 2020}),
			"require": map[string]any{"aired": map[string]any{"to": 2030}}}, 2, nil},
		{"titles", map[string]any{"include": refs(map[string]any{"title": "cartoon a", "year": 2020}),
			"require": map[string]any{"aired": map[string]any{"to": 2030}, "titles": []any{"Xmas", "merry christmas"}}}, 1, nil},
		{"titles allow a plural", map[string]any{"include": refs(map[string]any{"title": "cartoon a", "year": 2020}),
			"require": map[string]any{"aired": map[string]any{"to": 2030}, "titles": []any{"special"}}}, 1, nil},
		{"titles match whole words", map[string]any{"include": refs(map[string]any{"title": "cartoon a", "year": 2020}),
			"require": map[string]any{"aired": map[string]any{"to": 2030}, "titles": []any{"christ", "erry"}}}, 0, []string{"no members"}},
		{"premiered", map[string]any{"include": refs(map[string]any{"title": "Cartoon A", "year": 1993}, map[string]any{"title": "Sitcom"}),
			"require": map[string]any{"premiered": map[string]any{"to": 1992}}}, 3, nil},
		{"not found", map[string]any{"include": refs(map[string]any{"title": "Missing Show"}, map[string]any{"title": "Cartoon A", "year": 1993})}, 3,
			[]string{`"Missing Show": not in the catalog`}},
		{"wrong year", map[string]any{"include": refs(map[string]any{"title": "Cartoon A", "year": 1999})}, 0,
			[]string{"not in the catalog", "no members"}},
		{"guid", map[string]any{"include": refs(map[string]any{"guid": "plex://show/10", "title": "Cartoon A"})}, 3, nil},
		{"unknown guid", map[string]any{"include": refs(map[string]any{"guid": "plex://show/999"})}, 0,
			[]string{"not in the catalog", "no members"}},
		{"season", map[string]any{"include": refs(map[string]any{"title": "Cartoon A", "year": 1993, "season": 1})}, 3, nil},
		{"missing season", map[string]any{"include": refs(map[string]any{"title": "Cartoon A", "year": 1993, "season": 7})}, 0,
			[]string{"has no season 7", "no members"}},
		{"exclude season", map[string]any{
			"include": refs(map[string]any{"title": "Cartoon A", "year": 1993}, map[string]any{"title": "Sitcom"}),
			"exclude": refs(map[string]any{"title": "Cartoon A", "year": 1993, "season": 1})}, 3, nil},
		{"unresolved exclude is an error", map[string]any{
			"include": refs(map[string]any{"title": "Sitcom"}), "exclude": refs(map[string]any{"title": "Nope"})}, 3,
			[]string{`exclude[0]: "Nope": not in the catalog`}},
		{"match by genre", map[string]any{"match": map[string]any{"genres": []any{"family"}},
			"require": map[string]any{"kinds": []any{"movie"}}}, 1, []string{"none of 1 members fits 30 minutes"}},
		{"match by year includes inherited", map[string]any{"match": map[string]any{"genres": []any{"Comedy"}, "years": map[string]any{"to": 1992}}}, 3, nil},
		{"include bypasses match", map[string]any{"include": refs(map[string]any{"title": "Feature", "kind": "movie"}),
			"match": map[string]any{"genres": []any{"Horror"}}, "require": map[string]any{"kinds": []any{"movie"}}}, 1,
			[]string{"none of 1 members fits 30 minutes"}},
		{"include doesn't bypass require", map[string]any{"include": refs(map[string]any{"title": "Feature"})}, 0,
			[]string{"no members"}},
		{"minutes", map[string]any{"include": refs(map[string]any{"title": "Sitcom"}),
			"require": map[string]any{"minutes": map[string]any{"from": 40}}}, 1, []string{"none of 1 members fits 30 minutes"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := f.resolve(t, def(t, setPool("cartoons", c.pool)))
			if n := len(res.Pools["cartoons"].Members); n != c.members {
				t.Errorf("members = %d (%s), want %d", n, episodes(res.Pools["cartoons"]), c.members)
			}
			// Every error matches a wanted substring, and each wanted
			// substring matches, in order (blocks repeat across days).
			var got []string
			for _, e := range res.Errors {
				got = append(got, e.String())
			}
			i := 0
			for _, g := range got {
				for i < len(c.errs) && !strings.Contains(g, c.errs[i]) {
					i++
				}
				if i == len(c.errs) {
					t.Fatalf("errors = %q, want %q", got, c.errs)
				}
			}
			if len(c.errs) > 0 && (len(got) == 0 || !strings.Contains(got[len(got)-1], c.errs[len(c.errs)-1])) {
				t.Fatalf("errors = %q, want %q", got, c.errs)
			}
		})
	}
}

func TestResolveSeasons(t *testing.T) {
	f := newFixture(t)
	d := def(t, func(m map[string]any) {
		m["pools"].(map[string]any)["holiday"] = map[string]any{
			"include": refs(map[string]any{"title": "Cartoon A", "year": 2020}),
			"require": map[string]any{"aired": map[string]any{"to": 2030}, "titles": []any{"christmas"}}}
		m["seasons"] = []any{map[string]any{"name": "christmas", "dates": "December 20 - January 5", "days": map[string]any{
			"fri": []any{map[string]any{"start": "20:00", "end": "21:00", "pool": "holiday"}},
			"sat": []any{map[string]any{"start": "06:00", "end": "06:30", "pool": "sitcoms"}}}}}
	})
	res := f.resolve(t, d)
	if len(res.Errors) != 0 || len(res.Pools["holiday"].Members) != 1 || res.Pools["holiday"].Filtered["titles"] != 1 {
		t.Fatalf("errors %v, holiday %+v", res.Errors, res.Pools["holiday"])
	}
	var season []channel.BlockReport
	for _, b := range res.Blocks {
		if b.Season != "" {
			season = append(season, b)
		}
	}
	if len(season) != 2 || season[0] != (channel.BlockReport{Season: "christmas", Dates: "December 20 - January 5", Day: "fri",
		Start: "20:00", End: "21:00", Pool: "holiday", Members: 1, Fit: 1}) {
		t.Fatalf("season blocks = %+v", season)
	}
	var warned bool
	for _, w := range res.Warnings {
		warned = warned || w.String() == "season christmas days.sat 06:00–06:30 (sitcoms): 1 of 3 members run longer than 30 minutes and won't air here"
	}
	if !warned {
		t.Fatalf("warnings = %v", res.Warnings)
	}
}

func TestResolveCandidates(t *testing.T) {
	f := newFixture(t)
	res := f.resolve(t, def(t, setPool("cartoons", map[string]any{"include": refs(map[string]any{"title": "Cartoon"})})))
	rr := res.Pools["cartoons"].Refs[0]
	if rr.Problem == "" || len(rr.Candidates) != 2 || rr.Candidates[0].Year != 1993 || rr.Candidates[0].Episodes != 5 {
		t.Fatalf("ref = %+v", rr)
	}
	res = f.resolve(t, def(t, setPool("cartoons", map[string]any{"include": refs(map[string]any{"title": "Cartoon A"})})))
	if rr := res.Pools["cartoons"].Refs[0]; len(rr.Candidates) != 2 || rr.Candidates[1].Title != "Cartoon A (2020)" {
		t.Fatalf("ambiguous ref = %+v", rr)
	}
}

func TestResolveInvalid(t *testing.T) {
	f := newFixture(t)
	_, err := (&channel.Resolver{Store: f.store}).Resolve(f.ctx, def(t, func(m map[string]any) { m["number"] = 0 }))
	var ps channel.Problems
	if !errors.Is(err, channel.ErrInvalid) || !errors.As(err, &ps) || len(ps) != 1 {
		t.Fatalf("err = %v", err)
	}
}

func TestSave(t *testing.T) {
	f := newFixture(t)
	res := f.resolve(t, def(t, nil))
	r1, created, err := f.chans.Save(f.ctx, res)
	if err != nil || !created || r1.Revision != 1 || r1.Members != 6 {
		t.Fatalf("save = %+v, %v, %v", r1, created, err)
	}
	again, created, err := f.chans.Save(f.ctx, f.resolve(t, def(t, nil)))
	if err != nil || created || again.ID != r1.ID {
		t.Fatalf("resave = %+v, %v, %v", again, created, err)
	}
	r2, created, err := f.chans.Save(f.ctx, f.resolve(t, def(t, func(m map[string]any) { m["name"] = "Toons East" })))
	if err != nil || !created || r2.Revision != 2 {
		t.Fatalf("edit = %+v, %v, %v", r2, created, err)
	}
	if l, err := f.chans.Latest(f.ctx, "toons"); err != nil || l.ID != r2.ID || l.Name != "Toons East" {
		t.Fatalf("latest = %+v, %v", l, err)
	}

	other := f.resolve(t, def(t, func(m map[string]any) { m["key"] = "other" }))
	if _, _, err := f.chans.Save(f.ctx, other); !errors.Is(err, channel.ErrNumberTaken) {
		t.Fatalf("same number: err = %v", err)
	}
	bad := f.resolve(t, def(t, setPool("cartoons", map[string]any{"include": refs(map[string]any{"title": "Nope"})})))
	if _, _, err := f.chans.Save(f.ctx, bad); !errors.Is(err, channel.ErrUnresolved) {
		t.Fatalf("unresolved: err = %v", err)
	}

	for _, q := range []string{`update channel_revisions set name = 'x'`, `delete from channel_members`, `delete from channel_revisions`} {
		if _, err := f.pool.Exec(f.ctx, q); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Fatalf("%s: err = %v", q, err)
		}
	}
}

func TestBlockFit(t *testing.T) {
	f := newFixture(t)
	res := f.resolve(t, def(t, func(m map[string]any) {
		m["days"].(map[string]any)["sat"] = []any{
			map[string]any{"start": "00:00", "end": "12:00", "pool": "cartoons"},
			map[string]any{"start": "12:00", "end": "12:30", "pool": "sitcoms"},
			map[string]any{"start": "12:30", "end": "24:00", "pool": "cartoons"},
		}
	}))
	if len(res.Errors) != 0 {
		t.Fatal(res.Errors)
	}
	var found bool
	for _, w := range res.Warnings {
		found = found || w.String() == "days.sat 12:00–12:30 (sitcoms): 1 of 3 members run longer than 30 minutes and won't air here"
	}
	var br channel.BlockReport
	for _, b := range res.Blocks {
		if b.Day == "sat" && b.Start == "12:00" {
			br = b
		}
	}
	if !found || br.Members != 3 || br.Fit != 2 || br.End != "12:30" {
		t.Fatalf("warnings = %v, block = %+v", res.Warnings, br)
	}
}
