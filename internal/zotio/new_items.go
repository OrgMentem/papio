// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package zotio

import (
	"context"
	"fmt"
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

// isNewItem reports whether row is in the window and has no earlier job. An
// item without a readable date is left to the timed run.
func (s *Service) isNewItem(ctx context.Context, row MissingPDFItem, window NewItems) (bool, error) {
	added, err := time.Parse(time.RFC3339, strings.TrimSpace(row.DateAdded))
	if err != nil {
		return false, nil
	}
	// Zotero stores whole seconds, so the boundary second belongs to both
	// windows; the job check below keeps it from being requested twice.
	if added.Before(window.After.Truncate(time.Second)) || added.After(window.Through) {
		return false, nil
	}
	if s.Store == nil {
		return true, nil
	}
	var requested bool
	if err := s.Store.DB().QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM jobs WHERE work_request_id = ?)`, queueRequestID(row.Key),
	).Scan(&requested); err != nil {
		return false, fmt.Errorf("checking earlier jobs for Zotio item %s: %w", row.Key, err)
	}
	return !requested, nil
}
