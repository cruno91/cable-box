package plex

import (
	"encoding/json"
	"os"
	"testing"
)

// FuzzDecode checks that arbitrary server JSON never panics the decoder or
// normalizer, and that accepted items have well-formed keys.
func FuzzDecode(f *testing.F) {
	for _, n := range []string{"movies_page.json", "episodes_page.json", "sections.json"} {
		b, err := os.ReadFile("testdata/" + n)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
	f.Add([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":1e400,"type":"movie","year":"-"}]}}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		var w wireContainer
		if json.Unmarshal(b, &w) != nil {
			return
		}
		for _, m := range w.MediaContainer.Metadata {
			it, err := toItem(m, false)
			if err == nil && (!validKey(it.RatingKey) || it.Kind < Movie || it.Kind > Episode) {
				t.Fatalf("accepted bad item %+v", it)
			}
		}
		for _, d := range w.MediaContainer.Directory {
			if s, err := toSection(d); err == nil && !validKey(s.Key) {
				t.Fatalf("accepted bad section %+v", s)
			}
		}
	})
}
