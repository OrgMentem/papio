// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Package api exposes the acquisition core through strict local IPC methods.
package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"papio/internal/agentjson"
	"papio/internal/app"
	"papio/internal/batch"
	"papio/internal/bootstrap"
	"papio/internal/browser"
	"papio/internal/bundle"
	"papio/internal/campaign"
	"papio/internal/config"
	"papio/internal/discovery"
	"papio/internal/drive"
	"papio/internal/ipc"
	"papio/internal/job"
	"papio/internal/ownership"
	"papio/internal/protocol"
	"papio/internal/store"
	"papio/internal/update"
	"papio/internal/watch"
	"papio/internal/zotio"
)

// Version is the papio version, overridable at build time via
// -ldflags "-X papio/internal/api.Version=<v>". Defaults to a dev marker.
var Version = "0.1.0-dev"

// BrowserHostHelloMethod is how a native host declares, once at start, which of
// protocol.HostRelayedFeatures its own decoder accepts. It is a method of its
// own because the daemon decodes params strictly: a new browser.sync key would
// end every session of a newer host against an older daemon.
const BrowserHostHelloMethod = "browser.host_hello"

// BrowserHostHello is the BrowserHostHelloMethod request body.
type BrowserHostHello struct {
	SessionID     string   `json:"session_id"`
	Features      []string `json:"features"`
	DownloadSpool string   `json:"download_spool,omitempty"`
	ProfileID     *string  `json:"profile_id,omitempty"`
}

type SubmitResult struct {
	JobID string `json:"job_id"`
}

// SubmitV2Result preserves the legacy SubmitResult wire shape while exposing
// whether a live job already owned this acquisition.
type SubmitV2Result struct {
	JobID    string `json:"job_id"`
	Existing bool   `json:"existing"`
}

// ActionsOpenParams names the parked handoffs the CLI wants the extension to
// surface instead of duplicating their resolver tabs through the OS.
type ActionsOpenParams struct {
	JobIDs []string `json:"job_ids"`
}

// ActionsOpenResult distinguishes a usable compatible holder from the normal
// fallback path, while Queued reports how many focus requests reached it.
type ActionsOpenResult struct {
	Queued      int  `json:"queued"`
	SessionLive bool `json:"session_live"`
}

// ActionsOpenPlanResult names the jobs among an actions.open_plan request that
// actions.open would send back to resolving instead of focusing: each one's
// open manual download was left by an open-access route, or its library
// already reported no entitlement, so its library link cannot serve it. A new
// method rather than a field on ActionsOpenResult, because results decode
// strictly and an older CLI would reject the wider shape.
type ActionsOpenPlanResult struct {
	Rediscover []string `json:"rediscover"`
}

// AcquireReportParams names one persisted batch manifest, or "latest".
type AcquireReportParams struct {
	BatchID string `json:"batch_id"`
}

type JobDetail struct {
	Job     *job.Row          `json:"job"`
	Events  []map[string]any  `json:"events"`
	Actions []job.HumanAction `json:"actions"`
}

type ArtifactResult struct {
	Artifact *job.Artifact `json:"artifact"`
}

// BundleResult always points at the full export. IPC rejects unknown fields
// recursively, so older methods withhold a body newer than their decoder:
// bundle.export returns only the path, bundle.export_v2 includes v2 documents,
// and bundle.export_v3 includes both v2 and v3 documents.
type BundleResult struct {
	Path   string                      `json:"path"`
	Bundle *protocol.AcquisitionBundle `json:"bundle"`
}

// DocumentResult is the bundle.document result.
//
// Document is the bundle as JSON TEXT, not a decoded object, and that is the
// point. Results decode with DisallowUnknownFields recursively, so returning
// protocol.AcquisitionBundle inline — as BundleResult does — would mean a
// ratified method could never gain a bundle field without a new method name,
// defeating the schema_version the document already carries. As text the
// bundle evolves under its own versioning while this contract holds still.
// SchemaVersion is lifted out so a consumer can route to a decoder without
// parsing first.
type DocumentResult struct {
	SchemaVersion string `json:"schema_version"`
	Document      string `json:"document"`
}

// ArtifactLocation is the artifacts.locate result: enough to find and verify
// the bytes, and deliberately nothing else.
//
// Not job.Artifact. That is the persistence struct, so freezing it would make
// every future artifacts column a breaking change for older consumers — and it
// carries identity_result, which is last-writer-wins across every job sharing
// the digest (UpsertArtifact's ON CONFLICT DO UPDATE). ADR-0007 forbids
// projecting identity from a content-addressed artifact for exactly that
// reason, and internal/bundle already refuses to, reading AcquisitionIdentity
// instead. A ratified reader must not hand a consumer the field the domain
// says is unsafe to read. The rest of the artifact metadata lives in the
// bundle's artifact block.
type ArtifactLocation struct {
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
	MIME      string `json:"mime"`
	Path      string `json:"path"`
}

// JobsPage and ActionsPage decode the jobs.list_v2 / actions.list_v2 envelopes.
// `Truncated` is a proof rather than a hint: the daemon reached one row past the
// limit to answer it, so false means this is the complete list.
type JobsPage struct {
	Jobs      []job.Row `json:"jobs"`
	Truncated bool      `json:"truncated"`
}

type ActionsPage struct {
	Actions   []job.HumanAction `json:"actions"`
	Truncated bool              `json:"truncated"`
}

// ActivityPage is the bounded activity.list read model.
type ActivityPage struct {
	Entries   []store.ActivityEntry `json:"entries"`
	Truncated bool                  `json:"truncated"`
}

// FailuresPage is the bounded failures.list_v1 read model.
type FailuresPage struct {
	Failures  []store.FailureSummary `json:"failures"`
	Truncated bool                   `json:"truncated"`
}

// PageBulkStatsPage is the stats.page_bulk read model behind `papio stats
// page-bulk`: one row per source-origin class (store.PageBulkStatsRow).
// Not paginated — page_bulk_runs is a lifetime measurement log, small
// enough to aggregate in full every call — so there is no Truncated field.
type PageBulkStatsPage struct {
	Origins []store.PageBulkStatsRow `json:"origins"`
}

// RepairResult reports what jobs.repair_awaiting_human did. Outcome is a closed
// vocabulary — repaired, not_parked, has_open_actions, conflict — so a consumer
// never has to parse an error message to tell "nothing to repair" from "I could
// not repair it".
type RepairResult struct {
	JobID    string `json:"job_id"`
	Repaired bool   `json:"repaired"`
	Outcome  string `json:"outcome"`
	State    string `json:"state,omitempty"`
}

// SupplyPDFResult reports what jobs.supply_pdf did with one main PDF the
// operator supplied from a local file. Outcome is a closed vocabulary —
// accepted (the job is ready), needs_review (identity or safety review holds
// it), rejected (validation refused it; the job waits for a different file) —
// and State is the job's state afterwards. SHA256 names the supplied bytes.
type SupplyPDFResult struct {
	JobID       string `json:"job_id"`
	Outcome     string `json:"outcome"`
	State       string `json:"state"`
	SHA256      string `json:"sha256"`
	CandidateID int64  `json:"candidate_id"`
}

// SupplyPDFJobFinishedClass marks a jobs.supply_pdf refusal for a terminal
// job. The CLI keys its remedy on it (submit the work again, then supply the
// PDF to the new job), so it is part of the method's contract.
const SupplyPDFJobFinishedClass = "supply_pdf_job_finished"

// RedriveResult reports the new institutional handoff after one operator
// request. ActionID is zero when the redrive returned the job to resolving
// instead: a manual download the open-access route left, or a job whose
// institutional route has already reported no entitlement.
type RedriveResult struct {
	JobID    string `json:"job_id"`
	ActionID int64  `json:"action_id"`
}

// Receipt answers "what happened to this acquisition, and what exactly did it
// obtain" for one job. It exists for the states `acquisition-bundle/1` cannot
// describe — failures, which have no bundle — and deliberately does not restate
// what a bundle already carries. For a successful job it reports the components
// and points at the bundle rather than duplicating its candidate/validation
// blocks, so the two can never disagree (ADR-0007).
//
// Every field is a fact papio observed. There is no completeness verdict, no
// citation match, and no rights permission: those are judgements and belong to
// the consumer.
type Receipt struct {
	JobID     string `json:"job_id"`
	RequestID string `json:"request_id"`
	State     string `json:"state"`
	Terminal  bool   `json:"terminal"`
	// TerminalReason is a member of the closed job.TerminalReason vocabulary;
	// a value written by an older binary normalises to "unknown" rather than
	// leaking free text into a typed field.
	TerminalReason string `json:"terminal_reason,omitempty"`
	// Principal classifies the request origin (cli, mcp, or unknown), not an
	// authenticated identity or proof of whose entitlement obtained the bytes.
	// Consumers must not use it as a rights or permission input.
	Principal string `json:"principal"`
	// AttemptedTiers lists the access bases actually reached, in rank order —
	// candidates that were only ranked and never tried are excluded.
	AttemptedTiers []string `json:"attempted_tiers"`
	// Components is what this job holds, main first. Empty for a failure.
	Components []job.Component `json:"components"`
	// BundleAvailable reports that bundle.export can produce the full provenance
	// record — version, licence, access basis, validation — for this job.
	BundleAvailable bool `json:"bundle_available"`
}

// AdapterCaptureResult is the structured adapter.capture_v1 result. Routine
// browser conditions are outcomes, not RPC failures.
type AdapterCaptureResult = browser.CaptureResult

var adapterCaptureProviderRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

// Router returns the complete Phase 1 local RPC surface.
func Router(system *bootstrap.System) ipc.Router {
	return RouterWithShutdown(system, nil)
}

