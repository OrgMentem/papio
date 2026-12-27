// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Package review describes a parked PDF. Nothing here grants a review override.
package review

import "encoding/json"

// Evidence is a snapshot of the request and observations at validation time.
// TitleMatch describes the comparison, never a guessed title or PDF excerpt.
// Years are byline observations, not necessarily publication dates.
type Evidence struct {
	Reason         string `json:"reason"`
	RequestedTitle string `json:"requested_title,omitempty"`
	RequestedDOI   string `json:"requested_doi,omitempty"`
	RequestedYear  string `json:"requested_year,omitempty"`
	FoundDOI       string `json:"found_doi,omitempty"`
	FoundYears     string `json:"found_years,omitempty"`
	TitleMatch     string `json:"title_match,omitempty"`
	Text           string `json:"text"`
	Detail         string `json:"detail,omitempty"`
	ForeignDOI     bool   `json:"foreign_doi,omitempty"`
	OCRUsed        bool   `json:"ocr_used,omitempty"`
}

// Read tolerates pre-evidence actions. A damaged summary must not hide a review.
func Read(value string) *Evidence {
	if value == "" {
		return nil
	}
	var e Evidence
	if json.Unmarshal([]byte(value), &e) != nil || e.Reason == "" || e.Text == "" {
		return nil
	}
	return &e
}
