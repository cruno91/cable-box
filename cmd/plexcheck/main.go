// Command plexcheck scans Plex libraries through internal/plex, maps every
// part path with internal/pathmap and reports, as JSON on stdout, what
// doesn't resolve. It only issues Plex GET requests; with -stat it also stats
// mapped files. It writes nothing.
//
//	plexcheck -url http://plex:32400 -token-file /path/to/token \
//	  -map 'windows:X:\=/mnt/nas-media' [-sections 1,2] [-stat] [-details 20]
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cruno91/cablebox/internal/pathmap"
	"github.com/cruno91/cablebox/internal/plex"
)

const sourceID = "plex"

type mapFlags []pathmap.Mapping

func (m *mapFlags) String() string { return fmt.Sprint(len(*m)) }

func (m *mapFlags) Set(v string) error {
	style, rest, ok := strings.Cut(v, ":")
	pre, tgt, ok2 := strings.Cut(rest, "=")
	if !ok || !ok2 || (style != "posix" && style != "windows") {
		return errors.New(`want "posix:<plex prefix>=<pi root>" or "windows:<plex prefix>=<pi root>"`)
	}
	*m = append(*m, pathmap.Mapping{ID: "m" + strconv.Itoa(len(*m)+1), SourceID: sourceID,
		Style: pathmap.Style(style), SourcePrefix: pre, TargetRoot: tgt, Enabled: true})
	return nil
}

type report struct {
	Version  string          `json:"server_version"`
	Mappings []string        `json:"mappings"`
	Sections []sectionReport `json:"sections"`
	Seconds  float64         `json:"seconds"`
}

type sectionReport struct {
	Key       string                `json:"key"`
	Type      string                `json:"type"`
	Title     string                `json:"title"`
	Locations []locationReport      `json:"locations"`
	Scans     map[string]scanReport `json:"scans"`
	Items     int                   `json:"playable_items"`
	Versions  map[string]int        `json:"items_by_version_count"`
	Multipart int                   `json:"items_with_multipart_version"`
	NoMedia   int                   `json:"items_without_media"`
	Orphans   int                   `json:"episodes_missing_parent,omitempty"`
	Parts     int                   `json:"parts"`
	Unmapped  sample                `json:"unmapped_parts"`
	Stat      *statReport           `json:"stat,omitempty"`
	Genres    *genreReport          `json:"genres,omitempty"`
	Details   *detailReport         `json:"details,omitempty"`
}

type genreReport struct {
	Tags         int     `json:"tags"`
	Memberships  int     `json:"memberships"`
	Requests     int     `json:"requests"`
	MoreThanList int     `json:"items_with_more_genres_than_list"`
	Untagged     int     `json:"items_without_genres"`
	Seconds      float64 `json:"seconds"`
	// detail records compared with genre membership (-details)
	DetailSame int `json:"detail_same,omitempty"`
	DetailDiff int `json:"detail_diff,omitempty"`
}

type locationReport struct {
	Path   string `json:"path"`
	Target string `json:"target,omitempty"`
	Error  string `json:"error,omitempty"`
}

type scanReport struct {
	plex.ScanStats
	Complete bool    `json:"complete"`
	Error    string  `json:"error,omitempty"`
	Seconds  float64 `json:"seconds"`
}

type sample struct {
	Count   int      `json:"count"`
	Samples []string `json:"samples,omitempty"`
}

func (s *sample) add(v string, max int) {
	s.Count++
	if len(s.Samples) < max {
		s.Samples = append(s.Samples, v)
	}
}

type statReport struct {
	OK         int     `json:"regular_files"`
	Missing    sample  `json:"missing"`
	NotRegular sample  `json:"not_regular"`
	Errors     sample  `json:"errors"`
	Seconds    float64 `json:"seconds"`
}

type detailReport struct {
	Fetched            int     `json:"fetched"`
	MoreGenresInDetail int     `json:"more_genres_in_detail"`
	WallMSPerItem      float64 `json:"wall_ms_per_item"`
}