// RouterWithShutdown adds the process-lifecycle method used by `daemon stop`.
// The delayed callback lets the successful response flush before cancellation.
func RouterWithShutdown(system *bootstrap.System, shutdown context.CancelFunc) ipc.Router {
	var updateRefreshInFlight atomic.Bool
	approvals := &bulkApprovals{}
	methods := map[string]ipc.MethodHandler{
		"daemon.status_v1": func(_ context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			if err := ipc.DecodeParams(raw, &struct{}{}); err != nil {
				return badParams(err)
			}
			var digest string
			if system != nil {
				digest = system.Budgets.SharedDigest()
			}
			return marshal(DaemonStatusResult{
				statusResult:         daemonStatus(system),
				ProviderBudgetShared: digest != "",
				ProviderBudgetDigest: digest,
			})
		},
		"ping": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return ping(ctx, raw, system, &updateRefreshInFlight)
		},
		"adapter.captures.list": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return listCaptures(ctx, raw, system)
		},
		"adapter.captures.purge": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return purgeCaptures(ctx, raw, system)
		},
		"adapter.capture_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return adapterCapture(ctx, raw, system)
		},
		"acquire.submit": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return submit(ctx, raw, system)
		},
		"acquire.submit_v2": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return submitV2(ctx, raw, system)
		},
		"acquire.submit_v3": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return submitV3(ctx, raw, system)
		},
		"acquire.submit_once_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return submitOnce(ctx, raw, system)
		},
		"acquire.submit_batch_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return submitBatchMember(ctx, raw, system)
		},
		"campaigns.start_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return campaignCall(ctx, raw, system, (*campaign.Service).Start)
		},
		"campaigns.status_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return campaignCall(ctx, raw, system, (*campaign.Service).Status)
		},
		"acquire.report": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return acquireReport(ctx, raw, system, false)
		},
		"acquire.report_v2": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return acquireReport(ctx, raw, system, true)
		},
		"jobs.provenance_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return jobProvenance(ctx, raw, system)
		},
		"discovery.search": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return searchDiscovery(ctx, raw, system, false)
		},
		"discovery.search_v2": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return searchDiscovery(ctx, raw, system, true)
		},
		"discovery.search_unowned_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return searchUnowned(ctx, raw, system)
		},
		"discovery.search_unowned_v2": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return searchUnownedV2(ctx, raw, system)
		},
		"watch.edit_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return editWatch(ctx, raw, system)
		},
		"watch.edit_v2": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return editWatchV2(ctx, raw, system)
		},
		"jobs.forget_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return forgetJob(ctx, raw, system)
		},
		"jobs.archive": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return acquisitionDisposition(ctx, raw, system, "archive")
		},
		"jobs.restore": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return acquisitionDisposition(ctx, raw, system, "restore")
		},
		"jobs.disposition": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return acquisitionDisposition(ctx, raw, system, "inspect")
		},
		"watch.backfill_add_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return addGenericBackfill(ctx, raw, system)
		},
		"publication.watch_add_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return addPublicationWatch(ctx, raw, system)
		},
		"publication.watch_list_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return listPublicationWatches(ctx, raw, system)
		},
		"publication.notices_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return publicationNotices(ctx, raw, system)
		},
		"publication.watch_run_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return runPublicationWatch(ctx, raw, system)
		},
		"publication.watch_pause_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return pausePublicationWatch(ctx, raw, system)
		},
		"publication.acquire_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return acquirePublicationNotice(ctx, raw, system)
		},
		"managed_filing.list": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return managedFilings(ctx, raw, system, false)
		},
		"managed_filing.inspect": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return managedFilings(ctx, raw, system, true)
		},
		"managed_filing.retry": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return retryManagedFiling(ctx, raw, system)
		},
		"watch.add": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return addWatch(ctx, raw, system)
		},
		"watch.add_v2": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return addWatchV2(ctx, raw, system)
		},
		"watch.digest": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return watchDigest(ctx, raw, system)
		},
		"watch.digest_acquire": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return acquireWatchDigest(ctx, raw, system)
		},
		"watch.digest_clear": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return clearWatchDigest(ctx, raw, system)
		},
		"watch.list": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return listWatches(ctx, raw, system)
		},
		"watch.change_triggers_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return listChangeTriggers(ctx, raw, system)
		},
		"watch.list_v2": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return listWatchesV2(ctx, raw, system)
		},
		"watch.remove": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return removeWatch(ctx, raw, system)
		},
		"watch.remove_v2": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return removeWatchV2(ctx, raw, system)
		},
		"watch.resume": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return resumeWatch(ctx, raw, system, false)
		},
		"watch.resume_v2": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return resumeWatch(ctx, raw, system, true)
		},
		"watch.run": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return runWatch(ctx, raw, system)
		},
		"triage.snapshot": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return triageSnapshot(ctx, raw, system, false)
		},
		"triage.snapshot_v2": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return triageSnapshot(ctx, raw, system, true)
		},
		"triage.counts": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return triageCounts(ctx, raw, system)
		},
		"work.pulse_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return workPulse(ctx, raw, system)
		},
		"stats.get": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return triageStats(ctx, raw, system)
		},
		"config.snapshot_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return configSnapshot(ctx, raw, system)
		},
		"config.validate_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return configPatch(ctx, raw, system, false)
		},
		"config.apply_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return configPatch(ctx, raw, system, true)
		},
		"config.reload_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return configReload(ctx, raw, system)
		},
		"notify.show_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return notifyShow(ctx, raw, system)
		},
		"notify.preview_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return notifyPreview(ctx, raw, system)
		},
		"notify.test_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return notifyTest(ctx, raw, system)
		},
		"notify.webhook_test_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return notifyWebhookTest(ctx, raw, system)
		},
		"stats.page_bulk": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return pageBulkStats(ctx, raw, system)
		},
		"stats.producers_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return producerStats(ctx, raw, system)
		},
		"budget.acknowledge_closure_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return acknowledgeClosure(ctx, raw, system)
		},
		"triage.decide": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return triageDecide(ctx, raw, system)
		},
		TriageBatchMethod: func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return triageDecideBatch(ctx, raw, system)
		},
		"activity.list": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return listActivity(ctx, raw, system)
		},
		"failures.list_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return listFailureSummaries(ctx, raw, system)
		},
		"access_gaps.list_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return listAccessGaps(ctx, raw, system)
		},
		"access_gaps.works_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return listAccessGapWorks(ctx, raw, system)
		},
		"jobs.list": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return listJobs(ctx, raw, system)
		},
		"jobs.list_v2": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return listJobsV2(ctx, raw, system)
		},
		"jobs.list_v3": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return listJobsV3(ctx, raw, system)
		},
		"jobs.unfiled": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return unfiledJobs(ctx, raw, system)
		},
		"jobs.refile": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return refileJob(ctx, raw, system)
		},
		"jobs.refile_preview": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return refilePreview(ctx, raw, system)
		},
		"jobs.receipt": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return jobReceipt(ctx, raw, system)
		},
		"jobs.add_component": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return addComponent(ctx, raw, system)
		},
		"jobs.add_component_staged": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return addStagedComponent(ctx, raw, system)
		},
		"jobs.supply_pdf": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return supplyPDF(ctx, raw, system)
		},
		"jobs.repair_awaiting_human": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return repairAwaitingHuman(ctx, raw, system)
		},
		"jobs.redrive": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return redriveJob(ctx, raw, system)
		},
		"jobs.failures": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return listFailures(ctx, raw, system)
		},
		"jobs.incidents": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return listJobIncidents(ctx, raw, system)
		},
		"jobs.get": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return getJob(ctx, raw, system)
		},
		"jobs.get_v2": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return getJobV2(ctx, raw, system)
		},
		"jobs.get_v3": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return getJobV3(ctx, raw, system)
		},
		"jobs.diagnose_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return diagnoseJob(ctx, raw, system)
		},
		"jobs.diagnose_v2": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return diagnoseJobV2(ctx, raw, system)
		},
		"jobs.diagnose_v3": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return diagnoseJobV3(ctx, raw, system)
		},
		"jobs.states_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return jobStates(ctx, raw, system)
		},
		"jobs.queue_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return queueSummary(ctx, raw, system)
		},
		"jobs.cancel": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return cancelJob(ctx, raw, system)
		},
		"jobs.bulk_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return bulkJobs(ctx, raw, system, approvals, false)
		},
		"jobs.bulk_by_label_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return bulkJobs(ctx, raw, system, approvals, true)
		},
		"jobs.retry": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return retryJob(ctx, raw, system)
		},
		"actions.list": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return listActions(ctx, raw, system)
		},
		"actions.list_v2": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return listActionsV2(ctx, raw, system)
		},
		"actions.list_v3": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return listAttributedActions(ctx, raw, system, false)
		},
		"actions.list_v4": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return listAttributedActions(ctx, raw, system, true)
		},
		"actions.show_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return showAction(ctx, raw, system)
		},
		"actions.open": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return openActions(ctx, raw, system)
		},
		"actions.open_plan": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return planOpenActions(ctx, raw, system)
		},
		"actions.route_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return actionRoute(ctx, raw, system)
		},
		"drive.status": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return driveStatus(ctx, raw, system)
		},
		"drive.pause": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return drivePause(ctx, raw, system)
		},
		"drive.resume": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return driveResume(ctx, raw, system)
		},
		"system.status": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return systemStatus(ctx, raw, system)
		},
		"system.pause": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return systemPause(ctx, raw, system)
		},
		"system.resume": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return systemResume(ctx, raw, system)
		},
		"actions.retry_publisher": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return retryPublisher(ctx, raw, system)
		},
		"actions.resolve": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return resolveAction(ctx, raw, system)
		},
		"actions.dismiss": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return dismissAction(ctx, raw, system)
		},
		"grabs.identify": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return identifyGrab(ctx, raw, system)
		},
		"grabs.suggest": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return listGrabSuggestions(ctx, raw, system)
		},
		"grabs.confirm": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return confirmGrabCandidate(ctx, raw, system)
		},
		"grabs.binds": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return listAutonomousBinds(ctx, raw, system)
		},
		"grabs.binds_v2": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return listAutonomousBindsV2(ctx, raw, system)
		},
		"artifacts.get": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return getArtifact(ctx, raw, system)
		},
		"artifacts.locate": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return locateArtifact(ctx, raw, system)
		},
		"artifacts.validation": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return validationReports(ctx, raw, system)
		},
		"artifacts.text_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return artifactText(ctx, raw, system)
		},
		"bundle.document": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return bundleDocument(ctx, raw, system)
		},
		"bundle.export": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return exportBundle(ctx, raw, system)
		},
		"bundle.export_v2": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return exportBundleWithBody(ctx, raw, system, false)
		},
		"bundle.export_v3": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return exportBundleWithBody(ctx, raw, system, true)
		},
		"profile.snapshot_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return profileSnapshot(ctx, raw, system)
		},
		"doctor.run": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return runDoctor(ctx, raw, system)
		},
		"doctor.unattended_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			var params struct{}
			if err := ipc.DecodeParams(raw, &params); err != nil {
				return badParams(err)
			}
			return marshal(unattendedReport(ctx, system))
		},
		"zotio.preflight": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return zotioPreflight(ctx, raw, system, false)
		},
		"zotio.preflight_delivery_v1": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return zotioPreflight(ctx, raw, system, true)
		},
		"zotio.queue": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return zotioQueue(ctx, raw, system)
		},
		"zotio.missing_count": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return zotioMissingCount(ctx, raw, system)
		},
		"zotio.lookup_works": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return zotioLookupWorks(ctx, raw, system)
		},
		"library.lookup_works": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return libraryLookupWorks(ctx, raw, system)
		},
		"zotio.plan": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return zotioPlan(ctx, raw, system)
		},
		"zotio.apply": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return zotioApply(ctx, raw, system)
		},
		"zotio.import_backfill": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return zotioImportBackfill(ctx, raw, system)
		},
		"zotio.tags.reconcile": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return zotioTagsReconcile(ctx, raw, system)
		},
		"zotio.tags.retractions": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return zotioTagsRetractions(ctx, raw, system)
		},
		BrowserHostHelloMethod: func(_ context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return browserHostHello(raw, system)
		},
		"browser.sync": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return browserSync(ctx, raw, system)
		},
		"browser.sessions": func(_ context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return browserSessions(raw, system)
		},
		"browser.sessions_v2": func(_ context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return browserSessionList(raw, system.Browser.Sessions)
		},
		"browser.sessions_v3": func(_ context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return browserSessionList(raw, system.Browser.SessionsWithCapabilities)
		},
		"browser.claim": func(_ context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return browserClaim(raw, system)
		},
		"browser.dev_reload": func(_ context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return browserDevReload(raw, system)
		},
		"browser.effect_permit.resolve": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return browserResolveEffectPermit(ctx, raw, system)
		},
		"delivery.get": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return deliveryGet(ctx, raw, system)
		},
		"delivery.submit": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return deliverySubmit(ctx, raw, system)
		},
		"delivery.preview": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return deliveryPreview(ctx, raw, system)
		},
		"delivery.cancel": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return deliveryCancel(ctx, raw, system)
		},
		"delivery.action": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return deliveryAction(ctx, raw, system)
		},
		"delivery.resume": func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			return deliveryResume(ctx, raw, system)
		},
	}
	registerMCPReads(methods, system)
	if shutdown != nil {
		methods["daemon.shutdown"] = func(_ context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
			var params struct{}
			if err := ipc.DecodeParams(raw, &params); err != nil {
				return badParams(err)
			}
			time.AfterFunc(25*time.Millisecond, shutdown)
			return marshal(map[string]bool{"stopping": true})
		}
	}
	for name, handler := range methods {
		methods[name] = nameUnknownJob(handler, system)
	}
	agentMethods := maps.Clone(methods)
	delete(agentMethods, "daemon.shutdown")
	delete(agentMethods, "daemon.status_v1")
	methods[MethodMCPCall] = mcpCall(ipc.Router{Methods: agentMethods}, system)
	return ipc.Router{Methods: methods}
}

