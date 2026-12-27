// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package work

import "testing"

func TestDOIBookISBN(t *testing.T) {
	for _, test := range []struct{ doi, want string }{
		{"10.1007/978-3-319-57379-3_20", "9783319573793"},
		{"10.1093/oso/9780306406157.003.0005", "9780306406157"},
		{"10.1017/CBO9780306406157.004", "9780306406157"},
		{"10.4324/9780306406157-5", "9780306406157"},
		{"10.1007/0-306-40615-2_7", "0306406152"},
		{"10.1007/978-3-319-57379-4_20", ""}, // bad check digit
		{"10.1234/19780306406157", ""},       // longer digit run
		{"10.1234/97803064061571", ""},
		{"10.1037/0021-9010.87.4.611", ""},
		{"10.1002/example.42", ""},
		{"not a doi", ""},
	} {
		if got := DOIBookISBN(test.doi); got != test.want {
			t.Errorf("DOIBookISBN(%q) = %q, want %q", test.doi, got, test.want)
		}
	}
}

func TestIsContainerDOI(t *testing.T) {
	for _, test := range []struct {
		name, candidate, chapter string
		want                     bool
	}{
		{"springer book", "10.1007/978-3-319-57379-3", "10.1007/978-3-319-57379-3_20", true},
		{"springer sibling", "10.1007/978-3-319-57379-3_2", "10.1007/978-3-319-57379-3_20", false},
		{"oxford book", "10.1093/oso/9780306406157.001.0001", "10.1093/oso/9780306406157.003.0005", true},
		{"oxford sibling", "10.1093/oso/9780306406157.003.0006", "10.1093/oso/9780306406157.003.0005", false},
		{"cambridge book", "10.1017/9780306406157", "10.1017/9780306406157.004", true},
		{"other registrant", "10.4324/9780306406157", "10.1017/9780306406157.004", false},
		{"other book", "10.1007/978-0-306-40615-7", "10.1007/978-3-319-57379-3_20", false},
		{"the chapter itself", "10.1007/978-3-319-57379-3_20", "10.1007/978-3-319-57379-3_20", false},
		{"chapter is not the container of its book", "10.1007/978-3-319-57379-3_20", "10.1007/978-3-319-57379-3", false},
		{"no isbn in the name", "10.9999/book", "10.9999/book.ch1", false},
		{"Oxford tail on a Springer PDF", "10.1007/9780306406157.001.0001", "10.1007/9780306406157_1", false},
		{"Oxford book is not its own chapter", "10.1093/oso/9780306406157", "10.1093/oso/9780306406157.001.0001", false},
	} {
		if got := IsContainerDOI(test.candidate, test.chapter); got != test.want {
			t.Errorf("%s: got %v, want %v", test.name, got, test.want)
		}
	}
}

func TestBookContextKinds(t *testing.T) {
	for kind, want := range map[string][2]bool{
		"book-chapter": {true, false}, "monograph": {false, true}, "journal-article": {},
		"proceedings-article": {}, WorkTypeUnknown: {}, "": {},
	} {
		b := BookContext{Type: kind}
		if b.IsChapter() != want[0] || b.IsBook() != want[1] {
			t.Errorf("%q: chapter=%v book=%v", kind, b.IsChapter(), b.IsBook())
		}
	}
	if NormalizeWorkType(" Book-Chapter ") != "book-chapter" || NormalizeWorkType("<b>") != WorkTypeUnknown || NormalizeWorkType("") != WorkTypeUnknown {
		t.Error("NormalizeWorkType accepted a value that is not a type token")
	}
}
