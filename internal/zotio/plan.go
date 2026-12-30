// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package zotio

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"papio/internal/job"
	"papio/internal/store"
	"papio/internal/work"
)

const (
	ZotioPlanSchemaVersion = "papio-zotio-plan/1"
	applyClaimLease        = 15 * time.Minute
)

var planIDRE = regexp.MustCompile(`^zplan_[a-f0-9]{26}$`)

var materializeLocks = struct {
	sync.Mutex
	locks map[string]*materializeLock
}{locks: make(map[string]*materializeLock)}

type materializeLock struct {
	mu   sync.Mutex
	refs int
}

// lockMaterializeTarget serializes callers staging the same target path and
// returns the release. Staging targets embed a job ID and an artifact digest,
// so they are lifetime-unique and the registry entry must not outlive its
// holders. The reference count is what makes deletion safe: deleting right
// after Unlock would leave a waiter parked on the removed mutex while a later
// caller for the same path created a second one, so both would materialize the
// same target concurrently.
func lockMaterializeTarget(path string) func() {
	materializeLocks.Lock()
	lock := materializeLocks.locks[path]
	if lock == nil {
		lock = &materializeLock{}
		materializeLocks.locks[path] = lock
	}
	lock.refs++
	materializeLocks.Unlock()

	lock.mu.Lock()
	return func() {
		lock.mu.Unlock()
		materializeLocks.Lock()
		lock.refs--
		if lock.refs == 0 {
			delete(materializeLocks.locks, path)
		}
		materializeLocks.Unlock()
	}
}

// Plan is papio's immutable confirmation object around one exact Zotio preview.
type Plan struct {
	SchemaVersion      string          `json:"schema_version"`
	ID                 string          `json:"id"`
	JobID              string          `json:"job_id"`
	Route              string          `json:"route"`
	BundlePath         string          `json:"bundle_path"`
	ArtifactPath       string          `json:"artifact_path"`
	ArtifactSHA256     string          `json:"artifact_sha256"`
	ManifestPath       string          `json:"manifest_path,omitempty"`
	ExpectedParentKey  string          `json:"expected_parent_key,omitempty"`
	CollectionIsKey    bool            `json:"collection_is_key,omitempty"`
	DOI                string          `json:"doi,omitempty"`
	AttachmentMode     string          `json:"attachment_mode"`
	Collection         string          `json:"collection,omitempty"`
	PreviewArgs        []string        `json:"preview_args"`
	ApplyArgs          []string        `json:"apply_args"`
	Preview            json.RawMessage `json:"preview"`
	CreatedAt          string          `json:"created_at"`
	ConfirmationSHA256 string          `json:"confirmation_sha256"`
	// ManifestSHA256 binds the manifest bytes zotio will apply to this plan.
	// The plan names its manifest only by path, so the confirmation digest
	// covers the manifest only through this field, and Apply refuses a
	// manifest that no longer hashes to it.
	ManifestSHA256 string `json:"manifest_sha256,omitempty"`
	// CollectionKey is the policy collection the new item's manifest carries,
	// so the desktop save files it (describeNewItem). Empty means the item is
	// filed after the import, as every item was before.
	CollectionKey string `json:"collection_key,omitempty"`
	// SavesDOIAndAbstract reports that the new item's manifest carries both a
	// DOI and an abstract, so a desktop save leaves the post-import enrichment
	// nothing to fill.
	SavesDOIAndAbstract bool `json:"saves_doi_and_abstract,omitempty"`
}

// ApplyResult is the durable outcome returned on both first apply and replay.
type ApplyResult struct {
	PlanID          string          `json:"plan_id"`
	JobID           string          `json:"job_id"`
	Status          string          `json:"status"`
	ParentKey       string          `json:"parent_key,omitempty"`
	AttachmentKey   string          `json:"attachment_key,omitempty"`
	AppliedAt       string          `json:"applied_at"`
	Error           string          `json:"error,omitempty"`
	Zotio           json.RawMessage `json:"zotio"`
	receiptRequired bool
}

type mutationEnvelope struct {
	OK   bool   `json:"ok"`
	Mode string `json:"mode"`
	Plan struct {
		Summary struct {
			Planned int `json:"planned"`
			NoOp    int `json:"no_op"`
			Invalid int `json:"invalid"`
		} `json:"summary"`
	} `json:"plan"`
	Result *struct {
		Summary struct {
			Applied   int `json:"applied"`
			NoOp      int `json:"no_op"`
			Conflicts int `json:"conflicts"`
			Failed    int `json:"failed"`
		} `json:"summary"`
		Items []struct {
			Key    string `json:"key"`
			Status string `json:"status"`
			Reason any    `json:"reason"`
		} `json:"items"`
	} `json:"result"`
}

type importManifest struct {
	SchemaVersion int `json:"schema_version"`
	Entries       []struct {
		Path           string `json:"path"`
		Classification string `json:"classification"`
		Action         string `json:"action"`
		MatchedKey     string `json:"matched_key"`
		IdentifierType string `json:"identifier_type"`
		Identifier     string `json:"identifier"`
		Status         string `json:"status"`
		Note           string `json:"note"`
	} `json:"entries"`
}

// PlanJobs previews one exact Zotio mutation per ready papio job and records it
// in the exports ledger. Existing equivalent plans are returned idempotently.
func (s *Service) PlanJobs(ctx context.Context, jobIDs []string) ([]*Plan, error) {
	if err := s.requirePlanServices(); err != nil {
		return nil, err
	}
	if len(jobIDs) == 0 || len(jobIDs) > 50 {
		return nil, fmt.Errorf("plan requires 1..50 job IDs")
	}
	if _, err := s.CLI.Preflight(ctx); err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(jobIDs))
	plans := make([]*Plan, 0, len(jobIDs))
	for _, id := range jobIDs {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return nil, fmt.Errorf("job IDs must be nonempty and unique")
		}
		seen[id] = true
		// A missing or changed manifest cannot retire an outstanding save.
		plan, err := s.priorDelivery(ctx, id)
		if err == nil && plan == nil {
			plan, err = s.planJob(ctx, id, "")
		}
		if err != nil {
			return nil, fmt.Errorf("planning job %s: %w", id, err)
		}
		plans = append(plans, plan)
	}
	return plans, nil
}

