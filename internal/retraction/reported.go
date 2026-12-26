// Copyright 2026 OrgMentem. Licensed under MIT.

package retraction

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"papio/internal/config"
	"papio/internal/store"
	"papio/internal/triage"
	"papio/internal/work"
)

// Reported notices come from a source other than the Retraction Watch dataset:
// today LibKey's article lookup (ADR-0016 Decision 3). They live in their own
// file because each sweep replaces the dataset's notices, and because one
// source's finding must not overwrite the other's.
const (
	reportedFileName = "reported-notices.json"
	reportedVersion  = 1
)

const problematicJournal Nature = "problematic_journal"

// Keep acknowledgements with the report, not in the dataset's SQL table.
// A journal warning and an expression of concern are independent notices.
type report struct {
	Finding
	Dismissed  bool   `json:"dismissed,omitempty"`
	MatchedDOI string `json:"matched_doi,omitempty"`
	PMID       string `json:"pmid,omitempty"` // PubMed alias of a DOI-keyed notice
}

type reportedFile struct {
	Version int               `json:"version"`
	Notices map[string]report `json:"notices"`
}

// NewReportedOnly serves the inbox without reading or refreshing a disabled
// Retraction Watch source, even if an old cache remains on disk.
func NewReportedOnly(db *store.Store, dataDir string) *Sentinel {
	s := New(Options{Store: db, DataDir: dataDir})
	s.reportedOnly = true
	return s
}

func (s *Sentinel) inboxDataset() (map[string]Finding, error) {
	if s.reportedOnly {
		return nil, nil
	}
	cached, _, err := s.readCacheDetailed()
	return cached.Notices, err
}

