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
	const title = "An Example Chapter About Rivers"
	typed := func(kind string) work.Work {
		return work.Work{DOI: chapter, Title: title, Book: work.BookContext{Type: kind}}
	}
	// The pages that print both DOIs in a chapter file and in the whole book.
	own := title + "\nAda Example\n" + book + "\n" + chapter + "\n"
	for _, test := range []struct {
		name, excerpt string
		w             work.Work
		bound         []string
		want          string
	}{
		{"book and chapter", title + "\nBook DOI: " + book + "\nChapter DOI: " + chapter + "\n", typed("book-chapter"), []string{chapter}, VetoCompatible},
		{"chapter with its own section list", title + "\n" + book + "\n" + chapter + "\nContents\n1 Introduction\n", typed("book-chapter"), []string{chapter}, VetoCompatible},
		{"whole book, cover page first", "An Example Book\nAda Example\n" + book + "\n" + chapter + "\n\f" + own, typed("book-chapter"), []string{chapter}, VetoAmbiguous},
		{"whole book, contents on the first page", "An Example Book\n" + book + "\nContents\n" + title + "\n" + chapter + "\n", typed("book-chapter"), []string{chapter}, VetoAmbiguous},
		{"whole book citing the chapter in a sentence", "An Example Book\n" + book + "\nIncludes " + title + " (" + chapter + ")\n", typed("book-chapter"), []string{chapter}, VetoAmbiguous},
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

func TestChapterOnlyExemptsAnExplicitParentBesideItsBoundDOI(t *testing.T) {
	target := work.Work{DOI: "10.5555/river-system", Title: "Floods and changing river systems",
		Book: work.BookContext{Type: "book-chapter", DOI: "10.5555/water"}}
	own := target.Title + "\n" + target.DOI + "\n"
	for _, tc := range []struct{ text, want string }{
		{own + target.Book.DOI, VetoCompatible},
		{own + "10.5555/water-2", VetoAmbiguous},
		{own + target.Book.DOI + "\n10.5555/lakes", VetoAmbiguous},
		{target.Book.DOI + "\nContents\n" + own, VetoAmbiguous},
		{target.Title + "\n" + target.Book.DOI, VetoForeign},
	} {
		if got := CheckConclusiveIdentityOf(tc.text, target, []string{target.DOI}); got.Verdict != tc.want {
			t.Errorf("%s: %+v, want %s", tc.text, got, tc.want)
		}
	}
}

func TestLongFileNeverPassesAChapterRequest(t *testing.T) {
	chapter := work.Work{Book: work.BookContext{Type: "book-chapter"}}
	for _, test := range []struct {
		name  string
		w     work.Work
		pages int
		want  string
	}{
		{"a chapter", chapter, 100, IdentityPass},
		{"the whole book", chapter, 101, IdentityReview},
		{"a long article", work.Work{}, 300, IdentityPass},
	} {
		report := ReviewLongChapter(ValidationReport{
			Structural: StructuralReport{Valid: true, Pages: test.pages}, Identity: pass("exact normalized DOI match"),
		}, test.w)
		if report.Identity.Result != test.want {
			t.Errorf("%s: identity = %s (%v), want %s", test.name, report.Identity.Result, report.Identity.Evidence, test.want)
		}
	}
}
