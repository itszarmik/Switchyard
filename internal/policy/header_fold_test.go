package policy

import (
	"strings"
	"testing"
)

// headerNameEqual agrees with strings.EqualFold, including the two ASCII
// letters that fold to non-ASCII runes.
func TestHeaderNameEqualAgreesWithEqualFold(t *testing.T) {
	names := []string{"X-Switchyard-Profile", "x-a", "Kind", "Sort", "kelvin", "", "9x", "Kind", "ſort", "K"}
	keys := append([]string{"x-switchyard-profile", "X-SWITCHYARD-PROFILE", "y-a", "X-A", "kind", "KIND", "Kind", "sort", "ſort", "ſ", "k", "", "9X", "Y"}, names...)
	for _, n := range names {
		for _, k := range keys {
			if got, want := headerNameEqual(k, n), strings.EqualFold(k, n); got != want {
				t.Errorf("headerNameEqual(%q, %q) = %v, want %v", k, n, got, want)
			}
		}
	}
}