func (s *Service) planJob(ctx context.Context, jobID, missingParent string) (*Plan, error) {
	row, err := s.Bundle.Jobs.Get(ctx, jobID)
	if err != nil {
		return nil, err
	}
	bundlePath, acquisition, err := s.Bundle.Export(ctx, jobID, "")
	if err != nil {
		return nil, err
	}
	artifactPath := filepath.Join(filepath.Dir(bundlePath), filepath.FromSlash(acquisition.Artifact.Path))
	attachmentMode := s.attachmentMode()
	collection := strings.TrimSpace(row.Policy.Collection)
	// A job whose earlier create committed an item attaches to that item and
	// never creates another (committed.go).
	itemKey := acquisition.ZotioItemKey
	if itemKey == "" {
		if itemKey, err = s.committedParentKey(ctx, jobID, row.Work); err != nil {
			return nil, err
		}
	}
	if itemKey == "" {
		// An exact ownership match is stronger than the PDF resolver's
		// guess. In particular, a manifest create would duplicate this item.
		itemKey = missingParent
	}
	// The route belongs in the key, and the two branches below ask for different
	// ones, so it is resolved before the lookup rather than inside them.
	planRoute := newItemRoute(attachmentMode)
	if itemKey != "" {
		planRoute = existingItemRoute(attachmentMode)
	}
	idempotencyKey := planIdempotencyKey(jobID, acquisition.Artifact.SHA256, attachmentMode, collection, planRoute)
	if existing, err := s.recordedPlan(ctx, idempotencyKey); err != nil {
		return nil, err
	} else if existing != nil {
		stale, err := s.planManifestUnresolved(existing)
		if err != nil {
			return nil, err
		}
		// A stored new-item plan and an existing-item plan both ask for the
		// connector, so they share a key: a cached create is stale once the
		// job has an item to attach to.
		stale = stale || (itemKey != "" && existing.Route == "manifest_create")
		if stale {
			// Safe to invalidate: an unresolved manifest entry means Zotio
			// selected zero import operations (selected=0, planned=0), so no
			// Zotero mutation was attempted for this cached routing decision.
			// That is unlike ambiguous apply, where the mutation may have
			// succeeded before the deadline and invalidating would let PlanJobs
			// re-derive a fresh mutation for the same file, risking duplicate
			// attachment or duplicate library entry.
			if err := s.invalidatePlan(ctx, existing); err != nil {
				return nil, err
			}
		} else {
			return existing, nil
		}
	}

	plan := &Plan{
		SchemaVersion:  ZotioPlanSchemaVersion,
		ID:             job.NewID("zplan"),
		JobID:          jobID,
		BundlePath:     bundlePath,
		ArtifactPath:   artifactPath,
		ArtifactSHA256: acquisition.Artifact.SHA256,
		DOI:            acquisition.Identity.DOI,
		CreatedAt:      s.now().UTC().Format(time.RFC3339),
		AttachmentMode: attachmentMode,
		Collection:     collection,
	}
	if itemKey != "" {
		if !keyRE.MatchString(itemKey) {
			return nil, fmt.Errorf("invalid Zotero item key %q", itemKey)
		}
		// Missing-PDF queue jobs carry an existing Zotio item and a collection
		// key. Direct acquisitions normally have no item key, so a key-shaped
		// collection name remains a name and is filed. The unsupported case of
		// supplying both an explicit item key and a key-shaped collection name
		// remains ambiguous.
		plan.CollectionIsKey = acquisition.ZotioItemKey != "" && keyRE.MatchString(collection)
		plan.Route = "existing_item"
		plan.ExpectedParentKey = itemKey
		// "stored" mode here used to have no route to choose: attaching to an
		// item that already exists went through the Zotero Web API, which
		// uploads into Zotero's own file storage and consumes that plan whatever
		// the operator configured inside Zotero. On a WebDAV library zotio
		// refused it outright, so 13 of 161 plans on the machine where this was
		// measured had nowhere to go. The connector route closes that: zotio
		// creates a throwaway parent plus the file in one desktop session, moves
		// the attachment onto this item, and trashes the throwaway.
		//
		// A preview creates nothing and needs no running connector, so the
		// two-phase plan shape is unchanged; the apply needs Zotero desktop.
		// zotio titles the attachment from the filename it is handed, so papio
		// stages a readable copy rather than passing its own content-addressed
		// path. A cached plan keeps whatever path it recorded: the argv is the
		// mutation, and re-deriving one that zotio may already have applied is
		// the duplicate-paper risk this file guards everywhere else.
		staged, err := s.stageAttachment(plan, row.Work)
		if err != nil {
			return nil, err
		}
		attach := []string{"attachments", "add", itemKey, staged, "--mode", attachmentMode}
		if planRoute != "" {
			attach = append(attach, "--via", planRoute)
		}
		plan.PreviewArgs = append([]string{"--agent"}, attach...)
		plan.ApplyArgs = append([]string{"--agent", "--yes"}, attach...)
	} else {
		if !hasNewItemRoutingIdentifier(row.Work) {
			return nil, errors.New(newItemRoutingRefusal)
		}
		if err := s.CLI.Sync(ctx); err != nil {
			return nil, fmt.Errorf("refreshing Zotio library before deduplication: %w", err)
		}
		manifestJSON, manifest, err := s.resolveManifest(ctx, plan, row.Work)
		if err != nil {
			return nil, err
		}
		if manifestIsUnresolved(manifest) {
			if manifestJSON, manifest, err = s.describeUnresolved(ctx, row.Work, manifestJSON, manifest); err != nil {
				return nil, err
			}
		}
		plan.Route, plan.ExpectedParentKey, err = manifestRoute(manifest)
		if err != nil {
			return nil, err
		}
		// Only a desktop save can file and describe the item before the Web
		// API has it. A linked-file create goes through the Web API, where the
		// follow-ups find the new item at once.
		if plan.Route == "manifest_create" && planRoute == "connector" {
			if manifestJSON, err = s.describeNewItem(ctx, plan, row, manifestJSON); err != nil {
				return nil, err
			}
		}
		if plan.ManifestPath, plan.ManifestSHA256, err = s.writeManifest(plan, manifestJSON); err != nil {
			return nil, err
		}
		// Never "--via web": see newItemRoute for what that route did to a
		// WebDAV operator's storage plan, and why "auto" went too.
		importArgs := []string{"import", "apply", plan.ManifestPath, "--attach-mode", attachmentMode}
		if planRoute != "" {
			importArgs = append([]string{"--via", planRoute}, importArgs...)
		}
		plan.PreviewArgs = append([]string{"--agent"}, importArgs...)
		plan.ApplyArgs = append([]string{"--agent", "--yes"}, importArgs...)
	}

	preview, err := s.CLI.RunJSON(ctx, plan.PreviewArgs...)
	if connectorCreate(plan) && storedImportReplay(preview) {
		// The preview found a prior save or intent. This plan can only read
		// its receipt, even if the installed zotio changes before Apply.
		plan.ApplyArgs = receiptArgs(plan)
	} else if err != nil {
		return nil, fmt.Errorf("previewing Zotio mutation: %w", err)
	} else if err := validatePreview(preview); err != nil {
		return nil, err
	}
	plan.Preview = preview
	plan.ConfirmationSHA256, err = planDigest(plan)
	if err != nil {
		return nil, err
	}
	path, err := s.writePlan(plan)
	if err != nil {
		return nil, err
	}
	recorded, err := s.recordPlan(ctx, idempotencyKey, path, plan)
	if err != nil {
		return nil, err
	}
	return recorded, nil
}