type statusResult struct {
	Status                 string `json:"status"`
	Version                string `json:"version"`
	ExtensionConnected     bool   `json:"extension_connected"`
	ExtensionVersion       string `json:"extension_version,omitempty"`
	PendingBrowserSessions int    `json:"pending_browser_sessions,omitempty"`
	BrowserSessionDenied   int    `json:"browser_session_denied,omitempty"`
	UpdateAvailable        *bool  `json:"update_available,omitempty"`
	LatestVersion          string `json:"latest_version,omitempty"`
	ZotioUpdateAvailable   *bool  `json:"zotio_update_available,omitempty"`
	ZotioLatestVersion     string `json:"zotio_latest_version,omitempty"`
}

// DaemonStatusResult adds budget proof without widening the frozen ping result.
type DaemonStatusResult struct {
	statusResult
	ProviderBudgetShared bool   `json:"provider_budget_shared"`
	ProviderBudgetDigest string `json:"provider_budget_digest,omitempty"`
}

func daemonStatus(system *bootstrap.System) statusResult {
	result := statusResult{Status: "ok", Version: Version}
	if system != nil && system.Browser != nil {
		result.ExtensionVersion, result.ExtensionConnected, result.PendingBrowserSessions, result.BrowserSessionDenied = system.Browser.SessionStatus()
	}
	if system != nil && system.Updates != nil {
		available := false
		if info := system.Updates.Cached(); info != nil {
			result.LatestVersion = info.LatestVersion
			available = update.IsNewer(info.LatestVersion, Version)
		}
		result.UpdateAvailable = &available
		zotioAvailable := false
		if info, installed := update.NewZotio(system.Config.DataDir).CachedState(); info != nil {
			result.ZotioLatestVersion = info.LatestVersion
			zotioAvailable = installed != "" && update.IsNewer(info.LatestVersion, installed)
		}
		result.ZotioUpdateAvailable = &zotioAvailable
	}
	return result
}

func ping(ctx context.Context, raw json.RawMessage, system *bootstrap.System, updateRefreshInFlight *atomic.Bool) ([]byte, *ipc.RPCError) {
	if err := ipc.DecodeParams(raw, &struct{}{}); err != nil {
		return badParams(err)
	}
	result := daemonStatus(system)
	if system != nil && system.Updates != nil && updateRefreshInFlight.CompareAndSwap(false, true) {
		checker := system.Updates
		refreshCtx := context.WithoutCancel(ctx)
		go func() {
			defer updateRefreshInFlight.Store(false)
			_ = checker.Check(refreshCtx)
		}()
	}
	return marshal(result)
}

type acquireSubmitParams struct {
	Request    protocol.WorkRequest `json:"request"`
	AutoImport *bool                `json:"auto_import,omitempty"`
}

// acquireSubmitV2Params is FROZEN by ADR-0010 Decision 1 at exactly these three
// keys. Params are decoded with DisallowUnknownFields, and the ADR reasons at
// length that param widening is the worse direction of skew: a newer consumer
// sending a field an older daemon lacks has its whole call rejected. So a fourth
// key here is not an additive change, it is a breaking one — attribution lives on
// acquire.submit_v3 instead.
type acquireSubmitV2Params struct {
	Request    protocol.WorkRequest `json:"request"`
	AutoImport *bool                `json:"auto_import,omitempty"`
	Force      bool                 `json:"force,omitempty"`
}

// acquireSubmitV3Params adds consumer attribution. A new method rather than a
// new param on v2, per ADR-0009 Decision 1's rule that additive evolution gets a
// new method name — which applies to a ratified params object exactly as it
// applies to a ratified result.
//
// Consumer is a sibling of Request, not a work-request/1 field: that document
// describes the WORK, and one work submitted by two consumers is still one work.
// It is a caller-supplied label for the caller's own accounting, NOT an
// authenticated identity and NOT a rights input — the same refusal ADR-0009
// Decision 3 places on Receipt.Principal. papio authenticates nobody.
type acquireSubmitV3Params struct {
	Request    protocol.WorkRequest `json:"request"`
	AutoImport *bool                `json:"auto_import,omitempty"`
	Force      bool                 `json:"force,omitempty"`
	Consumer   string               `json:"consumer,omitempty"`
}

func submitV2(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params acquireSubmitV2Params
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	return submitted(ctx, system, params.Request, app.SubmitOptions{
		AutoImport: params.AutoImport,
		Force:      params.Force,
		QueueClass: job.QueueInteractive,
	})
}

func submitV3(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params acquireSubmitV3Params
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	return submitted(ctx, system, params.Request, app.SubmitOptions{
		AutoImport: params.AutoImport,
		Force:      params.Force,
		Consumer:   params.Consumer,
		QueueClass: job.QueueInteractive,
	})
}

// submitFailure keeps the message of a refusal caused by the request itself and
// leaves every other failure to failure, which logs it and reports it as
// internal rather than as the caller's mistake.
func submitFailure(err error) ([]byte, *ipc.RPCError) {
	var invalid *app.InvalidRequestError
	if errors.As(err, &invalid) {
		return badParams(invalid)
	}
	if errors.Is(err, job.ErrConflict) || errors.Is(err, job.ErrOnceConflict) {
		return nil, &ipc.RPCError{Code: "conflict", Message: safeMessage(err, "state conflict")}
	}
	return failure(err)
}

// submitRPCError maps an acquisition submit error onto the caller-facing RPC
// code shared by submit_v2, submit_v3, and submit_once_v1: an unset access
// mode is configuration_required, a request the caller got wrong is
// invalid_argument, and a once-only conflict is conflict. Everything else is
// the daemon's fault and stays internal.
func submitRPCError(err error) *ipc.RPCError {
	var unset *config.ErrAccessModeUnset
	if errors.As(err, &unset) {
		return &ipc.RPCError{Code: "configuration_required", Message: unset.Error()}
	}
	_, rpcErr := submitFailure(err)
	return rpcErr
}

func submitted(ctx context.Context, system *bootstrap.System, request protocol.WorkRequest, options app.SubmitOptions) ([]byte, *ipc.RPCError) {
	result, err := system.App.SubmitWithOptionsAs(ctx, PrincipalFrom(ctx), request, options)
	if err != nil {
		return nil, submitRPCError(err)
	}
	return marshal(SubmitV2Result{JobID: result.JobID, Existing: result.Existing})
}

func submit(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return badParams(err)
	}
	var request protocol.WorkRequest
	var autoImport *bool
	if _, ok := envelope["request"]; ok {
		var params acquireSubmitParams
		if err := ipc.DecodeParams(raw, &params); err != nil {
			return badParams(err)
		}
		request = params.Request
		autoImport = params.AutoImport
	} else if err := ipc.DecodeParams(raw, &request); err != nil {
		return badParams(err)
	}
	submitted, err := system.App.SubmitWithOptionsAs(ctx, PrincipalFrom(ctx), request, app.SubmitOptions{AutoImport: autoImport, QueueClass: job.QueueInteractive})
	if err != nil {
		return nil, submitRPCError(err)
	}
	return marshal(SubmitResult{JobID: submitted.JobID})
}

// BatchReport joins a persisted CLI batch manifest to the daemon's durable
// job/event state.
func BatchReport(ctx context.Context, system *bootstrap.System, batchID string) (*batch.Report, error) {
	if system == nil || system.Jobs == nil {
		return nil, errors.New("batch reports are not configured")
	}
	manifest, err := batch.Load(system.Config.DataDir, batchID)
	if err != nil {
		return nil, err
	}
	return batch.BuildReport(ctx, manifest, system.Jobs)
}

// acquireReport serves acquire.report and acquire.report_v2. Only v2 carries
// provenance and the breakdowns built from it: results decode strictly, so an
// older CLI would reject acquire.report with added fields.
func acquireReport(ctx context.Context, raw json.RawMessage, system *bootstrap.System, provenance bool) ([]byte, *ipc.RPCError) {
	var params AcquireReportParams
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if strings.TrimSpace(params.BatchID) == "" {
		return badParams(errors.New("batch_id is required"))
	}
	report, err := BatchReport(ctx, system, params.BatchID)
	if err != nil {
		switch {
		case errors.Is(err, batch.ErrManifestNotFound):
			return nil, &ipc.RPCError{Code: "not_found", Message: safeMessage(err, "batch report not found")}
		case errors.Is(err, batch.ErrInvalidBatchID):
			return nil, &ipc.RPCError{Code: "invalid_argument", Message: safeMessage(err, "invalid batch id")}
		default:
			return nil, &ipc.RPCError{Code: "internal", Message: safeMessage(err, "batch report failed")}
		}
	}
	if !provenance {
		report = report.WithoutProvenance()
	}
	return marshalReport(report)
}

// reportAuthorsKept is how many authors a work keeps in a report that would
// otherwise pass the transport's result cap.
const reportAuthorsKept = 10

// marshalReport encodes a batch report. An author-heavy batch passes the result
// cap in aggregate although each submission fits, and this report is the only
// joined view of the batch. Such a report cuts long author lists, ending each
// with BibTeX's "others"; every work and outcome stays.
func marshalReport(report *batch.Report) ([]byte, *ipc.RPCError) {
	data, rpcErr := marshal(report)
	if rpcErr != nil || len(data) <= ipc.MaxResultBytes {
		return data, rpcErr
	}
	for i := range report.Works {
		if authors := report.Works[i].Work.Authors; len(authors) > reportAuthorsKept {
			report.Works[i].Work.Authors = append(slices.Clip(authors[:reportAuthorsKept]), "others")
		}
	}
	return marshal(report)
}

// JobProvenanceParams names the job jobs.provenance_v1 reads.
type JobProvenanceParams struct {
	JobID string `json:"job_id"`
}

// jobProvenance serves jobs.provenance_v1: where one job's validated PDF came
// from. The result is empty for a job without one.
func jobProvenance(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params JobProvenanceParams
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if strings.TrimSpace(params.JobID) == "" {
		return badParams(errors.New("job_id is required"))
	}
	row, err := system.Jobs.Get(ctx, params.JobID)
	if err != nil {
		return jobFailure(err, params.JobID)
	}
	provenance, err := batch.JobProvenance(ctx, system.Jobs, row)
	if err != nil {
		return jobFailure(err, params.JobID)
	}
	return marshal(provenance)
}

func zotioPreflight(ctx context.Context, raw json.RawMessage, system *bootstrap.System, delivery bool) ([]byte, *ipc.RPCError) {
	var params struct{}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if system.Zotio == nil || system.Zotio.CLI == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "Zotio integration is not configured"}
	}
	result, err := system.Zotio.CLI.Preflight(ctx)
	if err != nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: safeMessage(err, "Zotio preflight failed")}
	}
	update.NewZotio(system.Config.DataDir).RememberInstalledVersion(result.Version)
	if delivery {
		return marshal(system.Zotio.CheckDelivery(ctx, result))
	}
	return marshal(result)
}

