package channel_test

import (
	"testing"

	"github.com/cruno91/cablebox/internal/channel"
)

// FuzzParse checks that any input either fails to parse or validate, or
// yields a schedule that tiles every day exactly.
func FuzzParse(f *testing.F) {
	f.Add([]byte(baseJSON))
	f.Add([]byte(`{"schema":1,"days":{"mon":["x",{"start":"23:30","end":"24:00","off_air":true}]}}`))
	f.Add([]byte(`{"pools":{"a":{"include":[{"guid":"plex://show/1","season":-1}]}}}`))
	f.Add([]byte(`{"seasons":[{"name":"x","dates":"December 20 - January 5","days":{"mon":[{"start":"20:00","end":"21:00","pool":"a"}]}}]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		d, err := channel.Parse(data)
		if err != nil || d.Validate() != nil {
			return
		}
		slots := map[string]int{}
		next := map[string]int{}
		for _, b := range d.Schedule() {
			if b.Season != "" {
				if b.To <= b.From || b.To > channel.SlotsPerDay {
					t.Fatalf("season block %+v", b)
				}
				continue
			}
			if b.From != next[b.Day] || b.To <= b.From {
				t.Fatalf("%s: block %s–%s after %d", b.Day, b.Start(), b.End(), next[b.Day])
			}
			if !b.OffAir {
				if _, ok := d.Pools[b.Pool]; !ok {
					t.Fatalf("unknown pool %q passed validation", b.Pool)
				}
			}
			next[b.Day] = b.To
			slots[b.Day] += b.To - b.From
		}
		for _, day := range channel.Days {
			if slots[day] != channel.SlotsPerDay {
				t.Fatalf("%s covers %d slots", day, slots[day])
			}
		}
	})
}
