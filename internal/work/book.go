// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package work

import (
	"regexp"
	"strings"
)

// BookContext is what the DOI's own Crossref record says about a work that is
// a book or a part of one. It is evidence about the work, not an identifier of
// it: the ISBN names the whole book, so it never enters Work.ISBN.
type BookContext struct {
	// Type is the Crossref record type ("book-chapter", "monograph",
	// "journal-article", ...), or WorkTypeUnknown when Crossref has no typed
	// record. Empty means nobody has asked.
	Type string
	// Title is the containing book's title. Set for parts of a book only.
	Title string
	// ISBN is the ISBN of the book the work is, or belongs to.
	ISBN string
	// DOI is the chapter record's explicit is-part-of DOI, never a version
	// or alternate identifier of the chapter.
	DOI string
}

// WorkTypeUnknown records a completed lookup that found no usable type.
const WorkTypeUnknown = "unknown"

var workTypeRE = regexp.MustCompile(`^[a-z][a-z-]{0,39}$`)

// NormalizeWorkType returns a Crossref type token, or WorkTypeUnknown for a
// value that is not one.
func NormalizeWorkType(raw string) string {
	value := strings.ToLower(strings.TrimSpace(raw))
	if !workTypeRE.MatchString(value) {
		return WorkTypeUnknown
	}
	return value
}

// IsChapter reports a separately registered part of a book.
func (b BookContext) IsChapter() bool {
	switch b.Type {
	case "book-chapter", "book-part", "book-section", "reference-entry":
		return true
	}
	return false
}

// IsBook reports a whole book.
func (b BookContext) IsBook() bool {
	switch b.Type {
	case "book", "monograph", "edited-book", "reference-book":
		return true
	}
	return false
}

var (
	doiISBN13RE = regexp.MustCompile(`97[89](?:-?[0-9]){10}`)
	doiISBN10RE = regexp.MustCompile(`[0-9]{1,5}-[0-9]{1,7}-[0-9]{1,7}-[0-9x]`)
)

// DOIBookISBN returns the ISBN a book publisher built into a DOI suffix, as in
// 10.1007/978-3-319-57379-3_20, or "" when there is none. The check digit must
// be valid, so an unrelated digit run is not mistaken for a book.
func DOIBookISBN(doi string) string {
	isbn, _ := doiBookISBN(doi)
	return isbn
}

// doiBookISBN also returns the offset just past the ISBN in the normalized DOI.
func doiBookISBN(doi string) (string, int) {
	normalized, err := NormalizeDOI(doi)
	if err != nil {
		return "", 0
	}
	suffixAt := strings.IndexByte(normalized, '/') + 1
	for _, pattern := range []*regexp.Regexp{doiISBN13RE, doiISBN10RE} {
		for _, span := range pattern.FindAllStringIndex(normalized[suffixAt:], -1) {
			start, end := suffixAt+span[0], suffixAt+span[1]
			if isDigit(normalized[start-1]) || (end < len(normalized) && isDigit(normalized[end])) {
				continue
			}
			isbn, err := NormalizeISBN(normalized[start:end])
			if err != nil {
				continue
			}
			if _, ok := ISBN13(isbn); ok {
				return isbn, end
			}
		}
	}
	return "", 0
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }

// MayNameBook limits extra metadata calls when a resolver already found a
// candidate. These are lookup hints, never proof of a chapter. A job without
// candidates gets the type from its version lookup regardless of DOI spelling.
func (w Work) MayNameBook() bool {
	if w.DOI == "" {
		return false
	}
	return w.ISBN != "" || bookDOIHint.MatchString(w.DOI) || DOIBookISBN(w.DOI) != ""
}

var bookDOIHint = regexp.MustCompile(`(?i)(?:^10\.(?:4324|1201)/|^10\.1007/[^/]+_[0-9]+(?:-[0-9]+)?$|^10\.1017/(?:cbo|cor|[a-z0-9]+\.[0-9]{3}$)|^10\.1093/(?:oso|acprof|oxfordhb|oxfordre|med|law|book)/|[./_-](?:book|chapter|ch)[./_-]?[0-9]+(?:[./_-]|$))`)

// IsContainerDOI reports whether candidate is the DOI of the book that contains
// chapter, judged from the two names alone. Both must be spelled identically
// through the book's ISBN, and candidate must then end, or carry only Oxford's
// whole-book tail ".001.0001". A sibling chapter carries its own tail and is
// never a container. Outside these families we need an explicit parent record.
func IsContainerDOI(candidate, chapter string) bool {
	book, errBook := NormalizeDOI(candidate)
	part, errPart := NormalizeDOI(chapter)
	if errBook != nil || errPart != nil || book == part {
		return false
	}
	_, end := doiBookISBN(part)
	if end == 0 || end == len(part) || !strings.HasPrefix(book, part[:end]) {
		return false
	}
	if book[end:] == ".001.0001" {
		return strings.HasPrefix(part, "10.1093/") && strings.HasPrefix(part[end:], ".003.")
	}
	return book[end:] == "" && part[end:] != ".001.0001"
}