func zotioQueue(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var options zotio.QueueOptions
	if err := ipc.DecodeParams(raw, &options); err != nil {
		return badParams(err)
	}
	if system.Zotio == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "Zotio integration is not configured"}
	}
	result, err := system.Zotio.QueueMissingPDF(ctx, options)
	if err != nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: safeMessage(err, "Zotio queue failed")}
	}
	return marshal(result)
}

func zotioMissingCount(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		Collection string `json:"collection"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if system.Zotio == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "Zotio integration is not configured"}
	}
	count, err := system.Zotio.MissingPDFCount(ctx, params.Collection)
	if err != nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: safeMessage(err, "Zotio missing-PDF count failed")}
	}
	return marshal(map[string]int{"missing": count})
}

func zotioLookupWorks(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var request zotio.LookupWorksRequest
	if err := ipc.DecodeParams(raw, &request); err != nil {
		return badParams(err)
	}
	if system.Zotio == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "Zotio integration is not configured"}
	}
	result, err := system.Zotio.LookupWorks(ctx, request)
	if err != nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: safeMessage(err, "Zotio ownership lookup failed")}
	}
	return marshal(result)
}

// LibraryLookupWorksRequest asks the generic holdings providers about a bounded
// batch of works.
//
// This is a new method rather than a widened zotio.lookup_works because nothing
// on the wire is additive (internal/ipc rejects unknown fields on the whole
// envelope) and, more importantly, because the two answer different questions:
// zotio.lookup_works returns a Zotero routing decision whose owned_missing_pdf
// status carries an item key callers act on, while this returns destination-
// neutral holdings claims plus per-source completeness. zotio.lookup_works keeps
// its old shape *and* its old semantics (ADR-0008 invariant 8).
type LibraryLookupWorksRequest struct {
	Works []ownership.Query `json:"works"`
	// ExpectedFingerprint binds the lookup to the configuration that selected
	// generic holdings. A daemon is reused per data_dir/socket, and --config may
	// name a different config with the same data directory, so without this a
	// stale or shared daemon would answer authoritatively against another
	// client's library.sources — reporting an empty registry as a complete
	// all-negative result, or suppressing a paper the caller's library does not
	// hold. Safe to require because this method is new: no released caller omits
	// it.
	ExpectedFingerprint string `json:"expected_fingerprint"`
}

func libraryLookupWorks(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var request LibraryLookupWorksRequest
	if err := ipc.DecodeParams(raw, &request); err != nil {
		return badParams(err)
	}
	if request.ExpectedFingerprint == "" || system == nil || request.ExpectedFingerprint != system.Config.LibraryFingerprint() {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "library configuration does not match caller"}
	}
	// The fingerprint proves the SOURCES match; it cannot prove this daemon chose
	// to consult them. A daemon with the same library.sources but zotio enabled
	// leaves the generic registry empty, and answering from it would be a
	// complete-looking negative.
	if system.Holdings == nil || !system.Holdings.Enabled() {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "generic library authority is not active"}
	}
	if len(request.Works) == 0 || len(request.Works) > 50 {
		return nil, &ipc.RPCError{Code: "invalid_argument", Message: "library lookup requires 1..50 works"}
	}
	return marshal(system.Holdings.Lookup(ctx, request.Works))
}

// WatchRemoveResult confirms removal of one scheduled watch.
type WatchRemoveResult struct {
	ID      int64 `json:"id"`
	Removed bool  `json:"removed"`
}

// WatchDigestResult contains recent alert-watch discoveries.
type WatchDigestResult struct {
	WatchID int64               `json:"watch_id"`
	Entries []watch.DigestEntry `json:"entries"`
}

func addWatch(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var input watch.CreateInput
	if err := ipc.DecodeParams(raw, &input); err != nil {
		return badParams(err)
	}
	if input.Filters.UsesV2Fields() {
		return badParams(errors.New("author, venue and collection filters need watch.add_v2"))
	}
	created, rpcErr := createWatch(ctx, input, system)
	if rpcErr != nil {
		return nil, rpcErr
	}
	return marshal(created)
}

func createWatch(ctx context.Context, input watch.CreateInput, system *bootstrap.System) (*watch.Watch, *ipc.RPCError) {
	if system == nil || system.Watches == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "watchlists are not configured"}
	}
	if source := strings.TrimSpace(input.Filters.Source); source != "" {
		configured := system.Config.Discovery.Sources
		if len(configured) == 0 {
			configured = []string{config.SourceOpenAlex}
		}
		// Every scheduled run would fail on a backend the daemon never built.
		if slices.Contains(config.SourcesInRole(config.RoleDiscoveryBackend), source) && !slices.Contains(configured, source) {
			return nil, &ipc.RPCError{Code: "invalid_argument", Message: fmt.Sprintf("discovery source %q is not configured; add it to discovery.sources and restart the daemon", source)}
		}
	}
	var created *watch.Watch
	var err error
	if input.Filters.UsesV2Fields() {
		created, err = system.WatchRunner.Add(ctx, input)
	} else {
		created, err = system.Watches.Create(ctx, input)
	}
	if err != nil {
		_, rpcErr := watchInputFailure(err)
		return nil, rpcErr
	}
	return created, nil
}

func listWatches(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	watches, rpcErr := loadWatches(ctx, raw, system)
	if rpcErr != nil {
		return nil, rpcErr
	}
	for i := range watches {
		watches[i] = watches[i].V1()
	}
	return marshal(watches)
}

func loadWatches(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]watch.Watch, *ipc.RPCError) {
	var params struct{}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		_, rpcErr := badParams(err)
		return nil, rpcErr
	}
	if system == nil || system.Watches == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "watchlists are not configured"}
	}
	watches, err := system.Watches.List(ctx)
	if err != nil {
		_, rpcErr := failure(err)
		return nil, rpcErr
	}
	return watches, nil
}

type CapturePurgeResult struct {
	Removed int `json:"removed"`
}

func listCaptures(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct{}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if system == nil || system.Captures == nil {
		return marshal([]any{})
	}
	rows, err := system.Captures.List(ctx)
	if err != nil {
		return failure(err)
	}
	if rows == nil {
		return marshal([]any{})
	}
	return marshal(rows)
}

func purgeCaptures(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		Host string `json:"host"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if system == nil || system.Captures == nil {
		return marshal(CapturePurgeResult{})
	}
	removed, err := system.Captures.Purge(ctx, params.Host)
	if err != nil {
		return failure(err)
	}
	return marshal(CapturePurgeResult{Removed: removed})
}

func adapterCapture(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		URL      string `json:"url"`
		Provider string `json:"provider"`
		Scenario string `json:"scenario"`
		SettleMS *int64 `json:"settle_ms,omitempty"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	parsed, err := url.ParseRequestURI(params.URL)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || len(params.URL) > 4000 {
		return badParams(errors.New("url must be a bounded https URL"))
	}
	if !adapterCaptureProviderRE.MatchString(params.Provider) {
		return badParams(errors.New("provider must be an adapter id such as wiley or sage: lowercase, starting with a letter, then letters, digits, underscore, or hyphen (max 64)"))
	}
	switch params.Scenario {
	case "success", "login-return", "no-entitlement", "drift", "terms":
	default:
		return badParams(errors.New("scenario must be success, login-return, no-entitlement, drift, or terms"))
	}
	if params.SettleMS != nil && (*params.SettleMS < 0 || *params.SettleMS > 10_000) {
		return badParams(errors.New("settle_ms must be between 0 and 10000"))
	}
	if system == nil || system.Browser == nil || system.Captures == nil || !system.Config.Captures.Enabled {
		return marshal(AdapterCaptureResult{Outcome: "not_permitted", Detail: "page capture storage is disabled"})
	}
	// The wait budget must scale with the requested settle: heavy provider
	// pages (JSTOR) can take ~30s to reach "complete" before the settle even
	// starts, and the result still rides a later sync frame.
	wait := 60 * time.Second
	if params.SettleMS != nil && *params.SettleMS > 0 {
		wait += time.Duration(*params.SettleMS) * time.Millisecond
	}
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	result := system.Browser.Capture(waitCtx, browser.CaptureRequest{
		URL: params.URL, Provider: params.Provider, Scenario: params.Scenario, SettleMS: params.SettleMS,
	})
	return marshal(result)
}

func watchDigest(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		ID    int64 `json:"id"`
		Limit int   `json:"limit"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil || params.ID <= 0 {
		if err == nil {
			err = errors.New("watch id is required")
		}
		return badParams(err)
	}
	if system == nil || system.Watches == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "watchlists are not configured"}
	}
	entries, err := system.Watches.Digest(ctx, params.ID, params.Limit)
	if err != nil {
		return failure(err)
	}
	return marshal(WatchDigestResult{WatchID: params.ID, Entries: entries})
}

func removeWatch(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params watch.IDInput
	if err := ipc.DecodeParams(raw, &params); err != nil || params.ID <= 0 {
		if err == nil {
			err = errors.New("watch id is required")
		}
		return badParams(err)
	}
	if system == nil || system.Watches == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "watchlists are not configured"}
	}
	if err := system.Watches.Remove(ctx, params.ID); err != nil {
		return failure(err)
	}
	return marshal(WatchRemoveResult{ID: params.ID, Removed: true})
}

// Error classes for watch.resume refusals. The CLI keys its guidance on them,
// so they are part of the method's contract.
const (
	WatchResumeNotDisabledClass    = "watch_not_disabled"
	WatchResumeRecoveryNeededClass = "watch_recovery_run_required"
)

// resumeWatch re-enables a watch that repeated failures disabled. It is its
// own method rather than a flag on watch.run so existing IPC shapes stay
// strict. It refuses unless a forced run has succeeded since the disable.
func resumeWatch(ctx context.Context, raw json.RawMessage, system *bootstrap.System, v2 bool) ([]byte, *ipc.RPCError) {
	var params watch.IDInput
	if err := ipc.DecodeParams(raw, &params); err != nil || params.ID <= 0 {
		if err == nil {
			err = errors.New("watch id is required")
		}
		return badParams(err)
	}
	if system == nil || system.Watches == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "watchlists are not configured"}
	}
	resumed, err := system.Watches.Resume(ctx, params.ID)
	switch {
	case errors.Is(err, watch.ErrWatchNotDisabled):
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: err.Error(), Detail: &ipc.ErrorDetail{ErrorClass: WatchResumeNotDisabledClass}}
	case errors.Is(err, watch.ErrWatchRecoveryRunRequired):
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: err.Error(), Detail: &ipc.ErrorDetail{ErrorClass: WatchResumeRecoveryNeededClass}}
	case err != nil:
		return failure(err)
	}
	if !v2 {
		return marshal(resumed.V1())
	}
	return marshal(resumed)
}

func runWatch(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params watch.IDInput
	if err := ipc.DecodeParams(raw, &params); err != nil || params.ID <= 0 {
		if err == nil {
			err = errors.New("watch id is required")
		}
		return badParams(err)
	}
	if system == nil || system.WatchRunner == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "watchlists are not configured"}
	}
	result, err := system.WatchRunner.Run(ctx, params.ID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Still internal with the watch class: the run path has no
			// not_found contract. The message names the id and the next step.
			return nil, &ipc.RPCError{
				Code: "internal", Message: "watch " + strconv.FormatInt(params.ID, 10) + " not found; run `papio watch list` to see watch ids",
				Detail: &ipc.ErrorDetail{ErrorClass: "watch_execution_failed"},
			}
		}
		return watchFailure(err)
	}
	return marshal(result)
}