// Apply verifies the immutable plan, artifact content address, and explicit
// confirmation digest before invoking Zotio with --yes. Replays return the
// recorded result without another Zotero write.
func (s *Service) Apply(ctx context.Context, planID, confirmation string) (*ApplyResult, error) {
	if err := s.requirePlanServices(); err != nil {
		return nil, err
	}
	preflight, err := s.CLI.Preflight(ctx)
	if err != nil {
		return nil, err
	}
	plan, err := s.LoadPlan(planID)
	if err != nil {
		return nil, err
	}
	disposition, err := s.Bundle.Jobs.Disposition(ctx, plan.JobID)
	if err != nil {
		return nil, err
	}
	if disposition.Disposition == job.DispositionArchived {
		return nil, fmt.Errorf("%w: acquisition is archived; restore it before filing", job.ErrConflict)
	}
	if err := s.checkDelivery(ctx, plan.JobID, plan.ArtifactSHA256); err != nil {
		return nil, err
	}
	if confirmation != plan.ConfirmationSHA256 {
		return nil, fmt.Errorf("confirmation SHA-256 does not match plan %s", plan.ID)
	}
	if err := verifyFileSHA256(plan.ArtifactPath, plan.ArtifactSHA256); err != nil {
		return nil, fmt.Errorf("verifying planned artifact: %w", err)
	}
	ledgerCtx := context.WithoutCancel(ctx)
	idempotencyKey := "zotio_apply:" + plan.ID + ":" + confirmation
	if err := s.expireStaleClaim(ledgerCtx, idempotencyKey, plan); err != nil {
		return nil, err
	}
	existing, err := s.recordedApply(ledgerCtx, idempotencyKey)
	if err != nil {
		return nil, err
	}
	receipts := connectorCreate(plan) && supportsReceipts(preflight)
	previewRefused := plan.Route == "manifest_create" && storedImportReplay(plan.Preview)
	if existing != nil && existing.Status == "ambiguous" {
		if receipts || previewRefused || existing.receiptRequired || storedImportReplay(existing.Zotio) {
			existing, err = s.settleConnectorReceipt(ctx, plan, idempotencyKey, existing, receipts)
		} else {
			existing, err = s.settleAmbiguousApply(ctx, plan, idempotencyKey, existing)
		}
		if err != nil {
			return nil, err
		}
	}
	if existing != nil {
		return s.finishRecordedApply(ctx, plan, existing)
	}
	if receipts || previewRefused {
		if err := s.verifyConnectorContent(plan); err != nil {
			return nil, err
		}
	} else if stale, err := s.planManifestUnresolved(plan); err != nil {
		return nil, err
	} else if stale {
		if err := s.invalidatePlan(ledgerCtx, plan); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("cached Zotio plan %s references an unresolved manifest; replan required", plan.ID)
	} else if err := verifyPlanManifest(plan); err != nil {
		return nil, err
	}
	if err := s.refuseCreateAfterCommit(ledgerCtx, plan); err != nil {
		return nil, err
	}
	// The epoch must predate the import it bounds: the daemon serves the
	// socket before its first maintenance pass, so an import that crashes
	// before that pass would otherwise be older than the epoch that pass
	// writes and fall outside the repair scan for good.
	if err := s.ensureFollowUpEpoch(ledgerCtx); err != nil {
		return nil, fmt.Errorf("recording the Zotio follow-up epoch: %w", err)
	}
	claimed, err := s.claimApply(ledgerCtx, idempotencyKey, plan.JobID, receipts || previewRefused)
	if err != nil {
		return nil, err
	}
	if !claimed {
		result, recordErr := s.recordedApply(ledgerCtx, idempotencyKey)
		if recordErr != nil {
			return nil, recordErr
		}
		if result != nil {
			if result.Status == "ambiguous" {
				return nil, unconfirmedApplyError(plan.ID, result, "")
			}
			return s.finishRecordedApply(ctx, plan, result)
		}
		// Another worker holds the reservation but has not recorded a result
		// yet: the mutation is in flight. Returning (nil,nil) would let
		// PlanAndApply synthesize a spurious 'failed' while the real Zotero
		// write is still running, which outer retry could turn into a duplicate
		// or contended mutation. Surface an explicit retryable conflict.
		return nil, WithErrorInfo(fmt.Errorf("Zotio apply reservation for plan %s is in progress: %w", plan.ID, job.ErrConflict))
	}
	if previewRefused {
		return s.recoverStoredSave(ctx, plan, idempotencyKey, plan.Preview, storedImportFound, receipts)
	}
	out, commandErr := s.CLI.RunJSON(ctx, plan.ApplyArgs...)
	if connectorCreate(plan) && storedImportReplay(out) {
		return s.recoverStoredSave(ctx, plan, idempotencyKey, out, storedImportFound, receipts)
	}
	if receipts && attachmentUnconfirmed(out) {
		// Dropping this plan would also delete the manifest that locates the
		// receipt, and the next pass could attach the same PDF twice.
		return s.recoverStoredSave(ctx, plan, idempotencyKey, out, "Zotero desktop did not confirm the saved PDF", receipts)
	}
	var envelope *mutationEnvelope
	if commandErr != nil {
		applyErr := fmt.Errorf("applying Zotio mutation: %w", commandErr)
		message, known := mutationFailure(out)
		if known {
			applyErr = fmt.Errorf("applying Zotio mutation: %s", message)
		}
		if errors.Is(commandErr, context.DeadlineExceeded) || errors.Is(commandErr, context.Canceled) || errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.Canceled) {
			return nil, s.recordAmbiguousApply(ctx, idempotencyKey, plan, out, applyErr)
		}
		if evidence := committedCreateEvidence(out); plan.Route == "manifest_create" && evidence != nil {
			return nil, s.recordCommittedCreate(ctx, idempotencyKey, plan, out, evidence, applyErr)
		}
		if !known {
			decoded, decodeErr := decodeApply(out)
			switch {
			case decodeErr == nil:
				// zotio reported every operation done and then exited with an
				// error: the envelope, not the exit status, says what Zotero
				// holds. Recording a failure would drop the plan and let the
				// next pass write the mutation again.
				log.Printf("papio: Zotio apply for job %s reported success but exited with an error: %v", plan.JobID, commandErr)
				envelope = decoded
			case !isDefiniteFailure(commandErr):
				// No apply outcome came back and zotio did not stop of its own
				// accord (a signal, an output cap, unreadable output, or stray
				// JSON before a kill): Zotero may already hold the mutation.
				// Dropping the plan would let the next pass create the item
				// again.
				return nil, s.recordAmbiguousApply(ctx, idempotencyKey, plan, out, applyErr)
			}
		}
		if envelope == nil {
			failure := s.recordFailedApplyAndInvalidatePlan(ctx, idempotencyKey, plan, out, applyErr)
			if plan.CollectionKey != "" && desktopTargetMissing(out) {
				// zotio refused before saving anything, and the plan is gone, so
				// the next plan can safely leave the collection to the follow-up.
				if err := s.deferCollectionFiling(ctx, plan); err != nil {
					log.Printf("papio: deferring Zotio collection filing for job %s: %v", plan.JobID, err)
				}
				return nil, fmt.Errorf("%w: %w", errFilingTargetMissing, failure)
			}
			return nil, failure
		}
	} else if envelope, err = decodeApply(out); err != nil {
		applyErr := fmt.Errorf("decoding Zotio apply result: %w", err)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.Canceled) {
			return nil, s.recordAmbiguousApply(ctx, idempotencyKey, plan, out, applyErr)
		}
		if evidence := committedCreateEvidence(out); plan.Route == "manifest_create" && evidence != nil {
			return nil, s.recordCommittedCreate(ctx, idempotencyKey, plan, out, evidence, applyErr)
		}
		if _, known := mutationFailure(out); !known {
			// Not an apply envelope at all, so it says nothing about what
			// the mutation did.
			return nil, s.recordAmbiguousApply(ctx, idempotencyKey, plan, out, applyErr)
		}
		return nil, s.recordFailedApplyAndInvalidatePlan(ctx, idempotencyKey, plan, out, applyErr)
	}
	result := &ApplyResult{
		PlanID:    plan.ID,
		JobID:     plan.JobID,
		Status:    "applied",
		ParentKey: plan.ExpectedParentKey,
		AppliedAt: s.now().UTC().Format(time.RFC3339),
		Zotio:     out,
	}
	if err := s.confirmDelivery(ctx, plan, envelope, result); err != nil {
		if envelope.Result.Summary.Applied == 0 && envelope.Result.Summary.NoOp == 0 && len(envelope.Result.Items) == 1 && envelope.Result.Items[0].Status == "skipped" {
			return nil, s.recordFailedApplyAndInvalidatePlan(ctx, idempotencyKey, plan, out, err)
		}
		// An incomplete receipt may follow a committed write. Reconcile it
		// against Zotero, never blindly repeat even the same connector save.
		return nil, s.recordAmbiguousApply(ctx, idempotencyKey, plan, out, unconfirmedApplyError(plan.ID, nil, err.Error()))
	}
	// The write to Zotero has happened; neither the record nor the job's
	// transition may be lost to a cancelled caller.
	if err := s.recordApply(ledgerCtx, idempotencyKey, result); err != nil {
		return nil, err
	}
	if err := s.markImported(ledgerCtx, result); err != nil {
		return nil, err
	}
	// The import is durable; a follow-up recording failure stays unmarked
	// for maintenance instead of failing the apply.
	if err := s.followUp(ctx, plan, result); err != nil {
		log.Printf("papio: finishing Zotio follow-ups of job %s: %v", plan.JobID, err)
	}
	return result, nil
}

