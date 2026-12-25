// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package zotio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"papio/internal/work"
)

const (
	libraryPageSize = 100
	maxLibraryPages = 1000
)

// ValidCollectionKey reports whether key has the shape of a Zotero collection
// key.
func ValidCollectionKey(key string) bool { return keyRE.MatchString(key) }

type libraryRow struct {
	Key  string `json:"key"`
	Data struct {
		Key     string `json:"key"`
		DOI     string `json:"DOI"`
		Deleted any    `json:"deleted"`
	} `json:"data"`
}

// CollectionDOIs returns the distinct normalized DOIs of the items directly in
// one Zotero collection, with or without a PDF. The missing-PDF queue cannot
// answer this: it omits every item that already holds its PDF. The collection
// command checks that the key exists before listing its members.
func (s *Service) CollectionDOIs(ctx context.Context, collection string) ([]string, error) {
	if s == nil || s.CLI == nil {
		return nil, errors.New("Zotio integration is not configured")
	}
	if !keyRE.MatchString(collection) {
		return nil, fmt.Errorf("invalid Zotero collection key %q", collection)
	}
	items := make(map[string]bool)
	seen := make(map[string]bool)
	dois := []string{}
	for page := range maxLibraryPages {
		raw, err := s.CLI.RunJSON(ctx, "--agent", "collections", "items", collection,
			"--limit", strconv.Itoa(libraryPageSize), "--start", strconv.Itoa(page*libraryPageSize))
		if err != nil {
			return nil, fmt.Errorf("listing Zotero collection page %d: %w", page+1, err)
		}
		rows, err := decodeLibraryRows(raw)
		if err != nil {
			return nil, fmt.Errorf("decoding Zotero collection page %d: %w", page+1, err)
		}
		fresh := 0
		for _, row := range rows {
			key := strings.TrimSpace(row.Key)
			if key == "" {
				key = strings.TrimSpace(row.Data.Key)
			}
			if key == "" || items[key] {
				continue
			}
			items[key] = true
			fresh++
			if deletedFlag(row.Data.Deleted) {
				continue
			}
			doi, err := work.NormalizeDOI(row.Data.DOI)
			if err != nil || seen[doi] {
				continue
			}
			seen[doi] = true
			dois = append(dois, doi)
		}
		if len(rows) < libraryPageSize {
			return dois, nil
		}
		if fresh == 0 {
			return nil, errors.New("Zotero collection listing did not advance past a full page")
		}
	}
	return nil, fmt.Errorf("Zotero collection has more than %d items", maxLibraryPages*libraryPageSize)
}

// decodeLibraryRows accepts both list shapes, but not an object without a
// results array: that would read as an empty library.
func decodeLibraryRows(raw json.RawMessage) ([]libraryRow, error) {
	rows, err := decodeRows[libraryRow](raw)
	if err == nil && rows == nil {
		return nil, errors.New("missing results array")
	}
	return rows, err
}