// checkJobState refuses a state filter that names no job state. An unknown
// value matches no rows, so without this a typo reads as an empty queue.
func checkJobState(state string) *ipc.RPCError {
	if state == "" || job.ValidState(state) {
		return nil
	}
	return &ipc.RPCError{Code: "invalid_argument", Message: "unknown job state " + strconv.Quote(state) + "; valid states: " + strings.Join(job.States, ", ")}
}

func listJobs(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		State string `json:"state,omitempty"`
		Limit int    `json:"limit,omitempty"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if rpcErr := checkJobState(params.State); rpcErr != nil {
		return nil, rpcErr
	}
	rows, err := system.Jobs.List(ctx, params.State, params.Limit)
	if err != nil {
		return failure(err)
	}
	return marshal(rows)
}

// listActivity serves the durable activity feed. It is a new method rather than
// widening an existing jobs result, keeping IPC readers fail-closed across
// daemon/CLI versions.
func listActivity(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		Limit     int    `json:"limit,omitempty"`
		BeforeSeq int64  `json:"before_seq,omitempty"`
		JobID     string `json:"job_id,omitempty"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if system == nil || system.Store == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "store is not configured"}
	}
	jobID := strings.TrimSpace(params.JobID)
	if jobID != "" && system.Jobs != nil {
		// An id that names no job would otherwise return an empty page,
		// indistinguishable from a real job with no events.
		if _, err := system.Jobs.Get(ctx, jobID); err != nil {
			return jobFailure(err, jobID)
		}
	}
	entries, truncated, err := system.Store.RecentEventsPage(params.Limit, params.BeforeSeq, jobID)
	if err != nil {
		return failure(err)
	}
	return marshal(ActivityPage{Entries: entries, Truncated: truncated})
}

// listFailureSummaries is an additive read model: failures.list_v1 owns its
// result shape rather than widening the older jobs.failures response.
func listFailureSummaries(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		Limit      int  `json:"limit,omitempty"`
		ByProvider bool `json:"by_provider,omitempty"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if system == nil || system.Store == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "store is not configured"}
	}
	failures, truncated, err := system.Store.FailureSummaries(ctx, params.Limit, params.ByProvider)
	if err != nil {
		return failure(err)
	}
	return marshal(FailuresPage{Failures: failures, Truncated: truncated})
}

// pageBulkStats exposes store.PageBulkStats behind stats.page_bulk
// (dev/post-build-followups.md item 3): the papio stats page-bulk read
// model over page_bulk_runs.
func pageBulkStats(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct{}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if system == nil || system.Store == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "store is not configured"}
	}
	origins, err := system.Store.PageBulkStats(ctx)
	if err != nil {
		return failure(err)
	}
	return marshal(PageBulkStatsPage{Origins: origins})
}

// listJobsV2 is jobs.list with the one thing a cohort-scale consumer cannot
// derive for itself: whether the page it just read was the whole list. It is a
// new method rather than a widened jobs.list result because the IPC envelope is
// decoded with DisallowUnknownFields, so an added field would make every older
// CLI reject a newer daemon's response.
func listJobsV2(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		State string `json:"state,omitempty"`
		Limit int    `json:"limit,omitempty"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if rpcErr := checkJobState(params.State); rpcErr != nil {
		return nil, rpcErr
	}
	rows, truncated, err := system.Jobs.ListPage(ctx, params.State, params.Limit)
	if err != nil {
		return failure(err)
	}
	return marshal(agentjson.Envelope("jobs", rows, truncated))
}

// repairAwaitingHuman returns an ORPHANED parked job to resolving: one that is
// awaiting_human with no open action left to act on, which no other verb can
// reach (jobs.retry refuses parked jobs by design, and actions.open needs an
// open handoff action). It is deliberately orphan-only and never accepts action
// ids, so a consumer cannot close actions it never read; a job that still has
// open actions is reported as such rather than repaired. This does not weaken
// the "handoff offers do not hard-expire" decision: nothing expires here, and
// the transactional lease predicate inside the store keeps an in-flight adoption
// from losing its download.
func repairAwaitingHuman(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		JobID string `json:"job_id"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil || strings.TrimSpace(params.JobID) == "" {
		if err == nil {
			err = errors.New("job_id is required")
		}
		return badParams(err)
	}
	row, err := system.Jobs.Get(ctx, params.JobID)
	if err != nil {
		return failure(err)
	}
	if row.State != job.StateAwaitingHuman {
		return marshal(RepairResult{JobID: params.JobID, Outcome: "not_parked", State: row.State})
	}
	open, err := system.Jobs.ListOpenHumanActionsForJobs(ctx, []string{params.JobID})
	if err != nil {
		return failure(err)
	}
	if len(open) != 0 {
		return marshal(RepairResult{JobID: params.JobID, Outcome: "has_open_actions", State: row.State})
	}
	err = system.Jobs.RepairAwaitingHuman(ctx, params.JobID, nil, map[string]any{"reason": "orphan_repair"})
	switch {
	case errors.Is(err, job.ErrConflict):
		// The job was leased or left awaiting_human between the read above and
		// the transaction. The store is authoritative; report the race.
		return marshal(RepairResult{JobID: params.JobID, Outcome: "conflict", State: row.State})
	case err != nil:
		return failure(err)
	}
	return marshal(RepairResult{JobID: params.JobID, Repaired: true, Outcome: "repaired", State: job.StateResolving})
}

func redriveJob(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		JobID            string `json:"job_id"`
		ExpectedRevision *int64 `json:"expected_revision"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if strings.TrimSpace(params.JobID) == "" || params.ExpectedRevision == nil || *params.ExpectedRevision < 0 {
		return badParams(errors.New("job_id and non-negative expected_revision are required"))
	}
	// Only a needs_review park left by an adopted file papio could not move
	// aside needs the filesystem; every other shape ignores the observation.
	fileGone := false
	if row, err := system.Jobs.Get(ctx, params.JobID); err == nil && row.State == job.StateNeedsReview {
		fileGone = adoptedFileGone(&system.Config, params.JobID)
	}
	id, err := system.Jobs.RedriveInstitutionalHandoff(ctx, params.JobID, *params.ExpectedRevision,
		system.Config.OpenURLBaseFor, func(detail string) bool {
			_, ok := app.OABrowserHandoffURL(detail)
			return ok
		}, fileGone, app.InstitutionalOpenURLHandoffDetail)
	if err != nil {
		return failure(err)
	}
	return marshal(RedriveResult{JobID: params.JobID, ActionID: id})
}

// adoptedFileGone reports whether no adoption root holds a file for jobID:
// each job directory is absent or holds only dotfiles (.DS_Store), which the
// adoption sweep never reads. A listing that fails or hits the TCC deadline is
// not evidence of absence, so it reports false and the park stays.
func adoptedFileGone(cfg *config.Config, jobID string) bool {
	for _, root := range cfg.AdoptionRoots() {
		entries, err := browser.BoundedReadDir(filepath.Join(root, jobID), nil, nil)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false
		}
		for _, entry := range entries {
			if !strings.HasPrefix(entry.Name(), ".") {
				return false
			}
		}
	}
	return true
}

func jobReceipt(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		JobID string `json:"job_id"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil || strings.TrimSpace(params.JobID) == "" {
		if err == nil {
			err = errors.New("job_id is required")
		}
		return badParams(err)
	}
	row, err := system.Jobs.Get(ctx, params.JobID)
	if err != nil {
		return failure(err)
	}
	principal, err := system.Jobs.Principal(ctx, params.JobID)
	if err != nil {
		return failure(err)
	}
	tiers, err := system.Jobs.AttemptedTiers(ctx, params.JobID)
	if err != nil {
		return failure(err)
	}
	components, err := system.Jobs.Components(ctx, params.JobID)
	if err != nil {
		return failure(err)
	}
	if components == nil {
		components = []job.Component{}
	}
	if tiers == nil {
		tiers = []string{}
	}
	// An empty reason stays empty: a job that has not ended has no reason, which
	// is not the same fact as "ended for an unrecognised reason".
	var reason job.TerminalReason
	if row.TerminalReason != "" {
		reason = job.NormalizeTerminalReason(row.TerminalReason)
	}
	receipt := Receipt{
		JobID:           row.ID,
		RequestID:       row.WorkRequestID,
		State:           row.State,
		Terminal:        job.Terminal(row.State),
		Principal:       string(principal),
		TerminalReason:  string(reason),
		AttemptedTiers:  tiers,
		Components:      components,
		BundleAvailable: row.State == job.StateReady || row.State == job.StateImported,
	}
	return marshal(receipt)
}

// addComponent files a supplement or appendix beside a job's main artifact. A
// quotation absent from a main PDF may sit in a supplement, so a consumer that
// reports "not found" without them would be making an accusation papio's own
// evidence does not support (ADR-0007).
func addComponent(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		JobID string `json:"job_id"`
		Path  string `json:"path"`
		Role  string `json:"role"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if strings.TrimSpace(params.JobID) == "" || strings.TrimSpace(params.Path) == "" || strings.TrimSpace(params.Role) == "" {
		return badParams(errors.New("job_id, path, and role are required"))
	}
	if system == nil || system.App == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "acquisition service is not configured"}
	}
	if err := system.App.AdoptComponent(ctx, params.JobID, params.Path, params.Role); err != nil {
		return nil, componentFailure(err)
	}
	return componentsResult(ctx, params.JobID, system)
}

