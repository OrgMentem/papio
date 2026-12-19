// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package zotio

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"papio/internal/agentjson"
	"papio/internal/job"
)

const (
	ImportBackfillLimitDefault = 50
	importBackfillLimitMax     = 50
)

// ImportBackfillRequest configures one bounded import-backfill pass.
type ImportBackfillRequest struct {
	Apply               bool   `json:"apply"`
	IncludeNotRequested bool   `json:"include_not_requested"`
	Limit               int    `json:"limit"`
	Cursor              string `json:"cursor,omitempty"`
}

// ImportBackfillItem is one job in a backfill breakdown or apply outcome.
type ImportBackfillItem struct {
	JobID     string `json:"job_id"`
	CreatedAt string `json:"created_at,omitempty"`
	Reason    string `json:"reason,omitempty"`
	Status    string `json:"status,omitempty"`
	ParentKey string `json:"parent_key,omitempty"`
	Error     string `json:"error,omitempty"`
}

// ImportBackfillSummary counts the cohort honestly for operators and agents.
type ImportBackfillSummary struct {
	Selected                 int  `json:"selected"`
	WouldImport              int  `json:"would_import"`
	AlreadyOwned             *int `json:"already_owned,omitempty"`
	AlreadyOwnedUndetermined bool `json:"already_owned_undetermined,omitempty"`
	ExpectedFail             int  `json:"expected_fail"`
	NewlyFiled               int  `json:"newly_filed,omitempty"`
	AlreadyInLibrary         int  `json:"already_in_library,omitempty"`
	SharedResolutionJobs     int  `json:"shared_resolution_jobs,omitempty"`
	Failed                   int  `json:"failed,omitempty"`
	IncludeNotRequested      bool `json:"include_not_requested"`
	NotRequestedExcluded     int  `json:"not_requested_excluded,omitempty"`
}

// ImportBackfillResult is stable machine output for `papio zotio import-backfill`.
type ImportBackfillResult struct {
	DryRun           bool                  `json:"dry_run"`
	Summary          ImportBackfillSummary `json:"summary"`
	WouldImport      []ImportBackfillItem  `json:"would_import"`
	AlreadyOwned     []ImportBackfillItem  `json:"already_owned"`
	ExpectedFail     []ImportBackfillItem  `json:"expected_fail"`
	NewlyFiled       []ImportBackfillItem  `json:"newly_filed,omitempty"`
	AlreadyInLibrary []ImportBackfillItem  `json:"already_in_library,omitempty"`
	Failed           []ImportBackfillItem  `json:"failed,omitempty"`
	Cursor           string                `json:"cursor,omitempty"`
	Truncated        bool                  `json:"truncated"`
}

// MarshalJSON normalizes list fields through agentjson so machine output never
// carries null row arrays and stays aligned with other papio agent surfaces.
func (r ImportBackfillResult) MarshalJSON() ([]byte, error) {
	type wire struct {
		DryRun           bool                  `json:"dry_run"`
		Summary          ImportBackfillSummary `json:"summary"`
		WouldImport      []ImportBackfillItem  `json:"would_import"`
		AlreadyOwned     []ImportBackfillItem  `json:"already_owned"`
		ExpectedFail     []ImportBackfillItem  `json:"expected_fail"`
		NewlyFiled       []ImportBackfillItem  `json:"newly_filed,omitempty"`
		AlreadyInLibrary []ImportBackfillItem  `json:"already_in_library,omitempty"`
		Failed           []ImportBackfillItem  `json:"failed,omitempty"`
		Cursor           string                `json:"cursor,omitempty"`
		Truncated        bool                  `json:"truncated"`
	}
	wouldImport, _ := agentjson.Truncate(r.WouldImport, 0)
	alreadyOwned, _ := agentjson.Truncate(r.AlreadyOwned, 0)
	expectedFail, _ := agentjson.Truncate(r.ExpectedFail, 0)
	newlyFiled, _ := agentjson.Truncate(r.NewlyFiled, 0)
	alreadyInLibrary, _ := agentjson.Truncate(r.AlreadyInLibrary, 0)
	failed, _ := agentjson.Truncate(r.Failed, 0)
	return json.Marshal(wire{
		DryRun:           r.DryRun,
		Summary:          r.Summary,
		WouldImport:      wouldImport,
		AlreadyOwned:     alreadyOwned,
		ExpectedFail:     expectedFail,
		NewlyFiled:       newlyFiled,
		AlreadyInLibrary: alreadyInLibrary,
		Failed:           failed,
		Cursor:           r.Cursor,
		Truncated:        r.Truncated,
	})
}

