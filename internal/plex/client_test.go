package plex

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cruno91/cablebox/internal/plex/plextest"
)

func fixtureToken(t *testing.T) Token {
	t.Helper()
	tok, err := ParseToken(plextest.Token)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func newClient(t *testing.T, url string, opts ...Option) *Client {
	t.Helper()
	opts = append([]Option{WithRetry(3, time.Millisecond, 5*time.Millisecond), WithRequestTimeout(2 * time.Second)}, opts...)
	c, err := New(url, fixtureToken(t), opts...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func movies(n int) []plextest.Item {
	var out []plextest.Item
	for i := 1; i <= n; i++ {
		rk := strconv.Itoa(100 + i)
		out = append(out, plextest.Item{
			RatingKey: rk, Type: "movie", Title: "Film " + rk, Year: 1980 + i,
			Genres: []string{"Comedy", "Drama", "Family"},
			Media: []plextest.Media{{ID: int64(1000 + i), Container: "mkv", VideoCodec: "h264",
				Parts: []plextest.Part{{ID: int64(2000 + i), File: `X:\Films\Film ` + rk + `.mkv`, Size: 1}}}},
		})
	}
	return out
}

func collect(t *testing.T, c *Client, section string, kind Kind) ([]Item, ScanStats, error) {
	t.Helper()
	var got []Item
	st, err := c.Items(context.Background(), section, kind, func(it Item) error { got = append(got, it); return nil })
	return got, st, err
}

func TestNewValidatesBaseURL(t *testing.T) {
	tok := fixtureToken(t)
	for _, u := range []string{"", "plex:32400", "ftp://h", "http://", "http://u:p@h", "http://h/x", "http://h?a=1", "http://h#f"} {
		if _, err := New(u, tok); err == nil {
			t.Errorf("New(%q) succeeded", u)
		}
	}
	if _, err := New("http://h:32400/", Token{}); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("zero token: %v", err)
	}
	if _, err := New("https://h:32400/", tok); err != nil {
		t.Errorf("valid URL: %v", err)
	}
}

func TestIdentityAndAuth(t *testing.T) {
	s := plextest.New(t)
	id, err := newClient(t, s.URL).Identity(context.Background())
	if err != nil || id.MachineIdentifier != "fixture-machine" || id.Version == "" {
		t.Fatalf("Identity = %+v, %v", id, err)
	}
	wrong, _ := ParseToken("wrong")
	c, _ := New(s.URL, wrong, WithRetry(3, time.Millisecond, time.Millisecond))
	_, err = c.Identity(context.Background())
	var se *StatusError
	if !errors.Is(err, ErrUnauthorized) || !errors.As(err, &se) || se.Code != 401 {
		t.Fatalf("wrong token err = %v", err)
	}
	if n := len(s.Requests()); n != 2 {
		t.Errorf("401 retried: %d requests", n)
	}
}

func TestSections(t *testing.T) {
	s := plextest.New(t)
	s.AddSection(plextest.Section{Key: "1", Type: "movie", Title: "Films", Locations: []string{`X:\Films`, `V:\Other`}})
	s.AddSection(plextest.Section{Key: "2", Type: "show", Title: "Series", Locations: []string{`X:\Series`}})
	secs, err := newClient(t, s.URL).Sections(context.Background())
	if err != nil || len(secs) != 2 {
		t.Fatalf("Sections = %v, %v", secs, err)
	}
	if secs[0].Key != "1" || len(secs[0].Locations) != 2 || secs[0].Locations[1].Path != `V:\Other` || secs[1].Type != "show" {
		t.Errorf("Sections = %+v", secs)
	}
}

func TestItemsPagination(t *testing.T) {
	s := plextest.New(t)
	s.Add("1", movies(7)...)
	c := newClient(t, s.URL, WithPageSize(3))
	got, st, err := collect(t, c, "1", Movie)
	if err != nil {
		t.Fatal(err)
	}
	if st != (ScanStats{Total: 7, Unique: 7, Pages: 3}) || len(got) != 7 {
		t.Fatalf("stats = %+v, got %d", st, len(got))
	}
	for i, it := range got {
		if it.RatingKey != strconv.Itoa(101+i) || it.Detail || len(it.Genres) != 2 {
			t.Errorf("item %d = %+v", i, it)
		}
	}
	for _, r := range s.Requests() {
		if r.Method != http.MethodGet || r.TokenInURL {
			t.Errorf("request %+v", r)
		}
	}
	// exact boundary: total is a multiple of the page size
	s2 := plextest.New(t)
	s2.Add("1", movies(6)...)
	if _, st, err := collect(t, newClient(t, s2.URL, WithPageSize(3)), "1", Movie); err != nil || st.Unique != 6 || st.Pages != 2 {
		t.Errorf("boundary: %+v %v", st, err)
	}
	// empty library is complete
	s3 := plextest.New(t)
	if _, st, err := collect(t, newClient(t, s3.URL), "9", Movie); err != nil || st.Total != 0 || st.Pages != 1 {
		t.Errorf("empty: %+v %v", st, err)
	}
}

func TestItemsIncomplete(t *testing.T) {
	cases := map[string]func(s *plextest.Server){
		"item added mid-scan": func(s *plextest.Server) {
			s.SetBeforePage(func(_ string, start int) {
				if start > 0 {
					s.SetBeforePage(nil)
					s.Add("1", plextest.Item{RatingKey: "999", Type: "movie", Title: "late"})
				}
			})
		},
		"removed and added, same total": func(s *plextest.Server) {
			s.SetBeforePage(func(_ string, start int) {
				if start > 0 {
					s.SetBeforePage(nil)
					s.Remove("1", "101")
					s.Add("1", plextest.Item{RatingKey: "999", Type: "movie", Title: "late"})
				}
			})
		},
		"no totalSize": func(s *plextest.Server) { s.SetOmitTotalSize(true) },
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			s := plextest.New(t)
			s.Add("1", movies(5)...)
			setup(s)
			_, _, err := collect(t, newClient(t, s.URL, WithPageSize(2)), "1", Movie)
			if !errors.Is(err, ErrIncomplete) {
				t.Fatalf("err = %v, want ErrIncomplete", err)
			}
		})
	}
}