func (s *Service) finishRecordedApply(ctx context.Context, plan *Plan, result *ApplyResult) (*ApplyResult, error) {
	if err := s.completeFollowUps(ctx, plan, result); err != nil {
		log.Printf("papio: completing Zotio follow-ups of job %s: %v", plan.JobID, err)
	}
	if err := s.markImported(context.WithoutCancel(ctx), result); err != nil {
		return nil, err
	}
	return result, nil
}

// markImported advances the acquisition lifecycle once the Zotero write is
// durably recorded: ready -> imported, carrying the item keys in the
// transition detail so reports need no exports-table access. A conflict means
// another actor (or an earlier replay) already moved the job — fine either
// way, the exports ledger stays the durable source of truth.
func (s *Service) markImported(ctx context.Context, result *ApplyResult) error {
	if result == nil || result.JobID == "" {
		return nil
	}
	switch result.Status {
	case "applied", "no_op", "duplicate":
	default:
		return nil
	}
	err := s.Bundle.Jobs.Transition(ctx, result.JobID, job.StateReady, job.StateImported, map[string]any{
		"status":         result.Status,
		"parent_key":     result.ParentKey,
		"attachment_key": result.AttachmentKey,
	})
	if errors.Is(err, job.ErrConflict) {
		return nil
	}
	return err
}

// fileCollection applies the optional policy filing after the import has been
// durably recorded. Filing is deliberately best-effort: an attachment/import
// must not be rolled back because a collection write cannot be completed.
// It reports whether it asked zotio to file, which is when it records an event.
// The error reports whether that event was durably recorded: a recording
// failure leaves the job without its completion marker so maintenance can
// finish it instead of losing it.
func (s *Service) fileCollection(ctx context.Context, plan *Plan, result *ApplyResult) (bool, error) {
	if plan == nil || result == nil || result.ParentKey == "" {
		return false, nil
	}
	collection := strings.TrimSpace(plan.Collection)
	if collection == "" {
		return false, nil
	}
	if plan.CollectionIsKey {
		// A missing-PDF queue filter is a Zotero collection key. The existing
		// parent already belongs to that collection; filing accepts names only.
		return false, nil
	}
	detail := map[string]any{"collection": collection}
	if out, err := s.CLI.RunJSON(ctx, "--agent", "--yes", "items", "add-to-collection", result.ParentKey, "--collection-name", collection); err != nil {
		recordFollowUpFailure(detail, err, out)
	} else {
		detail["status"] = "applied"
	}
	if err := s.Bundle.Jobs.RecordEvent(context.WithoutCancel(ctx), plan.JobID, followUpCollectionFiling, detail); err != nil {
		return true, fmt.Errorf("recording Zotio collection filing: %w", err)
	}
	return true, nil
}

// enrichAutoImportedParent fills only missing DOI and abstract metadata after a
// successful policy-driven auto-import. It deliberately does not request any
// OA-PDF remediation or validation mode, and its failure cannot undo the import.
// It reports whether it asked zotio to enrich, which is when it records an event.
// The error reports whether that event was durably recorded: a recording
// failure leaves the job without its completion marker so maintenance can
// finish it instead of losing it.
func (s *Service) enrichAutoImportedParent(ctx context.Context, plan *Plan, result *ApplyResult) (bool, error) {
	if !s.autoEnrichApplies(ctx, plan, result) {
		return false, nil
	}
	detail := map[string]any{
		"parent_key": result.ParentKey,
		"summary":    "filled missing DOI and abstract metadata",
	}
	if out, err := s.CLI.RunJSON(ctx,
		"--agent", "--yes", "items", "enrich",
		"--missing-doi", "--missing-abstract", "--keys", result.ParentKey,
	); err != nil {
		detail["summary"] = "metadata enrichment failed"
		recordFollowUpFailure(detail, err, out)
	} else {
		detail["status"] = "applied"
	}
	if err := s.Bundle.Jobs.RecordEvent(context.WithoutCancel(ctx), plan.JobID, followUpEnrich, detail); err != nil {
		return true, fmt.Errorf("recording Zotio enrich: %w", err)
	}
	return true, nil
}

