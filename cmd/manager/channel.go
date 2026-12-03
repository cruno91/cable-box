package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/cruno91/cablebox/internal/catalog"
	"github.com/cruno91/cablebox/internal/channel"
	"github.com/cruno91/cablebox/internal/fs42"
)

const channelUsage = `usage:
  manager channel check [-full] [-prefer-height N] FILE...   resolve definitions; print a report
  manager channel save [-prefer-height N] FILE...            resolve and store new revisions
  manager channel find [-kind show|movie] [-year N] TITLE    search the catalog
  manager channel compile -out DIR -content-root PATH [-sample N] [-season NAME=DATES] [-bump PATH]
                          [-filler-plan FILE] FILE...
                                                             write FS42 station configs and link plans`

func channelCmd(args []string, w io.Writer) error {
	if len(args) == 0 {
		return errors.New(channelUsage)
	}
	switch args[0] {
	case "check", "save":
		return channelResolve(args[0], args[1:], w)
	case "find":
		return channelFind(args[1:], w)
	case "compile":
		return channelCompile(args[1:], w)
	}
	return errors.New(channelUsage)
}

func encode(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// poolSummary is a pool's report without its member list.
type poolSummary struct {
	Members       int                       `json:"members"`
	Titles        []channel.TitleCount      `json:"titles"`
	NotSelectable map[catalog.Exclusion]int `json:"not_selectable,omitempty"`
	Filtered      map[string]int            `json:"filtered,omitempty"`
	Unresolved    []channel.RefResult       `json:"unresolved,omitempty"`
}

type channelReport struct {
	File     string                 `json:"file"`
	Key      string                 `json:"key,omitempty"`
	Name     string                 `json:"name,omitempty"`
	Number   int                    `json:"number,omitempty"`
	Digest   string                 `json:"digest,omitempty"`
	Errors   channel.Problems       `json:"errors"`
	Warnings channel.Problems       `json:"warnings"`
	Pools    map[string]poolSummary `json:"pools,omitempty"`
	Revision *channel.Revision      `json:"revision,omitempty"`
	Created  *bool                  `json:"created,omitempty"`
	Full     *channel.Resolution    `json:"resolution,omitempty"`
}

func channelResolve(cmd string, args []string, w io.Writer) error {
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	full := false
	if cmd == "check" {
		fs.BoolVar(&full, "full", false, "include every member, ref and block")
	}
	height := fs.Int("prefer-height", 0, "prefer versions at or below this height")
	fs.Parse(args)
	if fs.NArg() == 0 {
		return errors.New(channelUsage)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	pool, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	rv := &channel.Resolver{Store: catalog.NewStore(pool), Policy: catalog.Policy{PreferHeight: *height}}
	st := channel.NewStore(pool)

	var reports []channelReport
	var defs []*channel.Definition
	failed := 0
	for _, file := range fs.Args() {
		rep := channelReport{File: file, Errors: channel.Problems{}, Warnings: channel.Problems{}}
		reports = append(reports, rep)
		r := &reports[len(reports)-1]
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		d, err := channel.Parse(data)
		if err != nil {
			r.Errors = append(r.Errors, channel.Problem{Path: "", Msg: err.Error()})
			failed++
			continue
		}
		r.Key, r.Name, r.Number = d.Key, d.Name, d.Number
		res, err := rv.Resolve(ctx, d)
		var ps channel.Problems
		if errors.As(err, &ps) {
			r.Errors = ps
			failed++
			continue
		}
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		defs = append(defs, d)
		r.Digest, r.Errors, r.Warnings = res.Digest, res.Errors, res.Warnings
		r.Pools = map[string]poolSummary{}
		for name, pr := range res.Pools {
			s := poolSummary{Members: len(pr.Members), Titles: pr.Titles, NotSelectable: pr.NotSelectable, Filtered: pr.Filtered}
			for _, rr := range pr.Refs {
				if rr.Problem != "" {
					s.Unresolved = append(s.Unresolved, rr)
				}
			}
			r.Pools[name] = s
		}
		if full {
			r.Full = res
		}
		if len(res.Errors) > 0 {
			failed++
			continue
		}
		if cmd == "save" {
			rev, created, err := st.Save(ctx, res)
			if err != nil {
				r.Errors = append(r.Errors, channel.Problem{Path: "", Msg: err.Error()})
				failed++
				continue
			}
			r.Revision, r.Created = &rev, &created
		}
	}
	lineup := channel.CheckLineup(defs)
	out := struct {
		Channels []channelReport  `json:"channels"`
		Lineup   channel.Problems `json:"lineup"`
	}{reports, lineup}
	if out.Lineup == nil {
		out.Lineup = channel.Problems{}
	}
	if err := encode(w, out); err != nil {
		return err
	}
	if failed > 0 || len(lineup) > 0 {
		return fmt.Errorf("%d of %d definitions have errors; lineup problems: %d", failed, len(reports), len(lineup))
	}
	return nil
}

func channelFind(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("find", flag.ExitOnError)
	kind := fs.String("kind", "", `"show" or "movie"`)
	year := fs.Int("year", 0, "year")
	fs.Parse(args)
	if fs.NArg() != 1 || (*kind != "" && *kind != "show" && *kind != "movie") {
		return errors.New(channelUsage)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	res, err := catalog.NewStore(pool).SearchTitles(ctx, catalog.TitleQuery{Title: fs.Arg(0), Kind: *kind, Year: *year})
	if err != nil {
		return err
	}
	type hit struct {
		Kind     string `json:"kind"`
		Title    string `json:"title"`
		Year     int    `json:"year,omitempty"`
		GUID     string `json:"guid,omitempty"`
		Library  string `json:"library"`
		Episodes int    `json:"episodes,omitempty"`
	}
	conv := func(ms []catalog.TitleMatch) []hit {
		out := []hit{}
		for _, m := range ms {
			out = append(out, hit{m.Kind, m.Title, m.Year, m.GUID, m.Library, m.Episodes})
		}
		return out
	}
	return encode(w, map[string][]hit{"matches": conv(res.Matches), "suggestions": conv(res.Suggestions)})
}

func channelCompile(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("compile", flag.ExitOnError)
	out := fs.String("out", "", "directory for <network>.json configs and <network>.links.json plans")
	root := fs.String("content-root", "", "absolute directory on the Pi that holds <key>/<revision> link trees")
	n := fs.Int("sample", 0, "keep at most N members per pool (0 keeps all)")
	height := fs.Int("prefer-height", 0, "prefer versions at or below this height")
	var seasons, bumps mapFlags
	fs.Var(&seasons, "season", `move a season's dates for testing, "name=Month D[ - Month D]", repeatable`)
	fs.Var(&bumps, "bump", "synthetic filler file on the Pi, linked as bumps and as fallback content; repeatable")
	planFile := fs.String("filler-plan", "", `JSON {"channels": {KEY: fs42.FillerPlan}}: real ads and bumps per channel`)
	fs.Parse(args)
	if *out == "" || *root == "" || fs.NArg() == 0 || len(bumps) == 0 {
		return errors.New(channelUsage + "\n(at least one -bump is required: FS42 can't schedule without filler)")
	}
	var plans struct {
		Channels map[string]*fs42.FillerPlan `json:"channels"`
	}
	if *planFile != "" {
		f, err := os.Open(*planFile)
		if err != nil {
			return err
		}
		dec := json.NewDecoder(f)
		dec.DisallowUnknownFields()
		err = dec.Decode(&plans)
		f.Close()
		if err != nil {
			return fmt.Errorf("-filler-plan: %w", err)
		}
	}
	moved := map[string]string{}
	for _, v := range seasons {
		name, dates, ok := strings.Cut(v, "=")
		if _, err := channel.SeasonDates(dates); !ok || err != nil {
			return fmt.Errorf("-season %q: want name=Month D[ - Month D]", v)
		}
		moved[name] = dates
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	pool, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	cat := catalog.NewStore(pool)
	mp, err := cat.Mapper(ctx)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		return err
	}
	rv := &channel.Resolver{Store: cat, Policy: catalog.Policy{PreferHeight: *height}}
	type summary struct {
		Key        string `json:"key"`
		Network    string `json:"network_name"`
		Number     int    `json:"number"`
		ContentDir string `json:"content_dir"`
		Members    int    `json:"members"`
		Links      int    `json:"links"`
	}
	var sums []summary
	var defs []*channel.Definition
	for _, file := range fs.Args() {
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		d, err := channel.Parse(data)
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		defs = append(defs, d)
		res, err := rv.Resolve(ctx, d)
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		if len(res.Errors) > 0 {
			return fmt.Errorf("%s: %d resolution errors; run channel check", file, len(res.Errors))
		}
		rev := strings.TrimPrefix(res.Digest, "sha256:")[:12]
		if *n > 0 {
			rev += fmt.Sprintf("-s%d", *n)
		}
		mine := map[string]string{}
		for name, dates := range moved {
			if slices.ContainsFunc(d.Seasons, func(s channel.Season) bool { return s.Name == name }) {
				mine[name] = dates
			}
		}
		if len(mine) > 0 {
			rev += "-t" // dates moved for a test
		}
		cdir := path.Join(*root, d.Key, rev)
		st, err := fs42.Compile(res, fs42.Options{ContentDir: cdir, Mapper: mp, Sample: *n, SeasonDates: mine, Filler: bumps,
			Plan: plans.Channels[d.Key]})
		if err != nil {
			return err
		}
		plan, err := json.MarshalIndent(st.Links, "", " ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(*out, fs42.ConfName(st.Key)+".json"), append(st.Config, '\n'), 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(*out, fs42.ConfName(st.Key)+".links.json"), append(plan, '\n'), 0o644); err != nil {
			return err
		}
		sums = append(sums, summary{st.Key, st.NetworkName, st.Number, cdir, st.Members, len(st.Links)})
	}
	if ps := channel.CheckLineup(defs); len(ps) > 0 {
		return ps
	}
	for name := range moved {
		if !slices.ContainsFunc(defs, func(d *channel.Definition) bool {
			return slices.ContainsFunc(d.Seasons, func(s channel.Season) bool { return s.Name == name })
		}) {
			return fmt.Errorf("-season: no channel has a season %q", name)
		}
	}
	return encode(w, sums)
}
