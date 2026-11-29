// Package plextest is a fixture Plex Media Server for tests. It renders the
// PMS JSON shape observed on PMS 1.43 (key names, totalSize paging, tag-list
// truncation in list responses, XML when Accept isn't JSON, 401 without a
// token) from synthetic data, independently of the plex package's decoder.
package plextest

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Token is the fixture server's accepted token. It is not a real credential.
const Token = "fixture-token-not-a-secret"

type Section struct {
	Key       string
	Type      string // "movie" or "show"
	Title     string
	Locations []string
}

type Item struct {
	RatingKey            string
	Type                 string // movie, show, season, episode
	Title                string
	Year                 int
	AirDate              string
	GUID                 string
	ExternalGUIDs        []string
	Genres               []string
	ParentRatingKey      string
	GrandparentRatingKey string
	Index, ParentIndex   *int
	DurationMS           int64
	Media                []Media
}

type Media struct {
	ID         int64
	Container  string
	VideoCodec string
	AudioCodec string
	Resolution string
	Width      int
	Height     int
	Parts      []Part
}

type Part struct {
	ID         int64
	File       string
	Size       int64
	DurationMS int64
}

// Request is one request the server received.
type Request struct {
	Method     string
	Path       string
	Query      string
	TokenInURL bool
}

type Server struct {
	URL string

	srv        *httptest.Server
	mu         sync.Mutex
	sections   []Section
	items      map[string][]Item
	machineID  string
	listTagCap int
	omitTotal  bool
	fault      func(r *http.Request) int
	beforePage func(section string, start int)
	reqs       []Request
}

// New starts a server that is closed when the test ends.
func New(t testing.TB) *Server {
	s := &Server{items: map[string][]Item{}, machineID: "fixture-machine", listTagCap: 2}
	s.srv = httptest.NewServer(http.HandlerFunc(s.handle))
	s.URL = s.srv.URL
	t.Cleanup(s.srv.Close)
	return s
}

func (s *Server) AddSection(sec Section) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sections = append(s.sections, sec)
}

// RemoveSection deletes a section and its items.
func (s *Server) RemoveSection(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sections = slices.DeleteFunc(s.sections, func(sec Section) bool { return sec.Key == key })
	delete(s.items, key)
}

// Add appends items to a section, in server order.
func (s *Server) Add(section string, items ...Item) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items[section] = append(s.items[section], items...)
}

// Remove deletes an item from a section.
func (s *Server) Remove(section, ratingKey string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.items[section]
	for i, it := range l {
		if it.RatingKey == ratingKey {
			s.items[section] = append(l[:i:i], l[i+1:]...)
			return
		}
	}
}

// SetMachineIdentifier changes the identity's machineIdentifier (default
// "fixture-machine").
func (s *Server) SetMachineIdentifier(id string) { s.mu.Lock(); s.machineID = id; s.mu.Unlock() }

// SetListTagCap truncates genre lists in /all responses (default 2, as PMS
// 1.43 does). 0 disables truncation.
func (s *Server) SetListTagCap(n int) { s.mu.Lock(); s.listTagCap = n; s.mu.Unlock() }

// SetOmitTotalSize drops totalSize from /all responses.
func (s *Server) SetOmitTotalSize(v bool) { s.mu.Lock(); s.omitTotal = v; s.mu.Unlock() }

// SetFault installs a hook called for every request; a non-zero return is
// sent as that HTTP status.
func (s *Server) SetFault(f func(r *http.Request) int) { s.mu.Lock(); s.fault = f; s.mu.Unlock() }

// SetBeforePage installs a hook run before each /all page is built. It runs
// without the server lock held, so it may call Add or Remove.
func (s *Server) SetBeforePage(f func(section string, start int)) {
	s.mu.Lock()
	s.beforePage = f
	s.mu.Unlock()
}

// Requests returns every request received so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.reqs...)
}

