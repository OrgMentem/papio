// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package enrich

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"papio/internal/resolver"
	"papio/internal/work"
)

// maxBookTitleBytes bounds the container title, which travels in an OpenURL.
const maxBookTitleBytes = 300

// LookupWorkType requires an exact DOI echo before it lends a work its
// record type, title and containing book. Absence is a completed lookup.
func (e *Enricher) LookupWorkType(ctx context.Context, doi string) (work.Work, error) {
	normalized, err := work.NormalizeDOI(doi)
	if err != nil || work.HasDotSegment(normalized) {
		return work.Work{}, resolver.ErrNotApplicable
	}
	var metadata work.Work
	_, err = e.lookupDOIRecord(ctx, normalized, nil, true, &metadata)
	if errors.Is(err, ErrPublicationSourceUnsupported) {
		return work.Work{DOI: normalized, Book: work.BookContext{Type: work.WorkTypeUnknown}}, nil
	}
	return metadata, err
}

func (r *relationResponse) workMetadata(doi string) work.Work {
	record := &r.Message
	book := work.BookContext{Type: work.NormalizeWorkType(record.Type)}
	if !book.IsChapter() && !book.IsBook() {
		return work.Work{DOI: doi, Book: book}
	}
	if book.IsChapter() {
		book.Title = bookTitle(record.ContainerTitle)
		book.DOI = parentDOI(doi, record.Relation["is-part-of"])
	}
	book.ISBN = work.DOIBookISBN(doi)
	if book.ISBN == "" {
		for _, item := range record.ISBNType {
			if strings.EqualFold(item.Type, "electronic") {
				if isbn, err := work.NormalizeISBN(item.Value); err == nil {
					book.ISBN = isbn
					break
				}
			}
		}
	}
	if book.ISBN == "" {
		for _, raw := range record.ISBN {
			if isbn, err := work.NormalizeISBN(raw); err == nil {
				book.ISBN = isbn
				break
			}
		}
	}
	metadata := work.Work{DOI: doi, Book: book}
	if len(record.Title) != 0 {
		title := strings.Join(strings.Fields(record.Title[0]), " ")
		// Do not give the identity check a truncated title or the book's
		// title as the chapter's own.
		if len(title) <= maxBookTitleBytes && !strings.EqualFold(title, book.Title) {
			metadata.Title = title
		}
	}
	return metadata
}

// A series and a book can both be parents. Never choose between two DOIs
// or infer a parent from a version, a reference, or a shared prefix.
func parentDOI(chapter string, parents []relationTarget) string {
	var parent string
	for _, target := range parents {
		if !strings.EqualFold(strings.TrimSpace(target.IDType), "doi") {
			continue
		}
		doi, err := work.NormalizeDOI(target.ID)
		if err != nil || doi == chapter || work.HasDotSegment(doi) || (parent != "" && parent != doi) {
			return ""
		}
		parent = doi
	}
	return parent
}

// bookTitle picks the book out of a chapter's container titles. A book in a
// series lists the series first and the book last.
func bookTitle(titles []string) string {
	for i := len(titles) - 1; i >= 0; i-- {
		title := strings.Join(strings.Fields(titles[i]), " ")
		if title == "" {
			continue
		}
		if len(title) > maxBookTitleBytes {
			cut := maxBookTitleBytes
			for !utf8.RuneStart(title[cut]) {
				cut--
			}
			title = strings.TrimSpace(title[:cut])
		}
		return title
	}
	return ""
}

