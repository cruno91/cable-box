// Command manager is the cablebox control plane. The database URL comes from
// CABLEBOX_DATABASE_URL.
//
//	manager migrate
//	manager sync -url http://plex:32400 -token-file /path/to/token \
//	  [-sections 1,2] [-map 'windows:X:\=/mnt/nas-media']
//
// sync registers the Plex server as a source (keyed by its machine
// identifier), refreshes its libraries, enables the -sections libraries,
// stores -map path mappings, syncs every enabled library and prints the runs
// as JSON. It exits 1 if any run didn't complete. It only reads from Plex.
//
//	manager channel check|save|find ...
//
// check resolves channel definition files against the catalog and prints a
// report; save also stores each as a new revision when it changed. Both exit 1
// on any error. find searches show and movie titles.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cruno91/cablebox/internal/catalog"
	"github.com/cruno91/cablebox/internal/db"
	"github.com/cruno91/cablebox/internal/pathmap"
	"github.com/cruno91/cablebox/internal/plex"
)

func usage() {
	fmt.Fprintln(os.Stderr, "usage: manager migrate | manager sync -url URL -token-file PATH [flags] | manager channel ...")
	os.Exit(2)
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "migrate":
		err = migrate()
	case "sync":
		err = syncCmd(os.Args[2:], os.Stdout)
	case "channel":
		err = channelCmd(os.Args[2:], os.Stdout)
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "manager:", err)
		os.Exit(1)
	}
}

func openDB(ctx context.Context) (*pgxpool.Pool, error) {
	url := os.Getenv(db.EnvURL)
	if url == "" {
		return nil, fmt.Errorf("%s is not set", db.EnvURL)
	}
	return db.Open(ctx, url)
}

func migrate() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	pool, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	n, err := db.Migrate(ctx, pool)
	if err != nil {
		return err
	}
	fmt.Printf("applied %d migration(s)\n", n)
	return nil
}

type mapFlags []string

func (m *mapFlags) String() string     { return strings.Join(*m, ",") }
func (m *mapFlags) Set(v string) error { *m = append(*m, v); return nil }

func parseMapping(sourceID, v string) (pathmap.Mapping, error) {
	style, rest, ok := strings.Cut(v, ":")
	pre, tgt, ok2 := strings.Cut(rest, "=")
	if !ok || !ok2 || (style != "posix" && style != "windows") {
		return pathmap.Mapping{}, errors.New(`-map wants "posix:<plex prefix>=<pi root>" or "windows:<plex prefix>=<pi root>"`)
	}
	return pathmap.Mapping{SourceID: sourceID, Style: pathmap.Style(style), SourcePrefix: pre, TargetRoot: tgt, Enabled: true}, nil
}

type libraryOut struct {
	Key     string `json:"key"`
	Type    string `json:"type"`
	Title   string `json:"title"`
	Enabled bool   `json:"enabled"`
	Present bool   `json:"present"`
}

type runOut struct {
	Library     string  `json:"library"`
	State       string  `json:"state"`
	Seconds     float64 `json:"seconds"`
	Seen        int     `json:"items_seen"`
	Added       int     `json:"items_added"`
	Restored    int     `json:"items_restored"`
	Unavailable int     `json:"items_marked_unavailable"`
	Versions    int     `json:"versions_seen"`
	Parts       int     `json:"parts_seen"`
	Orphans     int     `json:"orphans"`
	Error       string  `json:"error,omitempty"`
}

func syncCmd(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("sync", flag.ExitOnError)
	var mapArgs mapFlags
	baseURL := fs.String("url", "", "Plex base URL, http(s)://host:port")
	tokenFile := fs.String("token-file", "", `token file ("X-Plex-Token: ..." or bare token); its path is stored as the source's token reference`)
	name := fs.String("name", "plex", "source name")
	sections := fs.String("sections", "", "comma-separated section keys to enable (others keep their setting; new libraries start disabled)")
	timeout := fs.Duration("timeout", 2*time.Hour, "overall deadline")
	fs.Var(&mapArgs, "map", `path mapping "style:<plex prefix>=<pi root>", repeatable`)
	fs.Parse(args)
	if *baseURL == "" || *tokenFile == "" || fs.NArg() > 0 {
		fs.Usage()
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	tok, err := plex.LoadTokenFile(*tokenFile)
	if err != nil {
		return err
	}
	c, err := plex.New(*baseURL, tok)
	if err != nil {
		return err
	}
	pool, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	st := catalog.NewStore(pool)

	id, err := c.Identity(ctx)
	if err != nil {
		return err
	}
	src, err := st.PutSource(ctx, catalog.Source{MachineIdentifier: id.MachineIdentifier, Name: *name,
		BaseURL: *baseURL, TokenRef: *tokenFile})
	if err != nil {
		return err
	}
	for _, v := range mapArgs {
		m, err := parseMapping(src.ID, v)
		if err != nil {
			return err
		}
		if _, err := st.PutPathMapping(ctx, m); err != nil {
			return err
		}
	}
	sy := &catalog.Syncer{Store: st}
	libs, err := sy.RefreshLibraries(ctx, c, src.ID)
	if err != nil {
		return err
	}
	want := map[string]bool{}
	for k := range strings.SplitSeq(*sections, ",") {
		if k = strings.TrimSpace(k); k != "" {
			want[k] = true
		}
	}
	byID := map[string]catalog.Library{}
	for i, l := range libs {
		if want[l.SectionKey] {
			delete(want, l.SectionKey)
			if !l.Enabled {
				if err := st.SetLibraryEnabled(ctx, l.ID, true); err != nil {
					return err
				}
				libs[i].Enabled = true
			}
		}
		byID[l.ID] = libs[i]
	}
	if len(want) > 0 {
		return fmt.Errorf("-sections: no movie or show library with key(s) %v", slices.Sorted(maps.Keys(want)))
	}

	runs, syncErr := sy.SyncSource(ctx, c, src.ID)
	out := struct {
		Libraries []libraryOut `json:"libraries"`
		Runs      []runOut     `json:"runs"`
	}{Libraries: []libraryOut{}, Runs: []runOut{}}
	for _, l := range libs {
		out.Libraries = append(out.Libraries, libraryOut{l.SectionKey, l.Type, l.Title, l.Enabled, l.Present})
	}
	incomplete := 0
	for _, r := range runs {
		if r.State != catalog.Complete {
			incomplete++
		}
		out.Runs = append(out.Runs, runOut{Library: byID[r.LibraryID].Title, State: string(r.State),
			Seconds: r.FinishedAt.Sub(r.StartedAt).Seconds(), Seen: r.ItemsSeen, Added: r.ItemsAdded,
			Restored: r.ItemsRestored, Unavailable: r.ItemsMarkedUnavailable, Versions: r.VersionsSeen,
			Parts: r.PartsSeen, Orphans: r.Orphans, Error: r.Error})
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(out); err != nil {
		return err
	}
	if syncErr != nil {
		return syncErr
	}
	if incomplete > 0 {
		return fmt.Errorf("%d of %d runs did not complete", incomplete, len(runs))
	}
	return nil
}