// autoEnrichApplies reports whether a successful import gets the post-import
// enrichment: auto-enrich is on and the job's policy asked for auto-import.
func (s *Service) autoEnrichApplies(ctx context.Context, plan *Plan, result *ApplyResult) bool {
	if !s.AutoEnrich || plan == nil || result == nil || result.Status != "applied" || result.ParentKey == "" {
		return false
	}
	row, err := s.Bundle.Jobs.Get(ctx, plan.JobID)
	return err == nil && row.Policy.AutoImport
}

// recordFollowUpFailure adds a failed follow-up's classification to its event
// detail. It classifies the mutation envelope zotio printed on stdout as well
// as the error line: a mutation names its per-item cause, such as the Web
// API's 404, only in the envelope, while its error line says just "mutation
// incomplete". A 404 is the one failure FollowUpRetrier repeats, so its hint
// says why instead of repeating the status.
func recordFollowUpFailure(detail map[string]any, err error, out json.RawMessage) {
	info := ErrorInfoFrom(WithErrorInfo(err, out))
	if info.HTTPStatus == http.StatusNotFound {
		info.Hint = webAPINotSyncedHint
	}
	detail["status"] = "error"
	detail["error_type"] = fmt.Sprintf("%T", err)
	detail["error_class"] = info.Class
	if info.Hint != "" {
		detail["error_hint"] = info.Hint
	}
	if info.HTTPStatus != 0 {
		detail["error_http_status"] = info.HTTPStatus
	}
}

// PlanAndApply creates an immutable plan for one ready job and immediately
// applies that exact plan. Both steps use the exports-ledger idempotency keys,
// so replays do not issue a second Zotero mutation.
func (s *Service) PlanAndApply(ctx context.Context, jobID string) (status, parentKey, attachmentKey string, err error) {
	if err := s.requirePlanServices(); err != nil {
		return "failed", "", "", err
	}
	plan, err := s.priorDelivery(ctx, jobID)
	if err != nil {
		return "failed", "", "", err
	}
	if plan == nil {
		var skip bool
		status, parentKey, skip, err = s.skipOwnedReadyImport(ctx, jobID)
		if skip || err != nil {
			return status, parentKey, "", err
		}
	}
	plan, result, err := s.planAndApplyOnce(ctx, jobID, plan, parentKey)
	if errors.Is(err, errFilingTargetMissing) {
		// Zotero desktop could not see the policy collection, so zotio saved
		// nothing. Apply has dropped that plan and recorded the filing as
		// deferred, so this plan leaves the collection to the follow-up.
		plan, result, err = s.planAndApplyOnce(ctx, jobID, nil, "")
	} else if errors.Is(err, errReplanRequired) {
		// Reconciliation retired a settled plan. Keep the known parent;
		// supersedeCommittedCreate records it separately for a create.
		plan, result, err = s.planAndApplyOnce(ctx, jobID, nil, plan.ExpectedParentKey)
	}
	if plan == nil {
		return "failed", "", "", err
	}
	if result == nil {
		if err == nil {
			err = errors.New("applying Zotio auto-import returned no result")
		}
		return "failed", plan.ExpectedParentKey, "", err
	}
	return result.Status, result.ParentKey, result.AttachmentKey, err
}

func (s *Service) planAndApplyOnce(ctx context.Context, jobID string, plan *Plan, missingParent string) (*Plan, *ApplyResult, error) {
	if plan == nil {
		if _, err := s.CLI.Preflight(ctx); err != nil {
			return nil, nil, err
		}
		var err error
		plan, err = s.planJob(ctx, jobID, missingParent)
		if err != nil {
			return nil, nil, fmt.Errorf("planning job %s: %w", jobID, err)
		}
	}
	result, err := s.Apply(ctx, plan.ID, plan.ConfirmationSHA256)
	return plan, result, err
}

// skipOwnedReadyImport short-circuits auto-import when Zotio's mirror already
// holds a parent item with a PDF for the job's identifiers. This avoids bundle
// export for DOI-only requests and records a duplicate outcome instead of an
// error when the library already has the paper.
func (s *Service) skipOwnedReadyImport(ctx context.Context, jobID string) (status, parentKey string, skip bool, err error) {
	disposition, dispositionErr := s.Bundle.Jobs.Disposition(ctx, jobID)
	if dispositionErr != nil {
		return "", "", false, dispositionErr
	}
	if disposition.Disposition == job.DispositionArchived {
		return "", "", false, job.ErrConflict
	}
	row, err := s.Bundle.Jobs.Get(ctx, jobID)
	if err != nil {
		return "", "", false, err
	}
	if err := s.checkDelivery(ctx, jobID, row.ArtifactSHA256); err != nil {
		return "", "", false, err
	}
	// A committed create can carry an exact parent even before an identifier
	// search can see it. Check that specific parent before attaching again.
	key := strings.TrimSpace(row.ZotioItemKey)
	if key == "" {
		key, err = s.committedParentKey(ctx, jobID, row.Work)
		if err != nil {
			return "failed", "", false, err
		}
	}
	if key == "" && !hasNewItemRoutingIdentifier(row.Work) {
		return "", "", false, nil
	}
	ownership, parentKey, err := s.planOwnership(ctx, &Plan{JobID: jobID, ExpectedParentKey: key})
	if err != nil {
		return "", "", false, fmt.Errorf("zotio could not check library ownership for job %s: %w", jobID, err)
	}
	if ownership != OwnershipOwnedWithPDF {
		return "", parentKey, false, nil
	}
	result := &ApplyResult{JobID: jobID, Status: "duplicate", ParentKey: parentKey}
	if err := s.markImported(ctx, result); err != nil {
		return "", parentKey, false, err
	}
	return "duplicate", parentKey, true, nil
}

// LoadPlan reads and verifies one private plan file by opaque ID.
func (s *Service) LoadPlan(planID string) (*Plan, error) {
	if !planIDRE.MatchString(planID) {
		return nil, fmt.Errorf("invalid Zotio plan ID %q", planID)
	}
	path := filepath.Join(s.DataDir, "zotio", "plans", planID+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading Zotio plan: %w", err)
	}
	var plan Plan
	if err := json.Unmarshal(data, &plan); err != nil {
		return nil, fmt.Errorf("decoding Zotio plan: %w", err)
	}
	if plan.SchemaVersion != ZotioPlanSchemaVersion || plan.ID != planID {
		return nil, fmt.Errorf("Zotio plan identity mismatch")
	}
	digest, err := planDigest(&plan)
	if err != nil {
		return nil, err
	}
	if digest != plan.ConfirmationSHA256 {
		return nil, fmt.Errorf("Zotio plan confirmation digest mismatch")
	}
	return &plan, nil
}

