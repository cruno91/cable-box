package catalog_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cruno91/cablebox/internal/catalog"
	"github.com/cruno91/cablebox/internal/db/dbtest"
	"github.com/cruno91/cablebox/internal/pathmap"
	"github.com/cruno91/cablebox/internal/plex"
	"github.com/cruno91/cablebox/internal/plex/plextest"
)

type env struct {
	t     *testing.T
	ctx   context.Context
	pool  *pgxpool.Pool
	store *catalog.Store
	sy    *catalog.Syncer
}

func newEnv(t *testing.T) *env {
	pool := dbtest.Open(t)
	st := catalog.NewStore(pool)
	return &env{t: t, ctx: context.Background(), pool: pool, store: st, sy: &catalog.Syncer{Store: st, Batch: 2}}
}

// server is a fixture Plex server with its client and catalog source.
type server struct {
	*plextest.Server
	c   *plex.Client
	src catalog.Source
}

func (e *env) server(machineID string) *server {
	e.t.Helper()
	s := plextest.New(e.t)
	s.SetMachineIdentifier(machineID)
	tok, err := plex.ParseToken(plextest.Token)
	if err != nil {
		e.t.Fatal(err)
	}
	c, err := plex.New(s.URL, tok, plex.WithPageSize(3), plex.WithRetry(4, time.Millisecond, 5*time.Millisecond))
	if err != nil {
		e.t.Fatal(err)
	}
	src, err := e.store.PutSource(e.ctx, catalog.Source{MachineIdentifier: machineID, Name: machineID,
		BaseURL: s.URL, TokenRef: "/etc/cablebox/" + machineID + ".token"})
	if err != nil {
		e.t.Fatal(err)
	}
	return &server{Server: s, c: c, src: src}
}

// libraries refreshes the source's libraries and returns them by section key.
func (e *env) libraries(s *server) map[string]catalog.Library {
	e.t.Helper()
	ls, err := e.sy.RefreshLibraries(e.ctx, s.c, s.src.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string]catalog.Library{}
	for _, l := range ls {
		out[l.SectionKey] = l
	}
	return out
}

func (e *env) sync(s *server, lib catalog.Library) (catalog.Run, error) {
	e.t.Helper()
	r, err := e.sy.SyncLibrary(e.ctx, s.c, lib.ID)
	if r.ID == "" {
		e.t.Fatalf("SyncLibrary recorded no run: %v", err)
	}
	return r, err
}

func (e *env) mustSync(s *server, lib catalog.Library) catalog.Run {
	e.t.Helper()
	r, err := e.sync(s, lib)
	if err != nil || r.State != catalog.Complete {
		e.t.Fatalf("sync: state %s, err %v", r.State, err)
	}
	return r
}

func (e *env) item(s *server, rk string) catalog.Item {
	e.t.Helper()
	it, err := e.store.ItemByRatingKey(e.ctx, s.src.ID, rk)
	if err != nil {
		e.t.Fatal(err)
	}
	return it
}

func (e *env) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(e.ctx, q, args...).Scan(&n); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
	return n
}

func movie(rk, title string, genres []string, media ...plextest.Media) plextest.Item {
	return plextest.Item{RatingKey: rk, Type: "movie", Title: title, Year: 2000, AirDate: "2000-01-01",
		GUID: "plex://movie/" + rk, ExternalGUIDs: []string{"imdb://tt" + rk, "tmdb://" + rk},
		Genres: genres, DurationMS: 5400000, Media: media}
}

func media(id int64, height int, files ...string) plextest.Media {
	m := plextest.Media{ID: id, Container: "mkv", VideoCodec: "h264", AudioCodec: "aac", Height: height, Width: height * 4 / 3}
	for i, f := range files {
		m.Parts = append(m.Parts, plextest.Part{ID: id*10 + int64(i), File: f, Size: 1000, DurationMS: 5400000})
	}
	return m
}

