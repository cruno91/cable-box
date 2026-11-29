package catalog

import (
	"math/rand/v2"
	"slices"
	"testing"
)

func ver(id string, mediaID int64, height int, files ...string) Version {
	v := Version{ID: id, PlexMediaID: mediaID, Height: height, VideoCodec: "h264", Available: true}
	for i, f := range files {
		v.Parts = append(v.Parts, Part{ID: id + "p", Ordinal: i, File: f, Available: true})
	}
	return v
}

func TestSelect(t *testing.T) {
	unavail := ver("u", 1, 480, "/m/a.mkv")
	unavail.Available = false
	partGone := ver("g", 2, 480, "/m/a.mkv")
	partGone.Parts[0].Available = false
	hevc := ver("h", 3, 480, "/m/a.mkv")
	hevc.VideoCodec = "HEVC"

	for _, tc := range []struct {
		name     string
		vs       []Version
		p        Policy
		want     string // version ID, or "" when excluded
		excluded Exclusion
	}{
		{"none", nil, Policy{}, "", NoVersions},
		{"only unavailable", []Version{unavail, partGone}, Policy{}, "", Unavailable},
		{"multipart only", []Version{ver("a", 1, 480, "/m/a.cd1.avi", "/m/a.cd2.avi")}, Policy{}, "", MultipartOnly},
		{"multipart skipped", []Version{ver("a", 1, 1080, "/m/1.mkv", "/m/2.mkv"), ver("b", 2, 480, "/m/b.mkv")}, Policy{}, "b", ""},
		{"extension not FS42", []Version{ver("a", 1, 480, "/m/a.iso")}, Policy{}, "", Unsupported},
		{"extension case-insensitive", []Version{ver("a", 1, 480, `X:\M\A.MKV`)}, Policy{}, "a", ""},
		{"no extension", []Version{ver("a", 1, 480, "/m/mkv")}, Policy{}, "", Unsupported},
		{"dot directory", []Version{ver("a", 1, 480, "/m.mkv/a")}, Policy{}, "", Unsupported},
		{"custom extensions", []Version{ver("a", 1, 480, "/m/a.mkv"), ver("b", 2, 480, "/m/b.mp4")}, Policy{Extensions: []string{"mp4"}}, "b", ""},
		{"codec filter", []Version{hevc, ver("b", 4, 480, "/m/b.mkv")}, Policy{VideoCodecs: []string{"h264"}}, "b", ""},
		{"codec filter case", []Version{hevc}, Policy{VideoCodecs: []string{"hevc"}}, "h", ""},
		{"rejected beats multipart", []Version{ver("a", 1, 480, "/m/1.avi", "/m/2.avi"), ver("b", 2, 480, "/m/b.iso")}, Policy{}, "", Unsupported},
		{"tallest by default", []Version{ver("a", 1, 480, "/a.mkv"), ver("b", 2, 1080, "/b.mkv"), ver("c", 3, 720, "/c.mkv")}, Policy{}, "b", ""},
		{"prefer 480", []Version{ver("a", 1, 360, "/a.mkv"), ver("b", 2, 1080, "/b.mkv"), ver("c", 3, 480, "/c.mkv")}, Policy{PreferHeight: 480}, "c", ""},
		{"prefer 480, only taller", []Version{ver("b", 2, 1080, "/b.mkv"), ver("c", 3, 720, "/c.mkv")}, Policy{PreferHeight: 480}, "c", ""},
		{"unknown height last", []Version{ver("a", 1, 0, "/a.mkv"), ver("b", 2, 2160, "/b.mkv")}, Policy{PreferHeight: 480}, "b", ""},
		{"tie: lowest media ID", []Version{ver("a", 9, 480, "/a.mkv"), ver("b", 5, 480, "/b.mkv")}, Policy{}, "b", ""},
		{"tie: lowest catalog ID", []Version{ver("z", 5, 480, "/a.mkv"), ver("y", 5, 480, "/b.mkv")}, Policy{}, "y", ""},
	} {
		got := Select(tc.vs, tc.p)
		if got.Version.ID != tc.want || got.Excluded != tc.excluded {
			t.Errorf("%s: got %q excluded %q (%+v); want %q excluded %q", tc.name, got.Version.ID, got.Excluded, got, tc.want, tc.excluded)
		}
		if tc.want != "" && got.Part.File != got.Version.Parts[0].File {
			t.Errorf("%s: part %q not the version's", tc.name, got.Part.File)
		}
	}
}

func TestSelectOrderIndependent(t *testing.T) {
	vs := []Version{
		ver("a", 7, 480, "/a.mkv"), ver("b", 3, 480, "/b.mkv"), ver("c", 3, 720, "/c.mp4"),
		ver("d", 1, 1080, "/d.avi", "/d2.avi"), ver("e", 2, 576, "/e.iso"), ver("f", 3, 480, "/f.mkv"),
	}
	p := Policy{PreferHeight: 480}
	want := Select(vs, p)
	if want.Version.ID != "b" || want.Eligible != 4 || want.Multipart != 1 || want.Rejected != 1 {
		t.Fatalf("Select = %+v", want)
	}
	r := rand.New(rand.NewPCG(1, 2))
	for range 200 {
		s := slices.Clone(vs)
		r.Shuffle(len(s), func(i, j int) { s[i], s[j] = s[j], s[i] })
		if got := Select(s, p); got.Version.ID != want.Version.ID {
			t.Fatalf("order %v picked %s, want %s", ids(s), got.Version.ID, want.Version.ID)
		}
	}
}

func ids(vs []Version) []string {
	var out []string
	for _, v := range vs {
		out = append(out, v.ID)
	}
	return out
}