// ImportBackfillImporter plans and applies one ready job through the same path
// inline auto-import uses.
type ImportBackfillImporter interface {
	PlanAndApply(context.Context, string) (status, parentKey, attachmentKey string, err error)
}

// citationRepairer is the optional half of ImportBackfillImporter: an importer
// that can also close a job's citation-metadata gap before it is judged. It is
// deliberately not part of ImportBackfillImporter — a plain importer stays a
// valid caller, and this package never learns what a metadata source is.
type citationRepairer interface {
	EnsureCitationMetadata(ctx context.Context, jobID string) error
}

// CitationMetadataUnavailableError defers an import whose required citation
// lookup failed or was refused, without spending an import attempt.
type CitationMetadataUnavailableError struct {
	Err     error
	RetryAt time.Time
}

func (e *CitationMetadataUnavailableError) Error() string {
	return fmt.Sprintf("citation metadata lookup unavailable: %v", e.Err)
}

func (e *CitationMetadataUnavailableError) Unwrap() error { return e.Err }

// ImportBackfill selects stranded ready jobs oldest-first, classifies them, and
// optionally imports them through PlanAndApply. Dry-run is the default: no
// Zotero writes and no durable auto-import events unless Apply is true.
func (s *Service) ImportBackfill(ctx context.Context, req ImportBackfillRequest, importer ImportBackfillImporter) (*ImportBackfillResult, error) {
	if s == nil || s.Store == nil || s.Bundle == nil || s.Bundle.Jobs == nil {
		return nil, errors.New("zotio import-backfill is not configured")
	}
	if req.Apply {
		if s.CLI == nil {
			return nil, errors.New("zotio is not configured")
		}
		if _, err := s.CLI.Preflight(ctx); err != nil {
			return nil, err
		}
		if importer == nil {
			return nil, errors.New("zotio import-backfill apply requires an importer")
		}
	}
	limit := effectiveImportBackfillLimit(req.Limit)
	cursor := strings.TrimSpace(req.Cursor)
	if err := s.ValidateImportBackfillCursor(ctx, cursor); err != nil {
		return nil, err
	}

	excluded, err := s.countImportBackfillExcluded(ctx, req.IncludeNotRequested)
	if err != nil {
		return nil, err
	}

	candidates, truncated, err := s.listImportBackfillCandidates(ctx, req.IncludeNotRequested, cursor, limit)
	if err != nil {
		return nil, err
	}

	result := &ImportBackfillResult{
		DryRun:       !req.Apply,
		Truncated:    truncated,
		WouldImport:  []ImportBackfillItem{},
		AlreadyOwned: []ImportBackfillItem{},
		ExpectedFail: []ImportBackfillItem{},
		Summary: ImportBackfillSummary{
			IncludeNotRequested:  req.IncludeNotRequested,
			NotRequestedExcluded: excluded,
		},
	}
	if req.Apply {
		result.NewlyFiled = []ImportBackfillItem{}
		result.AlreadyInLibrary = []ImportBackfillItem{}
		result.Failed = []ImportBackfillItem{}
	}

	ownedParents, ownershipKnown, ownershipErr := s.resolveImportBackfillOwnership(ctx, candidates)
	if ownershipErr != nil {
		return nil, ownershipErr
	}
	if !ownershipKnown {
		result.Summary.AlreadyOwnedUndetermined = true
	} else {
		count := 0
		result.Summary.AlreadyOwned = &count
	}

	// One parent per job: classification records the owned parent, and an
	// apply outcome that names one replaces it rather than counting the same
	// job twice, so dry-run and apply count the same cohort alike.
	resolvedParents := make(map[string]string)

	for _, candidate := range candidates {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		// Repair a closeable metadata gap BEFORE classifying, because
		// classification is what decides never to call the importer at all.
		// A ready job with no citation title is classified expectedFail and
		// skipped at the switch below, so a repair that lives on the importer
		// can never run for the one class of job that needs it — the papers
		// that already exhausted their retry budget and are reachable only
		// through this operator-driven path.
		//
		// The repairer rides the importer papio already passes here rather than
		// arriving as a new parameter or service field: discovery stays out of
		// this package, and a caller that supplies no repairer keeps the old
		// behaviour exactly.
		if req.Apply {
			if repairer, ok := importer.(citationRepairer); ok {
				if err := repairer.EnsureCitationMetadata(ctx, candidate.JobID); err != nil {
					outcome := ImportBackfillItem{
						JobID: candidate.JobID, CreatedAt: candidate.CreatedAt,
						Status: "error", Error: importBackfillItemError(err),
					}
					var unavailable *CitationMetadataUnavailableError
					if errors.As(err, &unavailable) {
						outcome.Status = "queued"
						outcome.Reason = "citation_metadata_unavailable"
					}
					result.Summary.Failed++
					result.Failed = append(result.Failed, outcome)
					continue
				}
			}
		}
		class, reason, parentKey, classifyErr := s.classifyImportBackfillJob(ctx, candidate.JobID, ownedParents, ownershipKnown)
		if classifyErr != nil {
			return nil, classifyErr
		}
		item := ImportBackfillItem{
			JobID:     candidate.JobID,
			CreatedAt: candidate.CreatedAt,
			Reason:    reason,
			ParentKey: parentKey,
		}
		switch class {
		case importBackfillWouldImport:
			result.Summary.WouldImport++
			result.WouldImport = append(result.WouldImport, item)
		case importBackfillAlreadyOwned:
			if result.Summary.AlreadyOwned != nil {
				*result.Summary.AlreadyOwned++
			}
			if item.ParentKey != "" {
				resolvedParents[candidate.JobID] = item.ParentKey
			}
			result.AlreadyOwned = append(result.AlreadyOwned, item)
		case importBackfillExpectedFail:
			result.Summary.ExpectedFail++
			result.ExpectedFail = append(result.ExpectedFail, item)
		}

		if !req.Apply {
			continue
		}

		switch class {
		case importBackfillExpectedFail:
			item.Error = reason
			result.Summary.Failed++
			result.Failed = append(result.Failed, item)
			continue
		case importBackfillAlreadyOwned:
			status, appliedParent, attachmentKey, applyErr := importer.PlanAndApply(ctx, candidate.JobID)
			s.recordAutoImportEvent(ctx, candidate.JobID, status, appliedParent, attachmentKey, applyErr)
			outcome := ImportBackfillItem{
				JobID:     candidate.JobID,
				CreatedAt: candidate.CreatedAt,
				Status:    status,
				ParentKey: appliedParent,
			}
			if applyErr != nil {
				outcome.Status = "error"
				outcome.Error = importBackfillItemError(applyErr)
				result.Summary.Failed++
				result.Failed = append(result.Failed, outcome)
				continue
			}
			if importBackfillStatusAlreadyInLibrary(status) {
				outcome.Reason = "already_in_library"
				if outcome.ParentKey != "" {
					resolvedParents[candidate.JobID] = outcome.ParentKey
				}
				result.Summary.AlreadyInLibrary++
				result.AlreadyInLibrary = append(result.AlreadyInLibrary, outcome)
				continue
			}
			result.Summary.NewlyFiled++
			result.NewlyFiled = append(result.NewlyFiled, outcome)
			continue
		}

		status, appliedParent, attachmentKey, applyErr := importer.PlanAndApply(ctx, candidate.JobID)
		s.recordAutoImportEvent(ctx, candidate.JobID, status, appliedParent, attachmentKey, applyErr)
		outcome := ImportBackfillItem{
			JobID:     candidate.JobID,
			CreatedAt: candidate.CreatedAt,
			Status:    status,
			ParentKey: appliedParent,
		}
		if applyErr != nil {
			outcome.Status = "error"
			outcome.Error = importBackfillItemError(applyErr)
			result.Summary.Failed++
			result.Failed = append(result.Failed, outcome)
			continue
		}
		if importBackfillStatusAlreadyInLibrary(status) {
			outcome.Reason = "already_in_library"
			if outcome.ParentKey != "" {
				resolvedParents[candidate.JobID] = outcome.ParentKey
			}
			result.Summary.AlreadyInLibrary++
			result.AlreadyInLibrary = append(result.AlreadyInLibrary, outcome)
			continue
		}
		result.Summary.NewlyFiled++
		result.NewlyFiled = append(result.NewlyFiled, outcome)
	}

	result.Summary.SharedResolutionJobs = countSharedResolutionJobs(resolvedParents)
	result.Summary.Selected = len(candidates)
	if len(candidates) > 0 {
		result.Cursor = candidates[len(candidates)-1].JobID
	}
	return result, nil
}

