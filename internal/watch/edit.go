// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package watch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// EditInput changes operational settings only. Identity, search seeds, mode,
// scheduling history, digest entries, and failure recovery stay unchanged.
type EditInput struct {
	ID           int64   `json:"id"`
	Label        *string `json:"label,omitempty"`
	Collection   *string `json:"collection,omitempty"`
	CadenceHours *int    `json:"cadence_hours,omitempty"`
	PerRunCap    *int    `json:"per_run_cap,omitempty"`
	YearFrom     *int    `json:"year_from,omitempty"`
	YearTo       *int    `json:"year_to,omitempty"`
	OAOnly       *bool   `json:"oa_only,omitempty"`
	OnChange     *bool   `json:"on_change,omitempty"`
	// Tags arrive through TaggedEditInput.
	Tags *[]string `json:"-"`
}

func (s *Store) Edit(ctx context.Context, input EditInput) (*Watch, error) {
	if s == nil || s.S == nil {
		return nil, errors.New("watch store is not configured")
	}
	if input.ID <= 0 {
		return nil, invalidInput("watch id must be positive")
	}
	if input.Label == nil && input.Collection == nil && input.CadenceHours == nil && input.PerRunCap == nil && input.YearFrom == nil && input.YearTo == nil && input.OAOnly == nil && input.OnChange == nil && input.Tags == nil {
		return nil, invalidInput("at least one of --label, --collection, --cadence, --limit-per-run, --year-from, --year-to, --oa-only, --on-change or --tag is required")
	}
	if input.OnChange != nil {
		s.triggerMu.Lock()
		defer s.triggerMu.Unlock()
	}
	tx, err := s.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	current, err := scanWatch(tx.QueryRowContext(ctx, watchSelect+` WHERE id = ?`, input.ID))
	if err != nil {
		return nil, err
	}
	next := CreateInput{Label: current.Label, Kind: current.Kind, Mode: current.Mode, Query: current.Query, Filters: current.Filters, Collection: current.Collection, CadenceHours: current.CadenceHours, PerRunCap: current.PerRunCap, Tags: current.Tags}
	if input.Label != nil {
		next.Label = *input.Label
	}
	if input.Collection != nil {
		next.Collection = *input.Collection
	}
	if input.Tags != nil {
		next.Tags = *input.Tags
	}
	if input.CadenceHours != nil {
		next.CadenceHours = *input.CadenceHours
	}
	if input.PerRunCap != nil {
		if *input.PerRunCap == 0 {
			return nil, invalidInput("--limit-per-run must be 1-%d", MaxPerRunCap)
		}
		next.PerRunCap = *input.PerRunCap
	}
	if input.YearFrom != nil {
		next.Filters.YearFrom = *input.YearFrom
	}
	if input.YearTo != nil {
		next.Filters.YearTo = *input.YearTo
	}
	if input.OAOnly != nil {
		next.Filters.OAOnly = *input.OAOnly
	}
	next, err = normalizeCreateInput(next)
	if err != nil {
		return nil, err
	}
	filters, err := json.Marshal(next.Filters)
	if err != nil {
		return nil, err
	}
	tags, err := encodeTags(next.Tags)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE watches SET label=?, collection=?, cadence_hours=?, per_run_cap=?, filters_json=?, import_tags_json=? WHERE id=?`, next.Label, next.Collection, next.CadenceHours, next.PerRunCap, string(filters), tags, input.ID); err != nil {
		return nil, fmt.Errorf("editing watch: %w", err)
	}
	if input.OnChange != nil {
		if err := editChangeTriggerTx(ctx, tx, *current, *input.OnChange); err != nil {
			return nil, err
		}
	}
	updated, err := scanWatch(tx.QueryRowContext(ctx, watchSelect+` WHERE id = ?`, input.ID))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return updated, nil
}

// ErrInvalidInput marks a refusal caused by the caller's own input. The API
// layer reports it as invalid_argument with the message, instead of as an
// internal fault.
var ErrInvalidInput = errors.New("invalid watch input")

// ErrNotConfigured marks a request the daemon cannot serve because the
// configuration it needs is absent.
var ErrNotConfigured = errors.New("watch feature not configured")

type invalidInputError struct{ message string }

func (e *invalidInputError) Error() string        { return e.message }
func (e *invalidInputError) Is(target error) bool { return target == ErrInvalidInput }

func invalidInput(format string, args ...any) error {
	return &invalidInputError{message: fmt.Sprintf(format, args...)}
}
