// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package pdf

import (
	"testing"

	"papio/internal/work"
)

func TestChapterExpectsItsBookDOI(t *testing.T) {
	const (
		chapter = "10.1093/oso/9780306406157.003.0005"
		sibling = "10.1093/oso/9780306406157.003.0006"
		book    = "10.1093/oso/9780306406157.001.0001"
	)
	typed := func(kind string) work.Work { return work.Work{DOI: chapter, Book: work.BookContext{Type: kind}} }
	for _, test := range []struct {
		name, excerpt string
		w             work.Work
		bound         []string
		want          string
	}{
		{"book and chapter", "Book DOI: " + book + "\nChapter DOI: " + chapter + "\n", typed("book-chapter"), []string{chapter}, VetoCompatible},
		{"book alone", "Book DOI: " + book + "\n", typed("book-chapter"), []string{chapter}, VetoForeign},
		{"book and a sibling", "Book DOI: " + book + "\nChapter DOI: " + sibling + "\n", typed("book-chapter"), []string{chapter}, VetoAmbiguous},
		{"chapter and a sibling", chapter + "\n" + sibling + "\n", typed("book-chapter"), []string{chapter}, VetoAmbiguous},
		{"all three", book + "\n" + chapter + "\n" + sibling + "\n", typed("book-chapter"), []string{chapter}, VetoAmbiguous},
		{"chapter and an unrelated work", chapter + "\n10.9999/other\n", typed("book-chapter"), []string{chapter}, VetoAmbiguous},
		{"type never looked up", book + "\n" + chapter + "\n", typed(""), []string{chapter}, VetoAmbiguous},
		{"typed as an article", book + "\n" + chapter + "\n", typed("journal-article"), []string{chapter}, VetoAmbiguous},
		{"chapter DOI not bound to the job", book + "\n" + chapter + "\n", typed("book-chapter"), nil, VetoAmbiguous},
		{"chapter alone", chapter + "\n", typed("book-chapter"), []string{chapter}, VetoCompatible},
	} {
		if got := CheckConclusiveIdentityOf(test.excerpt, test.w, test.bound); got.Verdict != test.want {
			t.Errorf("%s: verdict = %s (%v), want %s", test.name, got.Verdict, got.Evidence, test.want)
		}
	}
}
