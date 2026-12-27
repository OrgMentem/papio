// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package batch

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"papio/internal/job"
	"papio/internal/store"
)

const (
	// CountNone is the summary bucket for records whose value is empty: no
	// PDF for source and access basis, no reason for reason. Every record
	// lands in exactly one bucket per breakdown, so each breakdown sums to
	// the number of records.
	CountNone = "none"
	// ProvenanceUnknown marks a validated PDF whose origin papio did not
	// record. It is never inferred from another field.
	ProvenanceUnknown = "unknown"
)

// Provenance says where a validated PDF came from. All fields are empty for a
// record without one.
type Provenance struct {
	// Source is the accepted candidate's source, such as unpaywall, browser
	// or operator (a file the operator supplied).
	Source string `json:"source,omitempty"`
	// AccessBasis is the accepted candidate's access basis: open_access,
	// institutional, licensed_api or manual.
	AccessBasis string `json:"access_basis,omitempty"`
	// Provider is the host that served the PDF, or for a browser download
	// the page host the extension reported.
	Provider string `json:"provider,omitempty"`
}

// Candidates reads the accepted candidate behind one job's artifact.
type Candidates interface {
	CandidateForArtifact(ctx context.Context, jobID, sha string) (*job.Candidate, error)
}

// JobProvenance returns the provenance of a job's validated PDF. A job that is
// not ready or imported has none: its selected candidate is only an attempt.
func JobProvenance(ctx context.Context, candidates Candidates, row *job.Row) (Provenance, error) {
	if row == nil || (row.State != job.StateReady && row.State != job.StateImported) {
		return Provenance{}, nil
	}
	unknown := Provenance{Source: ProvenanceUnknown, AccessBasis: ProvenanceUnknown, Provider: ProvenanceUnknown}
	if row.ArtifactSHA256 == "" {
		return unknown, nil
	}
	candidate, err := candidates.CandidateForArtifact(ctx, row.ID, row.ArtifactSHA256)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Provenance{}, fmt.Errorf("reading PDF provenance for %s: %w", row.ID, err)
	}
	if err != nil || candidate == nil {
		return unknown, nil
	}
	return Provenance{
		Source:      orDefault(candidate.Source, ProvenanceUnknown),
		AccessBasis: orDefault(candidate.AccessBasis, ProvenanceUnknown),
		Provider:    orDefault(candidateProvider(candidate), ProvenanceUnknown),
	}, nil
}

// candidateProvider returns the host the PDF came from. A browser candidate's
// own URL is synthetic, so only its recorded page host names a provider; a
// fetched candidate's landing page can be a different site from the file's.
func candidateProvider(candidate *job.Candidate) string {
	raw := candidate.URLRedacted
	if candidate.Source == "browser" || raw == "" {
		raw = candidate.LandingRedacted
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return ""
	}
	return store.StripTerminalControls(strings.TrimSuffix(strings.ToLower(parsed.Hostname()), "."))
}

// Counts breaks a report's records down by source, access basis and reason.
type Counts struct {
	BySource      map[string]int `json:"by_source,omitempty"`
	ByAccessBasis map[string]int `json:"by_access_basis,omitempty"`
	ByReason      map[string]int `json:"by_reason,omitempty"`
}

// Add counts one record in every breakdown.
func (c *Counts) Add(provenance Provenance, reason string) {
	if c.BySource == nil {
		c.BySource, c.ByAccessBasis, c.ByReason = map[string]int{}, map[string]int{}, map[string]int{}
	}
	c.BySource[orDefault(provenance.Source, CountNone)]++
	c.ByAccessBasis[orDefault(provenance.AccessBasis, CountNone)]++
	c.ByReason[orDefault(reason, CountNone)]++
}

// Lines renders the recorded breakdowns, one line each, in a stable order.
func (c Counts) Lines() []string {
	var lines []string
	for _, group := range []struct {
		label  string
		counts map[string]int
	}{{"By source", c.BySource}, {"By access basis", c.ByAccessBasis}, {"By reason", c.ByReason}} {
		if len(group.counts) == 0 {
			continue
		}
		lines = append(lines, group.label+": "+countLine(group.counts))
	}
	return lines
}

func countLine(counts map[string]int) string {
	keys := make([]string, 0, len(counts))
	for key := range counts {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for i, key := range keys {
		keys[i] = fmt.Sprintf("%d %s", counts[key], store.StripTerminalControls(key))
	}
	return strings.Join(keys, ", ")
}

// PrimaryReason is the one reason token a work is counted under: its failure
// class, else its import error class, else its reason.
func (w ReportWork) PrimaryReason() string {
	return orDefault(w.FailureClass, orDefault(w.ErrorClass, w.Reason))
}

// WithoutProvenance returns the report in the shape acquire.report has always
// had. IPC results decode strictly, so an installed older CLI would reject a
// report carrying the newer fields.
func (r Report) WithoutProvenance() *Report {
	r.Summary.Counts = Counts{}
	works := make([]ReportWork, len(r.Works))
	for i, item := range r.Works {
		item.Provenance = Provenance{}
		works[i] = item
	}
	r.Works = works
	return &r
}

func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