func movieServer(e *env, machineID string) (*server, catalog.Library) {
	s := e.server(machineID)
	s.AddSection(plextest.Section{Key: "1", Type: "movie", Title: "Films", Locations: []string{`X:\Films`}})
	s.AddSection(plextest.Section{Key: "9", Type: "artist", Title: "Music"})
	s.Add("1",
		movie("101", "Two Versions", []string{"Comedy", "Drama", "Romance"},
			media(1001, 480, `X:\Films\a\a.mkv`), media(1002, 1080, `X:\Films\a\a.1080.mkv`)),
		movie("102", "Two Parts", []string{"Drama"}, media(1003, 480, `X:\Films\b\b.cd1.avi`, `X:\Films\b\b.cd2.avi`)),
		movie("103", "Plain", nil, media(1004, 480, `X:\Films\c\c.mp4`)),
		movie("104", "Unsupported", []string{"Horror"}, media(1005, 480, `X:\Films\d\d.iso`)),
		plextest.Item{RatingKey: "105", Type: "movie", Title: "No GUID", Media: []plextest.Media{media(1006, 480, `X:\Films\e.mkv`)}},
	)
	return s, e.libraries(s)["1"]
}

func TestRefreshLibraries(t *testing.T) {
	e := newEnv(t)
	s, lib := movieServer(e, "srv-a")
	if lib.Type != "movie" || lib.Title != "Films" || lib.Enabled || !lib.Present || !slices.Equal(lib.Locations, []string{`X:\Films`}) {
		t.Fatalf("library = %+v", lib)
	}
	if n := len(e.libraries(s)); n != 1 {
		t.Fatalf("%d libraries; non-video sections must be skipped", n)
	}
	if err := e.store.SetLibraryEnabled(e.ctx, lib.ID, true); err != nil {
		t.Fatal(err)
	}
	s.RemoveSection("1")
	got := e.libraries(s)["1"]
	if got.ID != lib.ID || got.Present || !got.Enabled {
		t.Fatalf("after removal: %+v", got)
	}
	r, err := e.sync(s, got)
	if r.State != catalog.Failed || err == nil || !strings.Contains(r.Error, "no longer listed") {
		t.Fatalf("sync of removed library: %s %v", r.State, err)
	}
	if runs, err := e.sy.SyncSource(e.ctx, s.c, s.src.ID); err != nil || len(runs) != 0 {
		t.Fatalf("SyncSource synced a removed library: %v, %v", runs, err)
	}
}

func TestSyncMovies(t *testing.T) {
	e := newEnv(t)
	s, lib := movieServer(e, "srv-a")
	r := e.mustSync(s, lib)
	if r.ItemsSeen != 5 || r.ItemsAdded != 5 || r.VersionsSeen != 6 || r.PartsSeen != 7 || r.ItemsMarkedUnavailable != 0 ||
		r.PlexVersion == "" || r.FinishedAt.IsZero() {
		t.Fatalf("run = %+v", r)
	}
	if l, _ := e.store.Library(e.ctx, lib.ID); l.LastCompleteSyncID != r.ID {
		t.Fatalf("last complete sync = %q, want %q", l.LastCompleteSyncID, r.ID)
	}

	two := e.item(s, "101")
	if two.Kind != "movie" || two.Year != 2000 || two.AirDate != "2000-01-01" || two.DurationMS != 5400000 || !two.Available {
		t.Fatalf("item = %+v", two)
	}
	gs, err := e.store.Genres(e.ctx, two.ID)
	if err != nil || len(gs) != 3 || gs[2].Name != "Romance" || gs[0].Inherited {
		t.Fatalf("genres = %v, %v; want all three despite list truncation", gs, err)
	}
	if n := e.count(`select count(*) from media_guids where item_id = $1`, two.ID); n != 2 {
		t.Fatalf("guids = %d", n)
	}

	pick := func(rk string, p catalog.Policy) catalog.Selection {
		vs, err := e.store.Versions(e.ctx, e.item(s, rk).ID)
		if err != nil {
			t.Fatal(err)
		}
		return catalog.Select(vs, p)
	}
	if sel := pick("101", catalog.Policy{PreferHeight: 480}); sel.Version.PlexMediaID != 1001 || sel.Part.File != `X:\Films\a\a.mkv` {
		t.Fatalf("101 prefer 480: %+v", sel)
	}
	if sel := pick("101", catalog.Policy{}); sel.Version.PlexMediaID != 1002 {
		t.Fatalf("101 default: %+v", sel)
	}
	if sel := pick("102", catalog.Policy{}); sel.Excluded != catalog.MultipartOnly {
		t.Fatalf("102: %+v", sel)
	}
	if sel := pick("104", catalog.Policy{}); sel.Excluded != catalog.Unsupported {
		t.Fatalf("104: %+v", sel)
	}
	if vs, _ := e.store.Versions(e.ctx, e.item(s, "102").ID); len(vs) != 1 || len(vs[0].Parts) != 2 || vs[0].Parts[1].Ordinal != 1 {
		t.Fatalf("102 versions = %+v", vs)
	}

	r2 := e.mustSync(s, lib)
	if r2.ItemsSeen != 5 || r2.ItemsAdded != 0 || r2.ItemsRestored != 0 || r2.ItemsMarkedUnavailable != 0 {
		t.Fatalf("resync = %+v", r2)
	}
	if n := e.count(`select count(*) from media_items`); n != 5 {
		t.Fatalf("items after resync = %d", n)
	}
	if n := e.count(`select count(*) from media_versions`); n != 6 {
		t.Fatalf("versions after resync = %d", n)
	}
}