var typeIDs = map[string]string{"1": "movie", "2": "show", "3": "season", "4": "episode"}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.reqs = append(s.reqs, Request{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery,
		TokenInURL: r.URL.Query().Has("X-Plex-Token")})
	fault, before := s.fault, s.beforePage
	s.mu.Unlock()

	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("X-Plex-Token") != Token {
		http.Error(w, "<html><body>401 Unauthorized</body></html>", http.StatusUnauthorized)
		return
	}
	if fault != nil {
		if code := fault(r); code != 0 {
			http.Error(w, "fault", code)
			return
		}
	}
	if !strings.Contains(r.Header.Get("Accept"), "application/json") {
		w.Header().Set("Content-Type", "text/xml;charset=utf-8")
		w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><MediaContainer size="0"/>`))
		return
	}

	p := r.URL.Path
	switch {
	case p == "/identity":
		s.mu.Lock()
		id := s.machineID
		s.mu.Unlock()
		s.json(w, map[string]any{"size": 0, "apiVersion": "1.2.3", "claimed": true,
			"machineIdentifier": id, "version": "1.43.5.0-fixture"}, nil)
	case p == "/library/sections":
		s.mu.Lock()
		dirs := []map[string]any{}
		for _, sec := range s.sections {
			locs := []map[string]any{}
			for i, l := range sec.Locations {
				locs = append(locs, map[string]any{"id": i + 1, "path": l})
			}
			dirs = append(dirs, map[string]any{"key": sec.Key, "type": sec.Type, "title": sec.Title,
				"agent": "fixture", "scanner": "fixture", "uuid": "uuid-" + sec.Key, "scannedAt": 1700000000,
				"Location": locs})
		}
		s.mu.Unlock()
		s.json(w, map[string]any{"size": len(dirs), "Directory": dirs}, nil)
	case strings.HasPrefix(p, "/library/sections/") && strings.HasSuffix(p, "/genre"):
		key := strings.TrimSuffix(strings.TrimPrefix(p, "/library/sections/"), "/genre")
		typ, ok := typeIDs[r.URL.Query().Get("type")]
		if !ok {
			http.Error(w, "type required", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		ids := genreIDs(s.items[key])
		used := map[string]bool{}
		for _, it := range s.items[key] {
			if it.Type == typ {
				for _, g := range it.Genres {
					used[g] = true
				}
			}
		}
		s.mu.Unlock()
		dirs := []map[string]any{}
		for _, g := range slices.Sorted(maps.Keys(used)) {
			dirs = append(dirs, map[string]any{"key": ids[g], "title": g, "fastKey": "/library/sections/" + key + "/all?genre=" + ids[g]})
		}
		s.json(w, map[string]any{"size": len(dirs), "Directory": dirs}, nil)
	case strings.HasPrefix(p, "/library/sections/") && strings.HasSuffix(p, "/all"):
		key := strings.TrimSuffix(strings.TrimPrefix(p, "/library/sections/"), "/all")
		q := r.URL.Query()
		typ, ok := typeIDs[q.Get("type")]
		if !ok {
			http.Error(w, "type required", http.StatusBadRequest)
			return
		}
		start := pageParam(r, "X-Plex-Container-Start", 0)
		size := pageParam(r, "X-Plex-Container-Size", 1<<30)
		if before != nil {
			before(key, start)
		}
		s.mu.Lock()
		var all []Item
		genre := q.Get("genre")
		ids := genreIDs(s.items[key])
		for _, it := range s.items[key] {
			if it.Type == typ && (genre == "" || slices.ContainsFunc(it.Genres, func(g string) bool { return ids[g] == genre })) {
				all = append(all, it)
			}
		}
		md := []map[string]any{}
		for i := start; i < len(all) && i < start+size; i++ {
			md = append(md, render(all[i], s.listTagCap))
		}
		mc := map[string]any{"size": len(md), "offset": start, "librarySectionID": key, "Metadata": md}
		hdr := map[string]string{"X-Plex-Container-Start": strconv.Itoa(start)}
		if !s.omitTotal {
			mc["totalSize"] = len(all)
			hdr["X-Plex-Container-Total-Size"] = strconv.Itoa(len(all))
		}
		s.mu.Unlock()
		s.json(w, mc, hdr)
	case strings.HasPrefix(p, "/library/metadata/"):
		rk := strings.TrimPrefix(p, "/library/metadata/")
		s.mu.Lock()
		var found *Item
		for _, l := range s.items {
			for i := range l {
				if l[i].RatingKey == rk {
					found = &l[i]
				}
			}
		}
		var md map[string]any
		if found != nil {
			md = render(*found, 0)
		}
		s.mu.Unlock()
		if md == nil {
			http.NotFound(w, r)
			return
		}
		s.json(w, map[string]any{"size": 1, "Metadata": []map[string]any{md}}, nil)
	default:
		http.NotFound(w, r)
	}
}

// genreIDs assigns stable numeric keys to a section's genre titles.
func genreIDs(items []Item) map[string]string {
	set := map[string]bool{}
	for _, it := range items {
		for _, g := range it.Genres {
			set[g] = true
		}
	}
	ids := map[string]string{}
	for i, g := range slices.Sorted(maps.Keys(set)) {
		ids[g] = strconv.Itoa(1000 + i)
	}
	return ids
}

func pageParam(r *http.Request, name string, def int) int {
	v := r.URL.Query().Get(name)
	if v == "" {
		v = r.Header.Get(name)
	}
	if n, err := strconv.Atoi(v); err == nil && n >= 0 {
		return n
	}
	return def
}

func (s *Server) json(w http.ResponseWriter, mc map[string]any, hdr map[string]string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Plex-Protocol", "1.0")
	for k, v := range hdr {
		w.Header().Set(k, v)
	}
	json.NewEncoder(w).Encode(map[string]any{"MediaContainer": mc})
}

// render builds a PMS-shaped metadata object. tagCap > 0 truncates genres.
func render(it Item, tagCap int) map[string]any {
	m := map[string]any{
		"ratingKey": it.RatingKey, "key": "/library/metadata/" + it.RatingKey, "type": it.Type,
		"title": it.Title, "summary": "Synthetic fixture item.", "addedAt": 1700000000, "updatedAt": 1700000500,
		// fields the client ignores, present so decoding is tested against them
		"thumb": "/library/metadata/" + it.RatingKey + "/thumb/1", "UltraBlurColors": map[string]any{"topLeft": "000000"},
		"Image": []map[string]any{{"alt": it.Title, "type": "coverPoster"}},
	}
	if it.GUID != "" {
		m["guid"] = it.GUID
	}
	if it.Year != 0 {
		m["year"] = it.Year
	}
	if it.AirDate != "" {
		m["originallyAvailableAt"] = it.AirDate
	}
	if it.DurationMS != 0 {
		m["duration"] = it.DurationMS
	}
	if it.ParentRatingKey != "" {
		m["parentRatingKey"] = it.ParentRatingKey
	}
	if it.GrandparentRatingKey != "" {
		m["grandparentRatingKey"] = it.GrandparentRatingKey
	}
	if it.Index != nil {
		m["index"] = *it.Index
	}
	if it.ParentIndex != nil {
		m["parentIndex"] = *it.ParentIndex
	}
	if len(it.ExternalGUIDs) > 0 {
		g := []map[string]any{}
		for _, id := range it.ExternalGUIDs {
			g = append(g, map[string]any{"id": id})
		}
		m["Guid"] = g
	}
	genres := it.Genres
	if tagCap > 0 && len(genres) > tagCap {
		genres = genres[:tagCap]
	}
	if len(genres) > 0 {
		g := []map[string]any{}
		for _, t := range genres {
			g = append(g, map[string]any{"tag": t})
		}
		m["Genre"] = g
	}
	if len(it.Media) > 0 {
		ms := []map[string]any{}
		for _, md := range it.Media {
			ps := []map[string]any{}
			for _, p := range md.Parts {
				ps = append(ps, map[string]any{"id": p.ID, "key": "/library/parts/" + strconv.FormatInt(p.ID, 10) + "/1/file",
					"file": p.File, "size": p.Size, "duration": p.DurationMS, "container": md.Container})
			}
			ms = append(ms, map[string]any{"id": md.ID, "container": md.Container, "videoCodec": md.VideoCodec,
				"audioCodec": md.AudioCodec, "videoResolution": md.Resolution, "width": md.Width, "height": md.Height,
				"duration": it.DurationMS, "Part": ps})
		}
		m["Media"] = ms
	}
	return m
}

// Ptr returns a pointer to v, for Index and ParentIndex.
func Ptr(v int) *int { return &v }
