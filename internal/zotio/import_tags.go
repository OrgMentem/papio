// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package zotio

import (
	"context"
	"errors"
	"fmt"
)

// fileTags puts the job's user-chosen tags on the imported parent, after the
// import has been durably recorded. Like fileCollection it is best-effort: a
// refused tag write never undoes the import. zotio takes every tag in one item
// write, so the tags land together or not at all.
//
// The tags are written as Zotero automatic tags, and zotio neither retypes nor
// repeats a tag the item already has, so a manual tag of the same name stays
// manual. They never enter the zotio_tag_state ledger: papio adds them once
// and does not reconcile or remove them afterwards.
//
// The command names no library, exactly as the import and fileCollection do.
// The exception tags pin the personal library with "--group="; pinning it here
// would tag the wrong library when ZOTERO_GROUP sent the import to a group.
//
// The tags come from the job's policy, not from the plan: Plan is a wire shape
// older clients decode strictly. It reports whether it asked zotio to tag,
// which is when it records an event, and its error reports whether that event
// was durably recorded (see fileCollection).
func (s *Service) fileTags(ctx context.Context, plan *Plan, result *ApplyResult) (bool, error) {
	if plan == nil || result == nil || result.ParentKey == "" {
		return false, nil
	}
	row, err := s.Bundle.Jobs.Get(ctx, plan.JobID)
	if err != nil {
		return false, fmt.Errorf("reading import tags: %w", err)
	}
	tags := row.Policy.ImportTags
	if len(tags) == 0 {
		return false, nil
	}
	detail := map[string]any{"parent_key": result.ParentKey, "tags": tags}
	args := []string{"--agent", "--yes", "items", "tags", "add", "--automatic"}
	for _, tag := range tags {
		args = append(args, "--tag="+tag)
	}
	out, runErr := s.CLI.RunJSON(ctx, append(args, result.ParentKey)...)
	// No event or completion marker: maintenance can safely repeat an
	// interrupted add, even if Zotero already received the command.
	if ctx.Err() != nil {
		return true, ctx.Err()
	}
	if errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) {
		return true, runErr
	}
	if _, _, err := decodeTagMutation(out, runErr, result.ParentKey); err != nil {
		recordFollowUpFailure(detail, err, out)
	} else {
		detail["status"] = "applied"
	}
	if err := s.Bundle.Jobs.RecordEvent(context.WithoutCancel(ctx), plan.JobID, followUpTagFiling, detail); err != nil {
		return true, fmt.Errorf("recording Zotio tag filing: %w", err)
	}
	return true, nil
}
