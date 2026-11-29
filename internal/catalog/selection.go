package catalog

import (
	"cmp"
	"slices"
	"strings"
)

// Version is one Plex version (Media) of an item.
type Version struct {
	ID          string
	PlexMediaID int64
	Container   string
	VideoCodec  string
	AudioCodec  string
	Width       int
	Height      int
	BitrateKbps int
	Available   bool
	Parts       []Part // by ordinal
}

// Part is one file of a version.
type Part struct {
	ID         string
	Ordinal    int
	PlexPartID int64
	File       string // as the Plex host sees it
	SizeBytes  int64
	DurationMS int64
	Available  bool
}

// FS42Extensions are the file extensions FS42 finds, lowercased.
var FS42Extensions = []string{"mp4", "mpg", "mpeg", "avi", "mov", "mkv", "ts", "m4v", "webm", "wmv"}

// Policy decides which versions are eligible and which one wins.
type Policy struct {
	// Extensions allowed for the part's file, lowercase. Empty means
	// FS42Extensions.
	Extensions []string
	// VideoCodecs allowed, lowercase as Plex reports them. Empty allows any.
	VideoCodecs []string
	// PreferHeight ranks versions at or below this height first, tallest
	// first, then taller versions, shortest first. 0 ranks tallest first.
	PreferHeight int
}

// Exclusion is why an item has no eligible version.
type Exclusion string

const (
	NoVersions    Exclusion = "no_versions"
	Unavailable   Exclusion = "unavailable"    // no available version with an available part
	MultipartOnly Exclusion = "multipart_only" // every available version has several parts
	Unsupported   Exclusion = "unsupported"    // extension or codec not allowed by the policy
)

// Selection is the result of Select.
type Selection struct {
	Version   Version // zero when Excluded is set
	Part      Part
	Excluded  Exclusion
	Eligible  int // eligible versions considered
	Multipart int // available versions skipped for having several parts
	Rejected  int // available single-part versions the policy rejected
}

// Select picks one single-part version. The result depends only on vs and p:
// eligible versions rank by height preference, then lowest Plex media ID,
// then catalog ID.
func Select(vs []Version, p Policy) Selection {
	var sel Selection
	if len(vs) == 0 {
		sel.Excluded = NoVersions
		return sel
	}
	exts := p.Extensions
	if len(exts) == 0 {
		exts = FS42Extensions
	}
	var ok []Version
	for _, v := range vs {
		if !v.Available || !slices.ContainsFunc(v.Parts, func(pt Part) bool { return pt.Available }) {
			continue
		}
		if n := countAvailable(v.Parts); n != 1 || len(v.Parts) != 1 {
			sel.Multipart++
			continue
		}
		if !slices.Contains(exts, extension(v.Parts[0].File)) ||
			(len(p.VideoCodecs) > 0 && !slices.Contains(p.VideoCodecs, strings.ToLower(v.VideoCodec))) {
			sel.Rejected++
			continue
		}
		ok = append(ok, v)
	}
	sel.Eligible = len(ok)
	if len(ok) == 0 {
		switch {
		case sel.Rejected > 0:
			sel.Excluded = Unsupported
		case sel.Multipart > 0:
			sel.Excluded = MultipartOnly
		default:
			sel.Excluded = Unavailable
		}
		return sel
	}
	best := slices.MinFunc(ok, func(a, b Version) int {
		return cmp.Or(
			cmp.Compare(heightRank(a.Height, p.PreferHeight), heightRank(b.Height, p.PreferHeight)),
			cmp.Compare(a.PlexMediaID, b.PlexMediaID),
			cmp.Compare(a.ID, b.ID),
		)
	})
	sel.Version, sel.Part = best, best.Parts[0]
	return sel
}

func countAvailable(ps []Part) int {
	n := 0
	for _, p := range ps {
		if p.Available {
			n++
		}
	}
	return n
}

// heightRank orders heights: lower ranks win. Unknown heights rank last.
func heightRank(h, prefer int) int {
	const big = 1 << 20
	switch {
	case h <= 0:
		return 3 * big
	case prefer <= 0:
		return big - h
	case h <= prefer:
		return big - h
	default:
		return big + h
	}
}

// extension returns the lowercase extension of a POSIX or Windows path.
func extension(file string) string {
	base := file[strings.LastIndexAny(file, `/\`)+1:]
	i := strings.LastIndexByte(base, '.')
	if i <= 0 {
		return ""
	}
	return strings.ToLower(base[i+1:])
}