func TestSyncShows(t *testing.T) {
	e := newEnv(t)
	s := e.server("srv-a")
	s.AddSection(plextest.Section{Key: "2", Type: "show", Title: "Shows"})
	ep := func(rk, season, show string, si, ei int) plextest.Item {
		return plextest.Item{RatingKey: rk, Type: "episode", Title: "Episode " + rk, AirDate: "2010-01-01",
			ParentRatingKey: season, GrandparentRatingKey: show, ParentIndex: plextest.Ptr(si), Index: plextest.Ptr(ei),
			DurationMS: 1320000, Media: []plextest.Media{media(int64(5000+len(rk)*100+ei), 480, "/tv/"+rk+".mkv")}}
	}
	s.Add("2",
		plextest.Item{RatingKey: "201", Type: "show", Title: "Show", Genres: []string{"Animation", "Comedy", "Sci-Fi"}},
		plextest.Item{RatingKey: "211", Type: "season", Title: "Season 1", ParentRatingKey: "201", Index: plextest.Ptr(1)},
		plextest.Item{RatingKey: "212", Type: "season", Title: "Specials", ParentRatingKey: "201", Index: plextest.Ptr(0)},
		ep("221", "211", "201", 1, 1),
		ep("222", "211", "201", 1, 2),
		ep("223", "212", "201", 0, 1),
		ep("228", "298", "299", 3, 1), // parent and show not in Plex
		plextest.Item{RatingKey: "229", Type: "episode", Title: "No parents", Media: []plextest.Media{media(5999, 480, "/tv/x.mkv")}},
	)
	lib := e.libraries(s)["2"]
	r := e.mustSync(s, lib)
	if r.ItemsSeen != 8 || r.Orphans != 2 {
		t.Fatalf("run = %+v", r)
	}
	show, s1, specials := e.item(s, "201"), e.item(s, "211"), e.item(s, "212")
	e1 := e.item(s, "221")
	if s1.ParentID != show.ID || s1.ShowID != show.ID || *s1.SeasonNumber != 1 || s1.EpisodeNumber != nil {
		t.Fatalf("season = %+v", s1)
	}
	if *specials.SeasonNumber != 0 {
		t.Fatalf("specials season number = %v", *specials.SeasonNumber)
	}
	if e1.ParentID != s1.ID || e1.ShowID != show.ID || *e1.SeasonNumber != 1 || *e1.EpisodeNumber != 1 {
		t.Fatalf("episode = %+v", e1)
	}
	if e.item(s, "223").ParentID != specials.ID {
		t.Fatal("specials episode not under specials")
	}
	for _, rk := range []string{"228", "229"} {
		if it := e.item(s, rk); it.ParentID != "" || it.ShowID != "" || !it.Available {
			t.Fatalf("orphan %s = %+v", rk, it)
		}
	}
	gs, err := e.store.Genres(e.ctx, e1.ID)
	if err != nil || len(gs) != 3 || !gs[0].Inherited {
		t.Fatalf("episode genres = %v, %v; want the show's three, inherited", gs, err)
	}
	if n := e.count(`select count(*) from media_genres mg join media_items i on i.id = mg.item_id where i.kind <> 'show'`); n != 0 {
		t.Fatalf("%d direct genres stored on seasons or episodes", n)
	}

	// The missing show appears: its episode links up on the next sync.
	s.Add("2", plextest.Item{RatingKey: "299", Type: "show", Title: "Late show"},
		plextest.Item{RatingKey: "298", Type: "season", ParentRatingKey: "299", Title: "Season 3", Index: plextest.Ptr(3)})
	if r := e.mustSync(s, lib); r.Orphans != 1 {
		t.Fatalf("orphans after the show appears = %d", r.Orphans)
	}
	if it := e.item(s, "228"); it.ShowID != e.item(s, "299").ID || it.ParentID != e.item(s, "298").ID {
		t.Fatalf("228 = %+v", it)
	}
}