// stageAttachment materializes the artifact under a readable basename for the
// attach route. The import route stages into a DIRECTORY zotio resolves, so it
// must hold exactly one file; this route names a single file, so it stages
// beside it under "attach" and cannot disturb a manifest resolution.
func (s *Service) stageAttachment(plan *Plan, w work.Work) (string, error) {
	name, err := attachStagingBasename(w)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(s.DataDir, "zotio", "staging", plan.JobID, plan.ArtifactSHA256, "attach")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	staged := filepath.Join(dir, name)
	if err := materializePrivateFile(plan.ArtifactPath, staged, plan.ArtifactSHA256); err != nil {
		return "", err
	}
	return staged, nil
}

// resolveManifest asks zotio to resolve the staged PDF and returns the manifest
// it answered, unwritten: describeUnresolved and describeNewItem may still
// complete it, and writeManifest stores what the plan binds. A non-zero exit
// that reports one unresolved entry still returns that entry, whose note
// names the cause (unresolvedEntryReport).
func (s *Service) resolveManifest(ctx context.Context, plan *Plan, w work.Work) (json.RawMessage, importManifest, error) {
	// The resolve directory is a child of the job/artifact directory, not the
	// directory itself. zotio scans every PDF in the directory it is given, and
	// an earlier papio named the staged DOI file differently (a ':' that is
	// invalid on Windows); a leftover from a run that staged but never recorded
	// a plan would otherwise sit beside the new name and yield a two-entry
	// manifest. Files an earlier plan may still reference are left in place.
	stagingDir := filepath.Join(s.DataDir, "zotio", "staging", plan.JobID, plan.ArtifactSHA256, "import")
	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
		return nil, importManifest{}, err
	}
	name, err := importStagingBasename(w)
	if err != nil {
		return nil, importManifest{}, err
	}
	staged := filepath.Join(stagingDir, name)
	if err := materializePrivateFile(plan.ArtifactPath, staged, plan.ArtifactSHA256); err != nil {
		return nil, importManifest{}, err
	}
	manifestJSON, err := s.CLI.RunJSON(ctx, "--agent", "import", "resolve", stagingDir)
	if err != nil && !unresolvedEntryReport(manifestJSON, err) {
		return nil, importManifest{}, fmt.Errorf("resolving Zotio import manifest: %w", err)
	}
	var manifest importManifest
	if err := json.Unmarshal(manifestJSON, &manifest); err != nil {
		return nil, importManifest{}, fmt.Errorf("decoding Zotio import manifest: %w", err)
	}
	if len(manifest.Entries) != 1 {
		return nil, importManifest{}, fmt.Errorf("Zotio resolver returned %d entries, want exactly one", len(manifest.Entries))
	}
	return manifestJSON, manifest, nil
}

// writeManifest stores the manifest zotio will apply and returns its path and
// SHA-256. The name carries the plan ID as well as the job and artifact: two
// plans for the same file (another attachment mode, a changed policy, two
// planners racing) used to share one path, so the later resolve rewrote the
// manifest the earlier plan had been confirmed against. The binding would now
// refuse that plan instead, so each plan gets a manifest of its own.
func (s *Service) writeManifest(plan *Plan, manifestJSON []byte) (string, string, error) {
	dir := filepath.Join(s.DataDir, "zotio", "manifests")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}
	path := filepath.Join(dir, plan.JobID+"-"+plan.ArtifactSHA256+"-"+plan.ID+".json")
	data := append(append(make([]byte, 0, len(manifestJSON)+1), manifestJSON...), '\n')
	if err := atomicPrivateWrite(path, data); err != nil {
		return "", "", err
	}
	sum := sha256.Sum256(data)
	return path, hex.EncodeToString(sum[:]), nil
}

// verifyPlanManifest refuses to apply a manifest other than the one the plan
// was confirmed against. zotio reads the manifest from disk at apply time, so
// without this check a manifest rewritten after the preview would run under
// the old confirmation. A plan from before the binding cannot prove its
// manifest, so it is refused too.
func verifyPlanManifest(plan *Plan) error {
	if plan.ManifestPath == "" {
		return nil
	}
	if plan.ManifestSHA256 == "" {
		return fmt.Errorf("Zotio plan %s does not bind its manifest; replan required", plan.ID)
	}
	if err := verifyFileSHA256(plan.ManifestPath, plan.ManifestSHA256); err != nil {
		return fmt.Errorf("verifying planned manifest: %w", err)
	}
	return nil
}

func manifestIsUnresolved(manifest importManifest) bool {
	if len(manifest.Entries) != 1 {
		return true
	}
	return manifest.Entries[0].Status != "resolved"
}

func (s *Service) loadManifestAt(path string) (importManifest, error) {
	if path == "" {
		return importManifest{}, fmt.Errorf("empty Zotio manifest path")
	}
	if filepath.Dir(path) != filepath.Join(s.DataDir, "zotio", "manifests") {
		return importManifest{}, fmt.Errorf("Zotio manifest path is outside the private manifest directory")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return importManifest{}, err
	}
	var manifest importManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return importManifest{}, fmt.Errorf("decoding Zotio import manifest: %w", err)
	}
	return manifest, nil
}

func (s *Service) planManifestUnresolved(plan *Plan) (bool, error) {
	if plan == nil || plan.ManifestPath == "" {
		return false, nil
	}
	manifest, err := s.loadManifestAt(plan.ManifestPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		return false, err
	}
	return manifestIsUnresolved(manifest), nil
}

func manifestRoute(manifest importManifest) (route, parent string, err error) {
	entry := manifest.Entries[0]
	if entry.Status != "resolved" {
		return "", "", fmt.Errorf("Zotio manifest entry is %q, not resolved", entry.Status)
	}
	switch {
	case entry.Action == "create" && entry.Classification == "new":
		return "manifest_create", "", nil
	case entry.Action == "attach" && entry.Classification == "attach_candidate" && keyRE.MatchString(entry.MatchedKey):
		return "manifest_attach", entry.MatchedKey, nil
	case entry.Action == "skip" && entry.Classification == "duplicate" && keyRE.MatchString(entry.MatchedKey):
		return "manifest_duplicate", entry.MatchedKey, nil
	default:
		return "", "", fmt.Errorf("unsupported Zotio manifest outcome action=%q classification=%q matched_key=%q", entry.Action, entry.Classification, entry.MatchedKey)
	}
}

func validatePreview(raw json.RawMessage) error {
	var envelope mutationEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return fmt.Errorf("decoding Zotio preview: %w", err)
	}
	if !envelope.OK || envelope.Mode != "preview" || envelope.Result != nil || envelope.Plan.Summary.Invalid != 0 {
		return fmt.Errorf("Zotio did not return a valid mutation preview")
	}
	if envelope.Plan.Summary.Planned+envelope.Plan.Summary.NoOp < 1 {
		return fmt.Errorf("Zotio preview contains no operation")
	}
	return nil
}

