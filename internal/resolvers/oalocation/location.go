// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Package oalocation selects open copies from records with a preferred location.
package oalocation

import (
	"iter"
	"strings"
)

// Choice keeps the URL and its location's rights and version evidence together.
type Choice[T any] struct {
	Location *T
	URL      string
	Source   string
	Direct   bool
}

// Select yields distinct PDFs in preference order, or one landing page if
// there are no PDFs. The provider callbacks return only eligible, valid URLs.
func Select[T any](best *T, locations []T, pdf, landing func(*T) string) iter.Seq[Choice[T]] {
	return func(yield func(Choice[T]) bool) {
		// Bound fetch attempts per record as in the OpenAIRE resolver.
		const maxCopies = 3
		var seen [maxCopies]string
		n := 0
		offer := func(loc *T, source string) bool {
			u := pdf(loc)
			if u == "" {
				return true
			}
			// Fragments do not change the HTTP request. Keep signed queries intact.
			key, _, _ := strings.Cut(u, "#")
			for _, prior := range seen[:n] {
				if prior == key {
					return true
				}
			}
			seen[n] = key
			n++
			return yield(Choice[T]{loc, u, source, true}) && n < maxCopies
		}
		if best != nil && !offer(best, "best") {
			return
		}
		for i := range locations {
			if !offer(&locations[i], "fallback_pdf") {
				return
			}
		}
		if n != 0 {
			return
		}
		if best != nil {
			if u := landing(best); u != "" {
				yield(Choice[T]{best, u, "best_landing", false})
				return
			}
		}
		for i := range locations {
			if u := landing(&locations[i]); u != "" {
				yield(Choice[T]{&locations[i], u, "fallback_landing", false})
				return
			}
		}
	}
}