func TestItemsCallbackErrorStops(t *testing.T) {
	s := plextest.New(t)
	s.Add("1", movies(5)...)
	stop := errors.New("stop")
	n := 0
	_, err := newClient(t, s.URL, WithPageSize(2)).Items(context.Background(), "1", Movie, func(Item) error {
		n++
		return stop
	})
	if !errors.Is(err, stop) || n != 1 {
		t.Fatalf("err = %v, calls %d", err, n)
	}
}

func TestItemsRejectsBadInput(t *testing.T) {
	c := newClient(t, "http://127.0.0.1:1")
	for _, k := range []string{"", "1/../2", "a", "1?x=1"} {
		if _, err := c.Items(context.Background(), k, Movie, func(Item) error { return nil }); err == nil {
			t.Errorf("section %q accepted", k)
		}
	}
	if _, err := c.Items(context.Background(), "1", Kind(9), func(Item) error { return nil }); err == nil {
		t.Error("kind 9 accepted")
	}
	if _, err := c.Metadata(context.Background(), "../identity"); err == nil {
		t.Error("bad ratingKey accepted")
	}
}

func TestShowHierarchy(t *testing.T) {
	s := plextest.New(t)
	s.Add("2",
		plextest.Item{RatingKey: "300", Type: "show", Title: "Example Show", Genres: []string{"Comedy"}},
		plextest.Item{RatingKey: "301", Type: "season", Title: "Season 1", ParentRatingKey: "300", Index: plextest.Ptr(1)},
		plextest.Item{RatingKey: "302", Type: "episode", Title: "Pilot", ParentRatingKey: "301", GrandparentRatingKey: "300",
			Index: plextest.Ptr(1), ParentIndex: plextest.Ptr(1), DurationMS: 1000,
			Media: []plextest.Media{{ID: 1, Parts: []plextest.Part{{ID: 2, File: `X:\Series\Example Show\S01E01.mkv`}}}}},
		plextest.Item{RatingKey: "303", Type: "episode", Title: "Special", ParentRatingKey: "304", GrandparentRatingKey: "300",
			Index: plextest.Ptr(1), ParentIndex: plextest.Ptr(0)},
	)
	c := newClient(t, s.URL)
	shows, _, err := collect(t, c, "2", Show)
	if err != nil || len(shows) != 1 {
		t.Fatalf("shows: %v %v", shows, err)
	}
	eps, _, err := collect(t, c, "2", Episode)
	if err != nil || len(eps) != 2 {
		t.Fatalf("episodes: %v %v", eps, err)
	}
	e := eps[0]
	if e.ParentRatingKey != "301" || e.GrandparentRatingKey != "300" || *e.Index != 1 || *e.ParentIndex != 1 ||
		e.Genres != nil || e.Media[0].Parts[0].File != `X:\Series\Example Show\S01E01.mkv` {
		t.Errorf("episode = %+v", e)
	}
	if eps[1].ParentIndex == nil || *eps[1].ParentIndex != 0 {
		t.Errorf("season 0 lost: %+v", eps[1])
	}
}