// addStagedComponent files a supplement or appendix the operator staged with
// `papio jobs add-component`. The params name the job and one file name inside
// the daemon-owned staging directory for that job, never a filesystem path, so
// a caller cannot make the daemon read an arbitrary file, and the file does not
// have to live in the browser adoption directory the daemon sweeps for a
// finished job. It is a separate method so jobs.add_component keeps the exact
// params ADR-0009 ratified.
func addStagedComponent(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		JobID string `json:"job_id"`
		Name  string `json:"name"`
		Role  string `json:"role"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if strings.TrimSpace(params.JobID) == "" || strings.TrimSpace(params.Name) == "" || strings.TrimSpace(params.Role) == "" {
		return badParams(errors.New("job_id, name, and role are required"))
	}
	if system == nil || system.App == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "acquisition service is not configured"}
	}
	if err := system.App.AdoptStagedComponent(ctx, params.JobID, params.Name, params.Role); err != nil {
		return nil, componentFailure(err)
	}
	return componentsResult(ctx, params.JobID, system)
}

// componentFailure classifies an AdoptComponent or AdoptStagedComponent error.
// Every sentinel is an ordinary operator mistake, not a daemon fault, so it
// must say what to change. The path sentinel deliberately does NOT echo the
// wrapped error: confinement failures carry the caller's filesystem path, and
// the daemon log is the place for that, not an RPC message.
func componentFailure(err error) *ipc.RPCError {
	switch {
	case errors.Is(err, app.ErrComponentRole):
		_, rpcErr := badParams(err)
		return rpcErr
	case errors.Is(err, app.ErrComponentPrecondition):
		log.Printf("rpc add_component precondition: %v", err)
		return &ipc.RPCError{Code: "precondition_failed", Message: "the job holds no main artifact to attach a component to"}
	case errors.Is(err, app.ErrComponentNoAdoptionRoot):
		log.Printf("rpc add_component adoption directory: %v", err)
		return &ipc.RPCError{Code: "precondition_failed", Message: "the job has no adoption directory; the daemon removes it for a finished job, so use `papio jobs add-component`, which stages the file itself"}
	case errors.Is(err, app.ErrComponentStagedName):
		log.Printf("rpc add_component staged name rejected: %v", err)
		return &ipc.RPCError{Code: "invalid_argument", Message: "the name must be a regular file staged in the job's component staging directory"}
	case errors.Is(err, app.ErrComponentPath):
		log.Printf("rpc add_component path rejected: %v", err)
		return &ipc.RPCError{Code: "invalid_argument", Message: "the file must be a regular file inside the job's adoption root"}
	case errors.Is(err, app.ErrComponentRejected):
		return &ipc.RPCError{Code: "invalid_argument", Message: safeMessage(err, "component rejected")}
	}
	_, rpcErr := failure(err)
	return rpcErr
}

func componentsResult(ctx context.Context, jobID string, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	components, err := system.Jobs.Components(ctx, jobID)
	if err != nil {
		return failure(err)
	}
	return marshal(agentjson.Envelope("components", components, false))
}

// supplyPDF adopts a main PDF the operator staged with `papio jobs
// supply-pdf`. The params name the job and one file name inside the
// daemon-owned staging directory for that job, never a filesystem path, so a
// caller cannot make the daemon read an arbitrary file. The file then takes
// the browser adoption path: quarantine, identity validation, and the review
// gate.
func supplyPDF(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		JobID string `json:"job_id"`
		Name  string `json:"name"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if strings.TrimSpace(params.JobID) == "" || strings.TrimSpace(params.Name) == "" {
		return badParams(errors.New("job_id and name are required"))
	}
	if system == nil || system.App == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "acquisition service is not configured"}
	}
	supplied, err := system.App.SupplyPDF(ctx, params.JobID, params.Name)
	if err != nil {
		// The name sentinel does not echo the wrapped error: confinement
		// failures carry the staging path, which belongs in the daemon log.
		var finished *app.SuppliedPDFJobFinishedError
		switch {
		case errors.As(err, &finished):
			return nil, &ipc.RPCError{
				Code:    "precondition_failed",
				Message: "the job is " + finished.State + ", which is final; it cannot take a supplied PDF",
				Detail:  &ipc.ErrorDetail{ErrorClass: SupplyPDFJobFinishedClass},
			}
		case errors.Is(err, app.ErrSuppliedPDFName):
			log.Printf("rpc supply_pdf name rejected: %v", err)
			return nil, &ipc.RPCError{Code: "invalid_argument", Message: "the name must be a regular file staged in the job's supply directory"}
		case errors.Is(err, app.ErrSuppliedPDFSize):
			return nil, &ipc.RPCError{Code: "invalid_argument", Message: safeMessage(err, "the supplied PDF is too large")}
		case errors.Is(err, app.ErrSuppliedPDFState):
			return nil, &ipc.RPCError{Code: "precondition_failed", Message: safeMessage(err, "the job cannot take a supplied PDF")}
		case errors.Is(err, job.ErrAdoptNotAwaiting):
			return nil, &ipc.RPCError{Code: "precondition_failed", Message: "the job is not waiting for a PDF; check it with papio jobs get"}
		}
		return failure(err)
	}
	row, err := system.Jobs.Get(ctx, params.JobID)
	if err != nil {
		return failure(err)
	}
	return marshal(SupplyPDFResult{
		JobID: params.JobID, Outcome: supplied.Outcome, State: row.State,
		SHA256: supplied.SHA256, CandidateID: supplied.CandidateID,
	})
}

func getJob(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		JobID string `json:"job_id"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil || strings.TrimSpace(params.JobID) == "" {
		if err == nil {
			err = errors.New("job_id is required")
		}
		return badParams(err)
	}
	row, err := system.Jobs.Get(ctx, params.JobID)
	if err != nil {
		return jobFailure(err, params.JobID)
	}
	events, err := system.Jobs.Events(ctx, params.JobID)
	if err != nil {
		return jobFailure(err, params.JobID)
	}
	attributedActions, err := system.Jobs.ListHumanActionsForJob(ctx, params.JobID)
	if err != nil {
		return jobFailure(err, params.JobID)
	}
	// One job-scoped read: the legacy global read was O(total actions) per
	// single-job request, and `papio status` calls this once per row. The
	// empty result is always [] rather than the old null, which came from
	// reslicing the global read; every consumer decodes into a slice, where
	// Go treats null and [] identically.
	jobActions := make([]job.HumanAction, 0, len(attributedActions))
	for _, action := range attributedActions {
		jobActions = append(jobActions, action.Action)
	}
	return marshal(JobDetail{Job: row, Events: events, Actions: jobActions})
}

func cancelJob(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		JobID string `json:"job_id"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil || strings.TrimSpace(params.JobID) == "" {
		if err == nil {
			err = errors.New("job_id is required")
		}
		return badParams(err)
	}
	cancelErr := system.App.CancelJob(ctx, params.JobID, "cancelled by user")
	if cancelErr != nil && !errors.Is(cancelErr, app.ErrCompensationIncomplete) {
		return jobFailure(cancelErr, params.JobID)
	}
	// The cancellation has committed even when its delivery compensation did
	// not, so the job's capture lease is released on both paths.
	releaseCaptureLeaseAfterCommit(ctx, system, params.JobID)
	if cancelErr != nil {
		return failure(cancelErr)
	}
	// Cancel is an idempotent no-op on a job that already reached any
	// terminal state, so "cancelled" reports the state the job is in now: a
	// job that finished a moment earlier was not cancelled by this call.
	row, err := system.Jobs.Get(ctx, params.JobID)
	if err != nil {
		return jobFailure(err, params.JobID)
	}
	return marshal(map[string]any{"job_id": params.JobID, "cancelled": row.State == job.StateCancelled})
}

func retryJob(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		JobID string `json:"job_id"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil || strings.TrimSpace(params.JobID) == "" {
		if err == nil {
			err = errors.New("job_id is required")
		}
		return badParams(err)
	}
	if err := recoveryService(system).Retry(ctx, params.JobID); err != nil {
		return jobFailure(err, params.JobID)
	}
	return marshal(map[string]any{"job_id": params.JobID, "state": job.StateResolving})
}

// captureReleaseTimeout bounds the capture-lease release that follows a
// committed job mutation.
const captureReleaseTimeout = 10 * time.Second

// releaseCaptureLeaseAfterCommit drops a job's provisional page-capture lease
// once the job's own mutation has committed. That mutation stands whatever
// happens here, so neither a caller that has gone away nor a release failure
// may turn it into an RPC failure the operator cannot repeat past: the
// release runs on a detached, bounded context and a failure is logged. A
// stranded lease only keeps diagnostic captures out of retention, and the
// bridge's lease sweep releases any lease whose job is not awaiting a human.
func releaseCaptureLeaseAfterCommit(ctx context.Context, system *bootstrap.System, jobID string) {
	if system.Captures == nil {
		return
	}
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), captureReleaseTimeout)
	defer cancel()
	if err := system.Captures.ReleaseJob(releaseCtx, jobID); err != nil {
		log.Printf("papio: releasing capture lease for %s after a committed change: %v", jobID, err)
	}
}

func resolveAction(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	return resolveActionCAS(ctx, raw, system)
}

// dismissAction closes a stale human action without disturbing its job. A new
// method rather than a widened actions.resolve, which is identity-review only:
// an older CLI rejects an unknown field but tolerates an unknown method.
//
// It exists because an advisory on a TERMINAL job previously had no supported
// way out. Cancel refuses a terminal job, resolve handles only identity review,
// and CloseStaleHumanActions deliberately spares informational advisories so a
// real conservative trace survives. Two operators hit that in one day: one
// edited the database directly, the other retried a settled job purely to
// cancel it again.
func dismissAction(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		ActionID         int64 `json:"action_id"`
		ExpectedRevision int64 `json:"expected_revision"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if params.ActionID <= 0 || params.ExpectedRevision <= 0 {
		return badParams(errors.New("action_id and expected_revision are required and must be positive"))
	}
	jobID, err := system.App.DismissAction(ctx, params.ActionID, params.ExpectedRevision)
	if err != nil {
		return failure(err)
	}
	return marshal(map[string]any{"job_id": jobID, "action_id": params.ActionID})
}

func listActions(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		OpenOnly *bool `json:"open_only,omitempty"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	openOnly := true
	if params.OpenOnly != nil {
		openOnly = *params.OpenOnly
	}
	actions, err := system.Jobs.ListHumanActions(ctx, openOnly)
	if err != nil {
		return failure(err)
	}
	return marshal(actions)
}

// listActionsV2 bounds actions.list, which is unbounded today, and reports
// truncation as a proof. New method for the same wire reason as jobs.list_v2.
func listActionsV2(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		OpenOnly *bool `json:"open_only,omitempty"`
		Limit    int   `json:"limit,omitempty"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	openOnly := true
	if params.OpenOnly != nil {
		openOnly = *params.OpenOnly
	}
	actions, truncated, err := system.Jobs.ListHumanActionsPage(ctx, openOnly, params.Limit)
	if err != nil {
		return failure(err)
	}
	return marshal(agentjson.Envelope("actions", actions, truncated))
}

// ActionRouteResult keeps the route out of the strictly decoded actions.open
// and actions.open_plan replies. A rediscovery never has a URL to launch.
type ActionRouteResult struct {
	URL        string `json:"url"`
	Rediscover bool   `json:"rediscover"`
}

func actionRoute(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		JobID    string `json:"job_id"`
		ActionID int64  `json:"action_id"`
		Revision int64  `json:"revision"`
		Refresh  bool   `json:"refresh"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if params.JobID == "" || params.ActionID <= 0 || params.Revision <= 0 {
		return badParams(errors.New("job_id, action_id and revision are required"))
	}
	ids := []string{params.JobID}
	actions, err := system.Jobs.ListOpenHumanActionsForJobs(ctx, ids)
	if err != nil {
		return failure(err)
	}
	for _, action := range actions {
		if action.ID != params.ActionID || action.Revision != params.Revision || action.Kind == "openurl_available" {
			continue
		}
		row, err := system.Jobs.Get(ctx, params.JobID)
		if err != nil {
			return failure(err)
		}
		if row.State != job.StateAwaitingHuman {
			break
		}
		if action.Kind == "manual_download" {
			rediscover, err := drive.ManualDownloadsToRediscover(ctx, system.Jobs, ids)
			if err != nil {
				return failure(err)
			}
			if len(rediscover) != 0 {
				return marshal(ActionRouteResult{Rediscover: true})
			}
		}
		// The store reads have finished. A real open may now warm the
		// daemon's route cache before the bridge takes its focus lock.
		mode := app.RoutePreview
		if params.Refresh {
			mode = app.RouteRefresh
		}
		target, ok, err := system.App.ResolveActionURL(ctx, &action, *row, mode)
		if err != nil {
			return failure(err)
		}
		if !ok {
			return marshal(ActionRouteResult{})
		}
		return marshal(ActionRouteResult{URL: target})
	}
	return failure(job.ErrConflict)
}

func openActions(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params ActionsOpenParams
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if system == nil {
		return marshal(ActionsOpenResult{})
	}
	// The request is a set. A job named twice is rediscovered, focused,
	// counted and audited once, so Queued and the audit batch_size never
	// exceed the distinct jobs; first-seen order is kept.
	jobIDs := uniqueJobIDs(params.JobIDs)
	// A manual download whose route is not the library's goes back to
	// resolving before anything is focused; focusing it would open the
	// library link. This does not need a browser: resolving re-derives the
	// open-access handoff, which the bridge offers once one is connected.
	if system.Jobs != nil {
		var err error
		if jobIDs, err = drive.RediscoverManualDownloads(ctx, system.Jobs, system.Config.OpenURLBaseFor, jobIDs); err != nil {
			return failure(err)
		}
	}
	if system.Browser == nil {
		return marshal(ActionsOpenResult{})
	}
	queued, sessionLive, err := drive.OpenHandoffs(ctx, system.Browser, system.Jobs, jobIDs, PrincipalFrom(ctx))
	if err != nil {
		return failure(err)
	}
	return marshal(ActionsOpenResult{Queued: queued, SessionLive: sessionLive})
}

