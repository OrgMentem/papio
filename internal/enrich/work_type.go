// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package enrich

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"papio/internal/resolver"
	"papio/internal/work"
)

// maxBookTitleBytes bounds the container title, which travels in an OpenURL.
const maxBookTitleBytes = 300

type workTypeResponse struct {
	Message struct {
		DOI            string   `json:"DOI"`
		Type           string   `json:"type"`
		ContainerTitle []string `json:"container-title"`
		ISBN           []string `json:"ISBN"`
	} `json:"message"`
}

// LookupWorkType reads what kind of work doi's own Crossref record describes.
// The record must echo doi exactly. A DOI Crossref does not hold is
// work.WorkTypeUnknown, not an error: the question is answered.
func (e *Enricher) LookupWorkType(ctx context.Context, doi string) (work.BookContext, error) {
	unknown := work.BookContext{Type: work.WorkTypeUnknown}
	if e == nil || e.client == nil {
		return work.BookContext{}, errors.New("enrich: HTTP client is not configured")
	}
	normalized, err := work.NormalizeDOI(doi)
	if err != nil || work.HasDotSegment(normalized) {
		return work.BookContext{}, resolver.ErrNotApplicable
	}
	endpoint, err := url.Parse(e.baseURL)
	if err != nil || endpoint.Scheme == "" || endpoint.Host == "" {
		return work.BookContext{}, errors.New("enrich: invalid configured endpoint")
	}
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + "/" + normalized
	if e.email != "" {
		query := endpoint.Query()
		query.Set("mailto", e.email)
		endpoint.RawQuery = query.Encode()
	}

	requestCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return work.BookContext{}, errors.New("enrich: could not construct request")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := e.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return work.BookContext{}, ctx.Err()
		}
		return work.BookContext{}, &resolver.TemporaryError{Err: errors.New("enrich: request failed")}
	}
	if resp == nil || resp.Body == nil {
		return work.BookContext{}, &resolver.TemporaryError{Err: errors.New("enrich: empty HTTP response")}
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return unknown, nil
	case resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return work.BookContext{}, temporaryStatus(resp)
	case resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices:
		return work.BookContext{}, fmt.Errorf("enrich: Crossref returned HTTP %d", resp.StatusCode)
	}

	var payload workTypeResponse
	if err := decodeBoundedJSON(resp.Body, e.maxBody, &payload); err != nil {
		if _, temporary := resolver.Temporary(err); temporary {
			return work.BookContext{}, err
		}
		return work.BookContext{}, fmt.Errorf("enrich: invalid Crossref response: %w", err)
	}
	record := payload.Message
	if echoed, err := work.NormalizeDOI(record.DOI); err != nil || echoed != normalized {
		return work.BookContext{}, errors.New("enrich: Crossref record DOI does not match the requested work")
	}
	book := work.BookContext{Type: work.NormalizeWorkType(record.Type)}
	if book.IsChapter() {
		book.Title = bookTitle(record.ContainerTitle)
	}
	if book.IsChapter() || book.IsBook() {
		book.ISBN = bookISBN(normalized, record.ISBN)
	}
	return book, nil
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

// bookISBN prefers the edition the DOI itself names, then the first valid ISBN
// the record lists.
func bookISBN(doi string, listed []string) string {
	if embedded := work.DOIBookISBN(doi); embedded != "" {
		return embedded
	}
	for _, raw := range listed {
		if isbn, err := work.NormalizeISBN(raw); err == nil {
			return isbn
		}
	}
	return ""
}
