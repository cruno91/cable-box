package catalog_test

import (
	"testing"

	"github.com/cruno91/cablebox/internal/catalog"
)

func TestNormalizeTitle(t *testing.T) {
	for in, want := range map[string]string{
		"The Office (US)":         "office",
		"Pokémon":                 "pokemon",
		"Ed, Edd n Eddy":          "ed edd n eddy",
		"Kenan & Kel":             "kenan and kel",
		"That '70s Show":          "that 70s show",
		"Chappelle's Show":        "chappelles show",
		"Theatre":                 "theatre",
		"  M*A*S*H  ":             "m a s h",
		"Castle (2009)":           "castle",
		"Aaahh!!! Real Monsters":  "aaahh real monsters",
		"Sabrina, the Teenage...": "sabrina the teenage",
	} {
		if got := catalog.NormalizeTitle(in); got != want {
			t.Errorf("NormalizeTitle(%q) = %q, want %q", in, got, want)
		}
	}
}