// RecordReportedNotices replaces the notices for one work by DOI, PMID or both.
// An empty list withdraws them. A repeat keeps the time a notice was first
// seen, and an unchanged report writes nothing.
func (s *Sentinel) RecordReportedNotices(ctx context.Context, doi, pmid, title string, natures []string) error {
	if s == nil {
		return nil
	}
	var err error
	if doi != "" {
		if doi, err = work.NormalizeDOI(doi); err != nil {
			return err
		}
	}
	if pmid != "" {
		if pmid, err = work.NormalizePMID(pmid); err != nil {
			return err
		}
	}
	if doi == "" && pmid == "" {
		return errors.New("retraction: reported notice has no valid DOI or PMID")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	notices, err := s.readReported()
	if err != nil {
		return err
	}
	// A later response can omit either identifier. Keep the link for as
	// long as the source reports any notice, including a dismissed one.
	if doi == "" || pmid == "" {
		for _, r := range notices {
			if r.PMID != "" && (r.PMID == pmid || r.DOI == doi) {
				doi, pmid = r.DOI, r.PMID
				break
			}
		}
	}
	var pmidKey string
	if pmid != "" {
		pmidKey = "pmid:" + pmid
		if doi == "" {
			doi, pmid = pmidKey, ""
		}
	}
	matches := func(_ string, r report) bool { return r.DOI == doi || r.DOI == pmidKey }
	// Most successful lookups have no notices. Avoid copying the inbox
	// unless this work actually has a previous report to withdraw.
	if len(natures) == 0 {
		before := len(notices)
		maps.DeleteFunc(notices, matches)
		if len(notices) == before {
			return nil
		}
		return s.writeReported(notices)
	}
	next := maps.Clone(notices)
	maps.DeleteFunc(next, matches)
	for _, value := range natures {
		nature, ok := parseNature(value)
		if value == string(problematicJournal) {
			nature, ok = problematicJournal, true
		}
		if !ok {
			return fmt.Errorf("retraction: unknown reported notice nature %q", value)
		}
		finding := Finding{DOI: doi, Nature: nature, NoticedAt: s.now().UTC(), Title: boundedTitle(title)}
		key := findingKey(finding)
		r, exists := notices[key]
		if !exists {
			r = report{Finding: finding}
		}
		if pmid != "" {
			// Older files can contain both keys. Keep the first report
			// and either dismissal, including the DOI's dataset match.
			finding.DOI = pmidKey
			if old, ok := notices[findingKey(finding)]; ok {
				if !exists || old.NoticedAt.Before(r.NoticedAt) {
					r.Finding = old.Finding
					r.DOI = doi
				}
				r.Dismissed = r.Dismissed || old.Dismissed
			}
			r.PMID = pmid
		}
		next[key] = r
	}
	if maps.Equal(notices, next) {
		return nil
	}
	if !s.reportedOnly {
		dataset, err := s.inboxDataset()
		if err != nil {
			return err
		}
		if err := s.syncDismissals(ctx, dataset, next); err != nil {
			return err
		}
	}
	return s.writeReported(next)
}

func boundedTitle(title string) string {
	runes := []rune(strings.TrimSpace(title))
	return string(runes[:min(len(runes), 500)])
}

func (s *Sentinel) reportedPath() string { return filepath.Join(s.dataDir, reportedFileName) }

// Writers hold s.mu across read-modify-write operations.
func (s *Sentinel) readReported() (map[string]report, error) {
	file, err := os.Open(s.reportedPath())
	if errors.Is(err, os.ErrNotExist) {
		return map[string]report{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("retraction: read reported notices: %w", err)
	}
	defer file.Close()
	var stored reportedFile
	if err := decodeBoundedJSON(file, maxCacheBody, &stored); err != nil {
		return nil, fmt.Errorf("retraction: decode reported notices: %w", err)
	}
	if stored.Version != reportedVersion {
		return nil, fmt.Errorf("retraction: reported notices version %d, want %d", stored.Version, reportedVersion)
	}
	if stored.Notices == nil || len(stored.Notices) > maxNotices {
		return nil, errors.New("retraction: invalid reported notice set")
	}
	for key, r := range stored.Notices {
		f := r.Finding
		if key != findingKey(f) || f.NoticeDOI != "" {
			return nil, errors.New("retraction: invalid reported notice key")
		}
		if r.PMID != "" {
			if pmid, err := work.NormalizePMID(r.PMID); err != nil || pmid != r.PMID || strings.HasPrefix(f.DOI, "pmid:") {
				return nil, errors.New("retraction: invalid reported notice PMID alias")
			}
		}
		workKey, err := triage.RetractionWorkKey(f.DOI)
		if err != nil || workKey != f.DOI || f.NoticedAt.IsZero() || (f.Nature != problematicJournal && !validNature(f.Nature)) {
			return nil, errors.New("retraction: invalid reported notice")
		}
	}
	return stored.Notices, nil
}

// writeReported requires the caller to hold s.mu. It keeps the newest
// maxNotices entries.
func (s *Sentinel) writeReported(notices map[string]report) error {
	data, err := json.Marshal(reportedFile{Version: reportedVersion, Notices: notices})
	if err != nil {
		return err
	}
	if len(notices) > maxNotices || int64(len(data)) > maxCacheBody {
		keys := make([]string, 0, len(notices))
		for key := range notices {
			keys = append(keys, key)
		}
		sort.Slice(keys, func(i, j int) bool {
			a, b := notices[keys[i]], notices[keys[j]]
			if !a.NoticedAt.Equal(b.NoticedAt) {
				return a.NoticedAt.After(b.NoticedAt)
			}
			return keys[i] < keys[j]
		})
		size := int64(len(data))
		for len(keys) > maxNotices || size > maxCacheBody {
			if len(keys) <= 1 {
				return fmt.Errorf("retraction: reported notice would exceed %d bytes", maxCacheBody)
			}
			key := keys[len(keys)-1]
			keys = keys[:len(keys)-1]
			k, _ := json.Marshal(key)
			v, _ := json.Marshal(notices[key])
			size -= int64(len(k) + len(v) + 2) // colon and comma
			delete(notices, key)
		}
		data, err = json.Marshal(reportedFile{Version: reportedVersion, Notices: notices})
		if err != nil {
			return err
		}
	}
	return s.replaceFile(s.reportedPath(), data)
}

// replaceFile atomically replaces one private file in the data directory.
func (s *Sentinel) replaceFile(path string, data []byte) error {
	if err := os.MkdirAll(s.dataDir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(s.dataDir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dataDir, ".retraction-cache-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	return config.SyncDir(s.dataDir)
}

// LibKey does not supply a notice DOI. Match by canonical work and nature,
// but remember the dataset notice DOI so a later replacement is still new.
func reportKey(f Finding) string {
	f.NoticeDOI = ""
	return findingKey(f)
}

// syncDismissals carries a dismissal across sources in either arrival order.
// The caller holds s.mu and persists changes to reports.
func (s *Sentinel) syncDismissals(ctx context.Context, dataset map[string]Finding, reports map[string]report) error {
	if len(dataset) == 0 || len(reports) == 0 {
		return nil
	}
	acked, err := s.acknowledged(ctx, nil)
	if err != nil {
		return err
	}
	for key, f := range dataset {
		id := reportKey(f)
		r, ok := reports[id]
		if !ok {
			continue
		}
		if acked[key] {
			r.Dismissed = true
			r.MatchedDOI = f.NoticeDOI
			reports[id] = r
		} else if r.Dismissed && (r.MatchedDOI == "" || r.MatchedDOI == f.NoticeDOI) {
			if err := s.ackDataset(ctx, f); err != nil {
				return err
			}
			r.MatchedDOI = f.NoticeDOI
			reports[id] = r
		}
	}
	return nil
}

// Expose only the most severe pending notice per work.
// Prefer the dataset for duplicates: it carries the notice DOI.
func pendingNotices(dataset map[string]Finding, reports map[string]report, acked map[string]bool) map[string]Finding {
	pending := make(map[string]Finding, len(dataset)+len(reports))
	for key, f := range dataset {
		id := reportKey(f)
		// The report may have arrived while the dataset was disabled.
		// Suppress its duplicate even before the next scheduled sweep.
		if acked[key] {
			if r, exists := reports[id]; exists {
				r.Dismissed = true
				r.MatchedDOI = f.NoticeDOI
				reports[id] = r
			}
			continue
		}
		r := reports[id]
		if r.Dismissed && (r.MatchedDOI == "" || r.MatchedDOI == f.NoticeDOI) {
			continue
		}
		if other, exists := pending[f.DOI]; !exists || prefer(f, other) {
			pending[f.DOI] = f
		}
	}
	for _, r := range reports {
		if r.Dismissed {
			continue
		}
		other, exists := pending[r.DOI]
		if !exists || other.Nature != r.Nature && (other.Nature == problematicJournal || prefer(r.Finding, other)) {
			pending[r.DOI] = r.Finding
		}
	}
	return pending
}