func TestSameRatingKeysOnTwoServers(t *testing.T) {
	e := newEnv(t)
	a, libA := movieServer(e, "srv-a")
	b, libB := movieServer(e, "srv-b")
	e.mustSync(a, libA)
	e.mustSync(b, libB)
	if n := e.count(`select count(*) from media_items`); n != 10 {
		t.Fatalf("items = %d, want 5 per server", n)
	}
	if e.item(a, "101").ID == e.item(b, "101").ID {
		t.Fatal("same ratingKey on two servers shares an item")
	}
	b.Remove("1", "101")
	if r := e.mustSync(b, libB); r.ItemsMarkedUnavailable != 1 {
		t.Fatalf("run = %+v", r)
	}
	if !e.item(a, "101").Available || e.item(b, "101").Available {
		t.Fatal("removal on one server affected the other")
	}

	// A client pointed at the wrong server must not touch the library.
	r, err := e.sy.SyncLibrary(e.ctx, a.c, libB.ID)
	if !errors.Is(err, catalog.ErrWrongServer) || r.State != catalog.Failed {
		t.Fatalf("wrong server: %s, %v", r.State, err)
	}
	if !e.item(b, "102").Available || e.count(`select count(*) from media_items where available`) != 9 {
		t.Fatal("wrong-server sync changed availability")
	}
}

func TestCompleteSyncMarksUnseen(t *testing.T) {
	e := newEnv(t)
	s, lib := movieServer(e, "srv-a")
	first := e.mustSync(s, lib)
	gone := e.item(s, "103")
	s.Remove("1", "103")
	r := e.mustSync(s, lib)
	if r.ItemsSeen != 4 || r.ItemsMarkedUnavailable != 1 {
		t.Fatalf("run = %+v", r)
	}
	got := e.item(s, "103")
	if got.ID != gone.ID || got.Available || got.Title != "Plain" {
		t.Fatalf("removed item = %+v; want kept, unavailable", got)
	}
	if n := e.count(`select count(*) from media_items where id = $1 and first_seen_sync_id = $2 and unavailable_since is not null`, got.ID, first.ID); n != 1 {
		t.Fatal("history of the removed item not kept")
	}
	if vs, _ := e.store.Versions(e.ctx, got.ID); len(vs) != 1 {
		t.Fatalf("versions of removed item = %v", vs)
	}

	s.Add("1", movie("103", "Plain", nil, media(1004, 480, `X:\Films\c\c.mp4`)))
	if r := e.mustSync(s, lib); r.ItemsRestored != 1 || r.ItemsAdded != 0 || r.ItemsMarkedUnavailable != 0 {
		t.Fatalf("restore run = %+v", r)
	}
	if it := e.item(s, "103"); !it.Available || it.ID != gone.ID {
		t.Fatalf("restored item = %+v", it)
	}
}

