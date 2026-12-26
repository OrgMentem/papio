// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package work

import (
	"strings"
	"testing"
)

func TestNormalizeISSN(t *testing.T) {
	for raw, want := range map[string]string{
		"0317-8471": "0317-8471", "03178471": "0317-8471", " 2434-561x ": "2434-561X",
		"0317-8472": "", "0000-0000": "", "X317-8471": "", "0317": "", "": "",
	} {
		got, err := NormalizeISSN(raw)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("NormalizeISSN(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
}

func TestNewVenueCleansProviderText(t *testing.T) {
	got := NewVenue(" Journal\n of\x1b Tests ", "bad", "0317-8471", "2434-561X")
	if want := (Venue{Container: "Journal of Tests", ISSN: "0317-8471"}); got != want {
		t.Fatalf("NewVenue = %+v, want %+v", got, want)
	}
	if got := NewVenue("see https://example.test/j?token=x"); !got.IsZero() {
		t.Fatalf("a title holding a URL was kept: %+v", got)
	}
	if got := NewVenue(strings.Repeat("é", 400)); len([]rune(got.Container)) != maxVenueContainerRunes {
		t.Fatalf("title not bounded: %d runes", len([]rune(got.Container)))
	}
}

func TestVenuePreferTakesWholeObservations(t *testing.T) {
	title, issn := Venue{Container: "A"}, Venue{ISSN: "0317-8471"}
	full := Venue{Container: "B", ISSN: "2434-561X"}
	for _, tc := range []struct{ held, other, want Venue }{
		{Venue{}, issn, issn}, {issn, title, title}, {title, issn, title},
		{title, full, full}, {full, title, full}, {full, Venue{Container: "C", ISSN: "0317-8471"}, full},
	} {
		if got := tc.held.Prefer(tc.other); got != tc.want {
			t.Errorf("%+v.Prefer(%+v) = %+v, want %+v", tc.held, tc.other, got, tc.want)
		}
	}
}
