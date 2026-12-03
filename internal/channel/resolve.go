package channel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/cruno91/cablebox/internal/catalog"
)

// Resolution is a definition resolved against the catalog. With no Errors it
// is deployable: every used pool has members and every block has members that
// fit it.
type Resolution struct {
	Key    string `json:"key"`
	Name   string `json:"name"`
	Number int    `json:"number"`
	// Digest covers the pinned definition, the policy and every pool's
	// members (item, version, part). The same definition and catalog give the
	// same digest.
	Digest     string                 `json:"digest"`
	Definition *Definition            `json:"definition"` // with GUIDs pinned on title refs
	Errors     Problems               `json:"errors"`
	Warnings   Problems               `json:"warnings"`
	Pools      map[string]*PoolResult `json:"pools"`
	Blocks     []BlockReport          `json:"blocks"`
}

// PoolResult is one pool's resolution.
type PoolResult struct {
	Refs    []RefResult `json:"refs"`
	Members []Member    `json:"members"`
	// Titles counts members per show (or movie), by title.
	Titles []TitleCount `json:"titles"`
	// NotSelectable counts items with no eligible version, by reason.
	NotSelectable map[catalog.Exclusion]int `json:"not_selectable,omitempty"`
	// Filtered counts items dropped by require, by field.
	Filtered     map[string]int `json:"filtered,omitempty"`
	AiredUnknown int            `json:"aired_unknown,omitempty"` // members without an air year
}

// RefResult is how one include or exclude ref resolved.
type RefResult struct {
	Path       string         `json:"path"`
	Ref        Ref            `json:"ref"`
	Item       *RefItem       `json:"item,omitempty"`
	Candidates []RefItem      `json:"candidates,omitempty"` // when ambiguous or not found
	Problem    string         `json:"problem,omitempty"`
	items      []catalog.Item // matched catalog items (one when resolved)
}

// RefItem is a catalog item a ref matched or could match.
type RefItem struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Title    string `json:"title"`
	Year     int    `json:"year,omitempty"`
	GUID     string `json:"guid,omitempty"`
	Library  string `json:"library,omitempty"`
	Episodes int    `json:"episodes,omitempty"`
}

// Member is one pool member with its chosen file.
type Member struct {
	ItemID     string `json:"item_id"`
	SourceID   string `json:"source_id"`
	Kind       string `json:"kind"`
	Title      string `json:"title"`
	Show       string `json:"show,omitempty"`
	Season     *int   `json:"season,omitempty"`
	Episode    *int   `json:"episode,omitempty"`
	AirDate    string `json:"air_date,omitempty"`
	DurationMS int64  `json:"duration_ms"`
	VersionID  string `json:"version_id"`
	PartID     string `json:"part_id"`
	File       string `json:"file"` // as the Plex host sees it
}

// TitleCount is a show's or movie's member count.
type TitleCount struct {
	Title   string `json:"title"`
	Members int    `json:"members"`
}

// BlockReport is one block's fit: members no longer than the block.
type BlockReport struct {
	Season  string `json:"season,omitempty"`
	Dates   string `json:"dates,omitempty"`
	Day     string `json:"day"`
	Start   string `json:"start"`
	End     string `json:"end"`
	Pool    string `json:"pool,omitempty"`
	OffAir  bool   `json:"off_air,omitempty"`
	Members int    `json:"members"`
	Fit     int    `json:"fit"`
}

// Resolver resolves definitions against a catalog. It is not safe for
// concurrent use.
type Resolver struct {
	Store  *catalog.Store
	Policy catalog.Policy

	titles *catalog.TitleIndex // loaded once per Resolve
}

// ErrInvalid wraps validation problems returned by Resolve.
var ErrInvalid = errors.New("channel: invalid definition")

