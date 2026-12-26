// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package zotio

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// NewItems selects items added to Zotero from After through Through that papio
// has never requested. A library-change run uses it, so an unrelated edit
// neither drains the older backlog ahead of its cadence nor repeats a job the
// user cancelled.
type NewItems struct {
	After, Through time.Time
}

// queueRequestID is the deterministic request ID of one Zotero item.
func queueRequestID(itemKey string) string { return "request_zotio_" + itemKey }

// newestPage is the most rows one bounded missing-PDF read returns. zotio
// lists the newest item first.
const newestPage = 500

// addedAt is when Zotero added the item. An item without a readable date is
// left to the timed run.
func addedAt(row MissingPDFItem) (time.Time, bool) {
	added, err := time.Parse(time.RFC3339, strings.TrimSpace(row.DateAdded))
	return added, err == nil
}

// newMissingPDF returns the missing-PDF rows in the window, oldest first. It
// reads the whole queue only when more items than one page arrived.
func (s *Service) newMissingPDF(ctx context.Context, collection string, window NewItems) ([]MissingPDFItem, error) {
	// Zotero stores whole seconds, so the boundary second belongs to both
	// windows; the job check keeps it from being requested twice.
	after := window.After.Truncate(time.Second)
	rows, err := s.CLI.MissingPDF(ctx, collection, newestPage)
	if err != nil {
		return nil, err
	}
	if len(rows) == newestPage {
		if oldest, ok := addedAt(rows[len(rows)-1]); ok && !oldest.Before(after) {
			if rows, err = s.CLI.MissingPDF(ctx, collection, 0); err != nil {
				return nil, err
			}
		}
	}
	fresh := rows[:0]
	for _, row := range rows {
		added, ok := addedAt(row)
		if !ok || added.Before(after) || added.After(window.Through) {
			continue
		}
		requested, err := s.everRequested(ctx, row.Key)
		if err != nil {
			return nil, err
		}
		if !requested {
			fresh = append(fresh, row)
		}
	}
	slices.SortStableFunc(fresh, func(a, b MissingPDFItem) int {
		first, _ := addedAt(a)
		second, _ := addedAt(b)
		return first.Compare(second)
	})
	return fresh, nil
}

func (s *Service) everRequested(ctx context.Context, itemKey string) (bool, error) {
	if s.Store == nil {
		return false, nil
	}
	var requested bool
	if err := s.Store.DB().QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM jobs WHERE work_request_id = ?)`, queueRequestID(itemKey),
	).Scan(&requested); err != nil {
		return false, fmt.Errorf("checking earlier jobs for Zotio item %s: %w", itemKey, err)
	}
	return requested, nil
}