// uniqueJobIDs returns ids without repeats, in first-seen order.
func uniqueJobIDs(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	return unique
}

// planOpenActions answers, without changing anything, which of the named
// jobs actions.open would send back to resolving; `papio actions open` prints
// that for --dry-run and keeps those jobs off its OS-launcher fallback.
func planOpenActions(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params ActionsOpenParams
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if system == nil || system.Jobs == nil {
		return marshal(ActionsOpenPlanResult{Rediscover: []string{}})
	}
	rediscover, err := drive.ManualDownloadsToRediscover(ctx, system.Jobs, params.JobIDs)
	if err != nil {
		return failure(err)
	}
	return marshal(ActionsOpenPlanResult{Rediscover: rediscover})
}

func getArtifact(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		JobID  string `json:"job_id,omitempty"`
		SHA256 string `json:"sha256,omitempty"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if (params.JobID == "") == (params.SHA256 == "") {
		return badParams(errors.New("exactly one of job_id or sha256 is required"))
	}
	sha := params.SHA256
	if params.JobID != "" {
		row, err := system.Jobs.Get(ctx, params.JobID)
		if err != nil {
			return failure(err)
		}
		sha = row.ArtifactSHA256
		if sha == "" {
			return nil, &ipc.RPCError{Code: "not_found", Message: "job has no validated artifact"}
		}
	}
	artifact, err := system.Jobs.GetArtifact(ctx, sha)
	if err != nil {
		return failure(err)
	}
	if artifact == nil {
		return nil, &ipc.RPCError{Code: "not_found", Message: "artifact not found"}
	}
	return marshal(ArtifactResult{Artifact: artifact})
}

func exportBundle(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	// Body withheld: see BundleResult. The exported file at Path is the
	// canonical document either way, so an older CLI still gets the export it
	// asked for and reads the bundle from disk.
	path, _, rpcErr := exportBundleFile(ctx, raw, system)
	if rpcErr != nil {
		return nil, rpcErr
	}
	return marshal(BundleResult{Path: path})
}

func exportBundleWithBody(ctx context.Context, raw json.RawMessage, system *bootstrap.System, supportsComponents bool) ([]byte, *ipc.RPCError) {
	path, result, rpcErr := exportBundleFile(ctx, raw, system)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if !supportsComponents && result.SchemaVersion != protocol.AcquisitionBundleSchemaVersionV2 {
		result = nil
	}
	return marshal(BundleResult{Path: path, Bundle: result})
}

// bundleDocument is a pure read: it builds and validates the bundle and returns
// it, writing nothing. bundle.export* materialises a directory as a side
// effect, which is the wrong shape for a ratified reader whose caller wants the
// document rather than a file it must then clean up.
func bundleDocument(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	jobID, rpcErr := requireJobID(raw)
	if rpcErr != nil {
		return nil, rpcErr
	}
	document, _, err := system.Bundle.Document(ctx, jobID)
	if err != nil {
		return failure(err)
	}
	// The same bytes bundle.json is written with, so a consumer reading over
	// IPC and one reading the exported file see an identical document.
	encoded, err := bundle.EncodeDocument(document)
	if err != nil {
		return failure(err)
	}
	return marshal(DocumentResult{SchemaVersion: document.SchemaVersion, Document: string(encoded)})
}

func locateArtifact(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	jobID, rpcErr := requireJobID(raw)
	if rpcErr != nil {
		return nil, rpcErr
	}
	// Locate, not Document: a ready job whose bytes hash correctly stays
	// locatable even when bundle construction would fail for reasons that have
	// nothing to do with finding the file.
	art, err := system.Bundle.Locate(ctx, jobID)
	if err != nil {
		return failure(err)
	}
	return marshal(ArtifactLocation{
		SHA256:    art.SHA256,
		SizeBytes: art.SizeBytes,
		MIME:      art.MIME,
		Path:      art.Path,
	})
}

func requireJobID(raw json.RawMessage) (string, *ipc.RPCError) {
	var params struct {
		JobID string `json:"job_id"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil || strings.TrimSpace(params.JobID) == "" {
		if err == nil {
			err = errors.New("job_id is required")
		}
		_, rpcErr := badParams(err)
		return "", rpcErr
	}
	return params.JobID, nil
}

func exportBundleFile(ctx context.Context, raw json.RawMessage, system *bootstrap.System) (string, *protocol.AcquisitionBundle, *ipc.RPCError) {
	var params struct {
		JobID     string `json:"job_id"`
		OutputDir string `json:"output_dir"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil || params.JobID == "" || params.OutputDir == "" {
		if err == nil {
			err = errors.New("job_id and output_dir are required")
		}
		_, rpcErr := badParams(err)
		return "", nil, rpcErr
	}
	// The daemon's working directory is whatever its launcher had, not the
	// caller's, so a relative destination would land somewhere the caller never
	// named and then be reported as if it were theirs.
	if !filepath.IsAbs(params.OutputDir) {
		return "", nil, &ipc.RPCError{Code: "invalid_argument", Message: "output_dir must be an absolute path"}
	}
	path, result, err := system.Bundle.Export(ctx, params.JobID, params.OutputDir)
	if err != nil {
		_, rpcErr := failure(err)
		return "", nil, rpcErr
	}
	return path, result, nil
}

func runDoctor(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct{}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	return marshal(system.DoctorReport(ctx))
}

func zotioPlan(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		JobIDs []string `json:"job_ids"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	plans, err := system.Zotio.PlanJobs(ctx, params.JobIDs)
	if err != nil {
		return zotioFailure(err)
	}
	return marshal(map[string]any{"plans": plans})
}

func zotioImportBackfill(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var req zotio.ImportBackfillRequest
	if err := ipc.DecodeParams(raw, &req); err != nil {
		return badParams(err)
	}
	if system.Zotio == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "Zotio integration is not configured"}
	}
	var importer zotio.ImportBackfillImporter
	if req.Apply {
		if system.App == nil || system.App.AutoImporter == nil {
			return nil, &ipc.RPCError{Code: "precondition_failed", Message: "Zotio integration is not configured"}
		}
		importer = system.App.AutoImporter
	}
	result, err := system.Zotio.ImportBackfill(ctx, req, importer)
	if err != nil {
		return zotioFailure(err)
	}
	return marshal(result)
}

func zotioTagsReconcile(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct{}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	result, err := system.Zotio.ReconcileTags(ctx)
	if err != nil {
		return zotioFailure(err)
	}
	return marshal(result)
}

func zotioTagsRetractions(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		Apply bool `json:"apply"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	result, err := system.Zotio.ReconcileRetractionTags(ctx, params.Apply)
	if err != nil {
		return zotioFailure(err)
	}
	return marshal(result)
}

func zotioApply(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		PlanID             string `json:"plan_id"`
		ConfirmationSHA256 string `json:"confirmation_sha256"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if params.PlanID == "" || params.ConfirmationSHA256 == "" {
		return badParams(errors.New("plan_id and confirmation_sha256 are required"))
	}
	result, err := system.Zotio.Apply(ctx, params.PlanID, params.ConfirmationSHA256)
	if err != nil {
		return zotioFailure(err)
	}
	return marshal(result)
}

func browserHostHello(raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params BrowserHostHello
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	system.Browser.HostHello(params.SessionID, params.Features, params.DownloadSpool, params.ProfileID)
	return marshal(struct{}{})
}

func browserSync(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		SessionID      string            `json:"session_id,omitempty"`
		RequireProfile bool              `json:"require_profile,omitempty"`
		Goodbye        bool              `json:"goodbye,omitempty"`
		Messages       []json.RawMessage `json:"messages,omitempty"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if params.RequireProfile && !system.Browser.HasProfileDeclaration(params.SessionID) {
		return badParams(errors.New("missing browser host profile declaration; reconnect the native host"))
	}
	outbound, err := system.Browser.Sync(ctx, params.SessionID, params.Goodbye, params.Messages)
	if err != nil {
		if errors.Is(err, browser.ErrInvalidFrame) || errors.Is(err, browser.ErrOutboundFrame) {
			// Fail-closed protocol violations and daemon-generated invalid
			// outbound frames remain fatal at the native-host boundary.
			if errors.Is(err, browser.ErrInvalidFrame) {
				return nil, &ipc.RPCError{Code: "invalid_argument", Message: safeMessage(err, "invalid browser frame")}
			}
			return failure(err)
		}
		// failures are explicit application dispositions so the native host
		// can report one request failure without tearing down the session.
		log.Printf("browser sync application failure: %v", err)
		return nil, &ipc.RPCError{Code: "application_failure", Message: "browser request could not be completed"}
	}
	if outbound == nil {
		outbound = []json.RawMessage{}
	}
	return marshal(map[string]any{"outbound": outbound})
}

// browserSessions lists connected browser sessions and arbitration counters.
func browserSessions(raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct{}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	sessions, denied, takeovers := system.Browser.Sessions()
	type legacySession struct {
		ID               string `json:"id"`
		ExtensionVersion string `json:"extension_version"`
		Holder           bool   `json:"holder"`
		HelloAt          string `json:"hello_at"`
		LastSyncAt       string `json:"last_sync_at"`
	}
	legacy := make([]legacySession, 0, len(sessions))
	for _, s := range sessions {
		legacy = append(legacy, legacySession{
			ID: s.ID, ExtensionVersion: s.ExtensionVersion, Holder: s.Holder,
			HelloAt: s.HelloAt, LastSyncAt: s.LastSyncAt,
		})
	}
	return marshal(map[string]any{"sessions": legacy, "denied_hellos": denied, "takeovers": takeovers})
}

// Older clients reject unknown result fields, so only v3 requests capabilities.
func browserSessionList(raw json.RawMessage, list func() ([]browser.SessionSummary, int, int)) ([]byte, *ipc.RPCError) {
	var params struct{}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	sessions, denied, takeovers := list()
	if sessions == nil {
		sessions = []browser.SessionSummary{}
	}
	return marshal(map[string]any{"sessions": sessions, "denied_hellos": denied, "takeovers": takeovers})
}

// browserClaim promotes a pending browser session to holder.
func browserClaim(raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		SessionID string `json:"session_id"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if strings.TrimSpace(params.SessionID) == "" {
		return badParams(errors.New("session_id is required"))
	}
	resolved, err := system.Browser.Claim(params.SessionID)
	if err != nil {
		return nil, &ipc.RPCError{Code: "invalid_argument", Message: safeMessage(err, "unknown browser session")}
	}
	return marshal(map[string]any{"claimed": true, "session_id": resolved})
}