func decodeApply(raw json.RawMessage) (*mutationEnvelope, error) {
	var envelope mutationEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("decoding Zotio apply result: %w", err)
	}
	if !envelope.OK || envelope.Mode != "apply" || envelope.Result == nil {
		return nil, fmt.Errorf("Zotio did not return a successful apply result")
	}
	if envelope.Result.Summary.Failed != 0 || envelope.Result.Summary.Conflicts != 0 {
		return nil, fmt.Errorf("Zotio apply reported %d failed and %d conflicted operations", envelope.Result.Summary.Failed, envelope.Result.Summary.Conflicts)
	}
	return &envelope, nil
}

// mutationFailure extracts Zotio's structured, known mutation outcome. A
// non-zero Zotio exit can still carry the exact safe reason (quota, conflict,
// validation, and so on); persisting it distinguishes a completed failure from
// an ambiguous transport loss.
func mutationFailure(raw json.RawMessage) (string, bool) {
	var envelope mutationEnvelope
	if len(raw) == 0 || json.Unmarshal(raw, &envelope) != nil || envelope.Mode != "apply" || envelope.Result == nil {
		return "", false
	}
	summary := envelope.Result.Summary
	if envelope.OK && summary.Failed == 0 && summary.Conflicts == 0 {
		return "", false
	}
	var reasons []string
	for _, item := range envelope.Result.Items {
		if item.Status != "failed" && item.Status != "conflict" {
			continue
		}
		if reason := mutationReason(item.Reason); reason != "" {
			reasons = append(reasons, reason)
		}
	}
	if len(reasons) != 0 {
		return strings.Join(reasons, "; "), true
	}
	return fmt.Sprintf("Zotio reported %d failed and %d conflicted operations", summary.Failed, summary.Conflicts), true
}

func mutationReason(value any) string {
	switch reason := value.(type) {
	case string:
		return strings.TrimSpace(reason)
	case map[string]any:
		for _, key := range []string{"message", "error", "reason"} {
			if text, ok := reason[key].(string); ok && strings.TrimSpace(text) != "" {
				return strings.TrimSpace(text)
			}
		}
		encoded, err := json.Marshal(reason)
		if err == nil && string(encoded) != "{}" {
			return string(encoded)
		}
	}
	return ""
}

func (s *Service) requirePlanServices() error {
	if s == nil || s.CLI == nil || s.Bundle == nil || s.Store == nil || strings.TrimSpace(s.DataDir) == "" {
		return fmt.Errorf("Zotio plan/apply integration is not configured")
	}
	return nil
}

func (s *Service) attachmentMode() string {
	if strings.TrimSpace(s.AttachmentMode) == "linked-file" {
		return "linked-file"
	}
	return "stored"
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) writePlan(plan *Plan) (string, error) {
	dir := filepath.Join(s.DataDir, "zotio", "plans")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, plan.ID+".json")
	data, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		return "", err
	}
	return path, atomicPrivateWrite(path, append(data, '\n'))
}