// Resolve validates d and resolves it. Validation problems are returned as an
// error wrapping ErrInvalid and Problems; resolution problems are reported in
// the Resolution. d is not modified.
func (r *Resolver) Resolve(ctx context.Context, d *Definition) (*Resolution, error) {
	if err := d.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	pinned, err := clone(d)
	if err != nil {
		return nil, err
	}
	r.titles = nil
	defer func() { r.titles = nil }()
	res := &Resolution{Key: d.Key, Name: d.Name, Number: d.Number, Definition: pinned,
		Errors: Problems{}, Warnings: Problems{}, Pools: map[string]*PoolResult{}}
	for _, name := range sortedKeys(pinned.Pools) {
		pr, err := r.resolvePool(ctx, pinned, name, res)
		if err != nil {
			return nil, err
		}
		res.Pools[name] = pr
	}
	for _, b := range pinned.Schedule() {
		br := BlockReport{Season: b.Season, Dates: b.Dates, Day: b.Day, Start: b.Start(), End: b.End(), Pool: b.Pool, OffAir: b.OffAir}
		if !b.OffAir {
			ms := res.Pools[b.Pool].Members
			br.Members = len(ms)
			limit := int64(b.Minutes()) * 60_000
			for _, m := range ms {
				if m.DurationMS > 0 && m.DurationMS <= limit {
					br.Fit++
				}
			}
			path := fmt.Sprintf("days.%s %s–%s (%s)", b.Day, br.Start, br.End, b.Pool)
			if b.Season != "" {
				path = "season " + b.Season + " " + path
			}
			switch {
			case br.Members == 0:
				// reported on the pool
			case br.Fit == 0:
				res.Errors = append(res.Errors, Problem{path, fmt.Sprintf("none of %d members fits %d minutes", br.Members, b.Minutes())})
			case br.Fit < br.Members:
				res.Warnings = append(res.Warnings, Problem{path, fmt.Sprintf("%d of %d members run longer than %d minutes and won't air here", br.Members-br.Fit, br.Members, b.Minutes())})
			}
		}
		res.Blocks = append(res.Blocks, br)
	}
	res.Digest, err = digest(pinned, r.Policy, res.Pools)
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (r *Resolver) resolvePool(ctx context.Context, d *Definition, name string, res *Resolution) (*PoolResult, error) {
	p := d.Pools[name]
	path := "pools." + name
	pr := &PoolResult{Refs: []RefResult{}, Members: []Member{}, Titles: []TitleCount{}}
	errorf := func(path, f string, a ...any) { res.Errors = append(res.Errors, Problem{path, fmt.Sprintf(f, a...)}) }
	warnf := func(path, f string, a ...any) {
		res.Warnings = append(res.Warnings, Problem{path, fmt.Sprintf(f, a...)})
	}

	resolveRefs := func(refs []Ref, field string) ([]string, error) {
		var ids []string
		for i := range refs {
			rr, err := r.resolveRef(ctx, refs[i])
			if err != nil {
				return nil, err
			}
			rr.Path = fmt.Sprintf("%s.%s[%d]", path, field, i)
			switch {
			case rr.Problem != "":
				errorf(rr.Path, "%s: %s", refs[i], rr.Problem)
			case !rr.items[0].Available:
				warnf(rr.Path, "%s is unavailable in the catalog", refs[i])
			default:
				ids = append(ids, rr.items[0].ID)
				if refs[i].GUID != "" && refs[i].Title != "" &&
					catalog.NormalizeTitle(refs[i].Title) != catalog.NormalizeTitle(rr.Item.Title) {
					warnf(rr.Path, "label %q differs from the catalog title %q", refs[i].Title, rr.Item.Title)
				}
				if refs[i].GUID == "" && rr.Item.GUID != "" {
					refs[i].GUID = rr.Item.GUID // pin
				}
			}
			pr.Refs = append(pr.Refs, rr)
		}
		return ids, nil
	}
	incIDs, err := resolveRefs(p.Include, "include")
	if err != nil {
		return nil, err
	}
	excIDs, err := resolveRefs(p.Exclude, "exclude")
	if err != nil {
		return nil, err
	}

	cands := map[string]catalog.Playable{}
	if len(incIDs) > 0 {
		ps, err := r.Store.Playables(ctx, catalog.PlayableFilter{Under: incIDs})
		if err != nil {
			return nil, err
		}
		for _, x := range ps {
			cands[x.ID] = x
		}
	}
	if m := p.Match; m != nil {
		f := catalog.PlayableFilter{Genres: m.Genres}
		if m.Years != nil {
			f.Years = [2]int{m.Years.From, m.Years.To}
		}
		ps, err := r.Store.Playables(ctx, f)
		if err != nil {
			return nil, err
		}
		for _, x := range ps {
			cands[x.ID] = x
		}
	}
	if len(excIDs) > 0 {
		ps, err := r.Store.Playables(ctx, catalog.PlayableFilter{Under: excIDs})
		if err != nil {
			return nil, err
		}
		for _, x := range ps {
			delete(cands, x.ID)
		}
	}

	req := d.Effective(p)
	kindsOK := req.Kinds
	if len(kindsOK) == 0 {
		kindsOK = kinds
	}
	var words []string
	for _, t := range req.Titles {
		w := catalog.NormalizeTitle(t)
		words = append(words, " "+w+" ", " "+w+"s ")
	}
	filtered := map[string]int{}
	var keep []catalog.Playable
	for _, id := range slices.Sorted(maps.Keys(cands)) {
		x := cands[id]
		switch {
		case !slices.Contains(kindsOK, x.Kind):
			filtered["kinds"]++
		case req.Premiered != nil && x.ProductionYear() != 0 && !req.Premiered.Contains(x.ProductionYear()):
			filtered["premiered"]++
		case req.Aired != nil && x.AiredYear() != 0 && !req.Aired.Contains(x.AiredYear()):
			filtered["aired"]++
		case len(words) > 0 && !slices.ContainsFunc(words, func(w string) bool {
			return strings.Contains(" "+catalog.NormalizeTitle(x.Title)+" ", w)
		}):
			filtered["titles"]++
		case req.Minutes != nil && (x.DurationMS == 0 || !req.Minutes.Contains(int((x.DurationMS+30_000)/60_000))):
			filtered["minutes"]++
		default:
			keep = append(keep, x)
		}
	}
	if len(filtered) > 0 {
		pr.Filtered = filtered
	}

	ids := make([]string, len(keep))
	for i, x := range keep {
		ids[i] = x.ID
	}
	versions := map[string][]catalog.Version{}
	if len(ids) > 0 {
		if versions, err = r.Store.VersionsByItem(ctx, ids); err != nil {
			return nil, err
		}
	}
	notSel := map[catalog.Exclusion]int{}
	titles := map[string]int{}
	for _, x := range keep {
		sel := catalog.Select(versions[x.ID], r.Policy)
		if sel.Excluded != "" {
			notSel[sel.Excluded]++
			continue
		}
		if req.Aired != nil && x.AiredYear() == 0 {
			pr.AiredUnknown++
		}
		dur := x.DurationMS
		if dur == 0 {
			dur = sel.Part.DurationMS
		}
		pr.Members = append(pr.Members, Member{ItemID: x.ID, SourceID: x.SourceID, Kind: x.Kind, Title: x.Title, Show: x.ShowTitle,
			Season: x.Season, Episode: x.Episode, AirDate: x.AirDate, DurationMS: dur,
			VersionID: sel.Version.ID, PartID: sel.Part.ID, File: sel.Part.File})
		t := x.ShowTitle
		if t == "" {
			t = x.Title
		}
		titles[t]++
	}
	if len(notSel) > 0 {
		pr.NotSelectable = notSel
	}
	for _, t := range slices.Sorted(maps.Keys(titles)) {
		pr.Titles = append(pr.Titles, TitleCount{t, titles[t]})
	}
	if len(pr.Members) == 0 {
		errorf(path, "no members")
	}
	if pr.AiredUnknown > 0 {
		warnf(path, "%d members have no air year, so require.aired couldn't check them", pr.AiredUnknown)
	}
	return pr, nil
}

func (r *Resolver) resolveRef(ctx context.Context, ref Ref) (RefResult, error) {
	rr := RefResult{Ref: ref}
	var items []catalog.Item
	if ref.GUID != "" {
		all, err := r.Store.ItemsByGUID(ctx, ref.GUID)
		if err != nil {
			return rr, err
		}
		for _, it := range all {
			if (ref.Kind == "" && it.Kind != "season") || it.Kind == ref.Kind {
				items = append(items, it)
			}
		}
		for _, it := range items {
			rr.Candidates = append(rr.Candidates, refItem(it, "", 0))
		}
	} else {
		if r.titles == nil {
			var err error
			if r.titles, err = r.Store.Titles(ctx); err != nil {
				return rr, err
			}
		}
		tr, err := r.titles.Search(catalog.TitleQuery{Title: ref.Title, Kind: ref.Kind, Year: ref.Year})
		if err != nil {
			return rr, err
		}
		for _, m := range tr.Matches {
			items = append(items, m.Item)
			rr.Candidates = append(rr.Candidates, refItem(m.Item, m.Library, m.Episodes))
		}
		if len(items) == 0 {
			for _, m := range tr.Suggestions {
				rr.Candidates = append(rr.Candidates, refItem(m.Item, m.Library, m.Episodes))
			}
		}
	}
	switch len(items) {
	case 0:
		rr.Problem = "not in the catalog"
		return rr, nil
	case 1:
	default:
		rr.Problem = fmt.Sprintf("ambiguous: %d matches; add year, kind or guid", len(items))
		return rr, nil
	}
	it := items[0]
	if ref.Season != nil {
		if it.Kind != "show" {
			rr.Problem = "season given for a " + it.Kind
			return rr, nil
		}
		s, err := r.Store.Season(ctx, it.ID, *ref.Season)
		if errors.Is(err, catalog.ErrNotFound) {
			rr.Problem = fmt.Sprintf("%s has no season %d", it.Title, *ref.Season)
			return rr, nil
		}
		if err != nil {
			return rr, err
		}
		s.GUID = it.GUID // pin the show; the season number stays in the ref
		s.Title = it.Title
		it = s
	}
	ri := rr.Candidates[0]
	ri.ID, ri.Kind = it.ID, it.Kind
	rr.Item, rr.items, rr.Candidates = &ri, []catalog.Item{it}, nil
	return rr, nil
}

func refItem(it catalog.Item, lib string, eps int) RefItem {
	return RefItem{ID: it.ID, Kind: it.Kind, Title: it.Title, Year: it.Year, GUID: it.GUID, Library: lib, Episodes: eps}
}

func clone(d *Definition) (*Definition, error) {
	b, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

func digest(d *Definition, p catalog.Policy, pools map[string]*PoolResult) (string, error) {
	members := map[string][]string{}
	for name, pr := range pools {
		ms := make([]string, len(pr.Members))
		for i, m := range pr.Members {
			ms[i] = m.ItemID + "/" + m.VersionID + "/" + m.PartID
		}
		slices.Sort(ms)
		members[name] = ms
	}
	pol := p
	if len(pol.Extensions) == 0 {
		pol.Extensions = catalog.FS42Extensions
	}
	pol.Extensions = slices.Sorted(slices.Values(pol.Extensions))
	pol.VideoCodecs = slices.Sorted(slices.Values(p.VideoCodecs))
	b, err := json.Marshal(struct {
		Schema     int                 `json:"schema"`
		Definition *Definition         `json:"definition"`
		Policy     catalog.Policy      `json:"policy"`
		Members    map[string][]string `json:"members"`
	}{Schema, d, pol, members})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// CheckLineup reports keys and channel numbers used by more than one
// definition.
func CheckLineup(ds []*Definition) Problems {
	var ps Problems
	keys, nums, names := map[string]string{}, map[int]string{}, map[string]string{}
	for _, d := range ds {
		if k, ok := keys[d.Key]; ok {
			ps = append(ps, Problem{"key", fmt.Sprintf("%q is used by %s and %s", d.Key, k, d.Name)})
		}
		if n, ok := nums[d.Number]; ok {
			ps = append(ps, Problem{"number", fmt.Sprintf("%d is used by %s and %s", d.Number, n, d.Name)})
		}
		if k, ok := names[d.Name]; ok {
			ps = append(ps, Problem{"name", fmt.Sprintf("%q is used by %s and %s", d.Name, k, d.Key)})
		}
		keys[d.Key], nums[d.Number], names[d.Name] = d.Name, d.Name, d.Key
	}
	return ps
}