func TestVersionAndPartChanges(t *testing.T) {
	e := newEnv(t)
	s, lib := movieServer(e, "srv-a")
	e.mustSync(s, lib)
	s.Remove("1", "101")
	s.Remove("1", "102")
	s.Add("1",
		movie("101", "Two Versions", []string{"Comedy"}, media(1002, 1080, `X:\Films\a\a.1080.mkv`)),
		movie("102", "Two Parts", []string{"Drama"}, media(1003, 480, `X:\Films\b\b.cd1.avi`)))
	e.mustSync(s, lib)

	vs, _ := e.store.Versions(e.ctx, e.item(s, "101").ID)
	if len(vs) != 2 || vs[0].PlexMediaID != 1001 || vs[0].Available || !vs[1].Available {
		t.Fatalf("101 versions = %+v; want 1001 kept, unavailable", vs)
	}
	if sel := catalog.Select(vs, catalog.Policy{PreferHeight: 480}); sel.Version.PlexMediaID != 1002 {
		t.Fatalf("selected %+v; an unavailable version must never be chosen", sel)
	}
	vs, _ = e.store.Versions(e.ctx, e.item(s, "102").ID)
	if len(vs) != 1 || len(vs[0].Parts) != 2 || !vs[0].Parts[0].Available || vs[0].Parts[1].Available {
		t.Fatalf("102 parts = %+v; want second part kept, unavailable", vs)
	}
	if sel := catalog.Select(vs, catalog.Policy{}); sel.Excluded != catalog.MultipartOnly {
		t.Fatalf("102: %+v; a version with a lost part stays multipart", sel)
	}
	if gs, _ := e.store.Genres(e.ctx, e.item(s, "101").ID); len(gs) != 1 || gs[0].Name != "Comedy" {
		t.Fatalf("101 genres = %v; want replaced", gs)
	}
}

func TestIncompleteSyncMarksNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		break_ func(s *server)
	}{
		{"item added mid-scan", func(s *server) {
			var once sync.Once
			s.SetBeforePage(func(section string, start int) {
				if start > 0 {
					once.Do(func() { s.Add("1", movie("100", "Late", nil, media(1000, 480, `X:\Films\late.mkv`))) })
				}
			})
		}},
		{"no totalSize", func(s *server) { s.SetOmitTotalSize(true) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			s, lib := movieServer(e, "srv-a")
			first := e.mustSync(s, lib)
			s.Remove("1", "103")
			tc.break_(s)
			r, err := e.sync(s, lib)
			if !errors.Is(err, plex.ErrIncomplete) || r.State != catalog.Incomplete || r.ItemsMarkedUnavailable != 0 || r.Error == "" {
				t.Fatalf("run = %+v, err %v", r, err)
			}
			if !e.item(s, "103").Available {
				t.Fatal("incomplete sync marked an item unavailable")
			}
			if l, _ := e.store.Library(e.ctx, lib.ID); l.LastCompleteSyncID != first.ID {
				t.Fatal("incomplete sync recorded as last complete")
			}
		})
	}
}

func TestTransientErrorsRetried(t *testing.T) {
	e := newEnv(t)
	s, lib := movieServer(e, "srv-a")
	var n atomic.Int32
	s.SetFault(func(r *http.Request) int {
		if strings.HasSuffix(r.URL.Path, "/all") && n.Add(1)%2 == 1 {
			return []int{http.StatusServiceUnavailable, http.StatusTooManyRequests, http.StatusBadGateway}[n.Load()%3]
		}
		return 0
	})
	if r := e.mustSync(s, lib); r.ItemsSeen != 5 {
		t.Fatalf("run = %+v", r)
	}
	if n.Load() < 4 {
		t.Fatalf("fault hook saw %d /all requests", n.Load())
	}
}

func TestGenreFailureKeepsGenresAndAvailability(t *testing.T) {
	e := newEnv(t)
	s, lib := movieServer(e, "srv-a")
	e.mustSync(s, lib)
	s.Remove("1", "103")
	s.SetFault(func(r *http.Request) int {
		if r.URL.Query().Has("genre") {
			return http.StatusInternalServerError
		}
		return 0
	})
	r, err := e.sync(s, lib)
	if err == nil || r.State != catalog.Failed || r.ItemsMarkedUnavailable != 0 {
		t.Fatalf("run = %+v, err %v", r, err)
	}
	if !e.item(s, "103").Available {
		t.Fatal("failed sync marked an item unavailable")
	}
	if gs, _ := e.store.Genres(e.ctx, e.item(s, "101").ID); len(gs) != 3 {
		t.Fatalf("genres after failed genre pass = %v", gs)
	}
}