func TestMetadataAndDetails(t *testing.T) {
	s := plextest.New(t)
	s.Add("1", movies(9)...)
	var inflight, peak atomic.Int32
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		n := inflight.Add(1)
		defer inflight.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		return http.DefaultTransport.RoundTrip(r)
	})
	c := newClient(t, s.URL, WithConcurrency(3), WithHTTPClient(&http.Client{Transport: rt}))
	it, err := c.Metadata(context.Background(), "101")
	if err != nil || !it.Detail || len(it.Genres) != 3 {
		t.Fatalf("Metadata = %+v, %v", it, err)
	}
	var keys []string
	for i := 1; i <= 9; i++ {
		keys = append(keys, strconv.Itoa(100+i))
	}
	var mu sync.Mutex
	var got []string
	if err := c.Details(context.Background(), keys, func(it Item) error {
		mu.Lock()
		got = append(got, it.RatingKey)
		mu.Unlock()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if !slices.Equal(got, keys) {
		t.Errorf("Details got %v", got)
	}
	if p := peak.Load(); p > 3 || p < 2 {
		t.Errorf("peak in-flight = %d, want 2..3", p)
	}
	err = c.Details(context.Background(), []string{"101", "555", "102"}, func(Item) error { return nil })
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("missing item err = %v", err)
	}
	if err := c.Details(context.Background(), nil, func(Item) error { return nil }); err != nil {
		t.Errorf("empty Details: %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRetries(t *testing.T) {
	s := plextest.New(t)
	var n atomic.Int32
	s.SetFault(func(*http.Request) int {
		if n.Add(1) <= 2 {
			return http.StatusServiceUnavailable
		}
		return 0
	})
	if _, err := newClient(t, s.URL).Identity(context.Background()); err != nil {
		t.Fatalf("transient 503s not retried: %v", err)
	}
	s.SetFault(func(*http.Request) int { return http.StatusBadGateway })
	_, err := newClient(t, s.URL).Identity(context.Background())
	var se *StatusError
	if !errors.As(err, &se) || se.Code != 502 {
		t.Fatalf("persistent 502 err = %v", err)
	}
	before := len(s.Requests())
	s.SetFault(nil)
	if _, err := newClient(t, s.URL).Metadata(context.Background(), "42"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("404 err = %v", err)
	}
	if d := len(s.Requests()) - before; d != 1 {
		t.Errorf("404 retried: %d requests", d)
	}
}

func TestPerAttemptTimeout(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"MediaContainer":{"machineIdentifier":"m"}}`))
	}))
	defer srv.Close()
	c := newClient(t, srv.URL, WithRequestTimeout(50*time.Millisecond))
	if _, err := c.Identity(context.Background()); err != nil {
		t.Fatalf("hung attempt not retried: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Identity(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled ctx err = %v", err)
	}
}

func TestRejectsNonJSONOversizeAndRedirects(t *testing.T) {
	var leaked atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Plex-Token") != "" {
			leaked.Store(true)
		}
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/identity":
			w.Header().Set("Content-Type", "text/xml;charset=utf-8")
			w.Write([]byte(`<MediaContainer machineIdentifier="m"/>`))
		case "/library/sections":
			http.Redirect(w, r, other.URL+"/library/sections", http.StatusFound)
		case "/library/metadata/1":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"1","type":"movie","summary":"` + strings.Repeat("x", 4096) + `"}]}}`))
		}
	}))
	defer srv.Close()
	c := newClient(t, srv.URL, WithMaxBody(1024))
	if _, err := c.Identity(context.Background()); !errors.Is(err, ErrBadResponse) {
		t.Errorf("XML err = %v", err)
	}
	var se *StatusError
	if _, err := c.Sections(context.Background()); !errors.As(err, &se) || se.Code != http.StatusFound {
		t.Errorf("redirect err = %v", err)
	}
	if leaked.Load() {
		t.Error("token sent to redirect target")
	}
	if _, err := c.Metadata(context.Background(), "1"); !errors.Is(err, ErrBadResponse) {
		t.Errorf("oversize err = %v", err)
	}
}

