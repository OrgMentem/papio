// Copyright 2026 OrgMentem. Licensed under MIT.

package retraction

import (
	"bytes"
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

type reportedFile struct {
	Version int                `json:"version"`
	Notices map[string]Finding `json:"notices"`
}

// RecordReportedNotices replaces the notices reported for one DOI with natures.
// An empty list withdraws them. A repeat keeps the time a notice was first
// seen, and an unchanged report writes nothing.
func (s *Sentinel) RecordReportedNotices(_ context.Context, doi, title string, natures []string) error {
	if s == nil {
		return nil
	}
	doi, err := work.NormalizeDOI(doi)
	if err != nil {
		return errors.New("retraction: reported notice has no valid DOI")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	notices, err := s.readReported()
	if err != nil {
		return err
	}
	next := maps.Clone(notices)
	maps.DeleteFunc(next, func(_ string, finding Finding) bool { return finding.DOI == doi })
	for _, value := range natures {
		nature, ok := parseNature(value)
		if !ok {
			return fmt.Errorf("retraction: unknown reported notice nature %q", value)
		}
		finding := Finding{DOI: doi, Nature: nature, NoticedAt: s.now().UTC(), Title: boundedTitle(title)}
		key := findingKey(finding)
		if old, exists := notices[key]; exists {
			finding = old
		}
		next[key] = finding
	}
	if maps.Equal(notices, next) {
		return nil
	}
	return s.writeReported(next)
}

func boundedTitle(title string) string {
	runes := []rune(strings.TrimSpace(title))
	return string(runes[:min(len(runes), 500)])
}

func (s *Sentinel) reportedPath() string { return filepath.Join(s.dataDir, reportedFileName) }

// readReported requires the caller to hold s.mu.
func (s *Sentinel) readReported() (map[string]Finding, error) {
	data, err := os.ReadFile(s.reportedPath())
	if errors.Is(err, os.ErrNotExist) {
		return map[string]Finding{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("retraction: read reported notices: %w", err)
	}
	var stored reportedFile
	if err := decodeBoundedJSON(bytes.NewReader(data), maxCacheBody, &stored); err != nil {
		return nil, fmt.Errorf("retraction: decode reported notices: %w", err)
	}
	if stored.Version != reportedVersion {
		return nil, fmt.Errorf("retraction: reported notices version %d, want %d", stored.Version, reportedVersion)
	}
	return validNotices(stored.Notices), nil
}

// writeReported requires the caller to hold s.mu. It keeps the newest
// maxNotices entries.
func (s *Sentinel) writeReported(notices map[string]Finding) error {
	if len(notices) > maxNotices {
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
		for _, key := range keys[maxNotices:] {
			delete(notices, key)
		}
	}
	data, err := json.Marshal(reportedFile{Version: reportedVersion, Notices: notices})
	if err != nil {
		return err
	}
	if int64(len(data)) > maxCacheBody {
		return fmt.Errorf("retraction: reported notices would exceed %d bytes", maxCacheBody)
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

// withReported adds the reported notices the dataset does not already cover.
// The inbox shows one item per DOI, so a reported notice appears only when the
// dataset has none for that DOI, or a milder one. acked drops notices already
// dismissed, so a dismissed report cannot hide the dataset's own notice.
func withReported(dataset, reported map[string]Finding, acked map[string]bool) map[string]Finding {
	if len(reported) == 0 {
		return dataset
	}
	out := make(map[string]Finding, len(dataset)+len(reported))
	worst := make(map[string]Finding)
	for key, finding := range dataset {
		out[key] = finding
		if current, ok := worst[finding.DOI]; !ok || prefer(finding, current) {
			worst[finding.DOI] = finding
		}
	}
	keys := make([]string, 0, len(reported))
	for key := range reported {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		finding := reported[key]
		if acked[key] {
			continue
		}
		current, exists := worst[finding.DOI]
		if exists && (current.Nature == finding.Nature || !prefer(finding, current)) {
			continue
		}
		if exists {
			for other, shown := range out {
				if shown.DOI == finding.DOI {
					delete(out, other)
				}
			}
		}
		out[key], worst[finding.DOI] = finding, finding
	}
	return out
}