func TestConcurrentSyncRejected(t *testing.T) {
	e := newEnv(t)
	s, lib := movieServer(e, "srv-a")
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	s.SetBeforePage(func(string, int) { once.Do(func() { close(entered); <-release }) })
	done := make(chan error, 1)
	go func() { _, err := e.sy.SyncLibrary(e.ctx, s.c, lib.ID); done <- err }()
	<-entered
	r, err := e.sy.SyncLibrary(e.ctx, s.c, lib.ID)
	close(release)
	if !errors.Is(err, catalog.ErrSyncInProgress) || r.ID != "" {
		t.Fatalf("second sync: %+v, %v", r, err)
	}
	if err := <-done; err != nil {
		t.Fatalf("first sync: %v", err)
	}
	if n := e.count(`select count(*) from sync_runs`); n != 1 {
		t.Fatalf("runs = %d", n)
	}
}

func TestStaleRunAbandoned(t *testing.T) {
	e := newEnv(t)
	s, lib := movieServer(e, "srv-a")
	if _, err := e.pool.Exec(e.ctx, `insert into sync_runs (library_id) values ($1)`, lib.ID); err != nil {
		t.Fatal(err)
	}
	e.mustSync(s, lib)
	if n := e.count(`select count(*) from sync_runs where state = 'abandoned' and finished_at is not null`); n != 1 {
		t.Fatalf("abandoned runs = %d", n)
	}
}

func TestCancelledSyncRecorded(t *testing.T) {
	e := newEnv(t)
	s, lib := movieServer(e, "srv-a")
	ctx, cancel := context.WithCancel(e.ctx)
	s.SetBeforePage(func(_ string, start int) {
		if start > 0 {
			cancel()
		}
	})
	r, err := e.sy.SyncLibrary(ctx, s.c, lib.ID)
	if !errors.Is(err, context.Canceled) || r.State != catalog.Failed {
		t.Fatalf("run = %+v, err %v", r, err)
	}
	if n := e.count(`select count(*) from sync_runs where state = 'failed'`); n != 1 {
		t.Fatal("cancelled run not recorded")
	}
	s.SetBeforePage(nil)
	e.mustSync(s, lib) // lock released
}

func TestPathMappings(t *testing.T) {
	e := newEnv(t)
	s, lib := movieServer(e, "srv-a")
	e.mustSync(s, lib)
	if _, err := e.store.PutPathMapping(e.ctx, pathmap.Mapping{SourceID: s.src.ID, Style: pathmap.Windows,
		SourcePrefix: `X:\`, TargetRoot: "/mnt/nas", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.PutPathMapping(e.ctx, pathmap.Mapping{SourceID: s.src.ID, Style: pathmap.Windows,
		SourcePrefix: `X:\`, TargetRoot: "relative", Enabled: true}); err == nil {
		t.Fatal("invalid mapping stored")
	}
	mp, err := e.store.Mapper(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	vs, _ := e.store.Versions(e.ctx, e.item(s, "103").ID)
	res, err := mp.Map(s.src.ID, vs[0].Parts[0].File)
	if err != nil || res.Path != "/mnt/nas/Films/c/c.mp4" {
		t.Fatalf("Map = %+v, %v", res, err)
	}
}

// TestNoTokenStored runs successful, failed and incomplete syncs and checks
// that no table holds the token.
func TestNoTokenStored(t *testing.T) {
	e := newEnv(t)
	s, lib := movieServer(e, "srv-a")
	e.mustSync(s, lib)
	s.SetFault(func(r *http.Request) int { return http.StatusUnauthorized })
	if r, err := e.sync(s, lib); !errors.Is(err, plex.ErrUnauthorized) || r.State != catalog.Failed {
		t.Fatalf("unauthorized: %s %v", r.State, err)
	}
	s.SetFault(nil)
	s.SetOmitTotalSize(true)
	e.sync(s, lib)

	rows, err := e.pool.Query(e.ctx, `select table_name from information_schema.tables where table_schema = 'public'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		tables = append(tables, n)
	}
	if len(tables) < 10 {
		t.Fatalf("tables = %v", tables)
	}
	for _, tb := range tables {
		if n := e.count(`select count(*) from `+tb+` t where strpos(row_to_json(t)::text, $1) > 0`, plextest.Token); n != 0 {
			t.Errorf("token found in %s", tb)
		}
	}
}