type importBackfillClass int

const (
	importBackfillWouldImport importBackfillClass = iota
	importBackfillAlreadyOwned
	importBackfillExpectedFail
)

type importBackfillCandidate struct {
	JobID     string
	CreatedAt string
}

func effectiveImportBackfillLimit(requested int) int {
	if requested <= 0 {
		return ImportBackfillLimitDefault
	}
	if requested > importBackfillLimitMax {
		return importBackfillLimitMax
	}
	return requested
}

func (s *Service) listImportBackfillCandidates(ctx context.Context, includeNotRequested bool, cursor string, limit int) ([]importBackfillCandidate, bool, error) {
	rows, err := s.Store.DB().QueryContext(ctx, `
		SELECT j.id, j.created_at
		FROM jobs j
		WHERE j.state = 'ready'
		  AND j.acquisition_disposition = 'active'
		  AND EXISTS (
			SELECT 1
			FROM job_artifacts ja
			WHERE ja.job_id = j.id
			  AND ja.identity_result IN ('pass', 'user_confirmed')
		  )
		  AND NOT EXISTS (
			SELECT 1
			FROM events e
			WHERE e.job_id = j.id
			  AND e.kind = 'zotio.auto_import'
			  AND json_extract(e.detail_json, '$.status') IN ('applied', 'no_op', 'duplicate')
			  AND e.seq = (
				SELECT MAX(e2.seq)
				FROM events e2
				WHERE e2.job_id = j.id AND e2.kind = 'zotio.auto_import'
			  )
		  )
		  AND (
			json_extract(j.policy_json, '$.auto_import') = 1
			OR ? = 1
		  )
		  AND (
			? = ''
			OR (j.created_at, j.id) > (
				SELECT created_at, id FROM jobs WHERE id = ?
			)
		  )
		ORDER BY j.created_at ASC, j.id ASC
		LIMIT ?`,
		boolInt(includeNotRequested), cursor, cursor, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	candidates := make([]importBackfillCandidate, 0, limit+1)
	for rows.Next() {
		var candidate importBackfillCandidate
		if err := rows.Scan(&candidate.JobID, &candidate.CreatedAt); err != nil {
			return nil, false, err
		}
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	truncated := len(candidates) > limit
	if truncated {
		candidates = candidates[:limit]
	}
	return candidates, truncated, nil
}

func (s *Service) countImportBackfillExcluded(ctx context.Context, includeNotRequested bool) (int, error) {
	if includeNotRequested {
		return 0, nil
	}
	var count int
	err := s.Store.DB().QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM jobs j
		WHERE j.state = 'ready'
		  AND j.acquisition_disposition = 'active'
		  AND EXISTS (
			SELECT 1
			FROM job_artifacts ja
			WHERE ja.job_id = j.id
			  AND ja.identity_result IN ('pass', 'user_confirmed')
		  )
		  AND COALESCE(json_extract(j.policy_json, '$.auto_import'), 0) != 1
		  AND NOT EXISTS (
			SELECT 1
			FROM events e
			WHERE e.job_id = j.id
			  AND e.kind = 'zotio.auto_import'
			  AND json_extract(e.detail_json, '$.status') IN ('applied', 'no_op', 'duplicate')
			  AND e.seq = (
				SELECT MAX(e2.seq)
				FROM events e2
				WHERE e2.job_id = j.id AND e2.kind = 'zotio.auto_import'
			  )
		  )`).Scan(&count)
	return count, err
}

func (s *Service) classifyImportBackfillJob(ctx context.Context, jobID string, ownedParents map[string]string, ownershipKnown bool) (class importBackfillClass, reason, parentKey string, err error) {
	row, err := s.Bundle.Jobs.Get(ctx, jobID)
	if err != nil {
		return importBackfillExpectedFail, "", "", err
	}
	disposition, dispositionErr := s.Bundle.Jobs.Disposition(ctx, jobID)
	if dispositionErr != nil {
		return importBackfillExpectedFail, "", "", dispositionErr
	}
	if disposition.Disposition == job.DispositionArchived {
		return importBackfillExpectedFail, "archived", "", nil
	}
	if ownershipKnown {
		if parentKey = ownedParents[jobID]; parentKey != "" {
			return importBackfillAlreadyOwned, "already_in_library", parentKey, nil
		}
	}
	if _, _, exportErr := s.Bundle.Export(ctx, jobID, ""); exportErr != nil {
		info := ErrorInfoFrom(exportErr)
		reason = info.Hint
		if reason == "" {
			reason = SanitizeErrorHint(exportErr.Error())
		}
		return importBackfillExpectedFail, reason, "", nil
	}
	if strings.TrimSpace(row.ZotioItemKey) == "" {
		if !hasNewItemRoutingIdentifier(row.Work) {
			info := ErrorInfoFrom(WithErrorInfo(errors.New(newItemRoutingRefusal)))
			return importBackfillExpectedFail, info.Hint, "", nil
		}
	}
	return importBackfillWouldImport, "", "", nil
}

// resolveImportBackfillOwnership batches LookupWorks the same way apply does so
// dry-run can report real already-owned counts without one sync per job. For
// 200 jobs this is four LookupWorks calls (50 works each), each doing one
// mirror sync — roughly four syncs total, not 200. The returned error
// distinguishes a failed lookup from an unconfigured Zotio: callers report
// the former instead of blaming "not configured".
func (s *Service) resolveImportBackfillOwnership(ctx context.Context, candidates []importBackfillCandidate) (map[string]string, bool, error) {
	if s == nil || s.CLI == nil {
		return nil, false, nil
	}
	ownedParents := make(map[string]string, len(candidates))
	// Jobs that already carry a Zotero item key used to be dropped here, on the
	// reasoning that they take the existing-item route and so need no ownership
	// answer. The opposite is true: when that item ALREADY holds the paper's
	// PDF the job is finished, and skipping the check is what made papio retry
	// an upload forever. Measured on the operator's library: three papers whose
	// item carried papio's own artifact — filename byte-equal to the job's
	// artifact SHA-256 — were re-attached on every pass, and Zotero refused
	// every time because a library whose files live on the operator's own file
	// store has no route for adding a stored file to an item that exists.
	keyedJobs := make(map[string]string, len(candidates))
	const batchSize = 50
	batchJobs := make([]string, 0, batchSize)
	batchWorks := make([]LookupWork, 0, batchSize)
	var flushErr error
	flush := func() bool {
		if len(batchWorks) == 0 {
			return true
		}
		result, err := s.LookupWorks(ctx, LookupWorksRequest{Works: batchWorks})
		if err != nil {
			flushErr = err
			return false
		}
		for i, jobID := range batchJobs {
			if i >= len(result.Works) {
				break
			}
			if result.Works[i].Status == OwnershipOwnedWithPDF && result.Works[i].ItemKey != "" {
				ownedParents[jobID] = result.Works[i].ItemKey
			}
		}
		batchJobs = batchJobs[:0]
		batchWorks = batchWorks[:0]
		return true
	}
	for _, candidate := range candidates {
		row, err := s.Bundle.Jobs.Get(ctx, candidate.JobID)
		if err != nil {
			return nil, false, err
		}
		if key := strings.TrimSpace(row.ZotioItemKey); key != "" {
			keyedJobs[candidate.JobID] = key
			continue
		}
		if !hasNewItemRoutingIdentifier(row.Work) {
			continue
		}
		batchJobs = append(batchJobs, candidate.JobID)
		batchWorks = append(batchWorks, LookupWorkFrom(row.Work))
		if len(batchWorks) == batchSize {
			if !flush() {
				return nil, false, flushErr
			}
		}
	}
	if !flush() {
		return nil, false, flushErr
	}
	if err := s.markKeyedItemsHoldingPDF(ctx, keyedJobs, ownedParents); err != nil {
		return nil, false, err
	}
	return ownedParents, true, nil
}

// markKeyedItemsHoldingPDF answers ownership for jobs whose Zotero item is
// already known. It shares one definition of "holds a PDF" with the
// auto-import skip so the dry-run's prediction and apply's behaviour cannot
// diverge — they were two separate exclusions of the same jobs before. It
// returns an error instead of a bare false so a failed confirmation reads
// as the lookup failure it is, not as an unconfigured Zotio.
func (s *Service) markKeyedItemsHoldingPDF(ctx context.Context, keyedJobs, ownedParents map[string]string) error {
	if len(keyedJobs) == 0 {
		return nil
	}
	keys := make([]string, 0, len(keyedJobs))
	for _, key := range keyedJobs {
		keys = append(keys, key)
	}
	holding, known := s.itemsConfirmedHoldingPDF(ctx, keys)
	if !known {
		return fmt.Errorf("reading zotio item attachments for keyed jobs")
	}
	for jobID, key := range keyedJobs {
		if holding[key] {
			ownedParents[jobID] = key
		}
	}
	return nil
}

func importBackfillStatusAlreadyInLibrary(status string) bool {
	switch status {
	case "no_op", "duplicate":
		return true
	default:
		return false
	}
}

func importBackfillItemError(err error) string {
	message := SanitizeErrorHint(err.Error())
	if message != "" {
		return message
	}
	return ErrorInfoFrom(err).Hint
}

// countSharedResolutionJobs counts the jobs beyond the first that resolved to
// each parent. resolvedParents maps a job id to its parent key.
func countSharedResolutionJobs(resolvedParents map[string]string) int {
	parentCounts := make(map[string]int, len(resolvedParents))
	for _, parent := range resolvedParents {
		parentCounts[parent]++
	}
	shared := 0
	for _, count := range parentCounts {
		if count > 1 {
			shared += count - 1
		}
	}
	return shared
}

func (s *Service) recordAutoImportEvent(ctx context.Context, jobID, status, parentKey, attachmentKey string, err error) {
	if s == nil || s.Bundle == nil || s.Bundle.Jobs == nil {
		return
	}
	eventCtx := context.WithoutCancel(ctx)
	detail := map[string]any{"parent_key": parentKey, "attachment_key": attachmentKey}
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		info := ErrorInfoFrom(err)
		detail["status"] = "error"
		detail["error_type"] = fmt.Sprintf("%T", err)
		detail["error_class"] = info.Class
		if info.Hint != "" {
			detail["error_hint"] = info.Hint
		}
		if info.HTTPStatus != 0 {
			detail["error_http_status"] = info.HTTPStatus
		}
		message := SanitizeErrorHint(err.Error())
		if message != "" {
			detail["error_message"] = message
			if info.Hint == "" {
				detail["error_hint"] = message
			}
		}
	} else {
		detail["status"] = status
		if status == "duplicate" {
			detail["reason"] = "already_in_library"
		}
	}
	_ = s.Bundle.Jobs.RecordEvent(eventCtx, jobID, "zotio.auto_import", detail)
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

// ValidateImportBackfillCursor reports whether a cursor still anchors a job row.
func (s *Service) ValidateImportBackfillCursor(ctx context.Context, cursor string) error {
	cursor = strings.TrimSpace(cursor)
	if cursor == "" {
		return nil
	}
	if !strings.HasPrefix(cursor, "job_") {
		return fmt.Errorf("invalid import-backfill cursor %q", cursor)
	}
	var id string
	err := s.Store.DB().QueryRowContext(ctx, `SELECT id FROM jobs WHERE id = ?`, cursor).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("import-backfill cursor %q not found", cursor)
	}
	return err
}