func serveFile(t *testing.T, name string) *httptest.Server {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// The testdata files are synthetic values in the exact shape PMS 1.43
// returned, including fields the client ignores and numeric strings.
func TestDecodeObservedShapes(t *testing.T) {
	ms, _, err := collect(t, newClient(t, serveFile(t, "movies_page.json").URL), "1", Movie)
	if err != nil || len(ms) != 2 {
		t.Fatalf("movies: %v %v", ms, err)
	}
	m := ms[0]
	if m.RatingKey != "101" || m.Title != "Example Film" || m.TitleSort != "Film, Example" || m.Year != 2000 ||
		m.AirDate != "2000-01-01" || m.DurationMS != 5400000 || m.ContentRating != "PG" ||
		m.GUID != "plex://movie/000000000000000000000101" || m.AddedAt.Unix() != 1600000000 {
		t.Errorf("movie fields: %+v", m)
	}
	if !slices.Equal(m.ExternalGUIDs, []string{"imdb://tt0000101", "tmdb://101", "tvdb://101"}) {
		t.Errorf("guids = %v", m.ExternalGUIDs)
	}
	if !slices.Equal(m.Genres, []string{"Comedy", "Drama"}) || len(m.Media) != 2 {
		t.Errorf("genres/media = %v %d", m.Genres, len(m.Media))
	}
	v1, v2 := m.Media[0], m.Media[1]
	if v1.Bitrate != 8000 || v1.Width != 1920 || v1.AspectRatio != 1.78 || v1.VideoResolution != "1080" ||
		v1.Parts[0].Size != 5400000000 || v1.Parts[0].File != `X:\Films\Example Film (2000)\Example Film (2000).mkv` {
		t.Errorf("version 1 = %+v", v1)
	}
	if v2.Bitrate != 4000 || v2.Height != 720 || v2.AspectRatio != 1.33 || v2.Parts[0].Size != 3000000000 {
		t.Errorf("numeric strings: %+v", v2)
	}
	m2 := ms[1]
	if m2.RatingKey != "102" || m2.Year != 2001 || m2.AirDate != "" || m2.DurationMS != 0 ||
		m2.Media[0].VideoResolution != "480" || len(m2.Media[0].Parts) != 2 {
		t.Errorf("second movie = %+v", m2)
	}

	eps, _, err := collect(t, newClient(t, serveFile(t, "episodes_page.json").URL), "2", Episode)
	if err != nil || len(eps) != 2 {
		t.Fatalf("episodes: %v %v", eps, err)
	}
	if e := eps[0]; e.GrandparentTitle != "Example Show" || e.ParentTitle != "Season 1" || *e.Index != 1 || e.Genres != nil {
		t.Errorf("episode = %+v", e)
	}
	if *eps[1].ParentIndex != 0 {
		t.Errorf("season 0 = %v", *eps[1].ParentIndex)
	}

	secs, err := newClient(t, serveFile(t, "sections.json").URL).Sections(context.Background())
	if err != nil || len(secs) != 2 || secs[0].Locations[0].ID != 10 || secs[1].ScannedAt.Unix() != 1700000000 {
		t.Errorf("sections = %+v %v", secs, err)
	}
	// an episodes page served for a movie request is rejected
	if _, _, err := collect(t, newClient(t, serveFile(t, "episodes_page.json").URL), "2", Movie); !errors.Is(err, ErrBadResponse) {
		t.Errorf("kind mismatch err = %v", err)
	}
}

func TestGenreMembership(t *testing.T) {
	s := plextest.New(t)
	s.Add("1",
		plextest.Item{RatingKey: "1", Type: "movie", Title: "a", Genres: []string{"Comedy", "Drama", "Family"}},
		plextest.Item{RatingKey: "2", Type: "movie", Title: "b", Genres: []string{"Drama"}},
		plextest.Item{RatingKey: "3", Type: "movie", Title: "c"},
		plextest.Item{RatingKey: "4", Type: "show", Title: "d", Genres: []string{"Western"}},
	)
	c := newClient(t, s.URL, WithPageSize(1))
	tags, err := c.Genres(context.Background(), "1", Movie)
	if err != nil || len(tags) != 3 {
		t.Fatalf("Genres = %v, %v", tags, err)
	}
	full := map[string][]string{}
	for _, g := range tags {
		if _, err := c.ItemsWithGenre(context.Background(), "1", Movie, g.Key, func(it Item) error {
			full[it.RatingKey] = append(full[it.RatingKey], g.Title)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(full["1"], []string{"Comedy", "Drama", "Family"}) || !slices.Equal(full["2"], []string{"Drama"}) || full["3"] != nil {
		t.Errorf("membership = %v", full)
	}
	if _, err := c.ItemsWithGenre(context.Background(), "1", Movie, "1&type=4", func(Item) error { return nil }); err == nil {
		t.Error("bad genre key accepted")
	}
}