// browserDevReload latches a one-shot dev_reload for the current holder so a
// development-mode extension reloads itself from disk. It never restarts a
// store-installed extension: the extension refuses the frame unless
// chrome.management.getSelf() reports installType "development".
func browserDevReload(raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		SessionID string `json:"session_id"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	sessionID, reloadID, err := system.Browser.RequestDevReload(params.SessionID)
	if err != nil {
		return nil, &ipc.RPCError{Code: "invalid_argument", Message: safeMessage(err, "no browser session holds the bridge")}
	}
	return marshal(map[string]any{"session_id": sessionID, "reload_id": reloadID})
}

func browserResolveEffectPermit(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		PermitID string `json:"permit_id"`
		Reason   string `json:"reason"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	params.PermitID = strings.TrimSpace(params.PermitID)
	params.Reason = strings.TrimSpace(params.Reason)
	if params.PermitID == "" || params.Reason == "" {
		return badParams(errors.New("permit_id and reason are required"))
	}
	if err := system.Jobs.ResolveUnknownEffectPermit(ctx, params.PermitID, params.Reason); err != nil {
		if errors.Is(err, job.ErrEffectPermitStale) {
			return nil, &ipc.RPCError{Code: "invalid_argument", Message: "effect permit is missing or not unknown_completion"}
		}
		return failure(err)
	}
	return marshal(map[string]any{"resolved": true, "permit_id": params.PermitID})
}

// searchDiscovery maps strict RPC input to the configured discovery sources.
func searchDiscovery(ctx context.Context, raw json.RawMessage, system *bootstrap.System, v2 bool) ([]byte, *ipc.RPCError) {
	var params discovery.SearchParams
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if strings.TrimSpace(params.Query) == "" && !params.HasCitationSnowball() {
		return badParams(errors.New("query is required unless a citation snowball DOI or PMID is supplied"))
	}
	if system == nil || system.Discovery == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "discovery is not configured"}
	}
	works, partial, err := searchWithPartialFailures(ctx, system.Discovery, params)
	// A backend that broke while another answered used to vanish here, leaving
	// a user unable to tell a dead backend from an unindexed work; a backend
	// that broke on every request used to log nothing at all, which is
	// backwards from what an operator needs. Both cases get the same
	// per-source log line here, unconditionally, before the error branch below
	// even runs. The messages are already sanitized by discovery; papio doctor
	// reports the same state.
	for _, failure := range partial {
		log.Printf("warning: discovery backend %s failed: %s", failure.Source, failure.Message)
	}
	if err != nil {
		// safeMessage bounds length but does not redact; the message built
		// below is already sanitized. SummarizeFailures names every backend
		// that broke — errors.As on a joined error only surfaces whichever
		// cause it finds first, which named one backend even when every
		// backend failed. partial is empty only when the configured source
		// does not implement PartialSearcher (a single backend, or a test
		// double), so SanitizeError on the raw error is still the right
		// fallback there.
		message := discovery.SummarizeFailures(partial)
		if message == "" {
			message = discovery.SanitizeError(err)
		}
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: safeMessage(errors.New(message), "discovery search failed")}
	}
	// Generic holdings sources answer only when zotio does not: mixed precedence
	// is out of scope (ADR-0008), and when zotio is configured its classification
	// stays exactly as it was.
	if system.Holdings.Enabled() {
		if warning := discovery.ClassifyHoldings(ctx, works, system.Holdings); warning != "" {
			log.Printf("warning: %s", warning)
		}
	} else {
		var lookup discovery.OwnershipLookup
		if system.Zotio != nil {
			lookup = system.Zotio
		}
		if warning := discovery.ClassifyOwnership(ctx, works, lookup); warning != "" {
			log.Printf("warning: %s", warning)
		}
	}
	if !v2 {
		works = discovery.WithoutFollowIDs(works)
	}
	return marshal(works)
}

// searchWithPartialFailures prefers the partial-aware search when the configured
// discovery source supports it, so a backend that failed alongside a successful
// one can still be reported. A source that does not (a single backend, or a test
// double) keeps the plain path.
func searchWithPartialFailures(ctx context.Context, source discovery.Source, params discovery.SearchParams) ([]discovery.DiscoveredWork, []discovery.BackendFailure, error) {
	if partial, ok := source.(discovery.PartialSearcher); ok {
		return partial.SearchPartial(ctx, params)
	}
	works, err := source.Search(ctx, params)
	return works, nil, err
}

func marshal(value any) ([]byte, *ipc.RPCError) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, &ipc.RPCError{Code: "internal", Message: "unable to encode daemon response"}
	}
	return data, nil
}

func badParams(err error) ([]byte, *ipc.RPCError) {
	return nil, &ipc.RPCError{Code: "invalid_argument", Message: safeMessage(err, "invalid parameters")}
}

// jobFailure is failure for a handler that was asked about one job id: an
// unknown id names itself and the command that lists the real ones, instead of
// the bare "record not found" failure gives for any missing row.
func jobFailure(err error, jobID string) ([]byte, *ipc.RPCError) {
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &ipc.RPCError{Code: "not_found", Message: "job " + strconv.Quote(jobID) + " not found; run `papio jobs list` to see job ids"}
	}
	return failure(err)
}

// nameUnknownJob gives every job-scoped method the jobFailure wording. A method
// whose params carry a job_id and that failed with the bare "record not found"
// is answered with the job named, but only after the job row is confirmed
// absent: the missing row may be another record (a delivery request, an
// artifact) belonging to a job that exists.
func nameUnknownJob(handler ipc.MethodHandler, system *bootstrap.System) ipc.MethodHandler {
	return func(ctx context.Context, raw json.RawMessage) ([]byte, *ipc.RPCError) {
		result, rpcErr := handler(ctx, raw)
		if rpcErr == nil || rpcErr.Code != "not_found" || rpcErr.Message != "record not found" || system == nil || system.Jobs == nil {
			return result, rpcErr
		}
		var params struct {
			JobID string `json:"job_id"`
		}
		if json.Unmarshal(raw, &params) != nil || strings.TrimSpace(params.JobID) == "" {
			return result, rpcErr
		}
		if _, err := system.Jobs.Get(ctx, params.JobID); errors.Is(err, sql.ErrNoRows) {
			return jobFailure(err, params.JobID)
		}
		return result, rpcErr
	}
}

func failure(err error) ([]byte, *ipc.RPCError) {
	var actionKind *job.ErrHumanActionKind
	var notCancelled *job.ErrDismissNotCancelled
	switch {
	case errors.Is(err, bundle.ErrComponent):
		log.Printf("rpc bundle component verification: %v", err)
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "cannot verify all bundle PDFs; check the components in papio jobs receipt and restore any missing or damaged files before exporting"}
	case errors.Is(err, app.ErrCompensationIncomplete):
		// A committed change takes precedence over any wrapped cause that
		// would otherwise report not_found or conflict and invite a retry.
		// The verb committed and only its follow-up write failed, so the
		// operator MUST NOT be told "operation failed": the obvious response to
		// that is to retry the verb, which is already done. The message is a
		// fixed template rather than the error text, because the wrapped cause
		// is database detail this seam does not disclose; the full chain goes to
		// the daemon log.
		log.Printf("rpc compensation incomplete: %v", err)
		return nil, &ipc.RPCError{Code: "internal", Message: "the request was recorded, but releasing its document-delivery request failed; the recorded change stands, so resolve the delivery request by hand rather than repeating this command"}
	case errors.Is(err, job.ErrHumanActionNotFound):
		return nil, &ipc.RPCError{Code: "not_found", Message: safeMessage(err, "no such review action")}
	case errors.As(err, &notCancelled):
		// The action close committed; the cause is database detail, so the
		// reply is the fixed template and the chain goes to the daemon log.
		log.Printf("rpc dismiss cancel failed: %v", err)
		return nil, &ipc.RPCError{Code: "internal", Message: safeMessage(notCancelled, "the action was dismissed, but its job was not cancelled")}
	case errors.Is(err, sql.ErrNoRows):
		return nil, &ipc.RPCError{Code: "not_found", Message: "record not found"}
	case errors.Is(err, job.ErrConflict):
		return nil, &ipc.RPCError{Code: "conflict", Message: safeMessage(err, "state conflict")}
	case errors.Is(err, job.ErrInvalidReviewInput):
		return nil, &ipc.RPCError{Code: "invalid_argument", Message: safeMessage(err, "invalid review input")}
	case errors.As(err, &actionKind):
		return nil, &ipc.RPCError{Code: "invalid_argument", Message: safeMessage(err, "unsupported human action")}
	default:
		log.Printf("rpc internal error: %v", err)
		return nil, &ipc.RPCError{Code: "internal", Message: "operation failed"}
	}
}

func zotioFailure(err error) ([]byte, *ipc.RPCError) {
	info := zotio.ErrorInfoFrom(err)
	log.Printf("rpc zotio error [%s]: %v", info.Class, err)
	detail := &ipc.ErrorDetail{
		ErrorClass:      info.Class,
		ErrorHint:       info.Hint,
		ErrorHTTPStatus: info.HTTPStatus,
	}
	// A daemon running without the Zotio integration is a precondition the
	// operator controls, not a daemon fault: answer it the way the guarded
	// zotio.* handlers do rather than as "operation failed".
	if info.Class == zotio.ErrorClassZotioNotConfigured {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "Zotio integration is not configured", Detail: detail}
	}
	return nil, &ipc.RPCError{Code: "internal", Message: "operation failed", Detail: detail}
}

func watchFailure(err error) ([]byte, *ipc.RPCError) {
	info := zotio.ErrorInfoFrom(err)
	log.Printf("rpc watch error [%s]: %v", info.Class, err)
	if info.Class == zotio.ErrorClassUnknown {
		info.Class = "watch_execution_failed"
		info.Hint = watchErrorHint(err)
	}
	message := "watch execution failed"
	var allFailed *watch.AllSubmissionsFailedError
	if errors.As(err, &allFailed) {
		// The counts and a safe cause name what failed, so a hint would only
		// repeat them. The full error is in the daemon log above.
		message = fmt.Sprintf("all %d watch submissions failed%s", allFailed.Count, submitCauseSuffix(allFailed.Cause))
		info.Hint = ""
	} else if info.Hint == message {
		// An unclassified failure has nothing to add to the message.
		info.Hint = ""
	}
	return nil, &ipc.RPCError{
		Code: "internal", Message: message,
		Detail: &ipc.ErrorDetail{
			ErrorClass:      info.Class,
			ErrorHint:       info.Hint,
			ErrorHTTPStatus: info.HTTPStatus,
		},
	}
}

// submitCauseSuffix names why a submission failed, but only for refusals whose
// text is safe to send: a request the caller got wrong, or an unset access
// mode. Any other cause (a store or transaction error, for instance) may carry
// database detail, so the suffix points at the daemon log instead.
func submitCauseSuffix(cause error) string {
	var invalid *app.InvalidRequestError
	var unset *config.ErrAccessModeUnset
	switch {
	case errors.As(cause, &invalid):
		return ": " + safeMessage(invalid, "invalid request")
	case errors.As(cause, &unset):
		return ": " + safeMessage(unset, "access mode is not configured")
	default:
		return "; see the daemon log for the cause"
	}
}

func watchErrorHint(err error) string {
	message := err.Error()
	switch {
	case strings.Contains(message, "response exceeds configured limit"):
		return "OpenAlex response exceeds configured limit"
	case strings.Contains(message, "invalid OpenAlex response"):
		return "OpenAlex response was invalid"
	case strings.Contains(message, "OpenAlex returned HTTP"):
		return "OpenAlex returned an error response"
	case strings.Contains(message, "contact email is required"):
		return "OpenAlex contact email is required"
	default:
		return "watch execution failed"
	}
}

func safeMessage(err error, fallback string) string {
	if err == nil {
		return fallback
	}
	message := strings.TrimSpace(err.Error())
	if message == "" || len(message) > 500 || strings.ContainsAny(message, "\r\n") {
		return fallback
	}
	return message
}