func planDigest(plan *Plan) (string, error) {
	copy := *plan
	copy.ConfirmationSHA256 = ""
	data, err := json.Marshal(copy)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func (s *Service) recordedPlan(ctx context.Context, key string) (*Plan, error) {
	var path string
	err := s.Store.DB().QueryRowContext(ctx,
		`SELECT path FROM exports WHERE kind = 'zotio_plan' AND idempotency_key = ?`, key).Scan(&path)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if filepath.Dir(path) != filepath.Join(s.DataDir, "zotio", "plans") {
		return nil, fmt.Errorf("recorded Zotio plan path is outside the private plan directory")
	}
	return s.LoadPlan(strings.TrimSuffix(filepath.Base(path), ".json"))
}

func (s *Service) recordPlan(ctx context.Context, key, path string, plan *Plan) (*Plan, error) {
	encoded, err := json.Marshal(plan)
	if err != nil {
		return nil, err
	}
	if _, err := s.Store.DB().ExecContext(ctx,
		`INSERT INTO exports (job_id, kind, idempotency_key, path, result_json, created_at)
		 VALUES (?, 'zotio_plan', ?, ?, ?, ?)
		 ON CONFLICT(idempotency_key) DO NOTHING`,
		plan.JobID, key, path, string(encoded), store.Now()); err != nil {
		return nil, err
	}
	// A concurrent PlanJobs for the same key may have inserted first; the plain
	// INSERT would otherwise fail on the unique idempotency_key. Re-read and
	// return the canonical recorded plan so duplicate callers converge on one
	// plan instead of erroring or diverging on plan ID.
	recorded, err := s.recordedPlan(ctx, key)
	if err != nil {
		return nil, err
	}
	if recorded == nil {
		return plan, nil
	}
	return recorded, nil
}

func (s *Service) recordFailedApplyAndInvalidatePlan(ctx context.Context, key string, plan *Plan, zotio json.RawMessage, applyErr error) error {
	durableCtx := context.WithoutCancel(ctx)
	if err := s.recordApply(durableCtx, key, failedApplyResult(s, plan, zotio, applyErr)); err != nil {
		return WithErrorInfo(fmt.Errorf("recording failed Zotio apply: %w", applyErr), zotio)
	}
	if err := s.invalidatePlan(durableCtx, plan); err != nil {
		return WithErrorInfo(fmt.Errorf("%w (invalidating cached Zotio plan: %w)", applyErr, err), zotio)
	}
	return WithErrorInfo(applyErr, zotio)
}

func failedApplyResult(s *Service, plan *Plan, zotio json.RawMessage, applyErr error) *ApplyResult {
	return &ApplyResult{
		PlanID:    plan.ID,
		JobID:     plan.JobID,
		Status:    "failed",
		ParentKey: plan.ExpectedParentKey,
		AppliedAt: s.now().UTC().Format(time.RFC3339),
		Error:     ClassifyError(applyErr, zotio).Hint,
		Zotio:     zotio,
	}
}

func (s *Service) recordAmbiguousApply(ctx context.Context, key string, plan *Plan, zotio json.RawMessage, applyErr error) error {
	info := ClassifyError(applyErr, zotio)
	result := &ApplyResult{
		PlanID:    plan.ID,
		JobID:     plan.JobID,
		Status:    "ambiguous",
		ParentKey: plan.ExpectedParentKey,
		AppliedAt: s.now().UTC().Format(time.RFC3339),
		Error:     info.Hint,
		Zotio:     zotio,
	}
	durableCtx := context.WithoutCancel(ctx)
	if err := s.recordApply(durableCtx, key, result); err != nil {
		return WithErrorInfo(fmt.Errorf("recording ambiguous Zotio apply: %w", applyErr), zotio)
	}
	// Leave the plan intact: the mutation may have succeeded before the deadline
	// so invalidating would let PlanJobs re-derive a fresh mutation for the same
	// file, risking duplicate attachment or duplicate library entry. A follow-up
	// PlanJobs is blocked by the ambiguous reservation until reconciliation
	// completes and the verification either records success or reopens retry.
	return WithErrorInfo(applyErr, zotio)
}

func (s *Service) invalidatePlan(ctx context.Context, plan *Plan) error {
	planPath := filepath.Join(s.DataDir, "zotio", "plans", plan.ID+".json")
	manifestPath := plan.ManifestPath
	if manifestPath != "" && filepath.Dir(manifestPath) != filepath.Join(s.DataDir, "zotio", "manifests") {
		return fmt.Errorf("Zotio manifest path is outside the private manifest directory")
	}

	tx, err := s.Store.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM exports WHERE kind = 'zotio_plan' AND path = ?`, planPath); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	for _, path := range []string{planPath, manifestPath} {
		if path == "" {
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (s *Service) recordedApply(ctx context.Context, key string) (*ApplyResult, error) {
	var raw sql.NullString
	var uncertain, receiptRequired bool
	err := s.Store.DB().QueryRowContext(ctx, `
		SELECT result_json, COALESCE(json_extract(result_json, '$.receipt_required'), 0), EXISTS (
			SELECT 1 FROM jobs WHERE id = exports.job_id AND state = 'ready'
			  AND (json_extract(result_json, '$.status') = 'no_op'
			    OR (json_extract(result_json, '$.status') = 'failed' AND json_extract(result_json, '$.zotio.result.summary.applied') > 0))
		) FROM exports WHERE kind = 'zotio_apply' AND idempotency_key = ?`, key).Scan(&raw, &receiptRequired, &uncertain)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !raw.Valid || raw.String == "" {
		// A legacy reservation may have been recorded before claims carried an
		// explicit in-progress status. claimApply replaces it below.
		return nil, nil
	}
	var result ApplyResult
	if err := json.Unmarshal([]byte(raw.String), &result); err != nil {
		return nil, fmt.Errorf("decoding recorded Zotio apply: %w", err)
	}
	result.receiptRequired = receiptRequired
	// Old builds recorded no_op for zero operations on a known parent, and
	// failed after an applied mutation that returned no attachment key. If
	// the job never left ready, recover both through the same ownership
	// check as an interrupted save. Never reopen a completed import.
	if uncertain {
		updated, err := s.Store.DB().ExecContext(ctx, `
			UPDATE exports SET result_json = json_set(result_json, '$.status', 'ambiguous')
			WHERE idempotency_key = ? AND kind = 'zotio_apply' AND result_json = ?
			  AND EXISTS (SELECT 1 FROM jobs WHERE id = exports.job_id AND state = 'ready')`, key, raw.String)
		if err != nil {
			return nil, err
		}
		changed, err := updated.RowsAffected()
		if err != nil {
			return nil, err
		}
		if changed != 1 {
			return nil, WithErrorInfo(fmt.Errorf("Zotio apply reservation changed while reconciling: %w", job.ErrConflict))
		}
		result.Status = "ambiguous"
	}
	if result.Status == "ambiguous" {
		// An ambiguous apply (timeout, cancellation, unreadable result, or an
		// expired claim) may have mutated Zotero. Surface it as an outcome so
		// Apply reconciles it (reconcile.go) rather than reissuing the
		// mutation; claimApply never reclaims it.
		return &result, nil
	}
	if result.Status == "in_progress" || result.Status == "failed" {
		// A failed apply is replayable; an in-progress apply remains owned by
		// another worker and is surfaced as a conflict by Apply.
		return nil, nil
	}
	return &result, nil
}

func (s *Service) claimApply(ctx context.Context, key, jobID string, receipts bool) (bool, error) {
	now := s.now().UTC()
	// Only a recorded failure or a legacy reservation without a status is
	// reclaimable. An in-progress claim is never reclaimed, however old: its
	// owner may have mutated Zotero before it died, so expireStaleClaim turns
	// an expired one into an ambiguous apply that reconciliation settles.
	result, err := s.Store.DB().ExecContext(ctx, `
		INSERT INTO exports (job_id, kind, idempotency_key, result_json, created_at)
		SELECT ?, 'zotio_apply', ?, json_object('status', 'in_progress', 'claimed_at', ?, 'receipt_required', ?), ?
		FROM jobs WHERE id = ? AND acquisition_disposition = 'active'
		ON CONFLICT(idempotency_key) DO UPDATE SET
			job_id = excluded.job_id,
			kind = excluded.kind,
			path = NULL,
			result_json = excluded.result_json,
			created_at = excluded.created_at
		WHERE exports.kind = 'zotio_apply' AND (
			exports.result_json IS NULL
			OR json_extract(exports.result_json, '$.status') = 'failed'
		)`,
		jobID, key, now.Unix(), receipts, store.Now(), jobID)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}

func (s *Service) recordApply(ctx context.Context, key string, result *ApplyResult) error {
	// Empty or truncated stdout would prevent json.Marshal from recording
	// the outcome and leave the claim held until lease expiry.
	if (result.Status == "ambiguous" || result.Status == "failed") && !json.Valid(result.Zotio) {
		result.Zotio = nil
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	updated, err := s.Store.DB().ExecContext(ctx,
		`UPDATE exports SET result_json = json_set(?, '$.receipt_required', json_extract(result_json, '$.receipt_required'))
		 WHERE kind = 'zotio_apply' AND idempotency_key = ?
			AND json_extract(result_json, '$.status') = 'in_progress'`,
		string(raw), key)
	if err != nil {
		return err
	}
	changed, err := updated.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return fmt.Errorf("Zotio apply reservation was not finalized")
	}
	return nil
}

func atomicPrivateWrite(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".papio-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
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
	return os.Rename(name, path)
}

func materializePrivateFile(source, target, expectedSHA string) error {
	unlock := lockMaterializeTarget(target)
	defer unlock()
	if err := verifyFileSHA256(target, expectedSHA); err == nil {
		return nil
	}
	// Do not blindly remove a file that may be mid-create by a raced caller;
	// our lock already serializes callers holding the same target path.
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, ".papio-stage-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := io.Copy(tmp, in); err != nil {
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
	if err := verifyFileSHA256(tmpName, expectedSHA); err != nil {
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		return err
	}
	// Re-verify through the final path name to guard against a last-moment
	// replacement that an atomic rename still serializes away on POSIX.
	return verifyFileSHA256(target, expectedSHA)
}
func verifyFileSHA256(path, expected string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return err
	}
	actual := hex.EncodeToString(hash.Sum(nil))
	if actual != expected {
		return fmt.Errorf("SHA-256 %s, want %s", actual, expected)
	}
	return nil
}

func stringField(values any, key string) string {
	fields, _ := values.(map[string]any)
	value, _ := fields[key].(string)
	return value
}
