// Command linktree creates a channel revision's link tree on the Pi from a
// link plan written by `manager channel compile`, checking every target first.
//
//	linktree -plan cm_x.links.json -root /path/gen/x/rev -allow /mnt/nas,/path/filler -mounted /mnt/nas
//
// It prints the result as JSON and exits 1 if any link failed a check.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/cruno91/cablebox/internal/catalog"
	"github.com/cruno91/cablebox/internal/linktree"
)

func main() {
	plan := flag.String("plan", "", "link plan (JSON)")
	root := flag.String("root", "", "content dir to create; must not exist")
	allow := flag.String("allow", "", "comma-separated roots targets must resolve under")
	mounted := flag.String("mounted", "", "comma-separated allowed roots that must be mount points")
	flag.Parse()
	if *plan == "" || *root == "" || *allow == "" || flag.NArg() > 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(*plan, *root, split(*allow), split(*mounted)); err != nil {
		fmt.Fprintln(os.Stderr, "linktree:", err)
		os.Exit(1)
	}
}

func split(s string) []string {
	var out []string
	for v := range strings.SplitSeq(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func run(planFile, root string, allow, mounted []string) error {
	data, err := os.ReadFile(planFile)
	if err != nil {
		return err
	}
	var links []linktree.Link
	if err := json.Unmarshal(data, &links); err != nil {
		return fmt.Errorf("plan: %w", err)
	}
	res, err := linktree.Build(links, linktree.Options{Root: root, Allow: allow, Mounted: mounted,
		Extensions: catalog.FS42Extensions})
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(res); err != nil {
		return err
	}
	if len(res.Failed) > 0 {
		return fmt.Errorf("%d of %d links failed checks", len(res.Failed), len(links))
	}
	return nil
}
