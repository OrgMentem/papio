// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package work

import (
	"fmt"
	"strings"
	"unicode"
)

// maxVenueContainerRunes bounds a provider-supplied journal title.
const maxVenueContainerRunes = 300

// Venue is the journal (or other serial) a work appeared in. It describes the
// work and never identifies it, so it is deliberately not part of Work.
type Venue struct {
	Container string `json:"container,omitempty"`
	ISSN      string `json:"issn,omitempty"`
}

// NewVenue builds a Venue from provider text. The title is reduced to one line
// of printable text and dropped when it holds a URL; the first valid ISSN wins
// and an invalid one is dropped.
func NewVenue(container string, issns ...string) Venue {
	container = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, container)), " ")
	if strings.Contains(container, "://") {
		container = ""
	}
	if runes := []rune(container); len(runes) > maxVenueContainerRunes {
		container = strings.TrimSpace(string(runes[:maxVenueContainerRunes]))
	}
	venue := Venue{Container: container}
	for _, raw := range issns {
		if issn, err := NormalizeISSN(raw); err == nil {
			venue.ISSN = issn
			break
		}
	}
	return venue
}

// IsZero reports whether the venue names nothing.
func (v Venue) IsZero() bool { return v == Venue{} }

// Prefer returns the better of two observations of one work's venue. An
// observation is taken whole, never merged field by field, so a title and an
// ISSN always come from the same record. The more complete one wins; on a tie
// the one already held stays.
func (v Venue) Prefer(other Venue) Venue {
	if other.rank() > v.rank() {
		return other
	}
	return v
}

func (v Venue) rank() int {
	switch {
	case v.ISSN != "" && v.Container != "":
		return 3
	case v.Container != "":
		return 2
	case v.ISSN != "":
		return 1
	default:
		return 0
	}
}

// NormalizeISSN returns the NNNN-NNNC form of an ISSN whose check digit holds.
func NormalizeISSN(raw string) (string, error) {
	digits := strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(strings.TrimSpace(raw)))
	if len(digits) != 8 {
		return "", fmt.Errorf("invalid ISSN %q", raw)
	}
	sum := 0
	for i := range 8 {
		c := digits[i]
		switch {
		case c >= '0' && c <= '9':
			sum += int(c-'0') * (8 - i)
		case c == 'X' && i == 7:
			sum += 10
		default:
			return "", fmt.Errorf("invalid ISSN %q", raw)
		}
	}
	if sum%11 != 0 || digits == "00000000" {
		return "", fmt.Errorf("invalid ISSN %q: check digit", raw)
	}
	return digits[:4] + "-" + digits[4:], nil
}
