package plex

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"sync"
)

// Identity returns the server's machine identifier and version. It doubles
// as an auth check.
func (c *Client) Identity(ctx context.Context) (Identity, error) {
	var w wireContainer
	if err := c.get(ctx, "/identity", nil, &w); err != nil {
		return Identity{}, err
	}
	mc := w.MediaContainer
	if mc.MachineIdentifier == "" {
		return Identity{}, fmt.Errorf("%w: identity without machineIdentifier", ErrBadResponse)
	}
	return Identity{MachineIdentifier: mc.MachineIdentifier, Version: mc.Version}, nil
}

// Sections lists the server's libraries.
func (c *Client) Sections(ctx context.Context) ([]Section, error) {
	var w wireContainer
	if err := c.get(ctx, "/library/sections", nil, &w); err != nil {
		return nil, err
	}
	out := make([]Section, 0, len(w.MediaContainer.Directory))
	for _, d := range w.MediaContainer.Directory {
		s, err := toSection(d)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// ScanStats describes one library scan.
type ScanStats struct {
	Total      int // PMS totalSize
	Unique     int // distinct ratingKeys delivered to the callback
	Duplicates int // repeated ratingKeys across pages, skipped
	Pages      int
}

// Items pages through every item of kind in a section and calls fn once per
// distinct ratingKey, in server order.
//
// Each page after the first re-requests the previous page's last item; if it
// isn't the same ratingKey, the library shifted under the scan (an item was
// added, removed or re-sorted before the cursor) and items may have been
// skipped. That, a missing or changed totalSize, an early empty page, or a
// distinct count that differs from totalSize returns ErrIncomplete. fn's
// error stops the scan and is returned as is.
func (c *Client) Items(ctx context.Context, sectionKey string, kind Kind, fn func(Item) error) (ScanStats, error) {
	return c.scan(ctx, sectionKey, kind, nil, fn)
}

// Tag is a filterable tag value in a section, such as a genre.
type Tag struct {
	Key   string
	Title string
}

// Genres lists the genres used by items of kind in a section.
func (c *Client) Genres(ctx context.Context, sectionKey string, kind Kind) ([]Tag, error) {
	if !validKey(sectionKey) {
		return nil, fmt.Errorf("plex: invalid section key %.40q", sectionKey)
	}
	if _, ok := kindOf(kind.String()); !ok {
		return nil, fmt.Errorf("plex: unsupported kind %v", kind)
	}
	var w wireContainer
	q := url.Values{"type": {strconv.Itoa(int(kind))}}
	if err := c.get(ctx, "/library/sections/"+sectionKey+"/genre", q, &w); err != nil {
		return nil, err
	}
	out := make([]Tag, 0, len(w.MediaContainer.Directory))
	for _, d := range w.MediaContainer.Directory {
		if !validKey(string(d.Key)) || d.Title == "" {
			return nil, fmt.Errorf("%w: section %s genre key %.40q title %.40q", ErrBadResponse, sectionKey, d.Key, d.Title)
		}
		out = append(out, Tag{Key: string(d.Key), Title: d.Title})
	}
	return out, nil
}

// ItemsWithGenre scans the items of kind that have the genre with key
// genreKey, under the same completeness rules as Items. Listing each genre's
// members gives complete genres without a detail request per item.
func (c *Client) ItemsWithGenre(ctx context.Context, sectionKey string, kind Kind, genreKey string, fn func(Item) error) (ScanStats, error) {
	if !validKey(genreKey) {
		return ScanStats{}, fmt.Errorf("plex: invalid genre key %.40q", genreKey)
	}
	return c.scan(ctx, sectionKey, kind, url.Values{"genre": {genreKey}}, fn)
}

func (c *Client) scan(ctx context.Context, sectionKey string, kind Kind, filter url.Values, fn func(Item) error) (ScanStats, error) {
	var st ScanStats
	if !validKey(sectionKey) {
		return st, fmt.Errorf("plex: invalid section key %.40q", sectionKey)
	}
	if _, ok := kindOf(kind.String()); !ok {
		return st, fmt.Errorf("plex: unsupported kind %v", kind)
	}
	path := "/library/sections/" + sectionKey + "/all"
	seen := map[string]bool{}
	total := -1
	last := "" // ratingKey at position start-1
	for start := 0; ; {
		from, size := start, c.pageSize
		if last != "" {
			from, size = start-1, c.pageSize+1
		}
		q := url.Values{
			"type":                   {strconv.Itoa(int(kind))},
			"includeGuids":           {"1"},
			"X-Plex-Container-Start": {strconv.Itoa(from)},
			"X-Plex-Container-Size":  {strconv.Itoa(size)},
		}
		for k, v := range filter {
			q[k] = v
		}
		var w wireContainer
		if err := c.get(ctx, path, q, &w); err != nil {
			return st, err
		}
		st.Pages++
		mc := w.MediaContainer
		if mc.TotalSize == nil {
			return st, fmt.Errorf("%w: section %s: no totalSize, completeness unverifiable", ErrIncomplete, sectionKey)
		}
		if t := int(*mc.TotalSize); total < 0 {
			total, st.Total = t, t
		} else if t != total {
			return st, fmt.Errorf("%w: section %s: totalSize changed from %d to %d during scan", ErrIncomplete, sectionKey, total, t)
		}
		md := mc.Metadata
		if last != "" {
			if len(md) == 0 || string(md[0].RatingKey) != last {
				return st, fmt.Errorf("%w: section %s: library changed during scan at offset %d", ErrIncomplete, sectionKey, start)
			}
			md = md[1:]
		}
		for _, m := range md {
			it, err := toItem(m, false)
			if err != nil {
				return st, err
			}
			if it.Kind != kind {
				return st, fmt.Errorf("%w: section %s: asked for %v, got %v %s", ErrBadResponse, sectionKey, kind, it.Kind, it.RatingKey)
			}
			if seen[it.RatingKey] {
				st.Duplicates++
				continue
			}
			seen[it.RatingKey] = true
			st.Unique++
			if err := fn(it); err != nil {
				return st, err
			}
		}
		if len(md) > 0 {
			last = string(md[len(md)-1].RatingKey)
		}
		start += len(md)
		if start >= total {
			break
		}
		if len(md) == 0 {
			return st, fmt.Errorf("%w: section %s: empty page at offset %d of %d", ErrIncomplete, sectionKey, start, total)
		}
	}
	if st.Unique != total {
		return st, fmt.Errorf("%w: section %s: %d distinct items, totalSize %d", ErrIncomplete, sectionKey, st.Unique, total)
	}
	return st, nil
}

// Metadata fetches one item's detail record (complete tag lists).
func (c *Client) Metadata(ctx context.Context, ratingKey string) (Item, error) {
	if !validKey(ratingKey) {
		return Item{}, fmt.Errorf("plex: invalid ratingKey %.40q", ratingKey)
	}
	var w wireContainer
	if err := c.get(ctx, "/library/metadata/"+ratingKey, nil, &w); err != nil {
		return Item{}, err
	}
	md := w.MediaContainer.Metadata
	if len(md) != 1 {
		return Item{}, fmt.Errorf("%w: metadata %s: %d records", ErrBadResponse, ratingKey, len(md))
	}
	it, err := toItem(md[0], true)
	if err != nil {
		return Item{}, err
	}
	if it.RatingKey != ratingKey {
		return Item{}, fmt.Errorf("%w: metadata %s returned %s", ErrBadResponse, ratingKey, it.RatingKey)
	}
	return it, nil
}

// Details fetches detail records with at most the configured number of
// requests in flight. fn is called from one goroutine at a time, in completion
// order. The first error (from a fetch or fn) cancels the rest and is
// returned.
func (c *Client) Details(ctx context.Context, ratingKeys []string, fn func(Item) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		it  Item
		err error
	}
	jobs := make(chan string)
	results := make(chan result)
	var wg sync.WaitGroup
	for range min(c.concurrency, len(ratingKeys)) {
		wg.Go(func() {
			for k := range jobs {
				it, err := c.Metadata(ctx, k)
				select {
				case results <- result{it, err}:
				case <-ctx.Done():
					return
				}
			}
		})
	}
	go func() {
		defer close(jobs)
		for _, k := range ratingKeys {
			select {
			case jobs <- k:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() { wg.Wait(); close(results) }()
	var first error
	for r := range results {
		if first != nil {
			continue
		}
		err := r.err
		if err == nil {
			err = fn(r.it)
		}
		if err != nil {
			first = err
			cancel()
		}
	}
	if first != nil {
		return first
	}
	return ctx.Err()
}