func main() {
	var maps mapFlags
	baseURL := flag.String("url", "", "Plex base URL, http(s)://host:port")
	tokenFile := flag.String("token-file", "", `token file ("X-Plex-Token: ..." or bare token)`)
	sections := flag.String("sections", "", "comma-separated section keys (default: all movie and show sections)")
	doStat := flag.Bool("stat", false, "stat every mapped part path")
	genres := flag.Bool("genres", true, "list each genre's members for complete top-level genres")
	details := flag.Int("details", 0, "fetch detail records for the first N top-level items, to time them and compare genres with -genres")
	samples := flag.Int("samples", 5, "example paths per problem")
	timeout := flag.Duration("timeout", 30*time.Minute, "overall deadline")
	flag.Var(&maps, "map", `path mapping "style:<plex prefix>=<pi root>", repeatable`)
	flag.Parse()
	if *baseURL == "" || *tokenFile == "" {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(*baseURL, *tokenFile, *sections, maps, *doStat, *genres, *details, *samples, *timeout); err != nil {
		fmt.Fprintln(os.Stderr, "plexcheck:", err)
		os.Exit(1)
	}
}

func run(baseURL, tokenFile, sectionList string, maps []pathmap.Mapping, doStat, genres bool, details, nSamples int, timeout time.Duration) error {
	t0 := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	tok, err := plex.LoadTokenFile(tokenFile)
	if err != nil {
		return err
	}
	c, err := plex.New(baseURL, tok)
	if err != nil {
		return err
	}
	mp, err := pathmap.New(maps)
	if err != nil {
		return err
	}
	id, err := c.Identity(ctx)
	if err != nil {
		return err
	}
	secs, err := c.Sections(ctx)
	if err != nil {
		return err
	}
	want := map[string]bool{}
	for k := range strings.SplitSeq(sectionList, ",") {
		if k = strings.TrimSpace(k); k != "" {
			want[k] = true
		}
	}
	rep := report{Version: id.Version}
	for _, m := range maps {
		rep.Mappings = append(rep.Mappings, fmt.Sprintf("%s:%s=%s", m.Style, m.SourcePrefix, m.TargetRoot))
	}
	for _, s := range secs {
		if s.Type != "movie" && s.Type != "show" || len(want) > 0 && !want[s.Key] {
			continue
		}
		delete(want, s.Key)
		sr, err := checkSection(ctx, c, mp, s, doStat, genres, details, nSamples)
		if err != nil {
			return err
		}
		rep.Sections = append(rep.Sections, sr)
	}
	if len(want) > 0 {
		return fmt.Errorf("unknown or unsupported sections: %v", slices.Sorted(func(yield func(string) bool) {
			for k := range want {
				if !yield(k) {
					return
				}
			}
		}))
	}
	rep.Seconds = since(t0)
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(rep)
}

func since(t time.Time) float64 { return float64(time.Since(t).Milliseconds()) / 1000 }

func checkSection(ctx context.Context, c *plex.Client, mp *pathmap.Mapper, s plex.Section, doStat, genres bool, details, nSamples int) (sectionReport, error) {
	sr := sectionReport{Key: s.Key, Type: s.Type, Title: s.Title, Scans: map[string]scanReport{}, Versions: map[string]int{}}
	for _, l := range s.Locations {
		lr := locationReport{Path: l.Path}
		if r, err := mp.Map(sourceID, l.Path); err != nil {
			lr.Error = err.Error()
		} else {
			lr.Target = r.Path
		}
		sr.Locations = append(sr.Locations, lr)
	}
	kinds := []plex.Kind{plex.Movie}
	if s.Type == "show" {
		kinds = []plex.Kind{plex.Show, plex.Season, plex.Episode}
	}
	parents := map[string]bool{}
	var top []string
	var playable []plex.Item
	var topGenres = map[string]int{}
	for _, k := range kinds {
		t := time.Now()
		st, err := c.Items(ctx, s.Key, k, func(it plex.Item) error {
			switch k {
			case plex.Show, plex.Season:
				parents[it.RatingKey] = true
			}
			if k == plex.Movie || k == plex.Show {
				top = append(top, it.RatingKey)
				topGenres[it.RatingKey] = len(it.Genres)
			}
			if k == plex.Movie || k == plex.Episode {
				playable = append(playable, it)
			}
			return nil
		})
		scan := scanReport{ScanStats: st, Complete: err == nil, Seconds: since(t)}
		if err != nil {
			if !errors.Is(err, plex.ErrIncomplete) {
				return sr, err
			}
			scan.Error = err.Error()
		}
		sr.Scans[k.String()] = scan
	}
	var mapped []string
	for _, it := range playable {
		if it.Kind == plex.Episode && (!parents[it.ParentRatingKey] || !parents[it.GrandparentRatingKey]) {
			sr.Orphans++
		}
		sr.Items++
		sr.Versions[strconv.Itoa(len(it.Media))]++
		if len(it.Media) == 0 {
			sr.NoMedia++
		}
		multi := false
		for _, m := range it.Media {
			multi = multi || len(m.Parts) > 1
			for _, p := range m.Parts {
				sr.Parts++
				r, err := mp.Map(sourceID, p.File)
				if err != nil {
					sr.Unmapped.add(p.File, nSamples)
					continue
				}
				mapped = append(mapped, r.Path)
			}
		}
		if multi {
			sr.Multipart++
		}
	}
	if doStat {
		sr.Stat = statAll(mapped, nSamples)
	}
	var full map[string][]string
	if genres {
		topKind := kinds[0]
		t := time.Now()
		gr := &genreReport{}
		tags, err := c.Genres(ctx, s.Key, topKind)
		if err != nil {
			return sr, err
		}
		gr.Tags, gr.Requests = len(tags), 1
		full = map[string][]string{}
		for _, g := range tags {
			st, err := c.ItemsWithGenre(ctx, s.Key, topKind, g.Key, func(it plex.Item) error {
				full[it.RatingKey] = append(full[it.RatingKey], g.Title)
				return nil
			})
			if err != nil {
				return sr, err
			}
			gr.Requests += st.Pages
			gr.Memberships += st.Unique
		}
		for _, k := range top {
			n := len(full[k])
			if n > topGenres[k] {
				gr.MoreThanList++
			}
			if n == 0 {
				gr.Untagged++
			}
		}
		gr.Seconds = since(t)
		sr.Genres = gr
	}
	if details > 0 && len(top) > 0 {
		keys := top[:min(details, len(top))]
		dr := &detailReport{}
		t := time.Now()
		var mu sync.Mutex
		err := c.Details(ctx, keys, func(it plex.Item) error {
			mu.Lock()
			defer mu.Unlock()
			dr.Fetched++
			if len(it.Genres) > topGenres[it.RatingKey] {
				dr.MoreGenresInDetail++
			}
			if full != nil {
				if slices.Equal(slices.Sorted(slices.Values(it.Genres)), slices.Sorted(slices.Values(full[it.RatingKey]))) {
					sr.Genres.DetailSame++
				} else {
					sr.Genres.DetailDiff++
				}
			}
			return nil
		})
		if err != nil {
			return sr, err
		}
		dr.WallMSPerItem = float64(time.Since(t).Milliseconds()) / float64(dr.Fetched)
		sr.Details = dr
	}
	return sr, nil
}

func statAll(paths []string, nSamples int) *statReport {
	t := time.Now()
	r := &statReport{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	jobs := make(chan string)
	for range 8 {
		wg.Go(func() {
			for p := range jobs {
				fi, err := os.Stat(p)
				mu.Lock()
				switch {
				case errors.Is(err, fs.ErrNotExist):
					r.Missing.add(p, nSamples)
				case err != nil:
					r.Errors.add(p+": "+err.Error(), nSamples)
				case !fi.Mode().IsRegular():
					r.NotRegular.add(p, nSamples)
				default:
					r.OK++
				}
				mu.Unlock()
			}
		})
	}
	for _, p := range paths {
		jobs <- p
	}
	close(jobs)
	wg.Wait()
	r.Seconds = since(t)
	return r
}
