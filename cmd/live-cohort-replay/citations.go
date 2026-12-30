// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"papio/internal/bench"
	"papio/internal/work"
)

type crossrefWork struct {
	DOI      string   `json:"DOI"`
	Title    []string `json:"title"`
	Subtitle []string `json:"subtitle"`
	Author   []struct {
		Family string `json:"family"`
		Given  string `json:"given"`
	} `json:"author"`
	Issued struct {
		Parts [][]int `json:"date-parts"`
	} `json:"issued"`
	UpdateTo []json.RawMessage `json:"update-to"`
}

func citePanel(out io.Writer, panelPath, citationPath string) error {
	panel, err := bench.LoadCohort(panelPath)
	if err != nil {
		return err
	}
	if err := addCitations(&panel, citationPath); err != nil {
		return err
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(panel)
}

// Join only on the original request DOI. Never follow a reference, update,
// corrected identifier or result row to fill a gap in the bibliography.
func addCitations(panel *bench.Cohort, citationPath string) error {
	targets := make(map[string]*bench.Work, len(panel.Works))
	for i := range panel.Works {
		w := &panel.Works[i]
		if w.Request.DOI == "" {
			continue
		}
		doi, err := work.NormalizeDOI(w.Request.DOI)
		if err != nil || targets[doi] != nil {
			return fmt.Errorf("panel work %d: invalid or duplicate DOI", i+1)
		}
		targets[doi] = w
	}
	data, err := os.ReadFile(citationPath)
	if err != nil {
		return err
	}
	var response struct {
		Status  string `json:"status"`
		Message struct {
			crossrefWork
			Items []crossrefWork `json:"items"`
		} `json:"message"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return fmt.Errorf("decode Crossref works: %w", err)
	}
	m := &response.Message
	if (response.Status != "" && response.Status != "ok") || (m.Items == nil) == (m.DOI == "") {
		return errors.New("expected a Crossref message with either items or one work")
	}
	if m.Items == nil {
		m.Items = []crossrefWork{m.crossrefWork}
	}
	seen := make(map[string]bool, len(m.Items))
	for i := range m.Items {
		r := &m.Items[i]
		doi, err := work.NormalizeDOI(r.DOI)
		if err != nil || seen[doi] {
			return fmt.Errorf("Crossref work %d: invalid or duplicate DOI", i+1)
		}
		seen[doi] = true
		if w := targets[doi]; w != nil {
			if err := r.addCitation(w); err != nil {
				return fmt.Errorf("Crossref work %d: %w", i+1, err)
			}
		}
	}
	return panel.Validate()
}

var noticeTitle = regexp.MustCompile(`(?i)^(?:(?:author|publisher)\s+)?(?:correction|errat(?:um|a)|corrigend(?:um|a)|retraction)(?:$|\s+(?:to|of|for)\b|\s*[:\[(–—-])`)

func (r *crossrefWork) addCitation(w *bench.Work) error {
	parts := r.Issued.Parts
	if len(r.Title) != 1 || len(r.Subtitle) > 1 || len(r.Author) == 0 || len(parts) != 1 || len(parts[0]) == 0 || len(parts[0]) > 3 || parts[0][0] < 1000 || parts[0][0] > 9999 {
		return errors.New("need one title, named authors and one issued year")
	}
	title := strings.TrimSpace(r.Title[0])
	if title == "" || len(r.UpdateTo) != 0 || noticeTitle.MatchString(title) {
		return errors.New("blank title or update notice")
	}
	if len(r.Subtitle) == 1 {
		if subtitle := strings.TrimSpace(r.Subtitle[0]); subtitle != "" {
			title = strings.TrimSuffix(title, ":") + ": " + subtitle
		}
	}
	known := w.Citation()
	year := parts[0][0]
	if (known.Title != "" && !strings.EqualFold(strings.TrimSpace(known.Title), title)) ||
		(known.Year != 0 && known.Year != year) || (len(known.Authors) != 0 && len(known.Authors) != len(r.Author)) {
		return errors.New("citation conflicts with the panel")
	}
	var authors []string
	if len(known.Authors) == 0 {
		authors = make([]string, len(r.Author))
	}
	for i, a := range r.Author {
		family := strings.TrimSpace(a.Family)
		if family == "" {
			return errors.New("missing author family name")
		}
		if authors != nil {
			authors[i] = family
			continue
		}
		name := strings.TrimSpace(known.Authors[i])
		if !strings.EqualFold(name, family) && !strings.EqualFold(name, strings.TrimSpace(a.Given)+" "+family) {
			return errors.New("author conflicts with the panel")
		}
	}
	if known.Title != "" && known.Year != 0 && authors == nil {
		return nil
	}
	// Keep any original evidence intact when filling missing fields.
	var e bench.ExpectedCitation
	if w.ExpectedCitation != nil {
		e = *w.ExpectedCitation
	}
	if known.Title == "" {
		e.Title = title
	}
	if known.Year == 0 {
		e.Year = year
	}
	if authors != nil {
		e.Authors = authors
	}
	w.ExpectedCitation = &e
	return nil
}
