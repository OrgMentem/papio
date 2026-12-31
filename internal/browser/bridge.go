// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Package browser implements the daemon side of the Phase 2 ordinary-Chrome
// institutional handoff. The bridge speaks locked papio-browser/1 as a
// pull loop over daemon-owned local IPC: the extension delivers observation
// frames and the bridge returns command frames. Browser messages are strictly
// re-validated here (fail closed) and treated as observations only — they never
// authorize a job transition the core policy would forbid. PDF bytes and secrets
// never cross this boundary; only metadata, timing, and local paths do.
package browser

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"papio/internal/acquisitionagent"
	"papio/internal/app"
	"papio/internal/artifact"
	"papio/internal/batch"
	"papio/internal/captures"
	"papio/internal/config"
	"papio/internal/grab"
	"papio/internal/job"
	"papio/internal/notify"
	"papio/internal/ownership"
	"papio/internal/pdf"
	"papio/internal/preview"
	"papio/internal/protocol"
	"papio/internal/pulse"
	"papio/internal/resolvers/libkey"
	"papio/internal/routes"
	"papio/internal/store"
	"papio/internal/syspause"
	"papio/internal/triage"
	"papio/internal/watch"
	"papio/internal/work"
	"papio/internal/zotio"
)

const (
	handoffActionKind           = "openurl_handoff"
	nativeViewerDownloadFeature = "native_viewer_download_v1"
	// nativeViewerDownloadV2Feature is v1 plus the viewer_capture record: the
	// daemon accepts that message and attributes the bytes it names. It takes
	// v1's slot for a peer that advertises both, so the list does not grow.
	nativeViewerDownloadV2Feature = "native_viewer_download_v2"
	// manualDownloadActionKind is focusable and offerable, but never driven:
	// the offer hands the institution's route to the human, who fetches the
	// file themselves and lets papio adopt it.
	manualDownloadActionKind = "manual_download"
	// MinExtensionVersion: 0.5.0 renamed the wire access mode to "delegated";
	// older extensions fail-closed on offers carrying it.
	MinExtensionVersion = "0.5.0"
	// DirectRouteMinExtensionVersion is the first extension that understands
	// direct provider-file URLs in a job_offer. Older extensions would open
	// these URLs in a broker tab and cannot participate in route sequencing.
	DirectRouteMinExtensionVersion = "0.13.0"
	pageAcquireFeature             = "page_acquire"
	triageSnapshotFeature          = "triage_snapshot_v1"
	triageSnapshotSchema2Feature   = "triage_snapshot_schema_v2"
	triageMutationsFeature         = "triage_mutations_v1"
	reviewPreviewFeature           = "review_preview_v1"
	statsFeature                   = "browser_stats_v1"
	pageCaptureFeature             = "page_capture_v1"
	pageCaptureRequestFeature      = "page_capture_request_v1"
	activityFeedFeature            = "activity_feed_v1"
	triageCountsSchema2Feature     = "triage_counts_schema_v2"
	sessionEvidenceFeature         = "session_evidence_v1"
	// helloAck adds sessionSignOutFeature for a peer whose hello advertised it.
	sessionSignOutFeature        = protocol.SessionSignOutFeature
	institutionNameFeature       = "institution_name_v1"
	deliveryContextFeature       = "delivery_context_v1"
	pageCaptureTermsFeature      = "page_capture_terms_v1"
	triageSnapshotSchema3Feature = "triage_snapshot_schema_v3"
	triageSnapshotSchema4Feature = "triage_snapshot_schema_v4"
	pageBulkAcquireFeature       = "page_bulk_acquire_v1"
	// New negotiated read/presentation capabilities. Keep this order frozen
	// with the hello_ack feature assertion.
	surfacePresenceFeature       = "surface_presence_v1"
	workPulseFeature             = "work_pulse_v1"
	activityPageV2Feature        = "activity_page_v2"
	pageBulkCohortV2Feature      = "page_bulk_cohort_v2"
	triageCountsSchema3Feature   = "triage_counts_schema_v3"
	triageSnapshotSchema5Feature = "triage_snapshot_schema_v5"
	// sessionRolesFeature tells the extension this daemon acknowledges a
	// hello it denies holdership to, and labels every hello_ack with the
	// role it grants ("holder" or "pending"). Without it a pending session
	// learns no daemon features and locally refuses every capability, even
	// the holder-independent ones the dispatcher already admits from it.
	sessionRolesFeature = "session_roles_v1"
	// pdfGrabV1Feature is ADR-0020's PDF-grab capability flag: it gates both
	// the pdf_grab_request/pdf_grab_result message pair and, extension-side,
	// whether the workspace even renders the grab row.
	pdfGrabV1Feature                    = "pdf_grab_v1"
	handoffLinkV1Feature                = "handoff_link_v1"
	providerDirectGetV1Feature          = "provider_direct_get_v1"
	providerDriveEpochV1Feature         = "provider_drive_epoch_v1"
	effectPermitFeature                 = protocol.EffectPermitFeature
	institutionalMaterializationFeature = protocol.InstitutionalMaterializationFeature
	// surfaceCloseFeature gates the generic one-use close-authorization
	// request/response pair (surface_close_request/surface_close_response),
	// independent of institutional_authentication_claim_v1.
	surfaceCloseFeature = protocol.SurfaceCloseFeature
	// institutionalAuthenticationClaimFeature gates the full claim-request
	// and claim-observation family (authentication_claim_request/response,
	// claim_observation/claim_observation_ack). It is the 32nd feature, the
	// last that every extension can receive: see WideHelloAckMinExtensionVersion
	// for features after it.
	institutionalAuthenticationClaimFeature = protocol.InstitutionalAuthenticationClaimFeature
	// pdfGrabSuggestV1Feature gates the inbox's operator candidate picker:
	// the pdf_grab_suggest_request/response ranked "which pending job is
	// this?" answer and the pdf_grab_confirm_request/response fenced bind
	// on the operator's chosen job (both wire Bridge.SuggestGrabCandidates/
	// ConfirmGrabCandidate, the same methods `papio grabs suggest`/`grabs
	// confirm` already call locally). An extension below this feature keeps
	// showing the old provide_identifier guidance text instead of sending a
	// frame the daemon has not proven it can answer.
	pdfGrabSuggestV1Feature = protocol.PdfGrabSuggestFeature
	// pageBulkPMCIDFeature tells the extension this daemon accepts a "pmcid"
	// row in page_bulk_status_request. An older daemon refuses the whole frame
	// over one unknown kind, so the extension withholds such rows from it.
	pageBulkPMCIDFeature = protocol.PageBulkPMCIDFeature
	// ProviderDirectGetMinExtensionVersion gates the additive frame away from
	// released 0.13.x sessions whose strict parser cannot know this message.
	ProviderDirectGetMinExtensionVersion = "0.14.0"
	// DevReloadMinExtensionVersion gates dev_reload away from released 0.14.x
	// sessions whose strict parser rejects the unknown type outright.
	DevReloadMinExtensionVersion = "0.15.0"
	// SessionRolesMinExtensionVersion is the first extension whose strict
	// hello_ack parser accepts role and browser_holder_generation. Released
	// 0.14.x rejects either field, drops the native port, and reconnects on
	// its next popup refresh. It also has no pending role: it must hear only
	// session_busy on a denied hello, the v0.21 wire it shipped against.
	SessionRolesMinExtensionVersion = "0.15.0"
	// WideHelloAckMinExtensionVersion is the first extension that accepts
	// more than protocol.LegacyHelloAckFeatures hello_ack features (up to
	// protocol.MaxHelloAckFeatures). helloAck sends an older or unversioned
	// peer only the first LegacyHelloAckFeatures entries of its list, so a
	// feature after the 32nd reaches 0.15.0+ only and MUST be appended after
	// institutionalAuthenticationClaimFeature, never inserted before it.
	WideHelloAckMinExtensionVersion = "0.15.0"
	// pageBulkConsumer is the sole daemon-assigned consumer for every job
	// created through page_bulk_submit_request (ADR-0019 Decision 6). The
	// extension never supplies it.
	pageBulkConsumer = "browser-page"
	// pdfGrabConsumerPrefix names every job a PDF grab creates or joins
	// (ADR-0020 Decision 4): "browser-pdf:<host>", the bare tab host the
	// grab came from.
	pdfGrabConsumerPrefix = "browser-pdf:"
	// grabsDirName is the reserved subtree under the adoption root holding
	// one directory per grab id (SweepTerminalAdoptions's unknown-dir
	// hygiene must never treat it as a stray job directory).
	grabsDirName = "grabs"
	// staleAwaitingGrabBudget covers daemon downtime and slow links; the
	// extension's explicit abandon path remains primary.
	staleAwaitingGrabBudget  = 6 * time.Hour
	previewCapabilityTTL     = 10 * time.Minute
	sessionEvidenceThrottle  = 60 * time.Second
	deliveryContextTTL       = 60 * time.Second
	maxOutstandingOffers     = 4
	maxInstitutionalReoffers = 4
	handoffPageLimit         = 500
	// maxFocusFramesPerPoll bounds the focus batch in ONE sync response. Focus
	// requests accumulate from a caller-supplied job-id list, so an unbounded
	// drain is the only term that can push a response past ipc.MaxResultBytes —
	// and a transport-level oversized response is fatal at the host boundary.
	// The remainder stays queued for the next ordinary poll. Pinned by
	// TestSyncResponseFitsResultCap.
	maxFocusFramesPerPoll = 32
	// maxTerminalCancelsPerPoll mirrors the durable query cap. A terminal-claim
	// backlog must leave the remainder for a later poll rather than make the
	// fail-fatal browser.sync transport exceed ipc.MaxResultBytes.
	maxTerminalCancelsPerPoll = job.TerminalMaterializationJobIDLimit
	// maxClaimObservationsPerPoll bounds how many queued claim_observation
	// frames one Sync poll answers with acks, mirroring
	// maxFocusFramesPerPoll's rationale: the extension MUST send at most
	// this many per poll (dev/active/claim-observation-protocol.md §5),
	// carrying any remainder to the next poll. Pinned by
	// TestSyncResponseFitsResultCap.
	maxClaimObservationsPerPoll = 32
)

// Session roles carried by hello_ack. Absent means "holder": an old daemon
// only ever acked the session it granted the bridge to.
const (
	sessionRoleHolder  = "holder"
	sessionRolePending = "pending"
)

// PDF-grab refusal reasons. The extension switches on these to pick user
// copy, so the set is closed and every member is produced by exactly one
// condition; Detail stays a human-readable companion, never the thing a UI
// parses. There is deliberately no "session_elsewhere": a grab is
// user-initiated and self-routed, so holdership never refuses one.
const (
	// grabReasonNoSession: the sender never completed a hello.
	grabReasonNoSession = "no_session"
	// grabReasonExtensionOutdated: the session lacks pdf_grab_v1 or the
	// effect-permit capability, or is below MinExtensionVersion.
	grabReasonExtensionOutdated = "extension_outdated"
	// There is no daemon-side "daemon_unsupported": NewBridge always
	// advertises pdf_grab_v1. The wire enum keeps that reason for the
	// extension, which raises it locally when an older daemon omits the feature.
	// grabReasonBusy: the single effect lane is occupied by another effect.
	grabReasonBusy = "busy"
	// grabReasonNotConfigured: grab storage is not configured.
	grabReasonNotConfigured = "not_configured"
	// grabReasonAdoptionUnhealthy: the adoption latch is unhealthy (on macOS,
	// usually withheld TCC consent for the downloads folder).
	grabReasonAdoptionUnhealthy = "adoption_unhealthy"
	// grabReasonTabUnusable: the requested tab/URL cannot be grabbed.
	grabReasonTabUnusable = "tab_unusable"
	// grabReasonInternal: an unexpected daemon-side failure.
	grabReasonInternal = "internal"
)

// HandoffFocusMinExtensionVersion is the first extension that parses
// handoff_focus. An older extension fails closed on an unknown type and
// disconnects the whole session, so the frame is withheld below this floor.
const HandoffFocusMinExtensionVersion = "0.8.0"

// CaptureRequestIDMinExtensionVersion is the first extension that echoes
// page_capture.request_id. Below it the daemon cannot bind a content frame to
// the request that asked for it, so pageCapture leaves pending.path empty and
// the page_capture_request_result handler rewrites a genuine "captured" into
// "nav_failed: capture content was not stored" — reporting failure for a page
// that was captured and stored. Refuse the capture up front instead: a named
// refusal beats a false failure, and this is a per-feature floor rather than a
// MinExtensionVersion bump on purpose, because an older extension still runs
// every offer and handoff correctly. Only adapter capture is version-coupled.
const CaptureRequestIDMinExtensionVersion = "0.10.0"

// ErrInvalidFrame marks a client-side protocol violation (a frame that fails
// strict decode, arrives before hello, or is not a legal inbound type). The RPC
// layer maps it to invalid_argument; other Sync errors are internal.
var ErrInvalidFrame = errors.New("invalid browser frame")

// beforeAutoBindFenceForTest, when non-nil, runs inside the fence transaction
// before eligibility is re-checked. Tests use it to make the fence window
// deterministic without relying on file-system timing. Nil in production.
var beforeAutoBindFenceForTest func() error

// beforeAutoBindTxForTest runs after the pre-transaction candidate decision
// and before the binding transaction opens. That is the window the fence
// exists to cover, and it is the only place a test can change the eligibility
// pool safely: inside the transaction the store's single connection is
// already held, so a pool write there would deadlock. Nil in production.
var beforeAutoBindTxForTest func() error

// afterAutoBindCommitForTest runs after MarkBoundToJobFenced commits but before
// the validated bytes are staged into the winner's adoption directory. Tests
// use it to simulate a concurrent cancel/terminal transition between commit
// and ingest.
var afterAutoBindCommitForTest func(grabID, jobID string) error

// Bridge is the per-daemon-run browser bridge. Sessions are tracked in
// memory: each native-host process carries a session_id, exactly one session
// holds the offer/handoff flow, and later hellos from other browsers wait as
// pending instead of silently stealing the session. A fresh hello from the
// holder still resets the offered/cancelled bookkeeping, which is exactly the
// recovery an MV3 service-worker restart needs.
type browserDownloadKey struct {
	JobID      string
	DownloadID int64
}

type hostDeclaration struct {
	features []string
	spool    *downloadSpool
	affinity resolverAffinity
}

type pendingBrowserDownload struct {
	Filename    string
	Spool       *downloadSpool
	SizeBytes   int64
	CandidateID int64
	// Adopting is true while CandidateID is not yet known and ingestion runs without b.mu.
	Adopting   bool
	Producer   *job.ArtifactProducerIdentity
	Receipt    *verifiedAdapterReceipt
	ReceivedAt time.Time
	run        *adoptionRun
}
type pendingDeliveryContext struct {
	Payload    protocol.DeliveryContextPayload
	ReceivedAt time.Time
}

// materializationOffer is the daemon's in-memory acknowledgement fence for a
// candidate offer. The candidate remains re-offerable while it is still
// eligible and unexpired; the map is keyed by job so cancellation can be
// announced even when no legacy handoff offer was sent.
type materializationOffer struct {
	CandidateID string
	ExpiresAt   time.Time
}

// CaptureRequest is the daemon RPC input for one browser-driven fixture
// capture. RequestID is generated by the bridge and never accepted from IPC.
type CaptureRequest struct {
	URL      string
	Provider string
	Scenario string
	SettleMS *int64
}

// CaptureResult is a routine, structured capture outcome. Path is populated
// only after the existing page_capture store path succeeds.
type CaptureResult struct {
	RequestID string `json:"request_id,omitempty"`
	Outcome   string `json:"outcome"`
	Detail    string `json:"detail,omitempty"`
	Path      string `json:"path,omitempty"`
}

type pendingPageCapture struct {
	payload   protocol.PageCaptureRequestPayload
	sessionID string
	delivered bool
	path      string
	result    chan CaptureResult
}

type pendingEffectPermitReconcile struct {
	permitID string
	jobID    string
}

// holdingsProvider is the ownership seam page-bulk acquisition needs. The
// concrete ownership.Registry satisfies it; Enabled distinguishes an active
// authority from nil/empty configuration without exposing registry details.
type holdingsProvider interface {
	Enabled() bool
	Lookup(context.Context, []ownership.Query) ownership.Result
}

// Bridge is the per-daemon-run browser bridge. Sessions are tracked in
// memory: each native-host process carries a session_id, exactly one session
// holds the offer/handoff flow, and later hellos from other browsers wait as
// pending instead of silently stealing the session. A fresh hello from the
type Bridge struct {
	// keptDigests maps a keptFile to its SHA-256.
	keptDigests sync.Map

	jobs     *job.Store
	svc      *app.Service
	holdings holdingsProvider
	// zotio answers library ownership for page_bulk_status when configured.
	// nil is a supported, first-class mode (ADR-0008: zotio and the generic
	// holdings registry never mix) — page_bulk_status then never calls
	// zotio and behaves exactly as it did before ownership was wired in.
	zotio        *zotio.Service
	triage       *triage.Service
	watchRunner  *watch.Runner
	watchRuns    browserWatchRuns
	preview      *preview.Server
	captureStore *captures.Store
	cfg          config.Config
	pulse        *pulse.Service
	pause        *syspause.Gate
	cohorts      *batch.Cohorts
	// grabs owns pdf_grabs (ADR-0020); constructed internally in NewBridge
	// from jobs.S rather than threaded through the constructor signature —
	// it shares the same *store.Store every other job.Store-backed accessor
	// in this package does.
	grabs *grab.Service

	// Version and Features are daemon capabilities announced in hello_ack.
	Version  string
	Features []string
	// hostRelayed is protocol.HostRelayedFeatures; hostDeclared is what each
	// session's native host said it relays. See HostHello.
	hostRelayed  []string
	hostDeclared map[string]hostDeclaration

	mu             sync.Mutex
	agentBackend   acquisitionagent.Backend
	agentDecisions map[string]*pendingAgentDecision
	agentClosed    bool
	// The agent's per-attempt decision count and wall time, and the deadline
	// of one backend request; SetAgentLimits changes them.
	agentMaxDecisions    int
	agentAttemptLimit    time.Duration
	agentRequestLimit    time.Duration
	nativeDownloads      map[string]*nativeDownloadReservation
	nativeIOGate         chan struct{}
	providerDriveEpochMu sync.Mutex
	seq                  int64
	// Only one permit can be held. Keep its exact target in memory so a
	// lost reply can be repeated without persisting ephemeral library URLs.
	issuedRoute protocol.InstitutionalRouteResponsePayload
	// Only a holder whose final hello_ack included the unused-route feature
	// may return a permit. Pending hellos do not change that grant.
	unusedRouteGeneration int64
	// arbitration owns holder identity, pending sessions, generation fences,
	// demotion notices, counters, and development reload reservations.
	arbitration sessionArbitration
	offered     map[string]bool // handoff jobs offered to the current holder
	// queuedOffers are jobs whose most recent browser.job_accept carried
	// disposition "queued" — the extension saying it took the offer into its
	// own queue and is NOT driving it. They are still offered; they are just
	// not in flight, so they must not consume the outstanding-offer budget.
	queuedOffers map[string]bool
	// rediscovering are jobs an outcome sent back to resolving. The offer
	// marks above still name the route that ended, so that a cancel reaches
	// its tab; releaseRediscoveredOffers drops them when the job parks again.
	rediscovering map[string]bool
	// Only negotiated job_offer frames can yield. A permission park retains
	// its surface and must not enter the tabless sign-in reoffer queue.
	permissionOffers map[string]permissionOffer
	cancelSent       map[string]bool // jobs a daemon-side cancel frame need not be emitted for
	// cancelAnnounced is the strictly narrower fact that AUTHORIZES retiring a
	// terminal job's materialization claim: the browser either received this
	// session's cancel frame, or reported the closure itself. cancelSent is not
	// that fact — `provider_outcome: cancelled` sets it to suppress a
	// redundant frame while the extension's own close may still be refused
	// (an institutional effect permit vetoes teardown mid-flight), leaving a
	// live tab. Retiring on the wider marker abandoned the claim behind a tab
	// papio had never told anyone to close, which is the litter this whole
	// mechanism exists to prevent.
	cancelAnnounced map[string]bool
	// A replayed auth return must not make the same holder open duplicate tabs.
	authReleased map[int64]bool
	// A return can reopen the probe window many times during one sign-in.
	// Absent: no confirmation. False: awaiting a queued reply. True: spent.
	confirmedQueue map[string]map[int64]bool
	// reofferPending prioritizes jobs released by the institutional-session
	// sweep when poll turns them back into job_offer frames. It is read and
	// pruned under b.mu; commit-side additions arrive through reofferQueued.
	reofferPending map[string]bool
	// reofferQueued stages re-offer additions made by artifact commits, which
	// run both with and without b.mu held. See queueReoffer.
	reofferQueued  map[string]bool
	reofferQueueMu sync.Mutex
	// driveOutcomeDue holds, per job, the deadline for the provider outcome
	// that must follow a generic drive result with no daemon successor. See
	// retireSilentProviderDrives.
	driveOutcomeDue map[string]driveOutcomeWait
	// heldOutcomes holds, per job, the route ending that arrived while the
	// job's file was being adopted or its ack was owed. See
	// holdOutcomeForAdoption.
	heldOutcomes map[string]heldOutcome
	// acksInReply counts the unfinished Syncs that carry each adoption ack. See
	// carryAdoptionAcks.
	acksInReply map[adoptionAck]int
	// directRouteAttempts retains a never-acquired tuple across busy polls.
	// It is not authorization state; successful acquire is the durable source.
	directRouteAttempts map[string]string
	// effectPermitReconciles binds each browser observation to the exact
	// daemon request that solicited it. Permit IDs alone are not job-scoped
	// correlation and must never authorize an unsolicited settlement.
	effectPermitReconciles map[string]pendingEffectPermitReconcile
	// reofferSourceJobID keeps an authenticated institutional session alive
	// per configured resolver profile across ordinary sync ticks, even after
	// its source settles.
	reofferSourceJobID map[string]string
	// Session evidence is timing-only and throttled per exact configured
	// resolver profile.
	lastSessionEvidenceAt map[string]time.Time
	// lastSignInReturnAt is when a paper last returned from a sign-in.
	lastSignInReturnAt time.Time
	// Reoffer sweeps are accounted per profile within one sync cycle; a
	// successful sweep for one profile must not suppress another profile.
	reofferRanThisSync map[string]bool
	// lastPacedHeld deduplicates the operator-visible pacing event while a
	// backlog remains unchanged across the native host's two-second polls.
	lastPacedHeld int
	// Completion metadata and delivery context arrive as adjacent extension
	// frames. Keep both briefly so either frame order is safe across a native
	// host RPC boundary; values are never durable and expire quickly.
	pendingDownloads map[browserDownloadKey]pendingBrowserDownload
	// adoptions holds the newest file run of each job that a Sync started and
	// that has not settled; its channel closes when it has. adoptionAcks holds
	// the job IDs whose download_complete ack each session is still owed. Both
	// maps and pollAdopting, set while the poll's own directory scan has a file
	// in validation, are guarded by b.mu. See startAdoption.
	adoptions     map[string]chan struct{}
	adoptionAcks  map[string][]adoptionAck
	pollAdopting  bool
	adoptionGrace time.Duration
	// adoptionCtx ends every such adoption at shutdown, and adoptionRuns lets
	// shutdown wait for them before the store closes.
	adoptionCtx   context.Context
	stopAdoptions context.CancelFunc
	adoptionRuns  sync.WaitGroup
	// fileReplies holds the answers each session is owed for its file requests,
	// oldest first; fileRequests counts the person-driven ones not yet done.
	// Both are guarded by b.mu. fileSlots bounds how many of those run at once.
	fileReplies  map[string][]*fileReply
	fileRequests int
	fileSlots    chan struct{}
	// supplementRuns holds the supplement reports of each job that are queued or
	// being filed. It is guarded by b.mu.
	supplementRuns   map[string][]protocol.SupplementCompletePayload
	deliveryContexts map[browserDownloadKey]pendingDeliveryContext
	// materializationOffered tracks the current candidate offer by job. It is
	// deliberately not a historical dedupe set: an offer is repeated on later
	// polls until the daemon observes a claim, a candidate/status change, or
	// expiry. Entries are removed with their focused job or on holder change.
	materializationOffered map[string]materializationOffer
	// materializationTracked keeps cancellation delivery alive after the
	// candidate offer is claimed and the reoffer state is cleared.
	materializationTracked map[string]bool
	// unframeableLogged keeps a withheld offer to one log line per job and
	// reason; every poll meets it again.
	unframeableLogged map[string]string
	// materializationRecoveryPending requests a durable scan after holder
	// promotion so explicit candidate work survives daemon/worker restart.
	materializationRecoveryPending bool
	// materializationClaimReconcileUnavailable fails closed after a transient
	// expired-claim reconciliation error, without masking profile/generation
	// authority uncertainty.
	materializationClaimReconcileUnavailable bool
	// materializationProfileAuthorityUnavailable keeps profile/key failures
	// distinct from claim-sweep failures; neither may clear the other.
	materializationProfileAuthorityUnavailable bool
	// materializationGenerationUnavailable retries durable holder-generation
	// allocation before exposing materialization after a transient store error.
	// Holder transitions write it under b.mu; adoption weighs artifacts without
	// b.mu (see weighArtifact), so it is atomic.
	materializationGenerationUnavailable atomic.Bool
	// materializationAuthorityUncertain fails closed after a holder generation
	// change whose stale-claim reconciliation could not be committed.
	materializationAuthorityUncertain bool
	// Focus requests survive a holder change so the replacement holder can
	// receive its offer before it is asked to surface the handoff. A focused
	// institutional candidate with no surface yet stays here, on the explicit
	// path, until its claim binds: that is what re-offers it the moment a held
	// sign-in slot frees, where the automatic path waits for a cold slot.
	focusPending map[string]bool
	// focusSent records which owed focus requests have already put their one
	// handoff_focus frame on the wire beside the candidate offer. The frame is
	// the operator's "asked for by name" to the extension; sending it every
	// poll for as long as the request stays owed would run the extension's
	// explicit-open path several times a second. A new FocusHandoffs request
	// clears it, so asking again sends it again.
	focusSent map[string]bool
	// routeEnded marks papers whose sign-in route ended on an error page. It
	// only tells PacingHeld to read the stored report, which decides. The
	// report handler sets it, and after a restart the first offer poll does.
	routeEnded map[string]bool
	// focusPriorityFrom tracks the claim and the end of the first free
	// window for an owed focus, even across scheduler pages. The deferral lasts
	// at most job.AuthenticationEntryBindDeadline: a focus that never reaches
	// the extension, or never turns into a reservation, must not park the
	// institution's other papers behind it.
	focusPriorityFrom map[string]focusPriority
	// reconcilePagedGeneration is the holder generation whose reconcile
	// handshake sent a full page of bindings. That browser's list is longer
	// than one request, so an omission from any one page proves nothing.
	reconcilePagedGeneration int64
	// materializationScheduleCursor is daemon-side keyset state. It is only
	// advanced after a scheduler query completes while this holder is still
	// current; DB scheduling itself never runs under b.mu.
	materializationScheduleCursor   job.CandidateScheduleCursor
	scheduleCursorPending           job.CandidateScheduleCursor
	materializationScheduleInFlight bool
	materializationScheduleVersion  uint64
	// materializationScheduleLatch is the version the current in-flight
	// scheduler query claimed the latch with. A plain version bump (a claim
	// released or an entitled landing) invalidates that query's page but not
	// its ownership of the latch, so only the query holding this exact token
	// may clear materializationScheduleInFlight.
	materializationScheduleLatch      uint64
	scheduleHasMorePending            bool
	scheduleEligibleCandidates        func(context.Context, int, job.CandidateScheduleCursor) (job.CandidateSchedulePage, error)
	materializationScheduleBlocked    bool
	materializationScheduleProcessed  bool
	prepareMaterializationCandidateFn func(context.Context, job.Row) (*job.BrowserCandidate, error)
	listAwaitingHuman                 func(context.Context, int) ([]job.Row, error)
	listOpenHandoffs                  func(context.Context, int) ([]job.OpenHandoffJob, bool, error)
	openHandoffForJobFn               func(context.Context, string) (*job.HumanAction, error)
	// session keeps the unchanged page_capture content frame unambiguous.
	pendingCaptures map[string]*pendingPageCapture
	now             func() time.Time
	// pageCaptures is the page-capture store seam; nil in production, where
	// pageCaptureStore falls back to captureStore. Tests substitute a store
	// whose write blocks to prove the write runs off b.mu.
	pageCaptures pageCaptureStorer
	// readDir is the adoption-directory ReadDir seam; nil in production,
	// where readAdoptionDir falls back to os.ReadDir. Tests substitute a
	// blocking or error-returning func to exercise adoptionScanSuspended
	// below without a real TCC-protected filesystem.
	readDir func(string) ([]os.DirEntry, error)
	// renameFile is the local-file move seam; nil uses os.Rename. Tests may
	// force EXDEV to exercise the copy-and-remove fallback.
	renameFile func(string, string) error
	// linkFile and renameNoReplaceFile are copyGrabFile's no-replace
	// publication seams; nil uses os.Link and renameNoReplace. Tests may race
	// a destination into place, report hard links unsupported to exercise the
	// exclusive-rename fallback, or fail both to exercise the fail-closed path.
	linkFile            func(string, string) error
	renameNoReplaceFile func(string, string) error
	// adoptionScanMu guards the scan latch. It is its own
	// lock, never b.mu: a ReadDir call that hangs behind a TCC consent wall
	// (see scanAdoptionDir) must never hold the session lock, or every other
	// bridge RPC wedges behind it — the exact incident this latch exists to
	// prevent.
	adoptionScanMu sync.Mutex
	// providerDriveEpochMu guards both receipt windows. Only one permit
	// can be held, but several workers' reports can follow settled drives.
	receiptPermitID string
	receiptDeadline time.Time
	downloadDue     map[string]downloadWait
	// adoptionScanSuspended latches true the instant an adoption listing,
	// inspection, or staging operation misses AdoptionScanDeadline. A syscall can block
	// forever, so every scan while this is true short-circuits to "nothing
	// adoptable" without spawning another goroutine — at most one hung call
	// is ever outstanding per bridge. The goroutine that tripped it clears
	// the flag, and logs the recovery, the moment it finally returns.
	// presence carries only focused surface leases; it is bounded and
	// holder-independent because pending sessions may report their own focus.
	presence      map[string]presenceLease
	presenceOrder []string
	// adapterControl is the daemon's canonical signed adapter control (nil
	// disables it). See adapter_control.go.
	adapterControl        AdapterControlSource
	adoptionScanSuspended bool
	// grabStageMu guards the active-owner count for each grab. A losing bind
	// must not release a concurrent winner's recovery exclusion. The adoption
	// gate serializes filesystem work without holding this bookkeeping lock.
	grabStageMu sync.Mutex
	grabStaging map[string]int
	// unavailableLogMu guards unavailableLog. Repeated identical read-model
	// failures (same surface and cause) log once per window instead of every
	// UI poll.
	unavailableLogMu sync.Mutex
	unavailableLog   map[string]unavailableLogState
	// adoptionScanGate is a capacity-1 semaphore held for the full lifetime
	// of one underlying adoption listing, inspection, or staging operation.
	adoptionScanGate chan struct{}
	// captureOrphanPinsReconciled records the one-time pre-index-first orphan
	// reconciliation. Index-first ordering makes new orphans impossible, so
	// the full capture-tree scan runs at most once per bridge; a failure
	// leaves the flag clear and the next poll retries. The caller holds b.mu.
	captureOrphanPinsReconciled bool
}

type presenceLease struct {
	surface  string
	focused  bool
	received time.Time
	clientAt time.Time
}

// PresenceProvider returns the daemon-owned focused-surface hint used by the
// notification router. It carries no browser metadata beyond the lease type.
func (b *Bridge) PresenceProvider() notify.PresenceProvider { return b }

// AnyFocused reports whether any focused popup/inbox lease was received within
// the bounded TTL. Receipt time, not the client timestamp, controls expiry.
func (b *Bridge) AnyFocused(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.anyFocusedLocked(now)
}

func (b *Bridge) anyFocusedLocked(now time.Time) bool {
	expired := false
	focused := false
	for id, lease := range b.presence {
		if now.Sub(lease.received) >= surfacePresenceTTL {
			delete(b.presence, id)
			expired = true
			continue
		}
		if lease.focused {
			focused = true
		}
	}
	if expired {
		b.compactPresenceOrderLocked()
	}
	return focused
}

// compactPresenceOrderLocked keeps the FIFO eviction index in one-to-one
// correspondence with the live lease map. The bounded map is tiny, so doing
// this after expiry is preferable to allowing stale ids to accumulate.
func (b *Bridge) compactPresenceOrderLocked() {
	if len(b.presenceOrder) == 0 {
		return
	}
	seen := make(map[string]struct{}, len(b.presenceOrder))
	compact := b.presenceOrder[:0]
	for _, id := range b.presenceOrder {
		if _, live := b.presence[id]; !live {
			continue
		}
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}
		compact = append(compact, id)
	}
	b.presenceOrder = compact
}

// legacySessionID stands in for native hosts older than the session_id field.
// It cannot collide with real ids (32 hex chars). Legacy hosts cannot be
// arbitrated, so a legacy hello always takes the session (and loses it to any
// later hello), preserving the historical last-hello-wins behavior.
const legacySessionID = "legacy"

// sessionStaleAfter is how long a holder may go without syncing before
// another browser may take over. Live native hosts poll every 2 seconds
// (nativehost.pollInterval); 5x that absorbs scheduling hiccups without
// making crash recovery feel slow.
const sessionStaleAfter = 10 * time.Second

// devReloadReservation is how long the bridge slot is held vacant for a
// browser that is restarting because of a dev_reload. A reload is the one
// disconnect that is not a departure: the same browser is coming straight
// back. Without the reservation an idle sibling browser's next poll takes
// the slot (measured: 4 of 5 reloads), the reloaded extension's fresh hello
// is then denied against the live new holder, and every later reload targets
// the sibling instead - so the operator reloads a browser they are not
// developing in while their dev browser sits pending and fails closed.
// Bounded so a reload that never comes back (extension removed, worker
// crash) still yields the slot: the measured restart is ~2s, and this is 5x
// that, mirroring sessionStaleAfter's reasoning.
const devReloadReservation = 10 * time.Second
const (
	surfacePresenceTTL = 120 * time.Second
	maxPresenceLeases  = 256
)

// pendingExpireAfter prunes pending sessions whose native host stopped
// syncing without a goodbye (browser killed) so `papio browser sessions`
// reflects reality.
const pendingExpireAfter = 5 * time.Minute

type parkedGrabItemSource struct {
	store *store.Store
	grabs *grab.Service
}

// DismissPdfGrab claims a parked grab before removing its quarantine directory.
// The durable claim excludes binding without holding the database connection
// during cleanup. The sweep retries unfinished claims after errors or a crash.
func (source parkedGrabItemSource) DismissPdfGrab(ctx context.Context, grabID string) (bool, error) {
	if source.grabs == nil || grabID == "" {
		return false, sql.ErrNoRows
	}
	if err := source.grabs.DeleteParked(ctx, grabID, func(quarantinePath string) error {
		if quarantinePath == "" {
			return nil
		}
		return os.RemoveAll(filepath.Dir(quarantinePath))
	}); err != nil {
		return false, err
	}
	return true, nil
}

func (source parkedGrabItemSource) SnapshotItems(ctx context.Context, tx *sql.Tx) ([]triage.Item, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, COALESCE(NULLIF(title, ''), url_host), state
		FROM pdf_grabs
		WHERE state = 'parked_no_identifier'
		ORDER BY updated_at ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]triage.Item, 0)
	for rows.Next() {
		var id, title, state string
		if err := rows.Scan(&id, &title, &state); err != nil {
			return nil, err
		}
		items = append(items, triage.Item{
			Kind:  triage.KindPdfGrab,
			ID:    triage.PdfGrabIDPrefix + id,
			Title: title,
			Ops:   []string{"provide_identifier", "dismiss"},
			PdfGrab: &triage.PdfGrab{
				GrabID: id, State: state,
			},
		})
	}
	return items, rows.Err()
}
func NewBridge(jobs *job.Store, svc *app.Service, triageService *triage.Service, watchRunner *watch.Runner, previewServer *preview.Server, captureStore *captures.Store, holdings holdingsProvider, zotioService *zotio.Service, cfg config.Config, version string) *Bridge {
	required := []string{
		pageAcquireFeature, triageSnapshotFeature, triageSnapshotSchema2Feature, triageMutationsFeature, reviewPreviewFeature, statsFeature, pageCaptureFeature, pageCaptureRequestFeature, activityFeedFeature, triageCountsSchema2Feature, sessionEvidenceFeature, deliveryContextFeature, pageCaptureTermsFeature, pageBulkAcquireFeature, triageSnapshotSchema3Feature, triageSnapshotSchema4Feature, pdfGrabV1Feature, handoffLinkV1Feature, providerDirectGetV1Feature, providerDriveEpochV1Feature, effectPermitFeature, institutionalMaterializationFeature,
		surfacePresenceFeature, workPulseFeature, activityPageV2Feature, pageBulkCohortV2Feature, triageCountsSchema3Feature, triageSnapshotSchema5Feature, sessionRolesFeature, pdfGrabSuggestV1Feature, surfaceCloseFeature,
		// institutionalAuthenticationClaimFeature is the 32nd slot: every
		// extension sees it. Append later features after it; extensions
		// below WideHelloAckMinExtensionVersion do not receive them.
		institutionalAuthenticationClaimFeature,
		pageBulkPMCIDFeature,
		protocol.ZoteroAutoFetchFeature,
		unavailableRecoveryFeature,
		triageRetryFeature,
		workAcquireFeature,
		protocol.TriageDecideBatchFeature,
		protocol.WatchManageFeature,
		protocol.AcquisitionPauseFeature,
		protocol.ReviewForgetFeature,
		protocol.TriageSnapshotSchema6Feature,
		protocol.TriageBatchRetryFeature,
	}
	var grabs *grab.Service
	var cohorts *batch.Cohorts
	if jobs != nil {
		grabs = grab.New(jobs.S, nil)
		if jobs.S != nil {
			cohorts = batch.New(jobs.S)
		}
		if triageService != nil {
			triageService.RegisterSource(parkedGrabItemSource{store: jobs.S, grabs: grabs})
		}
	}
	var nextEpoch func() (int64, error)
	if jobs != nil {
		nextEpoch = func() (int64, error) {
			return jobs.NextMaterializationHolderGeneration(context.Background())
		}
	}
	adoptionCtx, stopAdoptions := context.WithCancel(context.Background())
	return &Bridge{
		jobs: jobs, svc: svc, triage: triageService, watchRunner: watchRunner, preview: previewServer, captureStore: captureStore, holdings: holdings, zotio: zotioService, cfg: cfg, cohorts: cohorts,
		grabs:                  grabs,
		Version:                version,
		Features:               required,
		hostRelayed:            protocol.HostRelayedFeatures,
		hostDeclared:           map[string]hostDeclaration{},
		arbitration:            newSessionArbitration(nextEpoch),
		offered:                map[string]bool{},
		cancelSent:             map[string]bool{},
		cancelAnnounced:        map[string]bool{},
		authReleased:           map[int64]bool{},
		reofferPending:         map[string]bool{},
		reofferQueued:          map[string]bool{},
		driveOutcomeDue:        map[string]driveOutcomeWait{},
		downloadDue:            map[string]downloadWait{},
		heldOutcomes:           map[string]heldOutcome{},
		acksInReply:            map[adoptionAck]int{},
		directRouteAttempts:    map[string]string{},
		effectPermitReconciles: map[string]pendingEffectPermitReconcile{},
		reofferSourceJobID:     map[string]string{},
		lastSessionEvidenceAt:  map[string]time.Time{},
		reofferRanThisSync:     map[string]bool{},
		pendingDownloads:       map[browserDownloadKey]pendingBrowserDownload{},
		adoptions:              map[string]chan struct{}{},
		adoptionAcks:           map[string][]adoptionAck{},
		adoptionGrace:          adoptionReplyGrace,
		fileReplies:            map[string][]*fileReply{},
		fileSlots:              make(chan struct{}, maxFileRequestsRunning),
		supplementRuns:         map[string][]protocol.SupplementCompletePayload{},
		adoptionCtx:            adoptionCtx,
		stopAdoptions:          stopAdoptions,
		deliveryContexts:       map[browserDownloadKey]pendingDeliveryContext{},
		focusPending:           map[string]bool{},
		focusSent:              map[string]bool{},
		focusPriorityFrom:      map[string]focusPriority{},
		pendingCaptures:        map[string]*pendingPageCapture{},
		materializationOffered: map[string]materializationOffer{},
		presence:               map[string]presenceLease{},
		unavailableLog:         map[string]unavailableLogState{},
		materializationTracked: map[string]bool{},
		unframeableLogged:      map[string]string{},
		now:                    time.Now,
		agentMaxDecisions:      agentDecisionLimit,
		agentAttemptLimit:      agentAttemptDuration,
		agentRequestLimit:      agentRequestDuration,
		readDir:                os.ReadDir,
	}
}

// SessionInfo returns a consistent snapshot of the holder hello-session.
func (b *Bridge) SessionInfo() (extensionVersion string, adapterCount int, helloSeen bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.arbitration.holderSession() == nil {
		return "", 0, false
	}
	return b.arbitration.holderSession().ExtensionVersion, len(b.arbitration.holderSession().AdapterVersions), true
}

// SessionStatus returns the last committed arbitration state without taking
// b.mu. Diagnostic pings must answer even when a browser handler stalls.
func (b *Bridge) SessionStatus() (extensionVersion string, connected bool, pending, denied int) {
	if status := b.arbitration.status.Load(); status != nil {
		return status.extensionVersion, status.connected, status.pending, status.denied
	}
	return "", false, 0, 0
}

// FocusHandoffs queues compatible holder sessions to surface tracked handoffs.
// A missing, stale, legacy, or pre-handoff_focus holder is a normal fallback
// condition: callers must use the OS launcher rather than treating a routine
// browser absence as a bridge failure.
func (b *Bridge) FocusHandoffs(ctx context.Context, jobIDs []string) (queued int, sessionLive bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	sessionLive = focusCompatible(b.arbitration.holderSession(), b.now())
	if !sessionLive && !b.hasResolverAffinity() {
		return 0, false, nil
	}
	actions, err := b.jobs.ListHumanActions(ctx, true)
	if err != nil {
		return 0, true, err
	}
	// A manual download is focusable too. Its route is the institution's, not
	// the bare DOI — internal/app's HumanActionNextStepFor records that 32 of
	// 34 measured manual downloads need auth and a canonical publisher link
	// paywalls every one — so the CLI already sends `papio actions open` for
	// both kinds. Only the browser path was handoff-only, which left the
	// extension opening the canonical link while the CLI minted a route.
	// actions.open first sends the other manual downloads (left by an
	// open-access route, or on a library that already reported no
	// entitlement) back to resolving through drive.RediscoverManualDownloads,
	// so this path never receives one to open on the library route.
	//
	// This widens the EXPLICIT focus path only. handoffJobs, which feeds the
	// automatic offer gate, stays openurl_handoff: papio must not start
	// offering manual downloads on its own, and nothing here changes what a
	// plain session-live tick does.
	focusable := make(map[string]string, len(actions))
	focusableAction := make(map[string]job.HumanAction, len(actions))
	for _, action := range actions {
		if action.Kind == handoffActionKind || action.Kind == manualDownloadActionKind {
			focusable[action.JobID] = action.Kind
			focusableAction[action.JobID] = action
		}
	}
	// The open request is a set: a job named twice is focused, and counted,
	// once, so queued never exceeds the number of distinct jobs surfaced.
	seen := make(map[string]bool, len(jobIDs))
	for _, jobID := range jobIDs {
		if seen[jobID] {
			continue
		}
		seen[jobID] = true
		kind, ok := focusable[jobID]
		if jobID == "" || !ok {
			continue
		}
		// A focus already owed is not a refusal, and it must not skip the work
		// either: the marker is a sticky priority flag that outlives the poll
		// which delivered its frame, so short-circuiting on it meant an
		// operator asking again never reached the attempt decision below - the
		// exact case of a paper whose sign-in stalled. Re-marking an owed job
		// is idempotent; the paths that bail out below now decline to count a
		// focus that will not happen, which is what the count is for.
		row, getErr := b.jobs.Get(ctx, jobID)
		switch {
		case errors.Is(getErr, sql.ErrNoRows):
			continue
		case getErr != nil:
			return queued, true, getErr
		case row.State != job.StateAwaitingHuman:
			continue
		}
		// A job the offer loop will skip must not be counted as queued. Doing so
		// reports success for a focus that never happens — no frame, no event,
		// nothing on screen — and suppresses the CLI's own explicit-open
		// fallback, so the user is told papio acted and it did not.
		if _, offerable := b.offerableAccessMode(*row); !offerable {
			continue
		}
		// The same holds for a route no offer can carry and nothing can replace.
		if offerRouteProblem(b.handoffURL(*row, focusableAction[jobID])) != "" {
			permitted, err := b.unframeableFallbackPermitted(ctx, *row, focusableAction[jobID])
			if err != nil {
				return queued, true, err
			}
			if !permitted {
				continue
			}
		}
		now := b.now()
		target := b.resolverSession(row.Policy.Resolver, true, now)
		if target == nil {
			sessionLive = false
			continue
		}
		if target != b.arbitration.holderSession() && (!focusCompatible(b.arbitration.holderSession(), now) || !b.holderRoutes(*row, true)) {
			delete(target.routedActions, jobID)
			// If the old browser is still driving a paper, its replacement
			// will take the queued focus on an idle poll after it drains.
			if b.holderCanYield(ctx, now) {
				b.routeBrowser(target, focusableAction[jobID], now)
				b.reconcileMaterializationGeneration(ctx)
			}
		}
		// Materialization is papio driving the provider page. A manual
		// download is the opposite instruction — the human fetches the file —
		// so it takes the plain offer path below and never pins a candidate.
		// A job signed control suspends is opened for the human as an assisted
		// offer, so it pins no materialization candidate (automatic authority).
		controlReason, controlErr := b.actionControlSuppression(ctx, *row, focusableAction[jobID])
		if controlErr != nil {
			return queued, true, controlErr
		}
		if kind == handoffActionKind && b.institutionalMaterializationAvailable() && controlReason == "" {
			holderID := b.arbitration.holderSession().ID
			epoch := b.arbitration.generation()
			b.mu.Unlock()
			// An operator asking again for a paper whose attempt already
			// navigated and never delivered is the retry decision the
			// one-navigation-per-attempt invariant waits for; without it
			// prepareMaterializationCandidate below returns the same pinned
			// candidate forever and every claim answers 'busy'. A no-op unless
			// that attempt is provably spent. A sign-in route that ended on an
			// error page is spent once its hold lapses; until then the poll
			// raises its tab.
			if started, startErr := b.jobs.StartNextMaterializationAttemptForSpentCandidate(ctx, row.ID, now); startErr != nil {
				log.Printf("papio: starting the next materialization attempt for %s: %v", row.ID, startErr)
			} else if started {
				log.Printf("papio: %s asked again for a spent institutional attempt; starting the next one", row.ID)
			}
			candidate, candidateErr := b.prepareMaterializationCandidate(ctx, *row)
			b.mu.Lock()
			if b.arbitration.generation() != epoch || b.arbitration.holderSession() == nil || b.arbitration.holderSession().ID != holderID {
				if b.arbitration.holderSession() != nil && b.arbitration.holderSession().ID != legacySessionID && b.institutionalMaterializationAvailable() {
					b.focusPending[row.ID] = true
					delete(b.focusSent, row.ID)
					delete(b.focusPriorityFrom, row.ID)
					b.materializationTracked[row.ID] = false
					queued++
					continue
				}
				return queued, false, nil
			}
			if candidateErr != nil {
				return queued, true, candidateErr
			}
			if candidate == nil {
				continue
			}
		}
		// An explicit Open drives the paper even when its own terms step is
		// open: the operator is asking for a fresh look at a step papio parked,
		// and the focusPending checks in the offer loops are the path that
		// serves it. Asking again owes the extension a fresh focus frame.
		b.focusPending[jobID] = true
		delete(b.focusSent, jobID)
		delete(b.focusPriorityFrom, jobID)
		queued++
	}
	return queued, queued > 0 || sessionLive, nil
}

// SessionSummary is one connected browser session for status/CLI surfaces.
type SessionSummary struct {
	ID               string `json:"id"`
	ExtensionVersion string `json:"extension_version"`
	Browser          string `json:"browser,omitempty"`
	Holder           bool   `json:"holder"`
	HelloAt          string `json:"hello_at"`
	LastSyncAt       string `json:"last_sync_at"`

	// Only sessions_v3 includes the capabilities from this worker's hello.
	// An unpacked extension can change without changing its manifest version.
	AdapterVersions map[string]string `json:"adapter_versions,omitempty"`
	Features        []string          `json:"features,omitempty"`
}

// Sessions lists the holder and every pending session, holder first, plus the
// arbitration counters accumulated since daemon start.
func (b *Bridge) Sessions() (sessions []SessionSummary, deniedHellos, takeovers int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.arbitration.summaries(false)
}

// SessionsWithCapabilities snapshots each worker's advertised capabilities,
// not the capabilities of the daemon or the files currently on disk.
func (b *Bridge) SessionsWithCapabilities() ([]SessionSummary, int, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.arbitration.summaries(true)
}

func summarize(session *browserSession, holder, capabilities bool) SessionSummary {
	summary := SessionSummary{
		ID:               session.ID,
		ExtensionVersion: session.ExtensionVersion,
		Browser:          session.Browser,
		Holder:           holder,
		HelloAt:          session.HelloAt.UTC().Format(time.RFC3339),
		LastSyncAt:       session.LastSyncAt.UTC().Format(time.RFC3339),
	}
	if capabilities {
		summary.AdapterVersions = maps.Clone(session.AdapterVersions)
		summary.Features = slices.Clone(session.Features)
	}
	return summary
}

// Claim promotes a pending session to holder (the `papio browser use` path)
// and returns the resolved full session id. The demoted holder stays pending
// — it is still alive and polling. sessionID may be an unambiguous prefix.
func (b *Bridge) Claim(sessionID string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	resolved, transition, err := b.arbitration.claim(sessionID)
	if err != nil {
		return resolved, err
	}
	b.arbitration.holderSession().manual = true
	if !transition.changed {
		return resolved, nil
	}
	b.applyPromotion(transition, "claimed via papio browser use")
	b.reconcileMaterializationGeneration(context.Background())
	return resolved, nil
}

// RequestDevReload latches one dev_reload for the holder, or promotes the
// unambiguous session selected by prefix before latching. Selection, promotion,
// and latching share the bridge lock so a competing claim cannot redirect it.
// An un-emitted latch is idempotent: concurrent callers receive the same id.
func (b *Bridge) RequestDevReload(sessionPrefix string) (sessionID string, reloadID string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	holder := b.arbitration.holderSession()
	if sessionPrefix != "" {
		holder, err = b.arbitration.resolve(sessionPrefix)
		if err != nil {
			return "", "", err
		}
	}
	if holder == nil {
		return "", "", errors.New("no browser session holds the bridge")
	}
	// A launcher may load a temporary extension or use a persistent install.
	// runtime.reload() can disable the former; restart alone can leave the
	// latter running cached code. Refuse before promoting a pending session.
	if host := b.hostDeclared[holder.ID]; host.spool != nil || host.affinity.declared {
		return "", "", errors.New("launcher-managed browser: use Reload on the installed extension in that profile, or restart the launcher for a temporary extension; check `papio browser sessions --json` for the running adapter versions")
	}
	if compareVersion(holder.ExtensionVersion, DevReloadMinExtensionVersion) < 0 {
		return "", "", fmt.Errorf("browser extension v%s does not support dev_reload (needs v%s)", holder.ExtensionVersion, DevReloadMinExtensionVersion)
	}
	if holder != b.arbitration.holderSession() {
		_, transition, err := b.arbitration.claim(holder.ID)
		if err != nil {
			return "", "", err
		}
		b.applyPromotion(transition, "claimed via papio browser reload --session")
		b.reconcileMaterializationGeneration(context.Background())
	}
	if pending := b.arbitration.pendingDevReload(holder.ID); pending != "" {
		return holder.ID, pending, nil
	}
	reloadID = job.NewID("reload")
	sessionID, reloadID, err = b.arbitration.requestDevReload(reloadID)
	if err == nil {
		log.Printf("papio: dev_reload %s latched for browser session %s", reloadID, shortSession(sessionID))
	}
	return sessionID, reloadID, err
}

// applyPromotion resets Bridge-owned routing state after arbitration changes
// the holder. The arbitration module has already completed its transition.
// The caller holds b.mu.
func (b *Bridge) applyPromotion(transition arbitrationTransition, reason string) {
	b.retireAgentDecisions("")
	b.resetSessionEvidence()
	if previous := transition.previous; previous != nil {
		if capture := b.pendingCaptures[previous.ID]; capture != nil {
			delete(b.pendingCaptures, previous.ID)
			capture.result <- CaptureResult{
				RequestID: capture.payload.RequestID,
				Outcome:   "nav_failed",
				Detail:    "browser session changed during page capture",
			}
		}
	}
	if transition.generationErr != nil {
		b.materializationAuthorityUncertain = true
		b.materializationGenerationUnavailable.Store(true)
		log.Printf("papio: materialization holder generation unavailable: %v", transition.generationErr)
	} else if b.jobs != nil {
		b.materializationAuthorityUncertain = false
		b.materializationGenerationUnavailable.Store(false)
	}
	b.offered = map[string]bool{}
	b.queuedOffers = map[string]bool{}
	b.rediscovering = nil
	b.permissionOffers = nil
	b.cancelSent = map[string]bool{}
	b.cancelAnnounced = map[string]bool{}
	b.authReleased = map[int64]bool{}
	b.confirmedQueue = nil
	b.reofferPending = map[string]bool{}
	b.discardQueuedReoffers()
	b.materializationOffered = map[string]materializationOffer{}
	b.materializationTracked = map[string]bool{}
	// A focus request survives the holder change (focusPending); the frame it
	// owes does not: the replacement holder is a new extension instance with
	// no explicit-open marker, and its presence gate or a stored closed marker
	// would hold the re-sent candidate offer for good without the focus.
	b.focusSent = map[string]bool{}
	b.reofferRanThisSync = map[string]bool{}
	b.effectPermitReconciles = map[string]pendingEffectPermitReconcile{}
	b.materializationScheduleCursor = job.CandidateScheduleCursor{}
	b.scheduleCursorPending = job.CandidateScheduleCursor{}
	b.scheduleHasMorePending = false
	b.materializationScheduleBlocked = false
	b.materializationScheduleProcessed = false
	b.materializationScheduleInFlight = false
	b.materializationScheduleVersion++
	b.materializationRecoveryPending = true
	holder := b.arbitration.holderSession()
	log.Printf("papio: browser session %s (v%s) now holds the bridge: %s", shortSession(holder.ID), holder.ExtensionVersion, reason)
}

// reconcileMaterializationGeneration abandons claims fenced to older holder
// generations before the replacement holder can receive any candidate offer.
// A store failure is fail-closed: materialization offers stay disabled until a
// later holder promotion successfully reconciles the durable fence.
func (b *Bridge) reconcileMaterializationGeneration(ctx context.Context) {
	if b.jobs == nil || b.materializationGenerationUnavailable.Load() || b.materializationProfileAuthorityUnavailable {
		return
	}
	count, err := b.jobs.AbandonStaleMaterializations(ctx, b.arbitration.generation())
	if err != nil {
		b.materializationAuthorityUncertain = true
		log.Printf("papio: abandoning stale materialization claims failed: %v", err)
		return
	}
	b.materializationAuthorityUncertain = false
	if count > 0 {
		log.Printf("papio: abandoned %d stale materialization claims for holder generation %d", count, b.arbitration.generation())
	}
}

// recoverMaterializationFocus restores explicit focus and durable candidate
// tracking after a holder or daemon restart. Only open awaiting-human handoffs
// can regain focus. An open made without a holder can create its first candidate.
func (b *Bridge) recoverMaterializationFocus(ctx context.Context) error {
	if b.materializationGenerationUnavailable.Load() || b.materializationProfileAuthorityUnavailable || b.materializationAuthorityUncertain || b.materializationClaimReconcileUnavailable {
		return nil
	}
	actions, err := b.jobs.ListHumanActions(ctx, true)
	if err != nil {
		return err
	}
	for _, action := range actions {
		if action.Kind != handoffActionKind || action.Status != "open" || action.JobID == "" {
			continue
		}
		row, rowErr := b.jobs.Get(ctx, action.JobID)
		if errors.Is(rowErr, sql.ErrNoRows) || rowErr != nil || row.State != job.StateAwaitingHuman {
			continue
		}
		attempt, attemptErr := b.jobs.MaterializationAttemptRevision(ctx, row.ID)
		events, eventErr := b.jobs.Events(ctx, row.ID)
		if eventErr != nil {
			return eventErr
		}
		pending, opened := explicitOpenPending(events)
		if opened && !pending {
			continue
		}
		// A profile switch is not an explicit open. Automatic candidates
		// stay on the ordinary scheduler, with its pause and sign-in gates.
		if !pending && !b.focusPending[row.ID] && b.hasResolverAffinity() {
			continue
		}
		if !b.holderRoutes(*row, true) {
			continue
		}
		if attemptErr != nil || attempt < 1 {
			continue
		}
		candidate, candidateErr := b.jobs.CurrentBrowserCandidateForJob(ctx, row.ID, attempt)
		if candidateErr != nil || candidate == nil {
			continue
		}
		if candidate.Status != "eligible" && candidate.Status != "claimed" && candidate.Status != "materializing" {
			continue
		}
		if !pending {
			// Recovered focus overrides the hold on a failed sign-in, and
			// nobody asked for this paper by name.
			ended, endedErr := b.jobs.SignInRouteEndedJobs(ctx, []string{row.ID}, b.now())
			if endedErr != nil {
				return endedErr
			}
			if ended[row.ID] {
				b.materializationTracked[row.ID] = true
				continue
			}
		}
		b.focusPending[row.ID] = true
		b.materializationTracked[row.ID] = true
		// Only a browser that can take a candidate offer has one outstanding.
		// For any other, the entry would hold a slot nothing ever frees.
		if b.institutionalMaterializationAvailable() {
			b.materializationOffered[row.ID] = materializationOffer{CandidateID: candidate.ID}
		}
	}
	// An explicit CLI open can precede candidate creation (or use a holder
	// without materialization). The candidate-only recovery above cannot
	// restore that focus. Use the same bounded handoff page as the offer poll;
	// Events is ordered by sequence, so equal timestamps cannot change which
	// open or offer/claim outcome wins.
	handoffs, _, err := b.jobs.ListOpenHandoffJobsPage(ctx, handoffPageLimit)
	if err != nil {
		return err
	}
	for _, item := range handoffs {
		events, eventErr := b.jobs.Events(ctx, item.Row.ID)
		if eventErr != nil {
			return eventErr
		}
		if pending, _ := explicitOpenPending(events); pending || b.focusPending[item.Row.ID] && b.hasResolverAffinity() {
			b.focusPending[item.Row.ID] = true
			if b.holderRoutes(item.Row, true) && b.institutionalMaterializationAvailable() {
				attempt, attemptErr := b.jobs.MaterializationAttemptRevision(ctx, item.Row.ID)
				if attemptErr != nil {
					return attemptErr
				}
				candidate, candidateErr := b.jobs.CurrentBrowserCandidateForJob(ctx, item.Row.ID, attempt)
				if candidateErr != nil {
					return candidateErr
				}
				if candidate == nil {
					if _, err := b.prepareMaterializationCandidate(ctx, item.Row); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// explicitlyOpened reports that the operator's open of this job by name is
// still owed. focusPending alone does not say so: a holder change also marks
// every paper with a candidate to be recovered, and the paced drive asks
// through the same door. The caller holds b.mu.
func (b *Bridge) explicitlyOpened(ctx context.Context, jobID string) bool {
	if !b.focusPending[jobID] {
		return false
	}
	events, err := b.jobs.Events(ctx, jobID)
	if err != nil {
		log.Printf("papio: reading whether %s was opened by name: %v", jobID, err)
		return false
	}
	if pending, _ := explicitOpenPending(events); !pending {
		return false
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i]["kind"] == "handoff.opened" {
			detail, _ := events[i]["detail"].(map[string]any)
			return detail["principal"] == "cli"
		}
	}
	return false
}

// explicitOpenPending compares event sequence, not timestamps. An offer or
// either claim outcome closes every earlier open; a later explicit open
// restores it. Explicit means the operator's CLI or the operator-authorized
// paced drive (ADR-0009, amended 2026-09-23): a restart must not drop the
// paper either one is waiting on.
func explicitOpenPending(events []map[string]any) (pending, opened bool) {
	consumed := false
	for i := len(events) - 1; i >= 0; i-- {
		switch events[i]["kind"] {
		case "browser.handoff_offered", "browser.provider_outcome", "browser.institutional_effect_result":
			consumed = true
		case "handoff.opened":
			detail, _ := events[i]["detail"].(map[string]any)
			if principal := detail["principal"]; principal == "cli" || principal == job.PacerPrincipal {
				return !consumed, true
			}
			return false, true
		}
	}
	return false, false
}
func shortSession(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// ErrOutboundFrame marks a daemon-side contract failure while constructing an
// outbound browser frame. It is transport-fatal at the API/native-host
// boundary: silently converting it to an application refusal would hide a
// broken protocol implementation.
var ErrOutboundFrame = errors.New("outbound frame self-validation failed")

// Sync processes a batch of inbound frames (possibly empty for a poll) from
// one native-host session and returns the outbound command frames. Every
// inbound frame is re-validated with protocol.DecodeBrowserMessage; malformed
// frames fail the whole call closed. A frame or poll from a session the
// daemon does not know (daemon restart, dropped stale holder) gets a protocol
// error frame instructing the extension to re-hello. Only the holder session
// receives offer/cancel traffic; goodbye releases the session immediately.
// Every outbound frame is self-validated by the same decoder before it leaves.
func (b *Bridge) Sync(ctx context.Context, sessionID string, goodbye bool, frames []json.RawMessage) (_ []json.RawMessage, syncErr error) {
	b.mu.Lock()
	b.reofferRanThisSync = map[string]bool{}
	generationAtStart := b.arbitration.generation()
	defer b.mu.Unlock()
	if sessionID == "" {
		sessionID = legacySessionID
	}
	if goodbye {
		b.release(sessionID)
		return nil, nil
	}
	now := b.now()
	pollDecision := b.arbitration.poll(sessionID, now)
	if pollDecision.transition.changed {
		reason := "previous holder disconnected"
		if pollDecision.transition.previous != nil {
			reason = "holder " + shortSession(pollDecision.transition.previous.ID) + " went silent"
		}
		b.applyPromotion(pollDecision.transition, reason)
	} else if pollDecision.known && !pollDecision.holder && len(frames) == 0 {
		// Never reinterpret a pending browser's inbound observations as
		// holder traffic. A promotion on its idle poll gets the ordinary
		// generation fence and holder ack before receiving any offers.
		b.routePendingBrowser(ctx, sessionID, now)
	}

	// The frames below are sent once per latch. An error discards the whole
	// reply, so it must put back every latch this call consumed: a promoted
	// browser that never hears its holder ack drops each offer it is sent.
	var consumed oneShotLatches
	var downloads downloadReply
	defer func() {
		if syncErr != nil {
			b.arbitration.rearm(sessionID, consumed)
		}
		downloads.finish(b, syncErr == nil && ctx.Err() == nil)
	}()
	var out []json.RawMessage
	if promoted := b.arbitration.consumeHolderAck(sessionID); promoted != nil {
		consumed.holderAck = true
		if promoted.Outdated {
			// A promoted session skipped the hello path where the outdated
			// gate normally answers; staying silent would leave an
			// incompatible extension holding the bridge unaware.
			outdated, err := b.extensionOutdatedError()
			if err != nil {
				return nil, err
			}
			out = append(out, outdated...)
		} else {
			ack, err := b.helloAck(sessionRoleHolder, promoted.ExtensionVersion, promoted.Features, b.hostDeclared[promoted.ID].features...)
			if err != nil {
				return nil, err
			}
			out = append(out, ack)
		}
	}
	// A claim moved the bridge out from under this session. Tell it once, with
	// the same frame a denied hello gets, so its UI can stop claiming a live
	// papio connection and name the browser that now holds one.
	if b.arbitration.consumeDemotedNotice(sessionID) {
		consumed.demotedNotice = true
		busy, err := b.sessionBusy("")
		if err != nil {
			return nil, err
		}
		out = append(out, busy...)
	}
	// A latched dev_reload leaves on the very next poll, ahead of any other
	// work: the extension is about to restart, so nothing queued behind it
	// would survive to be handled.
	if reloadID := b.arbitration.pendingDevReload(sessionID); reloadID != "" {
		frame, err := b.frame(protocol.MsgDevReload, "", protocol.DevReloadPayload{ReloadID: reloadID})
		if err != nil {
			return nil, err
		}
		// Reserve from successful construction of the frame that will go on
		// the wire, not from the earlier latch.
		b.arbitration.emitDevReload(sessionID, reloadID, now)
		consumed.devReload = reloadID
		out = append(out, frame)
	}
	for _, raw := range frames {
		var msg *protocol.BrowserMessage
		var err error
		if b.legacyInstitutionalNavigationAllowed(sessionID) {
			msg, err = protocol.DecodeBrowserMessageWithLegacyInstitutionalNavigation(raw)
		} else {
			msg, err = protocol.DecodeBrowserMessage(raw)
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidFrame, err)
		}
		if msg.Type != protocol.MsgHello && !b.knownSession(sessionID) {
			return b.helloRequired()
		}
		replies, err := b.handle(ctx, sessionID, msg, &downloads)
		if err != nil {
			return nil, err
		}
		out = append(out, replies...)
		if b.arbitration.holderSession() != nil && b.arbitration.holderSession().ID == sessionID && b.arbitration.holderSession().Outdated {
			if b.arbitration.generation() != generationAtStart || b.materializationAuthorityUncertain {
				b.reconcileMaterializationGeneration(ctx)
			}
			return out, nil
		}
	}
	if !b.knownSession(sessionID) {
		required, err := b.helloRequired()
		if err != nil {
			return nil, err
		}
		return append(out, required...), nil
	}
	// Before the drain: an ack that leaves on this reply holds its job's
	// ending until a later Sync.
	if b.arbitration.isHolder(sessionID) {
		b.applyHeldOutcomes(ctx)
	}
	settleAcks := b.carryAdoptionAcks(sessionID)
	defer func() { settleAcks(syncErr == nil && ctx.Err() == nil) }()
	acks, err := b.drainAdoptionAcks(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	out = append(out, acks...)
	used := 0
	for _, frame := range out {
		used += len(frame)
	}
	fileFrames, err := b.drainFileReplies(sessionID, used)
	if err != nil {
		return nil, err
	}
	out = append(out, fileFrames...)
	agentReplies, err := b.drainAgentDecisions(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	out = append(out, agentReplies...)
	if b.arbitration.holderSession() == nil || b.arbitration.holderSession().ID != sessionID || b.arbitration.holderSession().Outdated {
		// Pending sessions poll but never receive offer/cancel traffic.
		return out, nil
	}
	if b.arbitration.generation() != generationAtStart || b.materializationAuthorityUncertain {
		b.reconcileMaterializationGeneration(ctx)
	}
	b.repairAdapterUpgradeParks(ctx)
	// Rebuild explicit focus before scheduling, so an open recorded while no
	// holder was live can create and offer its candidate on this first sync.
	if b.materializationRecoveryPending {
		if err := b.recoverMaterializationFocus(ctx); err != nil {
			log.Printf("papio: recovering durable materialization focus: %v", err)
		} else {
			b.materializationRecoveryPending = false
		}
	}
	// Candidate selection is durable scheduler work, not session arbitration.
	// Release b.mu while the indexed query runs so a stalled database cannot
	// prevent a live replacement holder from taking over. Revalidate both
	// holder identity and generation before using any returned descriptors.
	var scheduled []job.BrowserCandidateDescriptor
	schedulingUnavailable := false
	scheduleRan := false
	scheduleEpoch := b.arbitration.generation()
	scheduleVersion := b.materializationScheduleVersion
	if b.jobs != nil && b.institutionalMaterializationAvailable() && !b.materializationScheduleInFlight {
		cursor := b.materializationScheduleCursor
		b.materializationScheduleInFlight = true
		b.materializationScheduleVersion++
		scheduleVersion = b.materializationScheduleVersion
		b.materializationScheduleLatch = scheduleVersion
		scheduleRan = true
		schedule := b.scheduleEligibleCandidates
		if schedule == nil {
			schedule = func(sctx context.Context, slimit int, scursor job.CandidateScheduleCursor) (job.CandidateSchedulePage, error) {
				return b.jobs.ScheduleEligibleBrowserCandidates(sctx, slimit, scursor)
			}
		}
		b.mu.Unlock()
		page, scheduleErr := schedule(ctx, maxOutstandingOffers, cursor)
		b.mu.Lock()
		if b.materializationScheduleInFlight && b.materializationScheduleLatch == scheduleVersion {
			// Release the latch this query claimed even when its page is
			// stale; a holder transition already reset it, and a later query
			// holds its own token.
			b.materializationScheduleInFlight = false
		}
		if b.materializationScheduleVersion != scheduleVersion {
			return out, nil
		}
		if !b.arbitration.holderMatches(sessionID, scheduleEpoch) {
			return out, nil
		}
		if scheduleErr != nil {
			schedulingUnavailable = true
			log.Printf("papio: materialization scheduler unavailable: %v", scheduleErr)
		} else {
			scheduled = page.Candidates
			b.scheduleCursorPending = page.Cursor
			b.scheduleHasMorePending = page.HasMore
		}
	}
	b.materializationScheduleBlocked = false
	b.materializationScheduleProcessed = false
	offeredBefore := maps.Clone(b.offered)
	rediscoveringBefore := maps.Clone(b.rediscovering)
	permissionOffersBefore := maps.Clone(b.permissionOffers)
	materializationOfferedBefore := maps.Clone(b.materializationOffered)
	materializationTrackedBefore := maps.Clone(b.materializationTracked)
	focusPendingBefore := maps.Clone(b.focusPending)
	focusSentBefore := maps.Clone(b.focusSent)
	deliveredBefore := make(map[string]bool, len(b.pendingCaptures))
	for id, pending := range b.pendingCaptures {
		if pending != nil {
			deliveredBefore[id] = pending.delivered
		}
	}
	polled, err := b.poll(ctx, scheduled, schedulingUnavailable)
	if err != nil {
		// poll may stage offers/cancels or mark a pending capture delivered
		// before a later frame-construction failure. The API classifies routine
		// failures as non-fatal and discards this reply, so roll back all
		// in-memory staging that the browser never observed.
		b.offered = offeredBefore
		b.rediscovering = rediscoveringBefore
		b.permissionOffers = permissionOffersBefore
		b.materializationOffered = materializationOfferedBefore
		b.materializationTracked = materializationTrackedBefore
		b.focusPending, b.focusSent = focusPendingBefore, focusSentBefore
		for id, pending := range b.pendingCaptures {
			if pending != nil {
				pending.delivered = deliveredBefore[id]
			}
		}
		if len(out) != 0 && !errors.Is(err, ErrInvalidFrame) && !errors.Is(err, ErrOutboundFrame) {
			// These frames answer work that has already happened: a hello, a
			// request, a finished agent decision. They do not depend on the
			// offers, which the next poll builds again.
			log.Printf("papio: browser offers unavailable, replying without them: %v", err)
			return out, nil
		}
		return nil, err
	}
	if scheduleRan && !schedulingUnavailable && !b.materializationScheduleBlocked &&
		b.materializationScheduleProcessed && b.materializationScheduleVersion == scheduleVersion &&
		b.arbitration.holderMatches(sessionID, scheduleEpoch) {
		b.materializationScheduleCursor = b.scheduleCursorPending
		if !b.scheduleHasMorePending {
			b.materializationScheduleCursor = job.CandidateScheduleCursor{}
		}
	}
	return append(out, polled...), nil
}

// repairAdapterUpgradeParks keeps maintenance failures local to the daemon:
// a repair read or write must not disconnect the user's native browser session.
// The caller holds b.mu.
func (b *Bridge) repairAdapterUpgradeParks(ctx context.Context) {
	holder := b.arbitration.consumeAdapterUpgradeRepair(b.now())
	if holder == nil {
		return
	}
	if b.svc == nil {
		return
	}
	if err := b.svc.HandoffRepairer().RepairAdapterUpgrade(
		ctx,
		holder.ExtensionVersion,
		holder.AdapterVersions,
		extensionVersionNewer,
	); err != nil {
		log.Printf("papio: repairing provider parks after adapter upgrade: %v", err)
	}
}

// knownSession reports whether the session already completed a hello this
// daemon run. The caller holds b.mu.
func (b *Bridge) knownSession(sessionID string) bool {
	return b.arbitration.known(sessionID)
}

// Capture queues one directive for the current holder and waits for its
// correlated result. Routine absence, contention, and timeout stay structured.
func (b *Bridge) Capture(ctx context.Context, request CaptureRequest) CaptureResult {
	b.mu.Lock()
	now := b.now()
	if b.arbitration.holderSession() == nil || b.arbitration.holderSession().Outdated || now.Sub(b.arbitration.holderSession().LastSyncAt) > sessionStaleAfter {
		b.mu.Unlock()
		return CaptureResult{Outcome: "not_permitted", Detail: "no compatible browser session is connected"}
	}
	if compareVersion(b.arbitration.holderSession().ExtensionVersion, CaptureRequestIDMinExtensionVersion) < 0 {
		version := b.arbitration.holderSession().ExtensionVersion
		b.mu.Unlock()
		return CaptureResult{
			Outcome: "not_permitted",
			Detail: fmt.Sprintf("browser extension %s cannot correlate a capture; update to %s or newer",
				version, CaptureRequestIDMinExtensionVersion),
		}
	}
	sessionID := b.arbitration.holderSession().ID
	if _, exists := b.pendingCaptures[sessionID]; exists {
		b.mu.Unlock()
		return CaptureResult{Outcome: "busy", Detail: "a page capture is already outstanding for this browser session"}
	}
	requestID := newMsgID()
	pending := &pendingPageCapture{
		payload: protocol.PageCaptureRequestPayload{
			RequestID: requestID,
			URL:       request.URL,
			Provider:  request.Provider,
			Scenario:  request.Scenario,
			SettleMS:  request.SettleMS,
		},
		sessionID: sessionID,
		result:    make(chan CaptureResult, 1),
	}
	b.pendingCaptures[sessionID] = pending
	b.mu.Unlock()

	select {
	case result := <-pending.result:
		return result
	case <-ctx.Done():
		return b.settleCancelledCapture(sessionID, pending)
	}
}

// settleCancelledCapture resolves a Capture whose context ended: the delivered
// result if one is already buffered, otherwise a timeout, and in both cases the
// pending entry is left cleared.
//
// The result and the timeout can become ready in the same instant:
// pending.result is buffered (cap 1), and a deliverer (handle's
// page_capture_request_result case, release, or promote) may have
// already sent into it right as ctx expires. Go's select then
// chooses pseudo-randomly between the two ready cases, so the ctx arm
// can run even though a result is already sitting in the channel —
// reporting "timeout" for a capture that actually succeeded, while
// the file it already stored is silently orphaned (on disk, never
// reported). Re-check the channel in the same b.mu critical section
// that would otherwise clear the pending entry: whichever side (the
// deliverer's delete+send, or this recheck) reaches the lock first
// wins outright, so a delivered result is never dropped and the
// pending/busy entry is still cleared exactly once on every path.
//
// It is its own method so a test can enter this arm with a result already
// buffered: the select in Capture cannot be steered into the ctx arm.
func (b *Bridge) settleCancelledCapture(sessionID string, pending *pendingPageCapture) CaptureResult {
	b.mu.Lock()
	defer b.mu.Unlock()
	select {
	case result := <-pending.result:
		return result
	default:
	}
	if b.pendingCaptures[sessionID] == pending {
		delete(b.pendingCaptures, sessionID)
	}
	return CaptureResult{RequestID: pending.payload.RequestID, Outcome: "timeout", Detail: "browser page capture timed out"}
}

// release forgets a departing session. The caller holds b.mu.
func (b *Bridge) release(sessionID string) {
	delete(b.hostDeclared, sessionID)
	delete(b.adoptionAcks, sessionID)
	delete(b.fileReplies, sessionID)
	b.retireAgentDecisions(sessionID)
	departed, holderReleased := b.arbitration.release(sessionID)
	if holderReleased {
		log.Printf("papio: browser session %s (v%s) disconnected", shortSession(sessionID), departed.ExtensionVersion)
		b.reofferSourceJobID = map[string]string{}
	}
	if pending := b.pendingCaptures[sessionID]; pending != nil {
		delete(b.pendingCaptures, sessionID)
		pending.result <- CaptureResult{
			RequestID: pending.payload.RequestID,
			Outcome:   "nav_failed",
			Detail:    "browser session disconnected during page capture",
		}
	}
}

func (b *Bridge) finishReloadRelease(departed *browserSession) {
	delete(b.adoptionAcks, departed.ID)
	delete(b.fileReplies, departed.ID)
	b.retireAgentDecisions(departed.ID)
	log.Printf("papio: browser session %s (v%s) disconnected: reload latched", shortSession(departed.ID), departed.ExtensionVersion)
	b.reofferSourceJobID = map[string]string{}
	if pending := b.pendingCaptures[departed.ID]; pending != nil {
		delete(b.pendingCaptures, departed.ID)
		pending.result <- CaptureResult{
			RequestID: pending.payload.RequestID,
			Outcome:   "nav_failed",
			Detail:    "browser session disconnected during page capture",
		}
	}
}

// HostHello records the native host's decoder capabilities and optional
// launcher settings. Only the host supplies these, before the extension's
// hello. Resolve the opaque profile ID once, then discard it.
func (b *Bridge) HostHello(sessionID string, features []string, spoolPath string, profileID *string) {
	// Only the local host can declare a spool. Never accept a directory from
	// an extension frame or do filesystem work under the session lock.
	spool := privateDownloadSpool(spoolPath)
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, declared := b.hostDeclared[sessionID]; declared || b.knownSession(sessionID) {
		return
	}
	var affinity resolverAffinity
	if profileID != nil {
		// Only validated config keys can match. Never treat the ID itself
		// as a resolver, even when it happens to spell one.
		affinity = resolverAffinity{declared: true, resolver: b.cfg.Browser.ProfileResolvers[*profileID]}
		if affinity.resolver == "" {
			log.Printf("papio: browser session %s has no profile mapping; use 'papio browser use' for manual selection", shortSession(sessionID))
		}
	}
	b.hostDeclared[sessionID] = hostDeclaration{features: features, spool: spool, affinity: affinity}
}

// HasProfileDeclaration lets a profiled host detect a daemon restart between
// its declaration and the first extension hello. Only goodbye removes it.
func (b *Bridge) HasProfileDeclaration(sessionID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.hostDeclared[sessionID].affinity.declared
}

// Only the extension decodes outbound offers. The native host relays them raw.
func institutionNameNegotiated(version string, features []string) bool {
	return compareVersion(version, WideHelloAckMinExtensionVersion) >= 0 && slices.Contains(features, institutionNameFeature)
}

func (b *Bridge) offerInstitutionName(inst config.Institution) string {
	holder := b.arbitration.holderSession()
	if holder == nil || !institutionNameNegotiated(holder.ExtensionVersion, holder.Features) {
		return ""
	}
	return inst.InstitutionName
}

// helloAck builds the capability acknowledgement frame for the role this
// session was granted: sessionRoleHolder, or sessionRolePending for a hello
// that lost arbitration. A pending session is acked too — it still drives
// the holder-independent surfaces the dispatcher admits from a non-holder,
// and it can only know they exist from the feature list carried here.
// Below SessionRolesMinExtensionVersion the frame carries neither role nor
// browser_holder_generation, and handleHello never acks a pending session.
// hostFeatures is what the session's native host declared (HostHello).
// The caller holds b.mu.
func (b *Bridge) helloAck(role, peerVersion string, peerFeatures []string, hostFeatures ...string) (json.RawMessage, error) {
	features := slices.Clone(b.Features)
	// A peer requesting native-viewer outcomes also supports snapshot v3+.
	// Replace its redundant v2 hint. Older peers receive the unchanged
	// capability list.
	if slices.Contains(peerFeatures, nativeViewerDownloadFeature) && slices.Contains(features, triageSnapshotSchema3Feature) {
		if i := slices.Index(features, triageSnapshotSchema2Feature); i >= 0 {
			features[i] = nativeViewerDownloadFeature
		}
	}
	// A peer that sends viewer_capture records takes v2 in the same slot; v2
	// implies v1's outcomes, and older peers keep v1.
	if slices.Contains(peerFeatures, nativeViewerDownloadV2Feature) {
		if i := slices.Index(features, nativeViewerDownloadFeature); i >= 0 {
			features[i] = nativeViewerDownloadV2Feature
		}
	}
	// Agent peers implement snapshot v5. Reuse its superseded v3 hint;
	// older peers keep their exact list.
	if b.agentBackend != nil && !b.agentClosed && slices.Contains(peerFeatures, agentFallbackFeature) && slices.Contains(features, triageSnapshotSchema5Feature) {
		if i := slices.Index(features, triageSnapshotSchema3Feature); i >= 0 {
			features[i] = agentFallbackFeature
		}
	}
	// Only a peer advertising native import can receive this capability.
	// Snapshot v5 subsumes v4; old peers keep their list.
	if slices.Contains(peerFeatures, protocol.NativeClickAdoptionFeature) && slices.Contains(features, triageSnapshotSchema5Feature) {
		if i := slices.Index(features, triageSnapshotSchema4Feature); i >= 0 {
			features[i] = protocol.NativeClickAdoptionFeature
		}
	}
	// Navigation depends on both the decision loop and native reservation transfer.
	// Counts v3 subsumes v2; old peers keep their original list.
	if slices.Contains(peerFeatures, protocol.AgentNavigationFeature) && slices.Contains(features, agentFallbackFeature) && slices.Contains(features, protocol.NativeClickAdoptionFeature) && slices.Contains(features, triageCountsSchema3Feature) {
		if i := slices.Index(features, triageCountsSchema2Feature); i >= 0 {
			features[i] = protocol.AgentNavigationFeature
		}
	}
	// A pre-0.15.0 extension rejects the whole ack above 32 features. The
	// first 32 entries are the list such a peer was built against, and it
	// ignores the names of features it does not implement anyway.
	if compareVersion(peerVersion, WideHelloAckMinExtensionVersion) < 0 && len(features) > protocol.LegacyHelloAckFeatures {
		features = features[:protocol.LegacyHelloAckFeatures]
	}
	// agent_actions_v2 sits after the legacy prefix, so only a wide-ack peer
	// can receive it, and only one that advertised it while a backend is live.
	if compareVersion(peerVersion, WideHelloAckMinExtensionVersion) >= 0 && b.agentBackend != nil && !b.agentClosed && slices.Contains(peerFeatures, protocol.AgentActionsV2Feature) {
		features = append(features, protocol.AgentActionsV2Feature)
	}
	// Admission diagnostics also explain attempts without a decision backend.
	if compareVersion(peerVersion, WideHelloAckMinExtensionVersion) >= 0 && slices.Contains(peerFeatures, protocol.MsgAgentAdmissionV1) {
		features = append(features, protocol.MsgAgentAdmissionV1)
	}
	if compareVersion(peerVersion, WideHelloAckMinExtensionVersion) >= 0 && b.supplementsNegotiated(peerFeatures) {
		features = append(features, protocol.SupplementFeature)
	}
	if compareVersion(peerVersion, WideHelloAckMinExtensionVersion) >= 0 && slices.Contains(peerFeatures, sessionSignOutFeature) {
		features = append(features, sessionSignOutFeature)
	}
	if compareVersion(peerVersion, WideHelloAckMinExtensionVersion) >= 0 && slices.Contains(peerFeatures, protocol.HandoffPermissionYieldFeature) {
		features = append(features, protocol.HandoffPermissionYieldFeature)
	}
	if b.queueHoldNegotiated(peerVersion, peerFeatures, hostFeatures) {
		features = append(features, protocol.MsgQueueHoldV1)
	}
	if institutionNameNegotiated(peerVersion, peerFeatures) {
		features = append(features, institutionNameFeature)
	}
	if adapterReceiptNegotiated(peerVersion, peerFeatures) {
		features = append(features, protocol.AdapterDownloadReceiptFeature)
	}
	if compareVersion(peerVersion, WideHelloAckMinExtensionVersion) >= 0 &&
		slices.Contains(peerFeatures, institutionalMaterializationFeature) &&
		slices.Contains(peerFeatures, effectPermitFeature) &&
		slices.Contains(peerFeatures, protocol.InstitutionalRouteUnusedFeature) {
		features = append(features, protocol.InstitutionalRouteUnusedFeature)
	}
	if compareVersion(peerVersion, WideHelloAckMinExtensionVersion) >= 0 &&
		slices.Contains(peerFeatures, protocol.HandoffRouteEndedFeature) {
		features = append(features, protocol.HandoffRouteEndedFeature)
	}
	// Last, so no conditional entry can bring back a feature whose frames this
	// session's host would reject, and the legacy prefix stays as truncated.
	features = slices.DeleteFunc(features, func(feature string) bool {
		return slices.Contains(b.hostRelayed, feature) && !slices.Contains(hostFeatures, feature)
	})
	features = features[:min(len(features), protocol.MaxHelloAckFeatures)]
	payload := protocol.HelloAckPayload{
		DaemonVersion:   b.Version,
		Features:        features,
		ResolverOrigins: b.cfg.ResolverOrigins(),
	}
	// Version-gated field, added while the feature list was full; a new
	// boolean capability belongs in features instead. An older strict
	// hello_ack parser rejects the field. Pending sessions get it too, since
	// each session applies control against its own bundle.
	if b.adapterControl != nil && compareVersion(peerVersion, AdapterControlMinExtensionVersion) >= 0 {
		payload.AdapterControl = true
	}
	if compareVersion(peerVersion, SessionRolesMinExtensionVersion) >= 0 {
		payload.Role = role
		if role == sessionRoleHolder {
			generation := b.arbitration.generation()
			payload.BrowserHolderGeneration = &generation
		}
	}
	if role == sessionRoleHolder {
		b.unusedRouteGeneration = 0
		if slices.Contains(features, protocol.InstitutionalRouteUnusedFeature) {
			b.unusedRouteGeneration = b.arbitration.generation()
		}
		if slices.Contains(features, protocol.HandoffPermissionYieldFeature) {
			b.permissionOffers = make(map[string]permissionOffer)
		}
	}
	return b.frame(protocol.MsgHelloAck, "", payload)
}

func institutionalMaterializationMessage(msgType string) bool {
	switch msgType {
	case protocol.MsgInstitutionalClaimRequest, protocol.MsgInstitutionalBindRequest,
		protocol.MsgInstitutionalRouteRequest, protocol.MsgInstitutionalNavigatedRequest,
		protocol.MsgInstitutionalReconcileRequest:
		return true
	}
	return false
}

// institutionalAuthenticationClaimMessage reports whether msgType is part
// of the claim-observation protocol family
// (dev/active/claim-observation-protocol.md §2.1/§2.2).
// authentication_claim_request precedes a requires_auth tab and is
// current-holder-only; claim_observation is a historical-report frame,
// admitted from any known session per Decision 4's "an old holder's
// browser is still allowed to report what already happened locally" —
// every reducer path checks browser_holder_generation before mutating, so a
// non-holder or demoted session cannot revive a stale claim, it can only
// report it (which acks stale).
func institutionalAuthenticationClaimMessage(msgType string) bool {
	switch msgType {
	case protocol.MsgAuthenticationClaimRequest, protocol.MsgClaimObservation:
		return true
	}
	return false
}

func (b *Bridge) institutionalMaterializationAvailable() bool {
	return b != nil && b.arbitration.holderSession() != nil && b.arbitration.holderSession().ID != legacySessionID &&
		!b.materializationAuthorityUncertain &&
		!b.materializationProfileAuthorityUnavailable &&
		!b.materializationGenerationUnavailable.Load() &&
		!b.materializationClaimReconcileUnavailable &&
		slices.Contains(b.arbitration.holderSession().Features, institutionalMaterializationFeature) &&
		slices.Contains(b.arbitration.holderSession().Features, effectPermitFeature)
}
func (b *Bridge) legacyInstitutionalNavigationAllowed(sessionID string) bool {
	if b == nil {
		return false
	}
	session := b.arbitration.session(sessionID)
	return session != nil &&
		slices.Contains(session.Features, institutionalMaterializationFeature) &&
		!slices.Contains(session.Features, effectPermitFeature)
}

func materializationMAC(key []byte, label string, values ...string) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(label))
	for _, value := range values {
		_, _ = mac.Write([]byte{0})
		_, _ = mac.Write([]byte(value))
	}
	return hex.EncodeToString(mac.Sum(nil))
}

func materializationRevision(key []byte, values ...string) int64 {
	sum := materializationMAC(key, "route_revision", values...)
	raw, _ := hex.DecodeString(sum[:16])
	n := int64(binary.BigEndian.Uint64(raw) & uint64(^uint64(0)>>1))
	if n < 1 {
		return 1
	}
	return n
}

// authenticationEntryIdentity derives the human sign-in entry each configured
// profile shares, which is what an authentication claim is (ADR-0022; the
// plan's corrected cardinality rule: "a claim may group profiles sharing one
// human entry"). The federated entity ID names that entry when it is
// declared. When it is not, the resolver ORIGIN names it - a library with no
// federated entity is still signed into at one origin - and a profile sharing
// that origin with exactly one declared entity adopts it.
//
// The config name is never the entry identity, which is what this replaces.
// Naming your own institution under [browser.resolvers.<name>] while the same
// resolver is already the top-level default is ordinary configuration, and it
// minted a SECOND claim for one library: two sign-in slots where the
// cardinality invariant promises one, and evidence for one that proves
// nothing for the other. Measured live 2026-08-20 on the operator's own
// config: `default` keyed on its entity, `example` keyed on the string "example".
func authenticationEntryIdentity(cfg *config.Config, name string, inst config.Institution) string {
	if inst.ShibbolethEntityID != "" {
		return inst.ShibbolethEntityID
	}
	origin, err := protocol.ResolverOrigin(inst.OpenURLBase)
	if err != nil {
		origin = ""
	}
	origins := cfg.ResolverProfilesForOrigin(origin)
	declared := ""
	for _, peer := range origins {
		peerInst, ok := cfg.InstitutionFor(peer)
		if !ok || peerInst.ShibbolethEntityID == "" {
			continue
		}
		if declared != "" && declared != peerInst.ShibbolethEntityID {
			// Two federated entities behind one origin are two entries; an
			// entity-less profile cannot be assigned to either.
			declared = ""
			break
		}
		declared = peerInst.ShibbolethEntityID
	}
	if declared != "" {
		return declared
	}
	if origin != "" {
		return origin
	}
	return name
}

// profileAuthorityDigest is the keyed digest of everything that fixes one
// institution profile's routing authority; a change bumps the profile revision
// and so retires evidence and route suppressions earned under the old value.
// The OpenAthens domain and the EZproxy prefix join it only when set: appending
// an empty value would change every existing profile's digest, and so bump
// every revision once on upgrade, for a field those profiles do not use.
func profileAuthorityDigest(key []byte, name string, inst config.Institution) string {
	values := []string{
		name, inst.OpenURLBase, inst.ShibbolethEntityID, inst.ProquestAccountID,
		inst.LibKeyMode, strconv.FormatInt(inst.LibKeyLibraryID, 10),
	}
	if inst.OpenAthensDomain != "" {
		values = append(values, "openathens_domain", inst.OpenAthensDomain)
	}
	if inst.EZproxyPrefix != "" {
		values = append(values, "ezproxy_prefix", inst.EZproxyPrefix)
	}
	return materializationMAC(key, "profile_authority", values...)
}

func (b *Bridge) reconcileMaterializationProfiles(ctx context.Context, key []byte) error {
	specs := make([]job.InstitutionProfileSpec, 0, len(b.cfg.ResolverNames()))
	for _, name := range b.cfg.ResolverNames() {
		inst, ok := b.cfg.InstitutionFor(name)
		if !ok {
			continue
		}
		name = resolverProfileKey(name)
		specs = append(specs, job.InstitutionProfileSpec{
			ConfiguredName:  name,
			AuthorityDigest: profileAuthorityDigest(key, name, inst),
			AuthenticationClaimID: materializationMAC(key, "authentication_claim",
				authenticationEntryIdentity(&b.cfg, name, inst)),
		})
	}
	_, err := b.jobs.ReconcileInstitutionProfiles(ctx, specs)
	return err
}

// termsActionKind is the operator's own terms step for one paper. While it is
// open the paper is parked on its surface, and nothing automatic offers it.
const termsActionKind = "terms_acceptance_required"

// termsPendingJobs names the jobs among ids that carry an open terms action.
func (b *Bridge) termsPendingJobs(ctx context.Context, ids []string) (map[string]bool, error) {
	actions, err := b.jobs.ListOpenHumanActionsForJobs(ctx, ids)
	if err != nil {
		return nil, err
	}
	var pending map[string]bool
	for _, action := range actions {
		if action.Kind == termsActionKind && action.Status == "open" {
			if pending == nil {
				pending = map[string]bool{}
			}
			pending[action.JobID] = true
		}
	}
	return pending, nil
}

// operatorClosedSignIns names the requires_auth handoff jobs among ids whose
// sign-in surface the operator closed, or whose sign-in route ended on an error
// page (job.SignInRouteEndedJobs), and that nothing has since reopened.
// Three things lift the hold, because each is the operator or fresh evidence
// speaking: an explicit open (focusPending), an offer already outstanding
// (inFlight, which an explicit open or a pre-restart grant produced and which
// must keep being serviced), and a sibling's entitled sign-in (reofferPending,
// which has already passed the evidence gate). A read failure withholds
// nothing.
func (b *Bridge) operatorClosedSignIns(ctx context.Context, ids []string, handoff map[string]job.HumanAction, inFlight map[string]bool) (map[string]bool, error) {
	candidates := make([]string, 0, len(ids))
	for _, id := range ids {
		if action, ok := handoff[id]; ok && handoffNeedsSignIn(action) &&
			!b.focusPending[id] && !b.reofferPending[id] && !inFlight[id] {
			candidates = append(candidates, id)
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	closed, err := b.jobs.OperatorClosedSurfaceJobs(ctx, candidates)
	if err != nil {
		return nil, err
	}
	// The browser holds the failed page in its tab. A new surface would take
	// the institution back from the papers it was freed for.
	ended, err := b.jobs.SignInRouteEndedJobs(ctx, candidates, b.now())
	if err != nil {
		return closed, err
	}
	b.noteRouteEnded(ended)
	if closed == nil {
		return ended, nil
	}
	maps.Copy(closed, ended)
	return closed, nil
}

func (b *Bridge) openHandoffForJob(ctx context.Context, jobID string) (*job.HumanAction, error) {
	if b.openHandoffForJobFn != nil {
		return b.openHandoffForJobFn(ctx, jobID)
	}
	actions, err := b.jobs.ListOpenHumanActionsForJobs(ctx, []string{jobID})
	if err != nil {
		return nil, err
	}
	// Prefer a handoff when a job somehow carries both: papio driving the page
	// supersedes asking the human to fetch it.
	var manual *job.HumanAction
	for i := range actions {
		if actions[i].JobID != jobID || actions[i].Status != "open" {
			continue
		}
		switch actions[i].Kind {
		case handoffActionKind:
			return &actions[i], nil
		case manualDownloadActionKind:
			if manual == nil {
				manual = &actions[i]
			}
		}
	}
	if manual != nil {
		return manual, nil
	}
	return nil, sql.ErrNoRows
}

func (b *Bridge) prepareMaterializationCandidate(ctx context.Context, row job.Row) (*job.BrowserCandidate, error) {
	if b.prepareMaterializationCandidateFn != nil {
		return b.prepareMaterializationCandidateFn(ctx, row)
	}
	if b.jobs == nil || row.ID == "" {
		return nil, job.ErrMaterializationStale
	}
	key, err := b.jobs.InstitutionAuthorityKey(ctx)
	if err != nil {
		return nil, err
	}
	if err := b.reconcileMaterializationProfiles(ctx, key); err != nil {
		return nil, err
	}
	profileName := resolverProfileKey(row.Policy.Resolver)
	profile, err := b.jobs.InstitutionProfileByConfiguredName(ctx, profileName)
	if err != nil {
		return nil, err
	}
	if profile == nil || profile.TombstonedAt != "" {
		return nil, job.ErrMaterializationStale
	}
	attempt, err := b.jobs.MaterializationAttemptRevision(ctx, row.ID)
	if err != nil {
		return nil, err
	}
	// The provider fence is decided BEFORE the existing lookup, because a
	// candidate minted under a superseded fence must not be reused. An
	// open-access route was minted with the institution's domain until this
	// changed, so the eligible rows already in the store carry a fence they
	// never earned; that is repaired here rather than by a migration, because
	// this machine runs two papio binaries and either can have written one.
	domain, err := b.candidateSafetyDomain(ctx, key, profile.ID, row.ID)
	if err != nil {
		return nil, err
	}
	if existing, getErr := b.jobs.CurrentBrowserCandidateForJob(ctx, row.ID, attempt); getErr != nil {
		return nil, getErr
	} else if existing != nil {
		// The repair is scoped to the mismatches known to be wrong: this
		// job's route is open-access and its stored candidate carries some
		// other fence, or the stored candidate carries an open-access or
		// publisher fence and the route has since fallen back to another one
		// (fallbackOAHandoff replaces the action, not the candidate, so the
		// library route it opens would otherwise be claimed under the OA
		// host's fence and never serialize with its institution siblings).
		// Nothing else in production writes this column, so a
		// general "any mismatch is stale" rule would also be true today, but
		// it is a wider claim than the defect needs and it would rewrite the
		// candidates that tests and future callers legitimately pre-create.
		//
		// The fence is corrected in place rather than by retiring the row.
		// Retiring looked safer and is not: a paper that re-claims every few
		// minutes always holds a live claim, so any liveness guard defers
		// forever on exactly the paper doing the harm - measured live
		// 2026-08-23, one open-access preprint renewed its lease across three
		// deploys while 23 siblings stayed suppressed. Nothing about the
		// surface depends on this value: the tab is reached by candidate id,
		// binding, and tab id, and the offer path re-reads the row every poll,
		// so at worst one poll declines to offer and the next agrees.
		misfenced := existing.SafetyDomainID != domain && (strings.HasPrefix(domain, "oa:") ||
			strings.HasPrefix(existing.SafetyDomainID, "oa:") || strings.HasPrefix(existing.SafetyDomainID, "publisher:"))
		if !misfenced {
			return existing, nil
		}
		if err := b.jobs.RefenceBrowserCandidate(ctx, existing.ID, existing.SafetyDomainID, domain); err != nil {
			return nil, err
		}
		refenced, refencedErr := b.jobs.GetBrowserCandidate(ctx, existing.ID)
		if refencedErr != nil {
			return nil, refencedErr
		}
		if refenced != nil {
			return refenced, nil
		}
		return existing, nil
	}
	strategy := "title"
	switch {
	case row.Work.DOI != "":
		strategy = "doi"
	case row.Work.PMID != "":
		strategy = "pmid"
	case row.Work.ArXiv != "":
		strategy = "arxiv"
	case row.Work.ISBN != "":
		strategy = "isbn"
	case row.Work.OpenAlex != "":
		strategy = "openalex"
	}
	routeRevision := materializationRevision(key, profile.ID, strategy, row.ID, strconv.FormatInt(attempt, 10), row.Work.DOI, row.Work.PMID, row.Work.ArXiv, row.Work.ISBN, row.Work.OpenAlex)
	input := job.BrowserCandidateInput{
		ID:    materializationMAC(key, "browser_candidate", profile.ID, strconv.FormatInt(profile.Revision, 10), profile.AuthorityDigest, strconv.FormatInt(routeRevision, 10), strategy, row.ID, strconv.FormatInt(attempt, 10)),
		JobID: row.ID, JobAttemptRevision: attempt,
		InstitutionProfileID: profile.ID, InstitutionProfileRevision: profile.Revision,
		RouteRevision: routeRevision, RouteClass: "institutional", IdentifierStrategy: strategy,
		PreRouteSafetyKey: materializationMAC(key, "pre_route_safety", profile.ID, row.ID, strconv.FormatInt(attempt, 10)),
		// The safety domain is a PROVIDER fence, so it must be shared by every
		// job that will reach the same provider; the scheduler's sibling
		// anti-join is the only thing serializing irreversible effects across
		// jobs, and it compares this value. Mixing row.ID in gave every job a
		// private domain, so that anti-join could never match a sibling and
		// cross-job serialization silently did nothing. The shared axis is the
		// route's own provider, which is the institution profile for a library
		// route and doi.org for an open-access one - see candidateSafetyDomain.
		SafetyDomainID:   domain,
		AdapterRevision:  "packaged:institutional_materialization/1",
		EffectContractID: "browser_tab:institutional_materialization/1", Status: "eligible",
	}
	candidate, createErr := b.jobs.CreateBrowserCandidate(ctx, input)
	if createErr != nil {
		if existing, getErr := b.jobs.CurrentBrowserCandidateForJob(ctx, row.ID, attempt); getErr == nil && existing != nil {
			return existing, nil
		}
	}
	return candidate, createErr
}

// currentMaterializationEligibility is the shared fence for every
// browser-tab materialization effect. A candidate may remain in the durable
// store after its job is cancelled, its handoff action is resolved, or an
// explicit retry starts a new attempt; none of those late frames may mutate
// the old attempt.
func (b *Bridge) currentMaterializationEligibility(ctx context.Context, candidate *job.BrowserCandidate) (*job.Row, *job.HumanAction, bool, error) {
	if candidate == nil || candidate.JobID == "" {
		return nil, nil, false, nil
	}
	row, err := b.jobs.Get(ctx, candidate.JobID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, false, nil
		}
		return nil, nil, false, err
	}
	if row == nil || row.State != job.StateAwaitingHuman || job.Terminal(row.State) {
		return row, nil, false, nil
	}
	attempt, err := b.jobs.MaterializationAttemptRevision(ctx, candidate.JobID)
	if err != nil {
		return row, nil, false, err
	}
	if attempt != candidate.JobAttemptRevision {
		return row, nil, false, nil
	}
	action, err := b.openHandoffForJob(ctx, candidate.JobID)
	if errors.Is(err, sql.ErrNoRows) {
		return row, nil, false, nil
	}
	if err != nil {
		return row, nil, false, err
	}
	// A manual-download action keeps the operator's Open affordance, but it
	// does not authorize another automated attempt. A late frame from the
	// replaced handoff must not claim or bind a new sign-in surface for it.
	if action == nil || action.Kind != handoffActionKind {
		return row, action, false, nil
	}
	// An eligible offer can outlive a wrong-work latch. Recheck before
	// accepting a delayed claim, without disturbing a surface already bound.
	if candidate.Status == "eligible" && handoffNeedsSignIn(*action) {
		latched, err := b.browserOfferLatched(ctx, *row, *action)
		if err != nil || latched {
			return row, action, false, err
		}
	}
	return row, action, true, nil
}

func (b *Bridge) clearMaterializationOffer(jobID string) {
	if jobID == "" {
		return
	}
	delete(b.materializationOffered, jobID)
	delete(b.focusPending, jobID)
	delete(b.focusSent, jobID)
}
func (b *Bridge) clearMaterializationTracking(jobID string) {
	b.clearMaterializationOffer(jobID)
	delete(b.materializationTracked, jobID)
}

func (b *Bridge) institutionalMaterializationDisabled(msg *protocol.BrowserMessage) ([]json.RawMessage, error) {
	detail := "institutional materialization is not negotiated by the current holder"
	var responseType string
	var payload any
	switch msg.Type {
	case protocol.MsgInstitutionalClaimRequest:
		p := msg.Payload.(*protocol.InstitutionalClaimRequestPayload)
		responseType, payload = protocol.MsgInstitutionalClaimResponse, protocol.InstitutionalClaimResponsePayload{RequestID: p.RequestID, Outcome: "feature_disabled", Detail: detail}
	case protocol.MsgInstitutionalBindRequest:
		p := msg.Payload.(*protocol.InstitutionalBindRequestPayload)
		responseType, payload = protocol.MsgInstitutionalBindResponse, protocol.InstitutionalBindResponsePayload{RequestID: p.RequestID, Outcome: "feature_disabled", Detail: detail}
	case protocol.MsgInstitutionalRouteRequest:
		p := msg.Payload.(*protocol.InstitutionalRouteRequestPayload)
		responseType, payload = protocol.MsgInstitutionalRouteResponse, protocol.InstitutionalRouteResponsePayload{RequestID: p.RequestID, Outcome: "feature_disabled", Detail: detail}
	case protocol.MsgInstitutionalNavigatedRequest:
		p := msg.Payload.(*protocol.InstitutionalNavigatedRequestPayload)
		responseType, payload = protocol.MsgInstitutionalNavigatedResponse, protocol.InstitutionalNavigatedResponsePayload{RequestID: p.RequestID, Outcome: "feature_disabled", Detail: detail}
	case protocol.MsgInstitutionalReconcileRequest:
		p := msg.Payload.(*protocol.InstitutionalReconcileRequestPayload)
		responseType, payload = protocol.MsgInstitutionalReconcileResponse, protocol.InstitutionalReconcileResponsePayload{RequestID: p.RequestID, Outcome: "feature_disabled", Detail: detail}
	default:
		return nil, nil
	}
	frame, err := b.frame(responseType, msg.JobID, payload)
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

func liveMaterializationClaim(c *job.MaterializationClaim, now time.Time) bool {
	if c == nil || c.BrowserHolderGeneration < 0 {
		return false
	}
	switch c.Phase {
	case "claimed", "bound", "route_issued", "navigated":
	default:
		return false
	}
	if c.LeaseUntil == "" {
		return true
	}
	expires, err := time.Parse(time.RFC3339Nano, c.LeaseUntil)
	return err == nil && expires.After(now)
}

// logMaterializationRefusal records a materialization frame the daemon did not
// grant. Every refusal in this pipeline is otherwise invisible from the daemon
// side: the extension either retries locally with backoff or stalls, so a paper
// that never reaches a surface leaves no trace at all beyond a claim row that
// sits at its birth phase. Same gap the claim-observation ack had, and the same
// remedy - out of band in the log, never widened into a wire result.
func logMaterializationRefusal(frameType, jobID, outcome, detail string) {
	log.Printf("papio: materialization %s for %s not granted: %s (%s)",
		frameType, jobID, outcome, detail)
}

func (b *Bridge) materializationClaimResponse(jobID string, p protocol.InstitutionalClaimResponsePayload) ([]json.RawMessage, error) {
	if p.Outcome != "claimed" {
		logMaterializationRefusal(protocol.MsgInstitutionalClaimResponse, jobID, p.Outcome, p.Detail)
	}
	frame, err := b.frame(protocol.MsgInstitutionalClaimResponse, jobID, p)
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

func (b *Bridge) institutionalClaim(ctx context.Context, jobID string, p *protocol.InstitutionalClaimRequestPayload) ([]json.RawMessage, error) {
	requestID := ""
	if p != nil {
		requestID = p.RequestID
	}
	response := func(outcome, detail string) ([]json.RawMessage, error) {
		return b.materializationClaimResponse(jobID, protocol.InstitutionalClaimResponsePayload{
			RequestID: requestID, Outcome: outcome, Detail: detail,
		})
	}
	if p == nil || p.MaterializationKind != "browser_tab" {
		return response("not_eligible", "only browser-tab materialization is supported")
	}
	candidate, err := b.jobs.GetBrowserCandidate(ctx, p.CandidateID)
	if err != nil || candidate == nil || candidate.JobID != jobID {
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return response("error", "candidate state is unavailable")
		}
		return response("stale", "candidate is not current")
	}
	eligible, _, eligibleNow, eligibilityErr := b.currentMaterializationEligibility(ctx, candidate)
	if eligibilityErr != nil {
		return response("error", "handoff state is unavailable")
	}
	if !eligibleNow || eligible == nil || eligible.ID != jobID {
		return response("not_eligible", "the handoff is no longer open")
	}
	if candidate.Status != "eligible" && candidate.Status != "claimed" && candidate.Status != "materializing" {
		return response("stale", "candidate is no longer eligible")
	}
	if offer, offered := b.materializationOffered[jobID]; offered &&
		!offer.ExpiresAt.IsZero() && !offer.ExpiresAt.After(b.now()) {
		b.clearMaterializationOffer(jobID)
		if candidate.Status != "claimed" && candidate.Status != "materializing" {
			delete(b.materializationTracked, jobID)
		}
		return response("stale", "candidate offer has expired")
	}
	leaseUntil := b.now().Add(b.actionExpiry())
	claim, err := b.jobs.ClaimMaterialization(ctx, job.MaterializationClaimInput{
		CandidateID: candidate.ID, BrowserHolderGeneration: b.arbitration.generation(),
		JobAttemptRevision:         candidate.JobAttemptRevision,
		InstitutionProfileRevision: candidate.InstitutionProfileRevision,
		RouteRevision:              candidate.RouteRevision, MaterializationKind: p.MaterializationKind,
		LeaseUntil: leaseUntil,
	})
	if err != nil {
		outcome := "error"
		switch {
		case errors.Is(err, job.ErrMaterializationStale):
			outcome = "stale"
		case errors.Is(err, job.ErrMaterializationBusy), errors.Is(err, job.ErrMaterializationConflict):
			outcome = "busy"
			// "busy" means try again shortly, and the extension believes it:
			// it keeps the correlation and re-drives its bounded claim ladder
			// on every keepalive tick. When the conflict is the candidate's own
			// finished attempt that is never going to clear, so the honest
			// answer is that the candidate is stale - the outcome the extension
			// answers by dropping the workflow. Measured live 2026-08-20: three
			// papers burning a four-attempt ladder every ~60s indefinitely.
			if spent, spentErr := b.jobs.SpentMaterializationCandidate(ctx, jobID); spentErr != nil {
				log.Printf("papio: reading spent materialization attempt for %s: %v", jobID, spentErr)
			} else if spent {
				return response("stale", "this attempt is finished; ask again to start another")
			}
		}
		return response(outcome, "candidate claim was not accepted")
	}
	generation := claim.BrowserHolderGeneration
	return b.materializationClaimResponse(jobID, protocol.InstitutionalClaimResponsePayload{
		RequestID: requestID, Outcome: "claimed", CandidateID: candidate.ID, ClaimID: claim.ID, BindingID: claim.BindingID,
		BrowserHolderGeneration: &generation, LeaseUntil: claim.LeaseUntil,
	})
}

func (b *Bridge) institutionalBind(ctx context.Context, jobID string, p *protocol.InstitutionalBindRequestPayload) ([]json.RawMessage, error) {
	requestID := ""
	if p != nil {
		requestID = p.RequestID
	}
	result := protocol.InstitutionalBindResponsePayload{RequestID: requestID}
	if p == nil {
		result.Outcome, result.Detail = "stale", "binding request is missing"
		return b.frameInstitutionalBind(jobID, result)
	}
	claim, err := b.jobs.GetMaterializationClaim(ctx, p.ClaimID)
	if err != nil || claim == nil {
		result.Outcome, result.Detail = "stale", "claim is not current"
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			result.Outcome, result.Detail = "error", "claim state is unavailable"
		}
		return b.frameInstitutionalBind(jobID, result)
	}
	candidate, candidateErr := b.jobs.GetBrowserCandidate(ctx, claim.CandidateID)
	if candidateErr != nil {
		result.Outcome, result.Detail = "error", "candidate state is unavailable"
		return b.frameInstitutionalBind(jobID, result)
	}
	if candidate == nil || candidate.JobID != jobID || p.TabID < 0 ||
		!liveMaterializationClaim(claim, b.now()) ||
		claim.BrowserHolderGeneration != b.arbitration.generation() || claim.MaterializationKind != "browser_tab" {
		result.Outcome, result.Detail = "stale", "claim is fenced to another holder"
		return b.frameInstitutionalBind(jobID, result)
	}
	_, action, eligibleNow, eligibilityErr := b.currentMaterializationEligibility(ctx, candidate)
	if eligibilityErr != nil {
		result.Outcome, result.Detail = "error", "handoff state is unavailable"
		return b.frameInstitutionalBind(jobID, result)
	}
	if !eligibleNow {
		result.Outcome, result.Detail = "not_eligible", "the handoff is no longer open"
		return b.frameInstitutionalBind(jobID, result)
	}
	// The candidate's institution profile decides whether this bind also
	// owes the authentication-entry lease its owner-binding side channel
	// (claim-observation-protocol.md §4.1). Resolved before the bind itself
	// so a lookup failure fails closed instead of leaving a bound scaffold
	// whose lease ownership was never even attempted.
	authenticationClaimID := ""
	profile, profileErr := b.jobs.GetInstitutionProfile(ctx, candidate.InstitutionProfileID)
	if profileErr != nil {
		result.Outcome, result.Detail = "error", "institution profile state is unavailable"
		return b.frameInstitutionalBind(jobID, result)
	}
	if profile != nil {
		authenticationClaimID = profile.AuthenticationClaimID
	}
	// An open-access handoff reaches doi.org, not the library, so it owes the
	// institution nothing and must never arbitrate for its sign-in. Every
	// candidate is minted institutional (prepareMaterializationCandidate's
	// RouteClass literal - 25 of 25 store-wide) and FocusHandoffs selects on
	// the action KIND, which is openurl_handoff for both routes, so the two
	// were indistinguishable here and an OA paper took the fence.
	//
	// Measured live 2026-08-23: job_9f8bec30da97267aa9a7d89462, an open-access
	// ChemRxiv preprint offered as oa:doi.org with requires_auth false, held a
	// materialization claim at example.primo.exlibrisgroup.com while the daemon
	// refused a waiting sibling roughly twice a second. actionSafetyDomain
	// already trusts this exact predicate to answer "oa" instead of
	// "institution"; the claim path simply never consulted it.
	//
	// Blanking the identity is the whole fix: arbitration, the gate occurrence,
	// and the emitted pair are each already gated on it, and the wire calls a
	// bind with neither field legal ("an institution with no authentication
	// claim has neither"). It also correctly denies an OA tab the owner-binding
	// side channel, whose close retires everyone's session.
	//
	// The same holds for any handoff the daemon itself classified as needing
	// no sign-in: admission exempts it from arbitration and its offer says
	// requires_auth false, so refusing it here would count it against a claim
	// it never joined (spec agent-actions-v2 §7 item 1).
	if action != nil {
		if _, openAccess := app.OABrowserHandoffURL(action.Detail); openAccess || !handoffNeedsSignIn(*action) {
			authenticationClaimID = ""
		}
	}
	// The bind records this job as the entry's owner-binding (§4.1) and fails
	// closed when that write does not fence-match, so a paper that never
	// reserved the entry can never bind. That is reachable and was live: the
	// daemon-orchestrated pipeline (candidate offer -> claim -> scaffold ->
	// bind) has no consult in it, so any paper whose institution carried
	// another job's lease row hammered bind every ~2s forever, minting and
	// removing a scaffold each pass. Acquire the slot here through the same
	// arbitration the consult uses - it is the single gate, so one sign-in per
	// institution still holds - and refuse quietly when a live owner holds it.
	//
	// EXCEPT once the sign-in has landed and is entitled, which is the whole
	// point of sharing it. admitAutomaticMaterializationCandidates admits every
	// dependent on exactly this predicate, and then this reservation refused
	// them: at the same generation with fresh evidence nothing is revoked, so
	// Reserve answered busy, bind answered not_eligible, and the extension
	// retired the scaffold it had just built. That is the operator's "I log in
	// on one tab and the others stay stranded", one step further down than the
	// offer side it was blamed on - the dependents WERE offered, and could not
	// bind. An entitled entry is not a sign-in in progress; a sibling reading a
	// paper behind a completed sign-in is not arbitrating for anything.
	//
	// A dependent must still never take the owner-binding side channel: that
	// names the surface whose close retires the institution's sign-in, and a
	// sibling closing its reading tab must not end everyone's session.
	leaseOwnerClaimID := authenticationClaimID
	sharedBy := ""
	if authenticationClaimID != "" {
		lease, found, leaseErr := b.jobs.GetAuthenticationEntryLease(ctx, authenticationClaimID)
		if leaseErr != nil {
			result.Outcome, result.Detail = "error", "authentication entry lease is unavailable"
			return b.frameInstitutionalBind(jobID, result)
		}
		sharedBy = b.sharedSignInEvidence(ctx, profile)
		ownsEntry := found && lease.State != job.AuthenticationEntryLeaseExpired &&
			(lease.OwnerID == jobID || lease.HumanOwnerID == jobID)
		if sharedBy == "" {
			leaseID := evidenceObservationID("authentication_claim_lease", authenticationClaimID, jobID, strconv.FormatInt(b.arbitration.generation(), 10))
			if _, reserveErr := b.jobs.ReserveAuthenticationEntryLease(ctx, job.AuthenticationEntryLeaseInput{
				AuthenticationClaimID: authenticationClaimID, LeaseID: leaseID, OwnerID: jobID,
				BrowserHolderGeneration: b.arbitration.generation(), LeaseUntil: b.now().Add(b.actionExpiry()),
				Supersede: b.explicitlyOpened(ctx, jobID),
			}); reserveErr != nil {
				if !errors.Is(reserveErr, job.ErrAuthenticationEntryLeaseBusy) {
					result.Outcome, result.Detail = "error", "authentication entry lease is unavailable"
					return b.frameInstitutionalBind(jobID, result)
				}
				// not_eligible is the outcome the extension answers by retiring
				// the scaffold and clearing the workflow, which is exactly right
				// here: no surface, no retry storm, and the scheduler re-offers
				// this candidate once the institution is free.
				if claim.Phase == "claimed" && claim.BindingID == p.BindingID {
					if err := b.jobs.ReleaseUnroutedMaterializationClaim(ctx, claim.ID, candidate.ID); err != nil {
						log.Printf("papio: releasing refused sign-in claim for %s: %v", jobID, err)
					} else {
						b.materializationScheduleVersion++
					}
				}
				result.Outcome, result.Detail = "not_eligible", signInElsewhereDetail
				return b.frameInstitutionalBind(jobID, result)
			}
			ownsEntry = true
		}
		if ownsEntry {
			sharedBy = ""
		} else {
			leaseOwnerClaimID = ""
		}
	}
	// A successfully bound surface must always hand the extension the
	// authentication identity and the current login-gate occurrence. Without
	// this pair, the extension cannot emit claim_observation/owner_closed for
	// a pipeline-created surface and the daemon has no reliable close path.
	// Establish the occurrence BEFORE committing the materialization bind:
	// returning "bound" after a best-effort lookup failure strands a surface
	// with no observation identity (ExtensionLifecycle review, 2026-08-21).
	var gateOccurrenceID string
	if authenticationClaimID != "" && profile != nil {
		gateOccurrenceID, err = b.ensureAuthenticationClaimGateOccurrence(ctx, profile, authenticationClaimID, jobID, p.RequestID, sharedBy != "")
		if err != nil || gateOccurrenceID == "" {
			result.Outcome, result.Detail = "error", "authentication claim gate occurrence is unavailable"
			return b.frameInstitutionalBind(jobID, result)
		}
	}
	err = b.jobs.BindMaterializationWithLeaseOwner(ctx, claim.ID, p.BindingID, b.arbitration.generation(),
		candidate.InstitutionProfileRevision, p.TabID, leaseOwnerClaimID, jobID)
	if err != nil {
		// Every other refusal here names itself; this one answered a bare
		// "stale" with no detail, which is what made a live stall
		// undiagnosable from the daemon side. The lease-owner side channel
		// (claim-observation-protocol.md §4.1) is the likely half: the bind
		// records this job as the institution entry's owner-binding and
		// fails closed when that write is a fenced no-op, which is exactly
		// what happens when the job never reserved the entry in the first
		// place.
		result.Outcome, result.Detail = "stale",
			"the claim fence or the institution's sign-in slot was lost"
		if !errors.Is(err, job.ErrMaterializationStale) && !errors.Is(err, job.ErrMaterializationConflict) {
			result.Outcome, result.Detail = "error", "binding could not be recorded"
		}
		return b.frameInstitutionalBind(jobID, result)
	}
	if sharedBy != "" && claim.Phase == "claimed" {
		// Telemetry only: the bind is already committed.
		if eventErr := b.jobs.S.AppendEvent(ctx, jobID, job.SignInSharedEvent,
			map[string]any{"evidence": sharedBy}); eventErr != nil {
			log.Printf("papio: recording a shared sign-in for %s: %v", jobID, eventErr)
		}
	}
	result.Outcome = "bound"
	result.ClaimID, result.BindingID = claim.ID, p.BindingID
	if authenticationClaimID != "" {
		result.AuthenticationClaimID = authenticationClaimID
		result.GateOccurrenceID = gateOccurrenceID
	}
	return b.frameInstitutionalBind(jobID, result)
}

func (b *Bridge) frameInstitutionalBind(jobID string, p protocol.InstitutionalBindResponsePayload) ([]json.RawMessage, error) {
	if p.Outcome != "bound" {
		logMaterializationRefusal(protocol.MsgInstitutionalBindResponse, jobID, p.Outcome, p.Detail)
	}
	frame, err := b.frame(protocol.MsgInstitutionalBindResponse, jobID, p)
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}
func (b *Bridge) institutionalRoute(ctx context.Context, jobID string, p *protocol.InstitutionalRouteRequestPayload) ([]json.RawMessage, error) {
	requestID := ""
	if p != nil {
		requestID = p.RequestID
	}
	result := protocol.InstitutionalRouteResponsePayload{RequestID: requestID}
	if p == nil {
		result.Outcome, result.Detail = "stale", "route request is missing"
		return b.frameInstitutionalRoute(jobID, result)
	}
	claim, err := b.jobs.GetMaterializationClaim(ctx, p.ClaimID)
	if err != nil || claim == nil {
		result.Outcome, result.Detail = "stale", "claim is not current"
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			result.Outcome, result.Detail = "error", "claim state is unavailable"
		}
		return b.frameInstitutionalRoute(jobID, result)
	}
	if claim.BindingID != p.BindingID || claim.BrowserHolderGeneration != b.arbitration.generation() ||
		claim.MaterializationKind != "browser_tab" ||
		(claim.Phase != "bound" && claim.Phase != "route_issued" && claim.Phase != "navigated") {
		result.Outcome, result.Detail = "stale", "claim is fenced to another holder"
		return b.frameInstitutionalRoute(jobID, result)
	}
	candidate, candidateErr := b.jobs.GetBrowserCandidate(ctx, claim.CandidateID)
	if candidateErr != nil {
		result.Outcome, result.Detail = "error", "candidate state is unavailable"
		return b.frameInstitutionalRoute(jobID, result)
	}
	if candidate == nil || candidate.JobID != jobID {
		result.Outcome, result.Detail = "stale", "candidate is not current"
		return b.frameInstitutionalRoute(jobID, result)
	}
	profile, profileErr := b.jobs.GetInstitutionProfile(ctx, candidate.InstitutionProfileID)
	if profileErr != nil {
		result.Outcome, result.Detail = "error", "institution profile state is unavailable"
		return b.frameInstitutionalRoute(jobID, result)
	}
	if profile == nil || profile.TombstonedAt != "" || profile.Revision != candidate.InstitutionProfileRevision {
		result.Outcome, result.Detail = "stale", "institution profile fence was lost"
		return b.frameInstitutionalRoute(jobID, result)
	}
	row, action, eligibleNow, eligibilityErr := b.currentMaterializationEligibility(ctx, candidate)
	if eligibilityErr != nil {
		result.Outcome, result.Detail = "error", "handoff state is unavailable"
		return b.frameInstitutionalRoute(jobID, result)
	}
	if !eligibleNow || row == nil || action == nil {
		result.Outcome, result.Detail = "not_eligible", "the handoff is no longer open"
		return b.frameInstitutionalRoute(jobID, result)
	}
	// Stage the selection for sign-in and host checks. Only a successful
	// first authorization may change the action, in the permit transaction.
	original := *action
	routeURL := b.issuedRoute.URL
	if claim.Phase == "bound" {
		target, available, err := b.selectRoute(ctx, *row, action, app.RouteStage)
		if err != nil {
			result.Outcome, result.Detail = "error", "handoff state is unavailable"
			return b.frameInstitutionalRoute(jobID, result)
		}
		if !available || target == "" {
			result.Outcome, result.Detail = "not_eligible", "no current institutional route is available"
			return b.frameInstitutionalRoute(jobID, result)
		}
		routeURL = target
	} else if b.issuedRoute.ClaimID != claim.ID || b.issuedRoute.InstitutionalRequestID != p.InstitutionalRequestID {
		result.Outcome, result.Detail = "stale", "the issued route is no longer available"
		return b.frameInstitutionalRoute(jobID, result)
	}
	var ok bool
	// Checked before the permit: a reply that fails validation ends the session
	// after the effect is already committed.
	if routeURL, ok = protocol.WireURL(routeURL); !ok {
		result.Outcome, result.Detail = "not_eligible", "the route URL cannot be sent to the browser"
		return b.frameInstitutionalRoute(jobID, result)
	}
	// The bind may have ridden a sign-in that was shared then. A sign-out, a
	// sign-in page or expiry since withdraws it, and navigating now would put a
	// second sign-in page in front of the user. Only a first issuance is
	// checked: a replay repeats a navigation already permitted.
	if claim.Phase == "bound" {
		held, err := b.signInHeldAtRoute(ctx, claim, profile, *action)
		if err != nil {
			result.Outcome, result.Detail = "error", "authentication entry lease is unavailable"
			return b.frameInstitutionalRoute(jobID, result)
		}
		if held {
			// The extension closes the scaffold on not_eligible, so give the
			// candidate back for the scheduler to offer once the institution
			// is free.
			if err := b.jobs.ReleaseUnroutedMaterializationClaim(ctx, claim.ID, candidate.ID); err != nil {
				log.Printf("papio: releasing the unrouted claim of %s: %v", jobID, err)
				result.Outcome, result.Detail = "busy", signInElsewhereDetail
				return b.frameInstitutionalRoute(jobID, result)
			}
			b.clearMaterializationOffer(jobID)
			b.materializationScheduleVersion++
			result.Outcome, result.Detail = "not_eligible", signInElsewhereDetail
			return b.frameInstitutionalRoute(jobID, result)
		}
	}
	leaseUntil := b.now().Add(b.actionExpiry())
	if claim.LeaseUntil != "" {
		parsed, parseErr := time.Parse(time.RFC3339Nano, claim.LeaseUntil)
		if parseErr != nil {
			result.Outcome, result.Detail = "error", "claim lease is invalid"
			return b.frameInstitutionalRoute(jobID, result)
		}
		leaseUntil = parsed
	}
	if !b.effectPermitAvailable() {
		result.Outcome, result.Detail = "feature_disabled", "durable effect permits are unavailable"
		return b.frameInstitutionalRoute(jobID, result)
	}
	// candidate.SafetyDomainID is a keyed MAC for the permit fence, never a
	// public domain a signed document can name. Check the public
	// `institution:<host>` domain (the same one automatic offers use) and the
	// resolved route host, so a suspended domain or a suspended adapter's host
	// cannot obtain a navigation permit through an already bound claim.
	if reason := b.controlSuppression(actionSafetyDomain(b.cfg, *row, *action), "", []string{resolverHost(routeURL)}); reason != "" {
		result.Outcome, result.Detail = "not_eligible", controlRefusalDetail(reason)
		return b.frameInstitutionalRoute(jobID, result)
	}
	permit, acquireOutcome, acquireErr := b.jobs.AcquireInstitutionalEffectPermit(ctx, job.InstitutionalEffectPermitAcquireInput{
		Handoff: &original, RouteDetail: action.Detail,
		JobID: jobID, ClaimID: claim.ID, BindingID: p.BindingID,
		SafetyDomainID:          candidate.SafetyDomainID,
		InstitutionalRequestID:  p.InstitutionalRequestID,
		JobAttemptRevision:      candidate.JobAttemptRevision,
		BrowserHolderGeneration: b.arbitration.generation(),
		ExpectedEffectOrdinal:   p.ExpectedEffectOrdinal,
		LeaseUntil:              leaseUntil,
		Authorization: job.EffectPermitEvent{Kind: "browser.institutional_effect_authorized", Detail: map[string]any{
			"claim_id": claim.ID, "binding_id": p.BindingID,
			"institutional_request_id": p.InstitutionalRequestID,
			"expected_effect_ordinal":  p.ExpectedEffectOrdinal,
			"safety_domain":            candidate.SafetyDomainID,
		}},
	})
	if acquireErr != nil {
		switch {
		case errors.Is(acquireErr, job.ErrEffectPermitBusy):
			result.Outcome, result.Detail = "busy", "the effect lane is occupied"
		case errors.Is(acquireErr, job.ErrEffectPermitStale):
			result.Outcome, result.Detail = "stale", "the effect authorization fence was lost"
		default:
			result.Outcome, result.Detail = "error", "effect authorization is unavailable"
		}
		return b.frameInstitutionalRoute(jobID, result)
	}
	if permit == nil || permit.EffectOrdinal == nil {
		result.Outcome, result.Detail = "error", "effect authorization is incomplete"
		return b.frameInstitutionalRoute(jobID, result)
	}
	if acquireOutcome == job.EffectPermitDuplicate && permit.Status != job.EffectPermitHeld {
		result.Outcome, result.Detail = "stale", "the institutional effect was already resolved"
		return b.frameInstitutionalRoute(jobID, result)
	}
	issuedClaim, claimErr := b.jobs.GetMaterializationClaim(ctx, claim.ID)
	if claimErr != nil || issuedClaim == nil || issuedClaim.RouteIssuanceOrdinal < 1 ||
		issuedClaim.BindingID != p.BindingID || issuedClaim.EffectOrdinal != *permit.EffectOrdinal {
		result.Outcome, result.Detail = "error", "atomic route authorization is incomplete"
		return b.frameInstitutionalRoute(jobID, result)
	}
	ordinal := issuedClaim.RouteIssuanceOrdinal
	result.Outcome, result.RouteIssuanceOrdinal, result.EffectOrdinal, result.URL =
		"issued", ordinal, *permit.EffectOrdinal, routeURL
	result.ClaimID, result.BindingID = claim.ID, p.BindingID
	result.InstitutionalRequestID = p.InstitutionalRequestID
	// The lookup can expire between candidate and authorization. Only
	// peers advertising the route field can parse the revised sign-in state.
	if holder := b.arbitration.holderSession(); holder != nil && slices.Contains(holder.Features, protocol.InstitutionalRouteAuthFeature) {
		if acquireOutcome == job.EffectPermitDuplicate {
			result.RequiresAuth = b.issuedRoute.RequiresAuth
		} else {
			required := handoffNeedsSignIn(*action)
			result.RequiresAuth = &required
		}
	}
	b.issuedRoute = result
	return b.frameInstitutionalRoute(jobID, result)
}

// signInElsewhereDetail is the refusal the extension reads as "wait for the
// institution", on a bind and on a route.
const signInElsewhereDetail = "another sign-in for this institution is in progress"

// signInHeldAtRoute asks the bind's question again when the route is issued:
// does this paper's navigation still have the institution's sign-in, shared or
// its own? A paper that bound behind a shared sign-in since withdrawn takes the
// free entry here, so one paper meets the sign-in page and the rest wait.
func (b *Bridge) signInHeldAtRoute(ctx context.Context, claim *job.MaterializationClaim, profile *job.InstitutionProfile, action job.HumanAction) (bool, error) {
	jobID := action.JobID
	if _, openAccess := app.OABrowserHandoffURL(action.Detail); openAccess || !handoffNeedsSignIn(action) ||
		profile.AuthenticationClaimID == "" || b.sharedSignInEvidence(ctx, profile) != "" {
		return false, nil
	}
	lease, found, err := b.jobs.GetAuthenticationEntryLease(ctx, profile.AuthenticationClaimID)
	if err != nil {
		return false, err
	}
	if found && lease.State != job.AuthenticationEntryLeaseExpired &&
		(lease.OwnerID == jobID || lease.HumanOwnerID == jobID) {
		return false, nil
	}
	if _, err := b.jobs.ReserveAuthenticationEntryLease(ctx, job.AuthenticationEntryLeaseInput{
		AuthenticationClaimID: profile.AuthenticationClaimID,
		LeaseID: evidenceObservationID("authentication_claim_lease", profile.AuthenticationClaimID, jobID,
			strconv.FormatInt(b.arbitration.generation(), 10)),
		OwnerID: jobID, BrowserHolderGeneration: b.arbitration.generation(), LeaseUntil: b.now().Add(b.actionExpiry()),
		Supersede: b.explicitlyOpened(ctx, jobID),
	}); err != nil {
		if errors.Is(err, job.ErrAuthenticationEntryLeaseBusy) {
			return true, nil
		}
		return false, err
	}
	return false, b.jobs.SetAuthenticationEntryLeaseOwnerBinding(ctx, profile.AuthenticationClaimID, jobID,
		b.arbitration.generation(), claim.BindingID, claim.TabID)
}

func (b *Bridge) frameInstitutionalRoute(jobID string, p protocol.InstitutionalRouteResponsePayload) ([]json.RawMessage, error) {
	if p.Outcome != "issued" {
		logMaterializationRefusal(protocol.MsgInstitutionalRouteResponse, jobID, p.Outcome, p.Detail)
	}
	frame, err := b.frame(protocol.MsgInstitutionalRouteResponse, jobID, p)
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

func (b *Bridge) institutionalNavigated(ctx context.Context, jobID string, p *protocol.InstitutionalNavigatedRequestPayload) ([]json.RawMessage, error) {
	return b.institutionalNavigatedForSession(ctx, jobID, p, true)
}

func (b *Bridge) institutionalNavigatedForSession(ctx context.Context, jobID string, p *protocol.InstitutionalNavigatedRequestPayload, currentHolder bool) ([]json.RawMessage, error) {
	requestID := ""
	result := protocol.InstitutionalNavigatedResponsePayload{}
	if p != nil {
		requestID = p.RequestID
	}
	result.RequestID = requestID
	if p != nil && !p.NotDispatched && p.EffectOrdinal == 0 && p.InstitutionalRequestID == "" &&
		p.ClaimID != "" && p.BindingID != "" && p.RouteIssuanceOrdinal >= 1 && p.TabID >= 0 {
		legacyErr := b.jobs.SettleLegacyInstitutionalNavigation(ctx, jobID, p.ClaimID, p.BindingID, p.RouteIssuanceOrdinal)
		switch {
		case legacyErr == nil:
			result.Outcome, result.Detail = "stale", "navigation was settled as historical cleanup"
		case errors.Is(legacyErr, job.ErrEffectPermitStale):
			result.Outcome, result.Detail = "stale", "institutional effect does not match an occupying permit"
		default:
			result.Outcome, result.Detail = "error", "legacy institutional effect could not be recorded"
		}
		return b.frameInstitutionalNavigated(jobID, result)
	}
	if p == nil || p.ClaimID == "" || p.BindingID == "" ||
		p.InstitutionalRequestID == "" || p.EffectOrdinal < 1 ||
		p.RouteIssuanceOrdinal < 1 || p.TabID < 0 {
		result.Outcome, result.Detail = "stale", "navigation request is missing"
		return b.frameInstitutionalNavigated(jobID, result)
	}

	// The exact request identity is the settlement fence. Do not pre-read the
	// claim and reject here: the claim may have been superseded after the
	// browser navigation, but the historical permit still owns the cleanup
	// result. Current claim acknowledgement is performed by the permit
	// transaction only when all current fences still match.
	identity := job.EffectPermitIdentity{
		JobID: jobID, Kind: job.EffectKindInstitutional,
		ClaimID: p.ClaimID, BindingID: p.BindingID,
		EffectOrdinal: p.EffectOrdinal, InstitutionalRequestID: p.InstitutionalRequestID,
	}
	if p.NotDispatched {
		// Only the current holder can prove non-dispatch. The store may
		// settle a historical permit without restoring its binding.
		generation := b.arbitration.generation()
		if !currentHolder {
			result.Outcome, result.Detail = "stale", "only the current holder can return an unused route"
			return b.frameInstitutionalNavigated(jobID, result)
		}
		if !b.institutionalMaterializationAvailable() || b.arbitration.holderSession().Outdated ||
			b.unusedRouteGeneration == 0 || b.unusedRouteGeneration != generation {
			result.Outcome, result.Detail = "feature_disabled", "unused institutional routes are unavailable for this session"
			return b.frameInstitutionalNavigated(jobID, result)
		}
		err := b.jobs.ReturnUnusedInstitutionalRoute(ctx, identity, generation, p.RouteIssuanceOrdinal, p.TabID)
		switch {
		case err == nil:
			result.Outcome, result.ClaimID, result.BindingID = "unused", p.ClaimID, p.BindingID
			// A replay for the previous ordinal must not erase a newer route.
			if b.issuedRoute.ClaimID == p.ClaimID && b.issuedRoute.InstitutionalRequestID == p.InstitutionalRequestID {
				b.issuedRoute = protocol.InstitutionalRouteResponsePayload{}
			}
		case errors.Is(err, job.ErrEffectPermitStale):
			result.Outcome, result.Detail = "stale", "unused route is not current"
		default:
			result.Outcome, result.Detail = "error", "unused institutional route could not be returned"
		}
		return b.frameInstitutionalNavigated(jobID, result)
	}
	permit, lookupErr := b.jobs.GetEffectPermitByIdentity(ctx, identity)
	if lookupErr != nil {
		result.Outcome, result.Detail = "error", "institutional effect state is unavailable"
		return b.frameInstitutionalNavigated(jobID, result)
	}
	if permit == nil {
		// Historical pre-permit navigation is cleanup-only.  The exact
		// blocker tuple is the sole durable mutation; do not acknowledge or
		// otherwise touch the current claim/job generation.
		legacyErr := b.jobs.SettleLegacyEffectBlocker(ctx, job.LegacyEffectBlockerInput{
			Kind:          job.EffectKindInstitutional,
			JobID:         jobID,
			ClaimID:       p.ClaimID,
			BindingID:     p.BindingID,
			EffectOrdinal: p.EffectOrdinal,
		})
		switch {
		case legacyErr == nil:
			result.Outcome, result.Detail = "stale", "navigation was settled as historical cleanup"
		case errors.Is(legacyErr, job.ErrEffectPermitStale):
			result.Outcome, result.Detail = "stale", "institutional effect does not match an occupying permit"
		default:
			result.Outcome, result.Detail = "error", "legacy institutional effect could not be recorded"
		}
		return b.frameInstitutionalNavigated(jobID, result)
	}
	currentHolderGeneration := b.arbitration.generation()
	if !currentHolder {
		// A negotiated non-holder may settle its exact historical navigation,
		// but it can never pass the current-holder projection fence.
		currentHolderGeneration = -1
	}
	permit, _, settleErr := b.jobs.SettleEffectPermit(ctx, job.EffectPermitSettleInput{
		Identity: identity,
		RequiredEvents: []job.EffectPermitEvent{{Kind: "browser.institutional_effect_result", Detail: map[string]any{
			"claim_id": p.ClaimID, "binding_id": p.BindingID,
			"effect_ordinal": p.EffectOrdinal, "institutional_request_id": p.InstitutionalRequestID,
			"route_issuance_ordinal": p.RouteIssuanceOrdinal, "tab_id": p.TabID,
			"outcome": "acknowledged",
		}}},
		CurrentBrowserHolderGeneration: currentHolderGeneration,
		Navigation: &job.EffectPermitNavigationFence{
			ClaimID: p.ClaimID, BindingID: p.BindingID,
			RouteIssuanceOrdinal: p.RouteIssuanceOrdinal, TabID: p.TabID,
		},
	})
	if settleErr != nil {
		result.Outcome, result.Detail = "stale", "institutional effect does not match an occupying permit"
		if !errors.Is(settleErr, job.ErrEffectPermitStale) {
			result.Outcome, result.Detail = "error", "institutional effect settlement is unavailable"
		}
		return b.frameInstitutionalNavigated(jobID, result)
	}
	if permit != nil && permit.OperatorOverridden {
		result.Outcome, result.Detail = "overridden", "operator resolved the institutional effect"
		return b.frameInstitutionalNavigated(jobID, result)
	}
	if permit == nil || !permit.CurrentAtSettlement {
		result.Outcome, result.Detail = "stale", "navigation was settled as historical cleanup"
		return b.frameInstitutionalNavigated(jobID, result)
	}
	result.Outcome, result.Detail = "acknowledged", ""
	result.ClaimID, result.BindingID = p.ClaimID, p.BindingID
	return b.frameInstitutionalNavigated(jobID, result)
}

func (b *Bridge) frameInstitutionalNavigated(jobID string, p protocol.InstitutionalNavigatedResponsePayload) ([]json.RawMessage, error) {
	if p.Outcome != "acknowledged" && p.Outcome != "unused" {
		logMaterializationRefusal(protocol.MsgInstitutionalNavigatedResponse, jobID, p.Outcome, p.Detail)
	}
	frame, err := b.frame(protocol.MsgInstitutionalNavigatedResponse, jobID, p)
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

func (b *Bridge) institutionalReconcile(ctx context.Context, p *protocol.InstitutionalReconcileRequestPayload) ([]json.RawMessage, error) {
	requestID := ""
	if p != nil {
		requestID = p.RequestID
	}
	result := protocol.InstitutionalReconcileResponsePayload{RequestID: requestID, Outcome: "reconciled"}
	fail := func(detail string) {
		result.Outcome = "error"
		result.Detail = detail
		result.Claims = nil
	}
	if p == nil {
		fail("reconcile request is missing")
	} else {
		for _, binding := range p.Bindings {
			if binding.BindingID == "" || binding.TabID < 0 {
				continue
			}
			claim, err := b.jobs.MaterializationClaimByBindingID(ctx, binding.BindingID)
			if err != nil {
				fail("reconcile claim state is unavailable")
				break
			}
			if claim == nil {
				continue
			}
			// A parked claim waits for the operator on this very tab
			// (job.ParkMaterializationBindingForHuman). It no longer occupies
			// the institution, but its surface is still papio's: omitting it
			// here makes the extension close the tab the operator must use.
			parked := claim.Phase == "parked"
			if (!parked && !liveMaterializationClaim(claim, b.now())) ||
				claim.BrowserHolderGeneration != b.arbitration.generation() || claim.MaterializationKind != "browser_tab" {
				continue
			}
			candidate, err := b.jobs.GetBrowserCandidate(ctx, claim.CandidateID)
			if err != nil {
				fail("reconcile candidate state is unavailable")
				break
			}
			if candidate == nil {
				continue
			}
			_, _, eligibleNow, eligibilityErr := b.currentMaterializationEligibility(ctx, candidate)
			if eligibilityErr != nil {
				fail("reconcile handoff state is unavailable")
				break
			}
			if !eligibleNow {
				continue
			}
			// The reported tab must be the one the claim is durably bound to.
			// Echoing the extension's number back would let a reconcile assert
			// any tab as this materialization's tab, which is the one fact the
			// daemon is supposed to be the authority on.
			//
			// A claim is inserted with tab_id 0 in phase "claimed" and only
			// gains a real tab when BindMaterialization lands, while the
			// extension opens the scaffold tab BEFORE it sends the bind. So
			// "claimed with a live tab the daemon has not recorded" is the
			// normal transient state, and it is exactly what reconcile exists
			// to recover after a worker death. Rejecting it would omit the
			// claim, and the extension treats an omitted binding as dead: it
			// closes the tab and clears the workflow while the durable claim
			// stays live to its lease, blocking the candidate. Confirm such a
			// claim without asserting a tab, and enforce the match only once
			// the daemon actually has one.
			// Phase, not the tab value, says whether a tab is bound: tab 0 is
			// a legitimate bound tab here, so it cannot double as "unbound".
			var tabID *int64
			if claim.Phase != "claimed" {
				if claim.TabID != binding.TabID {
					continue
				}
				bound := claim.TabID
				tabID = &bound
			}
			// The wire has no parked phase, and both parsers reject unknown
			// values. "bound" is the honest projection: the tab is bound and
			// papio has no route or effect in flight on it.
			phase := claim.Phase
			if parked {
				phase = "bound"
			}
			result.Claims = append(result.Claims, protocol.InstitutionalReconcileClaim{
				ClaimID: claim.ID, BindingID: claim.BindingID, CandidateID: claim.CandidateID,
				Phase: phase, TabID: tabID,
			})

		}
	}
	// The handshake is also how entries a holder fence left waiting on their
	// sign-in tab learn whether that tab still exists. A listed binding is an
	// open tab and keeps its entry until its owner_closed; an omitted one is
	// gone and frees its entry, but only when this request is the browser's
	// whole list: the extension pages more than 32 bindings, and an omission
	// from one page of a longer list proves nothing.
	if p != nil && result.Outcome == "reconciled" {
		const reconcilePage = 32
		generation := b.arbitration.generation()
		if len(p.Bindings) >= reconcilePage {
			b.reconcilePagedGeneration = generation
		}
		reported := make([]string, 0, len(p.Bindings))
		for _, binding := range p.Bindings {
			reported = append(reported, binding.BindingID)
		}
		complete := len(p.Bindings) < reconcilePage && b.reconcilePagedGeneration != generation
		if _, err := b.jobs.SettleFencedEntrySurfaces(ctx, reported, complete, time.Now().UTC()); err != nil {
			log.Printf("papio: settling holder-fenced sign-in entries after reconcile: %v", err)
		}
	}
	frame, err := b.frame(protocol.MsgInstitutionalReconcileResponse, "", result)
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

// surfaceClose answers surface_close_request (surface_close_v1,
// dev/active/claim-observation-protocol.md §2.3). Generic, not job-scoped:
// a scaffold being closed may have no live job. A binding_id with no
// materialization_claims row at all is never daemon-closable — that covers
// both an unknown binding and an extension-minted pre-cutover scaffold,
// which the plan's narrowed migration promise deliberately leaves to a
// bounded operator review rather than daemon inference.
func (b *Bridge) surfaceClose(ctx context.Context, p *protocol.SurfaceCloseRequestPayload) ([]json.RawMessage, error) {
	requestID := ""
	bindingID := ""
	disposition := ""
	if p != nil {
		requestID = p.RequestID
		bindingID = p.BindingID
		disposition = p.Disposition
	}
	// The phase the refusal was measured against. Set once the claim is read,
	// because "disposition does not match the binding's current phase" is
	// unreadable without both halves: fifteen refused closes were logged that
	// way and none of them named which disposition lost, or to what.
	phase := ""
	result := protocol.SurfaceCloseResponsePayload{RequestID: requestID}
	frame := func() ([]json.RawMessage, error) {
		// A close papio declines is the one event in this subsystem with no
		// other trace: the extension asks once, retains the surface on any
		// answer but "authorized", and says nothing. So a blanket refusal of
		// every ordinary handoff tab went unnoticed for months while tabs piled
		// up in the operator's browser. Log every non-authorization with its
		// reason - opaque binding id only, no URL, no title.
		if result.Outcome != "authorized" {
			log.Printf("papio: surface close %s for binding %s: disposition %q, claim phase %q: %s",
				result.Outcome, bindingID, disposition, phase, result.Detail)
		}
		f, err := b.frame(protocol.MsgSurfaceCloseResponse, "", result)
		if err != nil {
			return nil, err
		}
		return []json.RawMessage{f}, nil
	}
	if p == nil {
		result.Outcome, result.Detail = "error", "surface close request is missing"
		return frame()
	}
	claim, err := b.jobs.MaterializationClaimByBindingID(ctx, p.BindingID)
	if err != nil {
		result.Outcome, result.Detail = "error", "binding state is unavailable"
		return frame()
	}
	if claim == nil {
		// No live claim means no candidate, no route, and no effect permit can
		// exist for this binding - every one of those is claim-scoped - so the
		// daemon has no stake in the surface and nothing to withhold. Answering
		// "not_eligible" here read as a refusal the extension had to obey, and
		// it was returned for EVERY ordinary URL-bearing handoff tab, which by
		// construction never has a candidate. The extension's own close intent
		// at the handoff-drive timeout was therefore refused every time, and a
		// dead surface accumulated for every paper that ever reached an
		// authentication wall. Ordinary handoff closure is browser-local
		// (AGENTS.md); say so, and let the browser's own guards decide.
		result.Outcome, result.Detail = "unclaimed", "binding has no live materialization claim"
		return frame()
	}
	phase = claim.Phase
	if p.BrowserHolderGeneration != b.arbitration.generation() {
		result.Outcome, result.Detail = "stale", "browser holder generation is not current"
		return frame()
	}
	eligible := false
	switch p.Disposition {
	case "materialization_settled":
		eligible = claim.Phase == "settled"
	case "claim_abandoned":
		eligible = claim.Phase == "abandoned"
	case "handoff_parked":
		// The browser is asserting a fact only it can know: it has parked this
		// handoff and is driving nothing through the surface. papio's own stake
		// in a surface is an in-flight provider effect and a live sign-in
		// lease on this binding (checked below) - so those are the only
		// vetoes here; the permit alone is the veto for scaffold_idle. The job
		// keeps its open handoff action either way: the
		// paper is still waiting for the operator, it just no longer holds a
		// browser tab hostage while it waits. `papio actions open` and the
		// inbox mint a fresh surface the moment the operator wants one.
		//
		// Measured live 2026-08-21: four surfaces refused on every reconcile
		// pass as "the binding still has an active browser handoff", which is
		// true and was never a reason to keep a tab the operator had not
		// touched in days.
		permit, permitErr := b.jobs.LiveEffectPermit(ctx)
		if permitErr != nil {
			result.Outcome, result.Detail = "error", "effect permit state is unavailable"
			return frame()
		}
		eligible = permit == nil || permit.ClaimID != claim.ID
		if !eligible {
			result.Detail = "the binding's provider effect is still in flight"
			break
		}
		// A sign-in the operator is working through is not parked, whatever
		// the browser believes. The entry lease is the daemon's own record of
		// that: reserved or human, naming this binding, inside its human-paced
		// renewal window (a bound sign-in is extended by §4.5 renewals on
		// login_started/mfa/challenge). An extension timer that fired three
		// minutes after the tab opened closed a tab mid-sign-in this way
		// (measured 2026-10-14), so the claim is refused here and an old
		// extension cannot do it either. The phase set is every phase in
		// which a bound surface can be on the sign-in route; `parked` is the
		// daemon's own release of the slot and `claimed` has no binding yet.
		switch claim.Phase {
		case "bound", "route_issued", "navigated":
			_, live, leaseErr := b.jobs.LiveAuthenticationEntryLeaseForBinding(ctx, claim.BindingID)
			if leaseErr != nil {
				result.Outcome, result.Detail = "error", "authentication entry state is unavailable"
				return frame()
			}
			if live {
				eligible = false
				result.Detail = "a sign-in is in progress on this surface"
			}
		}
	case "scaffold_idle":
		if claim.Phase == "claimed" || claim.Phase == "bound" {
			permit, permitErr := b.jobs.LiveEffectPermit(ctx)
			if permitErr != nil {
				result.Outcome, result.Detail = "error", "effect permit state is unavailable"
				return frame()
			}
			eligible = permit == nil || permit.ClaimID != claim.ID
		}
	case "surface_superseded":
		// The browser names a tab, and papio compares it to the tab it believes
		// drives this claim. A different tab is provably not the drive, in any
		// phase, so retiring it cannot interrupt anything papio has a stake in
		// - which is why no permit check follows on that branch.
		//
		// This exists because a duplicate could previously only be retired by
		// asserting scaffold_idle, a binding-wide claim that a navigated claim
		// structurally fails. The operator's browser accumulated three tabs on
		// one paper that way (measured live 2026-08-22).
		//
		// The named surface being this binding's OWN driven tab used to be
		// refused outright, on the reasoning that the two sides disagreed about
		// which surface is live. That reasoning holds only while this claim is
		// still the newest one for the paper. It usually is not: a re-drive
		// mints a NEW claim for the same paper and simply leaves the previous
		// one behind, and a lapsed lease is swept only at the next holder
		// promotion - so the superseded claim sits in `navigated` for the rest
		// of the browser session while its tab sits on the operator's screen.
		// Measured live 2026-08-26: six claims, six tabs, one paper, every
		// close refused.
		//
		// The authority is a strictly NEWER non-terminal sibling claim on the
		// same job attempt, never LiveMaterializationClaimForJob: that helper
		// orders by opaque claim id and returns one row, so with two claims
		// coexisting it names an arbitrary one and would have authorized
		// retiring the live drive's own surface about half the time (caught by
		// `-race` before this shipped). An unsettled effect for THIS claim
		// still vetoes closure.
		switch {
		case p.SurfaceTabID == nil:
			result.Detail = "surface_superseded requires the superseded tab"
		case *p.SurfaceTabID != claim.TabID:
			eligible = true
		default:
			// A claim that has settled or been abandoned drives nothing any
			// more, so its own tab is superseded whatever else exists: a
			// redrive abandons the previous claim and, on the handoff path,
			// drives the paper through a tab no claim names. Refusing here
			// kept one tab per redrive on the operator's screen (measured
			// live 2026-09-23: two to four tabs on single papers).
			superseded := claim.Phase == "settled" || claim.Phase == "abandoned"
			var supErr error
			if !superseded {
				superseded, supErr = b.jobs.SupersededMaterializationClaim(ctx, claim.ID)
			}
			if supErr != nil {
				result.Outcome, result.Detail = "error", "binding claim state is unavailable"
				return frame()
			}
			if !superseded {
				result.Detail = "the named surface is the binding's driven tab"
				break
			}
			permit, permitErr := b.jobs.LiveEffectPermit(ctx)
			if permitErr != nil {
				result.Outcome, result.Detail = "error", "effect permit state is unavailable"
				return frame()
			}
			eligible = permit == nil || permit.ClaimID != claim.ID
			if !eligible {
				result.Detail = "the binding's provider effect is not settled"
			}
		}
	case "job_inactive":
		// A navigated surface is not closable merely because it looks old.
		// The daemon must prove the browser handoff itself is no longer live:
		// terminal job, a binding whose own claim has settled or been
		// abandoned (a redrive abandons the old one while the paper waits on
		// a fresh handoff), or no open openurl_handoff action after the same
		// direct lookup poll() uses before emitting cancel. The binding
		// remains the resource identity, and an unsettled effect for this
		// exact claim still vetoes closure.
		candidate, candidateErr := b.jobs.GetBrowserCandidate(ctx, claim.CandidateID)
		if candidateErr != nil || candidate == nil {
			result.Outcome, result.Detail = "error", "binding candidate state is unavailable"
			return frame()
		}
		row, jobErr := b.jobs.Get(ctx, candidate.JobID)
		if jobErr != nil || row == nil {
			result.Outcome, result.Detail = "error", "binding job state is unavailable"
			return frame()
		}
		inactive := job.Terminal(row.State) || claim.Phase == "settled" || claim.Phase == "abandoned"
		if !inactive {
			_, actionErr := b.openHandoffForJob(ctx, row.ID)
			switch {
			case errors.Is(actionErr, sql.ErrNoRows):
				inactive = true
			case actionErr != nil:
				result.Outcome, result.Detail = "error", "browser handoff state is unavailable"
				return frame()
			}
		}
		if inactive {
			permit, permitErr := b.jobs.LiveEffectPermit(ctx)
			if permitErr != nil {
				result.Outcome, result.Detail = "error", "effect permit state is unavailable"
				return frame()
			}
			eligible = permit == nil || permit.ClaimID != claim.ID
			if !eligible {
				result.Detail = "the binding's provider effect is not settled"
			}
		} else {
			result.Detail = "the binding still has an active browser handoff"
		}
	}
	if !eligible {
		result.Outcome = "not_eligible"
		if result.Detail == "" {
			result.Detail = "disposition does not match the binding's current phase"
		}
		return frame()
	}
	id, nonce, issueErr := b.jobs.IssueCloseAuthorization(ctx, p.BindingID, p.BrowserHolderGeneration, p.Disposition, b.now())
	if issueErr != nil {
		if errors.Is(issueErr, job.ErrCloseAuthorizationConflict) {
			result.Outcome, result.Detail = "busy", "a live close authorization already exists for this binding"
		} else {
			result.Outcome, result.Detail = "error", "close authorization could not be recorded"
		}
		return frame()
	}
	generation := p.BrowserHolderGeneration
	result.Outcome, result.CloseAuthorizationID, result.Nonce, result.BrowserHolderGeneration =
		"authorized", id, nonce, &generation
	return frame()
}

// institutionalAuthenticationClaimDisabled answers the two claim-observation
// message types when the negotiating session has not advertised
// institutional_authentication_claim_v1. claim_observation_ack's closed
// outcome vocabulary (§2.2) has no "feature_disabled" member, so an
// unnegotiated observation is acked "rejected" instead — an ordinary,
// expected failure per this file's structured-outcome rule, never a raw
// error or a disconnect.
func (b *Bridge) institutionalAuthenticationClaimDisabled(msg *protocol.BrowserMessage) ([]json.RawMessage, error) {
	detail := "institutional authentication claim is not negotiated by the current holder"
	switch msg.Type {
	case protocol.MsgAuthenticationClaimRequest:
		p := msg.Payload.(*protocol.AuthenticationClaimRequestPayload)
		frame, err := b.frame(protocol.MsgAuthenticationClaimResponse, msg.JobID, protocol.AuthenticationClaimResponsePayload{
			RequestID: p.RequestID, Outcome: "feature_disabled", Detail: detail,
		})
		if err != nil {
			return nil, err
		}
		return []json.RawMessage{frame}, nil
	case protocol.MsgClaimObservation:
		p := msg.Payload.(*protocol.ClaimObservationPayload)
		frame, err := b.frame(protocol.MsgClaimObservationAck, msg.JobID, protocol.ClaimObservationAckPayload{
			RequestID: p.RequestID, Outcome: "rejected", Detail: detail,
			GateOccurrenceID: p.GateOccurrenceID, BrowserHolderGeneration: b.arbitration.generation(),
		})
		if err != nil {
			return nil, err
		}
		return []json.RawMessage{frame}, nil
	}
	return nil, nil
}

// authenticationClaimCurrentGateOccurrence reads the current human_gate.login
// occurrence scoped to one authentication claim, whatever its status
// (open or resolved) — the read-only half claim_observation's ack needs to
// always echo "the daemon's current occurrence id" (§2.2).
func (b *Bridge) authenticationClaimCurrentGateOccurrence(ctx context.Context, claimID string) (job.HumanGateObservation, bool, error) {
	rows, err := b.jobs.CurrentHumanGateObservations(ctx, string(job.HumanGateScopeAuthenticationClaim), claimID)
	if err != nil {
		return job.HumanGateObservation{}, false, err
	}
	for _, row := range rows {
		if row.GateType == job.HumanGateLogin {
			return row, true, nil
		}
	}
	return job.HumanGateObservation{}, false, nil
}

// ensureAuthenticationClaimGateOccurrence returns the id of the currently
// OPEN human_gate.login occurrence for claimID, minting one via the same
// occurrence-minting machinery institutional handlers already use
// (upsertProfileGate) whenever none is open — either because none exists
// yet (first grant) or because a prior cycle resolved it (a fresh grant
// reopens with a new occurrence id: "the gate id carries the frame's
// msg_id" rollover rule, ADR-0022 "Human gates are keyed to the
// occurrence"). Only the arbitration reducer (authenticationClaim) calls
// this; the observation reducer only ever reads the current occurrence.
func (b *Bridge) ensureAuthenticationClaimGateOccurrence(ctx context.Context, profile *job.InstitutionProfile, claimID, jobID, requestID string, shared bool) (string, error) {
	if row, ok, err := b.authenticationClaimCurrentGateOccurrence(ctx, claimID); err != nil {
		return "", err
	} else if ok && row.Status == job.HumanGateOpen {
		return row.ID, nil
	}
	observationKey := evidenceObservationID("authentication_claim_grant", requestID, claimID)
	detail := `{"source":"authentication_claim_request"}`
	if shared {
		// The binding needs an occurrence for observation fencing, but
		// this grant did not reserve a sign-in or observe a login wall.
		detail = job.SharedLoginGateDetail
	}
	if err := b.upsertProfileGate(ctx, observationKey, profile.ConfiguredName, jobID, job.HumanGateLogin, job.HumanGateOpen, detail); err != nil {
		return "", err
	}
	row, ok, err := b.authenticationClaimCurrentGateOccurrence(ctx, claimID)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errors.New("authentication claim gate occurrence could not be established")
	}
	return row.ID, nil
}

func (b *Bridge) authenticationClaimResponse(jobID string, p protocol.AuthenticationClaimResponsePayload) ([]json.RawMessage, error) {
	if p.Outcome != "open_new" && p.Outcome != "navigate_existing" {
		logMaterializationRefusal(protocol.MsgAuthenticationClaimResponse, jobID, p.Outcome, p.Detail)
	}
	frame, err := b.frame(protocol.MsgAuthenticationClaimResponse, jobID, p)
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

// authenticationClaim answers authentication_claim_request: the §2.1.1
// arbitration reducer. authentication_claim_id is always resolved here from
// candidate_id (Decision 2), never accepted from the wire. The lease id is
// deterministic per (claim, owning job, holder generation) — mirroring the
// legacy reserveAuthenticationEntry's derivation — so a genuine retry from
// the same owner replays into the same reservation instead of racing a
// fresh one.
func (b *Bridge) authenticationClaim(ctx context.Context, jobID string, p *protocol.AuthenticationClaimRequestPayload) ([]json.RawMessage, error) {
	requestID := ""
	if p != nil {
		requestID = p.RequestID
	}
	response := func(outcome, detail string) ([]json.RawMessage, error) {
		return b.authenticationClaimResponse(jobID, protocol.AuthenticationClaimResponsePayload{
			RequestID: requestID, Outcome: outcome, Detail: detail,
		})
	}
	if p == nil {
		return response("error", "authentication claim request is missing")
	}
	candidate, err := b.jobs.GetBrowserCandidate(ctx, p.CandidateID)
	if err != nil || candidate == nil || candidate.JobID != jobID {
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return response("error", "candidate state is unavailable")
		}
		return response("not_eligible", "candidate is not current")
	}
	if candidate.Status != "eligible" && candidate.Status != "claimed" && candidate.Status != "materializing" {
		return response("not_eligible", "candidate is no longer eligible")
	}
	// A delayed retry of an old offer must not take a new attempt's turn.
	if _, _, current, err := b.currentMaterializationEligibility(ctx, candidate); err != nil {
		return response("error", "handoff state is unavailable")
	} else if !current {
		return response("not_eligible", "candidate is not current")
	}
	profile, err := b.jobs.GetInstitutionProfile(ctx, candidate.InstitutionProfileID)
	if err != nil {
		return response("error", "institution profile state is unavailable")
	}
	if profile == nil || profile.TombstonedAt != "" || profile.Revision != candidate.InstitutionProfileRevision || profile.AuthenticationClaimID == "" {
		return response("not_eligible", "institution profile authority was lost")
	}
	claimID := profile.AuthenticationClaimID
	generation := b.arbitration.generation()
	if b.sharedSignInEvidence(ctx, profile) != "" {
		// The paper opens on its own surface and takes no slot: nobody is
		// waiting at a sign-in page to focus instead.
		occurrenceID, occErr := b.ensureAuthenticationClaimGateOccurrence(ctx, profile, claimID, jobID, requestID, true)
		if occErr != nil {
			return response("error", "gate occurrence state is unavailable")
		}
		return b.authenticationClaimResponse(jobID, protocol.AuthenticationClaimResponsePayload{
			RequestID: requestID, Outcome: "open_new",
			AuthenticationClaimID: claimID, BrowserHolderGeneration: &generation,
			GateOccurrenceID: occurrenceID, LeaseUntil: store.FormatTime(b.now().Add(b.actionExpiry())),
		})
	}
	leaseID := evidenceObservationID("authentication_claim_lease", claimID, jobID, strconv.FormatInt(generation, 10))
	lease, reserveErr := b.jobs.ReserveAuthenticationEntryLease(ctx, job.AuthenticationEntryLeaseInput{
		AuthenticationClaimID: claimID, LeaseID: leaseID, OwnerID: jobID,
		BrowserHolderGeneration: generation, LeaseUntil: b.now().Add(b.actionExpiry()),
		// An explicit open opens the requested paper. A holder still at its
		// sign-in (reserved) is focused instead.
		Supersede: p.Trigger == "explicit",
	})
	if reserveErr != nil {
		if !errors.Is(reserveErr, job.ErrAuthenticationEntryLeaseBusy) {
			return response("error", "authentication entry lease is unavailable")
		}
		owner, ok, ownerErr := b.jobs.GetAuthenticationEntryLease(ctx, claimID)
		if ownerErr != nil || !ok {
			return response("error", "authentication entry lease state is unavailable")
		}
		occurrenceID, occErr := b.ensureAuthenticationClaimGateOccurrence(ctx, profile, claimID, jobID, requestID, false)
		if occErr != nil {
			return response("error", "gate occurrence state is unavailable")
		}
		// This job is not getting a surface of its own, so give back what it
		// took to ask. Claiming the candidate precedes this arbitration and
		// flips it to 'claimed' — the state the scheduler reads as "in
		// progress" — so a refusal used to strand an unconsumed claim (tab 0,
		// no route, no effect) until its lease expired: the paper could not
		// retry, the scheduler could not re-offer it when the entry freed, and
		// nothing said so. Only an unconsumed claim is released; a surface or an
		// irreversible provider effect keeps it.
		if released, releaseErr := b.jobs.ReleaseUnconsumedMaterializationClaim(ctx, p.CandidateID); releaseErr != nil {
			log.Printf("papio: unconsumed materialization claim for %s could not be released: %v", jobID, releaseErr)
		} else if released {
			b.materializationScheduleVersion++
		}
		// focus_owner requires a real surface to focus (owner_binding_id is
		// wire-required on it); a busy lease whose owner has not bound a
		// surface yet (a race between its own open_new grant and its
		// institutional_bind_request) has nothing to focus, so it parks
		// exactly like the automatic-trigger case regardless of trigger.
		if p.Trigger == "explicit" && owner.State != job.AuthenticationEntryLeaseExpired && owner.OwnerBindingID != "" {
			return b.authenticationClaimResponse(jobID, protocol.AuthenticationClaimResponsePayload{
				RequestID: requestID, Outcome: "focus_owner",
				AuthenticationClaimID: claimID, BrowserHolderGeneration: &generation,
				GateOccurrenceID: occurrenceID, LeaseUntil: owner.LeaseUntil,
				OwnerBindingID: owner.OwnerBindingID, OwnerTabHint: owner.OwnerTabHint,
			})
		}
		dependents, depErr := b.jobs.EligibleAuthenticationClaimDependents(ctx, claimID)
		if depErr != nil {
			return response("error", "dependent count is unavailable")
		}
		return b.authenticationClaimResponse(jobID, protocol.AuthenticationClaimResponsePayload{
			RequestID: requestID, Outcome: "park",
			AuthenticationClaimID: claimID, BrowserHolderGeneration: &generation,
			GateOccurrenceID: occurrenceID, DependentCount: &dependents,
		})
	}
	occurrenceID, occErr := b.ensureAuthenticationClaimGateOccurrence(ctx, profile, claimID, jobID, requestID, false)
	if occErr != nil {
		return response("error", "gate occurrence state is unavailable")
	}
	// A live owner_binding_id means a surface already exists to navigate;
	// its absence — whether this reservation is brand new, or a replay of
	// one that has not reached institutional_bind_response yet — means
	// there is nothing to navigate to, so the extension is granted
	// permission to open one exactly as a fresh grant would (§2.1.1 case
	// 2/3 collapse to the same wire outcome here).
	if lease.OwnerBindingID != "" {
		return b.authenticationClaimResponse(jobID, protocol.AuthenticationClaimResponsePayload{
			RequestID: requestID, Outcome: "navigate_existing",
			AuthenticationClaimID: claimID, BrowserHolderGeneration: &generation,
			GateOccurrenceID: occurrenceID, LeaseUntil: lease.LeaseUntil,
			OwnerBindingID: lease.OwnerBindingID, OwnerTabHint: lease.OwnerTabHint,
		})
	}
	return b.authenticationClaimResponse(jobID, protocol.AuthenticationClaimResponsePayload{
		RequestID: requestID, Outcome: "open_new",
		AuthenticationClaimID: claimID, BrowserHolderGeneration: &generation,
		GateOccurrenceID: occurrenceID, LeaseUntil: lease.LeaseUntil,
	})
}

func (b *Bridge) claimObservationAck(jobID string, p protocol.ClaimObservationAckPayload) ([]json.RawMessage, error) {
	frame, err := b.frame(protocol.MsgClaimObservationAck, jobID, p)
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

// claimObservation answers claim_observation: the §2.2.1 observation
// reducer, fenced by §3's idempotency/ordering rule. gate_occurrence_id and
// browser_holder_generation are populated on every path, including the
// earliest possible returns, because the ack requires both unconditionally.
func (b *Bridge) claimObservation(ctx context.Context, jobID string, p *protocol.ClaimObservationPayload) ([]json.RawMessage, error) {
	generation := b.arbitration.generation()
	applyGeneration := generation
	if generation < 1 || b.arbitration.holderSession() == nil {
		// The ack must carry a non-negative protocol value, but no frame can
		// match the vacancy sentinel and gain current-holder authority.
		applyGeneration = -1
	}
	if p == nil {
		return b.claimObservationAck(jobID, protocol.ClaimObservationAckPayload{
			Outcome: "error", Detail: "claim observation is missing",
			GateOccurrenceID: "claim-observation-missing-payload", BrowserHolderGeneration: generation,
		})
	}
	applied, err := b.jobs.ApplyClaimObservation(ctx, job.ApplyClaimObservationInput{
		JobID: jobID, AuthenticationClaimID: p.AuthenticationClaimID, BindingID: p.BindingID,
		ObservationID: p.ObservationID, GateOccurrenceID: p.GateOccurrenceID,
		EventKind: p.EventKind, EventOrdinal: p.EventOrdinal,
		FrameGeneration: p.BrowserHolderGeneration, Generation: applyGeneration,
		AuthReturnedEvidenceObservationID: evidenceObservationID("claim_observation_auth_returned", p.ObservationID),
		LeaseUntil:                        b.now().Add(b.actionExpiry()),
		Now:                               b.now(),
	})
	if err != nil {
		return b.claimObservationAck(jobID, protocol.ClaimObservationAckPayload{
			RequestID: p.RequestID, Outcome: "error", Detail: "claim observation could not be applied",
			GateOccurrenceID: p.GateOccurrenceID, BrowserHolderGeneration: generation,
		})
	}
	if applied.EntitledLanding {
		// Nudge the existing materialization scheduler
		// (Bridge.Sync -> ScheduleEligibleBrowserCandidates, already run
		// unconditionally every Sync) and the legacy federated-login
		// reoffer path (reofferInstitutionalSiblings) — both already
		// poll/reopen on exactly this signal. A dependent that already
		// carries a durable browser_candidates row (Slice 4,
		// dev/adr/0028-surface-lifecycle-ownership.md) is picked up by
		// admitAutomaticMaterializationCandidates on the next poll purely
		// from the now-entitled lease state — no legacy reoffer needed for
		// it, and reofferInstitutionalSiblings is a harmless no-op for a
		// materialization-tracked job (poll's jobLoop skips tracked,
		// non-focused ids ahead of any legacy offer). A dependent with no
		// candidate at all has nothing to connect to yet and still needs
		// this call to resume. Run only after ApplyClaimObservation's own
		// transaction has committed: reofferInstitutionalSiblings opens its
		// own store transactions and would deadlock the single-writer
		// connection if nested inside that one.
		ownerJobID := jobID
		if claim, claimErr := b.jobs.MaterializationClaimByBindingID(ctx, p.BindingID); claimErr == nil && claim != nil {
			if candidate, candErr := b.jobs.GetBrowserCandidate(ctx, claim.CandidateID); candErr == nil && candidate != nil && candidate.JobID != "" {
				ownerJobID = candidate.JobID
			}
		}
		b.materializationScheduleVersion++
		if err := b.reofferInstitutionalSiblings(ctx, ownerJobID); err != nil {
			log.Printf("papio: claim observation entitled_landing reoffer unavailable: %v", err)
		}
	}
	// An observation the daemon declines is otherwise invisible on both sides:
	// the extension's outbox drain retires the entry on `rejected`/`stale`
	// (its own comment says a rejection "is still logged server-side", which
	// until now it was not), and nothing persists the ack outcome. So a
	// permanently refused login journal — measured live 2026-08-19, zero rows
	// across weeks of real sign-ins — looked exactly like a login nobody had
	// ever attempted. Log the disposition out of band rather than widening the
	// ack: the IPC result shape is fail-closed for older peers (AGENTS.md).
	if applied.Outcome != "applied" {
		log.Printf("papio: claim observation %s for %s not applied: %s (%s)",
			p.EventKind, jobID, applied.Outcome, applied.Detail)
	}
	// A lost access surface was silent on every operator surface: the badge
	// counts auth walls and required turns, the pulse skips gate members,
	// and owner_closed's own effects touch claim, lease, and journal — none
	// of which any popup card reads. So papio recovered a paper the
	// researcher had just watched disappear, and said nothing.
	//
	// This is legibility, not an interruption: it appends one durable
	// Activity row, which the popup's existing catch-up card already counts
	// and `papio activity` already prints. ADR-0023 Decision 5 forbids a
	// desktop notification for working progress, and this is working
	// progress.
	//
	// Gated on SurfaceLost so it states only what happened. An owner_closed
	// whose claim some earlier terminal transition already retired — the
	// ordinary tail of a SUCCESSFUL provider outcome — abandons nothing and
	// must stay quiet; announcing a loss there would contradict the delivery
	// the researcher is about to receive. That silence rests on the outcome
	// path having retired the claim first, which is best-effort: when it is
	// skipped or fails it only logs, so a trailing owner_closed can still
	// find a live claim and report the loss it genuinely observed.
	//
	// Recorded against the reducer's resolved OWNER, never the sender: a
	// dependent paper's missing-tab repair reports a dead surface for the
	// binding owned by the paper actually signing in, and attributing it to
	// the requester files the row against the wrong paper.
	//
	// Best-effort: a feed write must never fail the reducer's ack, whose
	// effects are already committed. The loss is a missing row, not a wrong
	// one — the journal has recorded the observation by then, so a replay is
	// answered `duplicate` and cannot re-append.
	if applied.Outcome == "applied" && applied.SurfaceLost {
		owner := applied.OwnerJobID
		if owner == "" {
			owner = jobID
		}
		if err := b.jobs.RecordEvent(ctx, owner, "browser.surface_closed", nil); err != nil {
			log.Printf("papio: recording browser.surface_closed for %s: %v", owner, err)
		}
		// The closed surface's own offer is tracked in materializationOffered
		// and counted by outstandingOffers. Left there, it reads as a fresh
		// outstanding offer: it lifts the operator-closed hold and, once the
		// entry slot goes cold, automatic admission re-offers. Retire it with
		// the surface it created. Only an owner_closed that really abandoned a
		// live claim does this, so a late report for an older binding never
		// drops a newer offer.
		if p.EventKind == "owner_closed" {
			b.clearMaterializationOffer(owner)
			b.materializationScheduleVersion++
		}
	}
	return b.claimObservationAck(jobID, protocol.ClaimObservationAckPayload{
		RequestID: p.RequestID, Outcome: applied.Outcome, Detail: applied.Detail,
		GateOccurrenceID: applied.GateOccurrenceID, BrowserHolderGeneration: generation,
		LeaseUntil: applied.LeaseUntil,
	})
}

// handle dispatches one decoded inbound frame from sessionID.
func (b *Bridge) handle(ctx context.Context, sessionID string, msg *protocol.BrowserMessage, downloads *downloadReply) ([]json.RawMessage, error) {
	if msg.Type == protocol.MsgHello {
		return b.handleHello(sessionID, msg.Payload.(*protocol.HelloPayload))
	}
	session := b.sessionByID(sessionID)
	historicalEffectResult := msg.Type == protocol.MsgProviderDriveEpochResultRequest ||
		msg.Type == protocol.MsgProviderDirectGetResult ||
		msg.Type == protocol.MsgTermsEffectResultRequest ||
		msg.Type == protocol.MsgInstitutionalNavigatedRequest
	if historicalEffectResult && session == nil {
		return b.helloRequired()
	}
	legacyInstitutionalNavigation := msg.Type == protocol.MsgInstitutionalNavigatedRequest &&
		session != nil &&
		slices.Contains(session.Features, institutionalMaterializationFeature) &&
		!slices.Contains(session.Features, effectPermitFeature)
	if historicalEffectResult && (b.arbitration.holderSession() == nil || b.arbitration.holderSession().ID != sessionID) &&
		!slices.Contains(session.Features, effectPermitFeature) && !legacyInstitutionalNavigation {
		// A non-holder may settle only the negotiated durable effect tuple;
		// featureless peers cannot establish that historical authority.
		return b.sessionBusy(msg.JobID)
	}
	if msg.Type == protocol.MsgTermsEffectStartRequest {
		if session == nil {
			return b.helloRequired()
		}
		if b.arbitration.holderSession() == nil || b.arbitration.holderSession().ID != sessionID {
			return b.sessionBusy(msg.JobID)
		}
		if session.Outdated {
			return b.extensionOutdatedError()
		}
	}
	if msg.Type == protocol.MsgSurfaceCloseRequest {
		if session == nil {
			return b.helloRequired()
		}
		if b.arbitration.holderSession() == nil || b.arbitration.holderSession().ID != sessionID {
			return b.sessionBusy(msg.JobID)
		}
		if session.Outdated {
			return b.extensionOutdatedError()
		}
	}
	if institutionalMaterializationMessage(msg.Type) {
		if session == nil {
			return b.helloRequired()
		}
		historicalResult := msg.Type == protocol.MsgInstitutionalNavigatedRequest
		if !historicalResult {
			if b.arbitration.holderSession() == nil || b.arbitration.holderSession().ID != sessionID {
				return b.sessionBusy(msg.JobID)
			}
			if session.Outdated {
				return b.extensionOutdatedError()
			}
		}
		// A negotiated pre-permit peer may submit only the old navigation
		// result shape, which is admitted as cleanup-only below.
		if !slices.Contains(session.Features, institutionalMaterializationFeature) ||
			(!slices.Contains(session.Features, effectPermitFeature) && !legacyInstitutionalNavigation) {
			return b.institutionalMaterializationDisabled(msg)
		}
		if !historicalResult && !b.institutionalMaterializationAvailable() {
			return b.institutionalMaterializationDisabled(msg)
		}
		switch msg.Type {
		case protocol.MsgInstitutionalClaimRequest:
			return b.institutionalClaim(ctx, msg.JobID, msg.Payload.(*protocol.InstitutionalClaimRequestPayload))
		case protocol.MsgInstitutionalBindRequest:
			return b.institutionalBind(ctx, msg.JobID, msg.Payload.(*protocol.InstitutionalBindRequestPayload))
		case protocol.MsgInstitutionalRouteRequest:
			return b.institutionalRoute(ctx, msg.JobID, msg.Payload.(*protocol.InstitutionalRouteRequestPayload))
		case protocol.MsgInstitutionalNavigatedRequest:
			return b.institutionalNavigatedForSession(ctx, msg.JobID, msg.Payload.(*protocol.InstitutionalNavigatedRequestPayload), b.arbitration.holderSession() != nil && b.arbitration.holderSession().ID == sessionID)
		case protocol.MsgInstitutionalReconcileRequest:
			// Omitting this case did not make reconcile unsupported: the frame
			// is protocol-defined, validated, gated as an institutional
			// materialization message above, and answered when the feature is
			// disabled. Falling out of this switch dropped it into the generic
			// unknown-frame default, which is classified ErrInvalidFrame and is
			// therefore transport-fatal — so the extension's post-restart
			// binding re-sync tore down the very session it was repairing.
			return b.institutionalReconcile(ctx, msg.Payload.(*protocol.InstitutionalReconcileRequestPayload))
		}
	}
	if institutionalAuthenticationClaimMessage(msg.Type) {
		if session == nil {
			return b.helloRequired()
		}
		historicalResult := msg.Type == protocol.MsgClaimObservation
		if !historicalResult {
			if b.arbitration.holderSession() == nil || b.arbitration.holderSession().ID != sessionID {
				return b.sessionBusy(msg.JobID)
			}
			if session.Outdated {
				return b.extensionOutdatedError()
			}
		}
		// Unlike institutional_materialization_v1 (which negotiates a wire
		// shape old extensions cannot parse), authentication_claim_request
		// and claim_observation are brand-new message types with no legacy
		// shape to disambiguate: the mere fact that a session sent one
		// proves it understands it. This gate checks the DAEMON's own
		// advertised capability, not the session's negotiated list, so
		// landing it daemon-side needs zero extension change (§6 rollout
		// point 1) — an old extension never sends these types at all, and a
		// new one only sends them after its OWN client-side gate
		// (background.ts's AUTHENTICATION_CLAIM_FEATURE) already saw this
		// daemon advertise it in hello_ack. b.Features is the required list
		// NewBridge hardcodes, so this is unreachable in practice — defense
		// in depth, exactly as the design doc's §2.1.1 rule 5 says.
		if !slices.Contains(b.Features, institutionalAuthenticationClaimFeature) {
			return b.institutionalAuthenticationClaimDisabled(msg)
		}
		switch msg.Type {
		case protocol.MsgAuthenticationClaimRequest:
			return b.authenticationClaim(ctx, msg.JobID, msg.Payload.(*protocol.AuthenticationClaimRequestPayload))
		case protocol.MsgClaimObservation:
			return b.claimObservation(ctx, msg.JobID, msg.Payload.(*protocol.ClaimObservationPayload))
		}
	}
	if b.arbitration.holderSession() == nil || b.arbitration.holderSession().ID != sessionID {
		switch msg.Type {
		case protocol.MsgPageAcquire, protocol.MsgWorkAcquire, protocol.MsgTriageSnapshotRequest, protocol.MsgTriageCountsRequest,
			protocol.MsgPageBulkStatusRequest, protocol.MsgPageBulkSubmitRequest, protocol.MsgPageBulkSubmitV2Request,
			protocol.MsgPdfGrabRequest, protocol.MsgPdfGrabStatusRequest, protocol.MsgPdfGrabAbandonRequest,
			protocol.MsgPdfGrabSuggestRequest, protocol.MsgPdfGrabConfirmRequest,
			protocol.MsgSurfacePresence, protocol.MsgWorkPulseRequest, protocol.MsgActivityPageRequest,
			protocol.MsgSystemPauseStatusRequest,
			protocol.MsgProviderDriveEpochResultRequest, protocol.MsgProviderDirectGetResult,
			protocol.MsgTermsEffectResultRequest,
			protocol.MsgStatsRequest, protocol.MsgZoteroAutoFetchRequest, protocol.MsgActivityRequest, protocol.MsgTriageDecide,
			protocol.MsgUnavailableListRequest, protocol.MsgPdfSupplyRequest,
			protocol.MsgTriageDecideBatch,
			protocol.MsgHumanActionResolve, protocol.MsgDeliveryReconcileRequest, protocol.MsgReviewForgetRequest,
			protocol.MsgReviewPreviewRequest,
			protocol.MsgWatchListRequest, protocol.MsgWatchManageRequest,
			protocol.MsgAdapterControlRequest, protocol.MsgAdapterControlApplyResult:
			// A frame is holder-independent when the human initiated it in
			// this browser, it starts no browser-side effect — no tab opened,
			// focused, grouped or closed; no offer, handoff, cancel or focus
			// frame emitted; no effect permit allocated or held; no provider
			// drive, direct get, terms acceptance or institutional navigation
			// started — and it claims no bridge-routed authority: it neither
			// depends on being the session the daemon would route
			// daemon-initiated work to, nor mutates holder-scoped bridge
			// state (materialization generation/epoch, offer bookkeeping,
			// schedule cursors, session evidence). Holdership is not a
			// concurrency fence, so mutating the daemon's own records is not
			// disqualifying: dismissing a triage item, resolving a parked
			// human action, reconciling a delivery request, ranking a parked
			// grab's candidates, or binding one to the operator's pick are
			// human decisions about daemon state, and the browser the human
			// clicked in is the right browser by construction. Confirm still
			// runs through the same fenced bind autonomous binding uses, so
			// holdership buys no extra safety a non-holder confirm lacks.
			// Exact historical result frames are also accepted from a
			// recognized old session: identity settlement is cleanup-only
			// unless the transaction independently proves the current
			// attempt and generation.
		default:
			// Offer/handoff frames from a non-holder are refused: acting on
			// them is exactly the silent session fight this arbitration
			// exists to prevent.
			return b.sessionBusy(msg.JobID)
		}
	} else if session.Outdated && !historicalEffectResult {
		// Version gates protect starts and mutable offer/handoff flow. An
		// exact historical result remains cleanup authority for its own permit.
		return b.extensionOutdatedError()
	}

	switch msg.Type {
	case protocol.MsgNativeDownloadRebindRequestV1:
		return b.rebindNativeDownload(ctx, sessionID, msg.JobID, msg.Payload.(*protocol.NativeDownloadRebindRequestV1Payload))
	case protocol.MsgNativeDownloadArmRequestV1:
		return b.armNativeDownload(ctx, sessionID, msg.JobID, msg.Payload.(*protocol.NativeDownloadArmRequestV1Payload))
	case protocol.MsgNativeDownloadImportRequestV1:
		return b.importNativeDownload(ctx, sessionID, msg.JobID, msg.Payload.(*protocol.NativeDownloadImportRequestV1Payload))
	case protocol.MsgAgentDecideRequestV1:
		return b.agentDecide(ctx, sessionID, msg.JobID, msg.Payload.(*protocol.AgentDecideRequestV1Payload))
	case protocol.MsgAgentDecideRequestV2:
		return b.agentDecideV2(ctx, sessionID, msg.JobID, msg.Payload.(*protocol.AgentDecideRequestV2Payload))
	case protocol.MsgAgentAdmissionV1:
		return nil, b.agentAdmission(ctx, sessionID, msg.JobID, msg.Payload.(*protocol.AgentAdmissionV1Payload))
	case protocol.MsgQueueHoldV1:
		if err := b.recordQueueHold(ctx, sessionID, msg); err != nil {
			log.Printf("papio: recording browser.queue_hold: %v", err)
		}
		return nil, nil
	case protocol.MsgAgentGateV2:
		return b.agentGate(ctx, sessionID, msg.JobID, msg.Payload.(*protocol.AgentGateV2Payload))
	case protocol.MsgAdapterControlRequest:
		return b.adapterControlRequest(sessionID, msg.Payload.(*protocol.AdapterControlRequestPayload))
	case protocol.MsgAdapterControlApplyResult:
		b.adapterControlApplied(session, msg.Payload.(*protocol.AdapterControlApplyResultPayload))
		return nil, nil
	case protocol.MsgSurfacePresence:
		return b.surfacePresence(ctx, msg.Payload.(*protocol.SurfacePresencePayload))
	case protocol.MsgWorkPulseRequest:
		return b.workPulse(ctx, msg.Payload.(*protocol.WorkPulseRequestPayload))
	case protocol.MsgSystemPauseStatusRequest:
		return b.systemPauseStatus(ctx, msg.Payload.(*protocol.SystemPauseStatusRequestPayload))
	case protocol.MsgActivityPageRequest:
		return b.activityPage(ctx, msg.Payload.(*protocol.ActivityPageRequestPayload))
	case protocol.MsgPageAcquire:
		return b.pageAcquire(ctx, msg.Payload.(*protocol.PageAcquirePayload))
	case protocol.MsgWorkAcquire:
		return b.workAcquire(ctx, msg.Payload.(*protocol.WorkAcquirePayload))

	case protocol.MsgTriageSnapshotRequest:
		return b.triageSnapshot(ctx, msg.Payload.(*protocol.TriageSnapshotRequestPayload))

	case protocol.MsgTriageCountsRequest:
		return b.triageCounts(ctx, msg.Payload.(*protocol.TriageCountsRequestPayload))

	case protocol.MsgTriageDecide:
		return b.triageDecide(ctx, msg.Payload.(*protocol.TriageDecidePayload))
	case protocol.MsgTriageDecideBatch:
		return b.triageDecideBatch(ctx, msg.Payload.(*protocol.TriageDecideBatchPayload))

	case protocol.MsgHumanActionResolve:
		return b.humanActionResolve(ctx, msg.Payload.(*protocol.HumanActionResolvePayload))

	case protocol.MsgReviewForgetRequest:
		return b.reviewForget(ctx, msg.Payload.(*protocol.ReviewForgetRequestPayload))
	case protocol.MsgDeliveryReconcileRequest:
		return b.deliveryReconcile(ctx, msg.Payload.(*protocol.DeliveryReconcilePayload))
	case protocol.MsgProviderDriveEpochStartRequest:
		return b.providerDriveEpochStart(ctx, msg.JobID, msg.Payload.(*protocol.ProviderDriveEpochStartRequestPayload))
	case protocol.MsgProviderDriveEpochResultRequest:
		currentHolder := b.arbitration.holderSession() != nil && b.arbitration.holderSession().ID == sessionID
		return b.providerDriveEpochResultForSession(ctx, msg.JobID, msg.Payload.(*protocol.ProviderDriveEpochResultRequestPayload), currentHolder, downloads)
	case protocol.MsgTermsEffectStartRequest:
		return b.termsEffectStart(ctx, msg.JobID, msg.Payload.(*protocol.TermsEffectStartRequestPayload))
	case protocol.MsgTermsEffectResultRequest:
		return b.termsEffectResult(ctx, msg.JobID, msg.Payload.(*protocol.TermsEffectResultRequestPayload))

	case protocol.MsgSurfaceCloseRequest:
		return b.surfaceClose(ctx, msg.Payload.(*protocol.SurfaceCloseRequestPayload))

	case protocol.MsgHandoffLinkRequest:
		return b.handoffLink(ctx, msg.Payload.(*protocol.HandoffLinkRequestPayload))

	case protocol.MsgReviewPreviewRequest:
		return b.reviewPreview(ctx, msg.Payload.(*protocol.ReviewPreviewRequestPayload))

	case protocol.MsgZoteroAutoFetchRequest:
		return b.zoteroAutoFetch(ctx, msg.Payload.(*protocol.ZoteroAutoFetchRequestPayload))
	case protocol.MsgStatsRequest:
		return b.stats(ctx, msg.Payload.(*protocol.StatsRequestPayload))
	case protocol.MsgWatchListRequest:
		return b.watchList(ctx, msg.Payload.(*protocol.WatchListRequestPayload))
	case protocol.MsgWatchManageRequest:
		return b.watchManage(ctx, msg.Payload.(*protocol.WatchManageRequestPayload))
	case protocol.MsgActivityRequest:
		return b.activity(ctx, msg.Payload.(*protocol.ActivityRequestPayload))
	case protocol.MsgUnavailableListRequest:
		return b.unavailableList(ctx, msg.Payload.(*protocol.UnavailableListRequestPayload))
	case protocol.MsgPdfSupplyRequest:
		return b.pdfSupply(ctx, sessionID, msg.Payload.(*protocol.PdfSupplyRequestPayload))

	case protocol.MsgPageBulkStatusRequest:
		return b.pageBulkStatus(ctx, msg.Payload.(*protocol.PageBulkStatusRequestPayload))

	case protocol.MsgPageBulkSubmitRequest:
		return b.pageBulkSubmit(ctx, msg.Payload.(*protocol.PageBulkSubmitRequestPayload))
	case protocol.MsgPageBulkSubmitV2Request:
		return b.pageBulkSubmitV2(ctx, msg.Payload.(*protocol.PageBulkSubmitV2RequestPayload))

	case protocol.MsgPdfGrabRequest:
		return b.pdfGrab(ctx, sessionID, msg.Payload.(*protocol.PdfGrabRequestPayload))

	case protocol.MsgPdfGrabStatusRequest:
		return b.pdfGrabStatus(ctx, msg.Payload.(*protocol.PdfGrabStatusRequestPayload))

	case protocol.MsgPdfGrabAbandonRequest:
		return b.pdfGrabAbandonSession(ctx, sessionID, msg.Payload.(*protocol.PdfGrabAbandonRequestPayload))

	case protocol.MsgPdfGrabSuggestRequest:
		return b.pdfGrabSuggest(ctx, sessionID, msg.Payload.(*protocol.PdfGrabSuggestRequestPayload))

	case protocol.MsgPdfGrabConfirmRequest:
		return b.pdfGrabConfirm(ctx, sessionID, msg.Payload.(*protocol.PdfGrabConfirmRequestPayload))

	case protocol.MsgPageCapture:
		b.pageCapture(ctx, sessionID, msg.JobID, msg.Payload.(*protocol.PageCapturePayload))
		return nil, nil

	case protocol.MsgPageCaptureRequestResult:
		p := msg.Payload.(*protocol.PageCaptureRequestResultPayload)
		pending := b.pendingCaptures[sessionID]
		if pending == nil || pending.payload.RequestID != p.RequestID {
			return nil, nil
		}
		outcome := p.Outcome
		detail := p.Detail
		if outcome == "captured" && pending.path == "" {
			outcome = "nav_failed"
			detail = "capture content was not stored"
		}
		delete(b.pendingCaptures, sessionID)
		pending.result <- CaptureResult{
			RequestID: p.RequestID,
			Outcome:   outcome,
			Detail:    detail,
			Path:      pending.path,
		}
		return nil, nil

	case protocol.MsgJobAccept:
		// The disposition is recorded only when the peer named one, so an
		// older extension's rows keep their existing shape and read as
		// driving — which is what its acks have always meant.
		var detail map[string]any
		queued := false
		if offer, ok := b.permissionOffers[msg.JobID]; ok && msg.Seq <= offer.seq {
			// A replay cannot undo a later drive, sign-in or permission park.
			return nil, nil
		}
		if p, ok := msg.Payload.(*protocol.JobAcceptPayload); ok && p.Disposition != "" {
			detail = map[string]any{"disposition": p.Disposition}
			queued = p.Disposition == protocol.JobAcceptDispositionQueued
			if queued && b.permissionOffers != nil && (!b.offered[msg.JobID] || b.permissionOffers[msg.JobID].id == "") {
				// A direct request or download now owns the slot, or the
				// browser no longer holds an offer for this job.
				return nil, nil
			}
			if p.YieldOfferID != "" {
				if !b.yieldPermissionOffer(ctx, msg, p.YieldOfferID) {
					return nil, nil
				}
				detail["yield_offer_id"] = p.YieldOfferID
			}
		}
		// The same signal the fruitless-epoch fold already respects, applied to
		// the transport budget it never reached. Measured on the operator's
		// machine 2026-08-21: 626 queued acks against 262 driving ones in a
		// single day, and the four papers holding the ENTIRE budget were
		// answering "queued" while 128 papers waited behind them. Charging a
		// paper for waiting its turn is the mistake job.HandoffAcceptedLease's
		// comment already names one layer down.
		if queued && !b.permissionOffers[msg.JobID].yielded {
			if b.queuedOffers == nil {
				b.queuedOffers = map[string]bool{}
			}
			b.queuedOffers[msg.JobID] = true
		} else {
			delete(b.queuedOffers, msg.JobID)
		}
		if !queued {
			b.resumePermissionOffer(msg)
		}
		if b.hasResolverAffinity() {
			if detail == nil {
				detail = make(map[string]any)
			}
			detail["browser_session"] = shortSession(sessionID)
			detail["browser_route"] = session.routeKind()
		}
		if err := b.jobs.S.AppendEvent(ctx, msg.JobID, "browser.job_accept", detail); err != nil {
			log.Printf("papio: recording browser.job_accept: %v", err)
		}
		return nil, nil

	case protocol.MsgHandoffOutcome:
		if err := b.handoffOutcome(ctx, msg.JobID, msg.Payload.(*protocol.HandoffOutcomePayload)); err != nil {
			log.Printf("papio: recording browser.handoff_outcome: %v", err)
		}
		return nil, nil

	case protocol.MsgJobReject:
		// job_reject has an empty payload, so it carries no provider evidence
		// about the paper or its route. The extension sent it only when its own
		// worker-local offer URL was gone, and treating that as a refusal moved
		// six queued institutional handoffs to terminal browser_rejected in one
		// drain (2026-09-23). The job keeps its open handoff and its route; only
		// this holder's offer bookkeeping is dropped so a later poll offers it
		// again through the ordinary offer gates.
		// The bookkeeping is the behavior; the event is its audit trail. A
		// failed write must not leave the offer latched for the rest of this
		// holder session, so the drop comes first and the failure is only logged.
		delete(b.offered, msg.JobID)
		delete(b.queuedOffers, msg.JobID)
		if err := b.jobs.S.AppendEvent(ctx, msg.JobID, "browser.job_reject", map[string]any{"disposition": "requeued"}); err != nil {
			log.Printf("papio: recording browser.job_reject: %v", err)
		}
		return nil, nil

	case protocol.MsgAuthPending, protocol.MsgAuthReturned:
		if err := b.recordAuth(ctx, msg); err != nil {
			log.Printf("papio: recording browser auth event: %v", err)
		}
		return nil, nil
	case protocol.MsgChallengeCleared:
		// A drive that hit a human gate and had it cleared is neither silence
		// nor an outcome, and the fold needs to hear about it: see
		// job.ChallengeClearedEvent. Recording it is the whole handler — there
		// is no reply, and a failure to append is logged like recordAuth's,
		// never fatal, because a lost accounting hint must not tear down a
		// live session.
		if err := b.jobs.S.AppendEvent(ctx, msg.JobID, job.ChallengeClearedEvent, nil); err != nil {
			log.Printf("papio: recording browser challenge_cleared: %v", err)
		}
		return nil, nil

	case protocol.MsgSessionEvidence:
		if err := b.sessionEvidence(ctx, msg.Payload.(*protocol.SessionEvidencePayload), msg.MsgID); err != nil {
			log.Printf("papio: recording browser session evidence: %v", err)
		}
		return nil, nil
	case protocol.MsgDeliveryContext:
		if err := b.deliveryContext(ctx, msg.JobID, msg.Payload.(*protocol.DeliveryContextPayload)); err != nil {
			log.Printf("papio: recording browser delivery context: %v", err)
		}
		return nil, nil
	case protocol.MsgDownloadStarted:
		p := msg.Payload.(*protocol.DownloadStartedPayload)
		// The worker has committed to delivery. Retire this offer's yield
		// authority before the separate download_complete frame can arrive.
		delete(b.permissionOffers, msg.JobID)
		delete(b.queuedOffers, msg.JobID)
		detail := map[string]any{"download_id": p.DownloadID, "filename": p.Filename}
		if b.adapterReceiptCapable(sessionID) {
			detail["browser_holder_generation"] = b.arbitration.generation()
		}
		if err := b.jobs.S.AppendEvent(ctx, msg.JobID, "browser.download_started", detail); err != nil {
			log.Printf("papio: recording browser.download_started: %v", err)
		}
		if row, err := b.jobs.Get(ctx, msg.JobID); err == nil {
			if err := b.resolveProfileGatesForJob(ctx,
				evidenceObservationID("download_started", msg.JobID, strconv.FormatInt(p.DownloadID, 10)),
				row.Policy.Resolver, msg.JobID, job.HumanGateLogin, job.HumanGateMFA,
				job.HumanGateCaptchaOrSecurity, job.HumanGateTermsRequired); err != nil {
				log.Printf("papio: resolving browser gates after download start: %v", err)
			}
		}
		return nil, nil

	case protocol.MsgDownloadComplete:
		p := msg.Payload.(*protocol.DownloadCompletePayload)
		key := browserDownloadKey{JobID: msg.JobID, DownloadID: p.DownloadID}
		detail := map[string]any{
			"download_id": p.DownloadID, "filename": p.Filename,
			"size_bytes": p.SizeBytes,
		}
		producer := artifactProducerIdentity(p.Producer)
		if producer != nil {
			// Persist the complete producer tuple before looking for the file
			// or attempting adoption. Chrome may deliver download_complete
			// before its rename lands in the adoption directory; a later
			// pre-adoption retry records the digest alongside this tuple.
			detail["producer"] = producer
		}
		if err := b.jobs.S.AppendEvent(ctx, msg.JobID, "browser.download_complete", detail); err != nil {
			// The producer tuple is the only artifact-to-effect correlation
			// authority. Never adopt bytes when its exact record failed to
			// reach durable storage.
			return nil, err
		}
		b.pruneDeliveryMetadata(b.now())
		pendingDownload := pendingBrowserDownload{
			Filename: p.Filename, Adopting: true, Producer: producer, ReceivedAt: b.now(),
			Spool: b.hostDeclared[sessionID].spool, SizeBytes: p.SizeBytes,
			run: &adoptionRun{sessionID: sessionID},
		}
		var err error
		if pendingDownload.run.attempt, err = b.jobs.MaterializationAttemptRevision(ctx, msg.JobID); err != nil {
			return nil, err
		}
		if b.joinAdoption(key, pendingDownload) {
			return nil, nil
		}
		b.pendingDownloads[key] = pendingDownload
		var provenance *app.BrowserDeliveryContext
		if pending, ok := b.deliveryContexts[key]; ok {
			provenance = browserDeliveryContext(&pending.Payload)
		}
		// Only this delivery can claim the receipt. A later sweep or context
		// retry cannot prove that it saw the same file at completion time.
		pendingDownload.Receipt = b.verifyAdapterReceipt(ctx, sessionID, msg.JobID, p)
		wait, stopWaiting := context.WithTimeout(ctx, b.adoptionGrace)
		defer stopWaiting()
		b.startAdoption(wait, msg.JobID, pendingDownload, provenance,
			func(ctx context.Context, candidateID int64, err error) {
				b.settleDownloadComplete(ctx, key, pendingDownload, candidateID, err)
			})
		// Sync drains the ack: with this reply when the adoption has settled,
		// else on a later poll.
		return nil, nil

	case protocol.MsgProviderDirectGetResult:
		if err := b.providerDirectGetResultForSession(ctx, msg.JobID, msg.Payload.(*protocol.ProviderDirectGetResultPayload), b.arbitration.holderSession() != nil && b.arbitration.holderSession().ID == sessionID); err != nil {
			log.Printf("papio: recording provider direct result: %v", err)
		}
		return nil, nil

	case protocol.MsgProviderOutcome:
		if msg.Payload.(*protocol.ProviderOutcomePayload).Outcome == "native_viewer_download_required" {
			session := b.arbitration.holderSession()
			if session == nil || !slices.Contains(session.Features, nativeViewerDownloadFeature) {
				return nil, nil
			}
		}
		if err := b.outcome(ctx, msg.JobID, msg.MsgID, msg.Payload.(*protocol.ProviderOutcomePayload)); err != nil {
			log.Printf("papio: recording browser provider outcome: %v", err)
		}
		return nil, nil

	case protocol.MsgSupplementRequest:
		return b.supplementRequest(ctx, msg.JobID, msg.Payload.(*protocol.SupplementRequestPayload))

	case protocol.MsgSupplementComplete:
		if err := b.supplementComplete(ctx, msg.JobID, msg.Payload.(*protocol.SupplementCompletePayload)); err != nil {
			log.Printf("papio: recording a supplement download: %v", err)
		}
		return nil, nil

	case protocol.MsgViewerCapture:
		// Recorded before the capture's file can land, so the promotion that
		// adopts it finds its producer even when the adoption sweep wins the
		// race with download_complete. A lost record only costs attribution.
		p := msg.Payload.(*protocol.ViewerCapturePayload)
		detail := map[string]any{"mechanism": p.Mechanism}
		if p.AdapterID != "" {
			detail["adapter_id"] = p.AdapterID
		}
		if p.AdapterVersion != "" {
			detail["adapter_version"] = p.AdapterVersion
		}
		if err := b.jobs.S.AppendEvent(ctx, msg.JobID, job.ViewerCaptureEvent, detail); err != nil {
			log.Printf("papio: recording %s: %v", job.ViewerCaptureEvent, err)
		}
		return nil, nil

	case protocol.MsgCancel:
		// Extension -> daemon: the user closed the broker-owned tab. Treat as a
		// cancelled outcome.
		if err := b.resolveHandoff(ctx, msg.JobID, "cancelled"); err != nil {
			log.Printf("papio: resolving cancelled handoff: %v", err)
			return nil, nil
		}
		// The browser closed the tab and told us, so there is nothing to echo
		// back AND the surface is provably gone: both markers are earned.
		b.cancelSent[msg.JobID] = true
		b.cancelAnnounced[msg.JobID] = true
		b.clearMaterializationTracking(msg.JobID)
		b.releaseAuthenticationClaimsHeldByJob(ctx, msg.JobID, job.ClaimReleaseOwnerClosed)
		if err := b.cancelJob(ctx, msg.JobID, job.TerminalReasonBrowserCancelled); err != nil {
			log.Printf("papio: cancelling browser job: %v", err)
		}
		return nil, nil
	case protocol.MsgEffectPermitReconcileResponse:
		p := msg.Payload.(*protocol.EffectPermitReconcileResponsePayload)
		if p == nil {
			return nil, nil
		}
		pending, requested := b.effectPermitReconciles[p.RequestID]
		if requested {
			delete(b.effectPermitReconciles, p.RequestID)
		}
		if !requested || pending.permitID != p.PermitID || pending.jobID != msg.JobID {
			return nil, nil
		}
		// Stale or error observations are ordinary no-ops; they must not
		// tear down the browser session.
		if p.Outcome == "stale" || p.Outcome == "error" {
			return nil, nil
		}
		permit, err := b.jobs.GetEffectPermit(ctx, p.PermitID)
		if err != nil || permit == nil || permit.JobID != msg.JobID {
			return nil, nil
		}
		// This response was correlated to a request emitted to the current
		// holder. The permit's stored generation is intentionally used for
		// historical classification after holder replacement.
		obs := job.EffectPermitObservation{
			PermitID:                p.PermitID,
			BrowserHolderGeneration: permit.BrowserHolderGeneration,
		}
		switch p.Outcome {
		case "settled":
			// Only a recorded terms acknowledgement is conclusive without a
			// daemon result event. Download/direct flags are local projections:
			// releasing on one can strand the durable route in-flight.
			if permit.Kind != job.EffectKindTerms {
				return nil, nil
			}
			obs.SettledProof = true
		case "recorded":
			obs.Dispatched = p.Dispatched
			obs.CorrelatedDownload = p.DownloadPresent
			obs.Acknowledged = p.Acknowledged
		default:
			return nil, nil
		}
		if _, err := b.jobs.ReconcileEffectPermit(ctx, obs); err != nil {
			// Stale is ordinary; never map to ErrInvalidFrame.
			if errors.Is(err, job.ErrEffectPermitStale) {
				return nil, nil
			}
			log.Printf("papio: effect permit reconcile: %v", err)
		}
		return nil, nil

	case protocol.MsgError:
		p := msg.Payload.(*protocol.ErrorPayload)
		// Legacy job-level error frames are intentionally uncorrelated. They
		// cannot mutate a direct route; only provider_direct_get_result carries
		// the daemon-minted route tuple.
		// Only the normalized code is durable; the free-text message is
		// extension-supplied and never persisted.
		if err := b.jobs.S.AppendEvent(ctx, msg.JobID, "browser.error",
			map[string]any{"code": p.Code}); err != nil {
			log.Printf("papio: recording browser error: %v", err)
		}
		if msg.JobID != "" && (p.Code == "provider_permission_missing" || p.Code == "provider_permission_lost") {
			if _, err := b.fallbackBlockedHandoff(ctx, msg.JobID, p.Code); err != nil {
				log.Printf("papio: applying permission fallback for %s: %v", msg.JobID, err)
			}
		}
		if p.Code == "download_not_pdf" {
			if err := b.fallbackOAAfterNotPDF(ctx, msg.JobID); err != nil {
				log.Printf("papio: applying download_not_pdf fallback for %s: %v", msg.JobID, err)
			}
		}
		return nil, nil

	default:
		return nil, fmt.Errorf("%w: unexpected inbound frame type %q", ErrInvalidFrame, msg.Type)
	}
}

// fallbackOAAfterNotPDF ends an open-access browser route that answered HTML.
// Unpaywall and OpenAlex hand papio publisher URLs (Wiley's pdfdirect) for
// articles that are not free to this browser; without an entitlement they
// serve the abstract page, and the old handler only recorded the error, so
// every new claim re-issued the same URL and authorized another effect for it
// (measured live 2026-09-23: three download_not_pdf and five authorizations of
// one pdfdirect URL in five minutes, while a same-journal sibling succeeded
// through the library). The route earns the same one institutional fallback
// as an explicit no_entitlement.
//
// The frame is job-level and uncorrelated, like job_reject, so it acts only
// while the job is parked on an OA handoff: HTML from the institutional route,
// a document delivery, or a late frame after the job moved on stays
// diagnostic. So does a frame that arrives before the browser began the
// current route: it repeats the ending of the route before it. An OA alternate
// found after the institutional route already proved empty is never converted
// back to that route.
func (b *Bridge) fallbackOAAfterNotPDF(ctx context.Context, jobID string) error {
	if strings.TrimSpace(jobID) == "" {
		return nil
	}
	row, err := b.jobs.Get(ctx, jobID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if row.State != job.StateAwaitingHuman {
		return nil
	}
	actions, err := b.jobs.ListOpenHumanActionsForJobs(ctx, []string{jobID})
	if err != nil {
		return err
	}
	oa := false
	for _, action := range actions {
		if action.Kind == handoffActionKind {
			_, oa = app.OABrowserHandoffURL(action.Detail)
			break
		}
	}
	if !oa {
		return nil
	}
	if awaiting, err := b.jobs.RouteFallbackAwaitingBrowser(ctx, jobID); err != nil || awaiting {
		return err
	}
	requeued, err := b.institutionalRouteRequeued(ctx, jobID)
	if err != nil {
		return err
	}
	fellBack := false
	if !requeued {
		if fellBack, err = b.fallbackOAHandoff(ctx, jobID, "download_not_pdf"); err != nil {
			return err
		}
	}
	if !fellBack {
		// No library route can follow. Exhaustion takes another open-access
		// route, or settles a job whose library already proved empty.
		_, err := b.leaveSpentOpenAccessRoute(ctx, jobID, "download_not_pdf", requeued)
		return err
	}
	// The OA attempt is finished: retire its binding so no later claim, holder
	// promotion, or re-offer can re-authorize the URL that answered HTML.
	b.retireFinishedProviderBinding(ctx, jobID, "download_not_pdf")
	return nil
}
func (b *Bridge) providerDriveEpochAuthorized(ctx context.Context, jobID, safetyDomain string) (bool, error) {
	if b == nil || b.jobs == nil || strings.TrimSpace(jobID) == "" {
		return false, nil
	}
	row, err := b.jobs.Get(ctx, jobID)
	if err != nil {
		return false, err
	}
	if row.State != job.StateAwaitingHuman || job.Terminal(row.State) {
		return false, nil
	}
	mode, ok := b.offerableAccessMode(*row)
	if !ok || mode != config.ModeDelegated {
		return false, nil
	}
	actions, err := b.jobs.ListOpenHumanActionsForJobs(ctx, []string{jobID})
	if err != nil {
		return false, err
	}
	for _, action := range actions {
		if action.JobID != jobID || action.Kind != handoffActionKind || action.Status != "open" {
			continue
		}
		// A start is authorized only for the currently offered provider
		// safety domain. Holder/attempt checks alone are insufficient after
		// promotion can replace the route while retaining the job handoff.
		if strings.TrimSpace(safetyDomain) != "" {
			currentDomain, domainErr := b.providerDriveSafetyDomain(ctx, jobID)
			if domainErr != nil {
				return false, domainErr
			}
			if currentDomain != strings.TrimSpace(safetyDomain) {
				return false, nil
			}
		}
		return true, nil
	}
	return false, nil
}

func (b *Bridge) providerDriveEpochStart(ctx context.Context, jobID string, p *protocol.ProviderDriveEpochStartRequestPayload) ([]json.RawMessage, error) {
	var requestID, driveAttemptID, strategy, revision string
	var ordinal int64
	var outcome, detail string
	if p == nil {
		outcome, detail = "error", "malformed provider drive epoch tuple"
	} else {
		requestID, driveAttemptID, ordinal, strategy, revision = p.RequestID, p.DriveAttemptID, p.Ordinal, p.Strategy, p.Revision
		if !validProviderDriveEpochTuple(driveAttemptID, ordinal, strategy, revision) {
			outcome, detail = "error", "malformed provider drive epoch tuple"
		} else if !b.effectPermitAvailable() {
			outcome, detail = "unsupported", "durable effect permits are not negotiated by the current holder"
		} else if !b.providerDriveEpochAvailable() {
			outcome, detail = "unsupported", "provider drive epochs are not negotiated by the current holder"
		} else {
			b.providerDriveEpochMu.Lock()
			events, err := b.jobs.Events(ctx, jobID)
			if err != nil {
				outcome, detail = "error", "provider drive epoch state is unavailable"
			} else {
				tuple := providerDriveEpochKey(driveAttemptID, ordinal, strategy, revision)
				current, _, applied, superseded, domain := providerDriveEpochState(events, tuple)
				if applied {
					outcome, detail = "duplicate", "drive epoch was already resolved"
				} else if current != tuple || domain == "" || superseded {
					outcome, detail = "stale", "drive epoch is not the current offered tuple"
				} else {
					authorized, authErr := b.providerDriveEpochAuthorized(ctx, jobID, domain)
					if authErr != nil {
						outcome, detail = "error", "provider drive epoch authorization is unavailable"
					} else if !authorized {
						outcome, detail = "stale", "drive epoch job is no longer awaiting this handoff"
					} else if reason := b.controlSuppression(domain, "", nil); reason != "" {
						outcome, detail = "unsupported", controlRefusalDetail(reason)
					} else {
						attempt, attemptErr := b.jobs.MaterializationAttemptRevision(ctx, jobID)
						if attemptErr != nil {
							outcome, detail = "error", "provider drive attempt state is unavailable"
						} else {
							permit, permitOutcome, acquireErr := b.jobs.AcquireEffectPermit(ctx, job.EffectPermitAcquireInput{
								Identity: job.EffectPermitIdentity{
									JobID: jobID, Kind: job.EffectKindGenericDrive,
									DriveAttemptID: driveAttemptID, Ordinal: ordinal,
									Strategy: strategy, Revision: revision,
								},
								JobAttemptRevision: attempt, BrowserHolderGeneration: b.arbitration.generation(),
								SafetyDomainID: domain, LeaseUntil: b.now().UTC().Add(b.actionExpiry()),
								Authorization: job.EffectPermitEvent{Kind: "browser.provider_drive_epoch_started", Detail: map[string]any{
									"drive_attempt_id": driveAttemptID, "ordinal": ordinal,
									"strategy": strategy, "revision": revision, "safety_domain": domain,
								}},
							})
							exactReplay := permit != nil && permit.Status == job.EffectPermitHeld &&
								permit.JobAttemptRevision == attempt &&
								permit.BrowserHolderGeneration == b.arbitration.generation() &&
								permit.SafetyDomainID == domain
							switch {
							case acquireErr != nil && errors.Is(acquireErr, job.ErrEffectPermitBusy):
								outcome, detail = "stale", "effect lane is occupied"
							case acquireErr != nil && errors.Is(acquireErr, job.ErrEffectPermitStale):
								outcome, detail = "stale", "drive epoch authorization is stale"
							case acquireErr != nil:
								outcome, detail = "error", "provider drive epoch start could not be recorded"
							case permitOutcome == job.EffectPermitAcquired || (permitOutcome == job.EffectPermitDuplicate && exactReplay):
								// A lost response may be replayed exactly once:
								// same tuple, attempt, holder generation, and
								// safety domain, with the permit still held.
								outcome, detail = "started", ""
								// A live drive owns this job again; its own
								// result re-arms the outcome deadline.
								delete(b.driveOutcomeDue, jobID)
								delete(b.downloadDue, jobID)
							case permitOutcome == job.EffectPermitDuplicate:
								outcome, detail = "duplicate", "drive epoch was already resolved or fenced"
							case permitOutcome == job.EffectPermitBusyOutcome:
								outcome, detail = "stale", "effect lane is occupied"
							default:
								outcome, detail = "stale", "drive epoch is stale"
							}
						}
					}
				}
			}
			b.providerDriveEpochMu.Unlock()
		}
	}
	frame, err := b.frame(protocol.MsgProviderDriveEpochStartResult, jobID, protocol.ProviderDriveEpochStartResultPayload{
		RequestID: requestID, DriveAttemptID: driveAttemptID, Ordinal: ordinal, Strategy: strategy, Revision: revision, Outcome: outcome, Detail: detail,
	})
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

func (b *Bridge) providerDriveEpochResultForSession(ctx context.Context, jobID string, p *protocol.ProviderDriveEpochResultRequestPayload, currentHolder bool, downloads *downloadReply) ([]json.RawMessage, error) {
	var requestID, driveAttemptID, strategy, revision string
	var ordinal int64
	var outcome, detail string
	if p == nil {
		outcome, detail = "error", "malformed provider drive epoch tuple"
	} else {
		requestID, driveAttemptID, ordinal, strategy, revision = p.RequestID, p.DriveAttemptID, p.Ordinal, p.Strategy, p.Revision
		if !validProviderDriveEpochTuple(driveAttemptID, ordinal, strategy, revision) || p.Outcome == "" {
			outcome, detail = "error", "malformed provider drive epoch result"
		} else {
			b.providerDriveEpochMu.Lock()
			identity := job.EffectPermitIdentity{
				JobID: jobID, Kind: job.EffectKindGenericDrive,
				DriveAttemptID: driveAttemptID, Ordinal: ordinal,
				Strategy: strategy, Revision: revision,
			}
			permit, lookupErr := b.jobs.GetEffectPermitByIdentity(ctx, identity)
			if lookupErr != nil {
				outcome, detail = "error", "provider drive permit state is unavailable"
			} else if permit == nil {
				legacyErr := b.jobs.SettleLegacyEffectBlocker(ctx, job.LegacyEffectBlockerInput{
					Kind:  job.EffectKindGenericDrive,
					JobID: jobID, DriveAttemptID: driveAttemptID, Ordinal: ordinal,
					Strategy: strategy, Revision: revision,
				})
				switch {
				case legacyErr == nil:
					outcome, detail = "applied", ""
				case errors.Is(legacyErr, job.ErrEffectPermitStale):
					outcome, detail = "stale", "drive epoch result does not match a started tuple"
				default:
					outcome, detail = "error", "legacy drive epoch result could not be recorded"
				}
			} else {
				resultDetail := map[string]any{
					"drive_attempt_id": driveAttemptID, "ordinal": ordinal,
					"strategy": strategy, "revision": revision,
					"outcome": p.Outcome, "safety_domain": permit.SafetyDomainID,
				}
				if p.Detail != "" {
					resultDetail["detail"] = redactProviderDetail(p.Detail)
				}
				effectOutcome, effectDetail := p.Outcome, p.Detail
				var resultStateErr error
				if permit.Status == job.EffectPermitSettled {
					var events []map[string]any
					events, resultStateErr = b.jobs.Events(ctx, jobID)
					if durable, ok := providerDriveEpochResultDetail(events, providerDriveEpochKey(driveAttemptID, ordinal, strategy, revision)); ok {
						resultDetail = durable
						effectOutcome = stringDetail(durable, "outcome")
						effectDetail = stringDetail(durable, "detail")
					}
				}
				if resultStateErr != nil {
					outcome, detail = "error", "provider drive result state is unavailable"
				} else {
					required := []job.EffectPermitEvent{{Kind: "browser.provider_drive_epoch_result", Detail: resultDetail}}
					var currentAttempt int64
					var attemptErr error
					if currentHolder {
						currentAttempt, attemptErr = b.jobs.MaterializationAttemptRevision(ctx, jobID)
					}
					current := currentHolder && attemptErr == nil && permit.JobAttemptRevision == currentAttempt && permit.BrowserHolderGeneration == b.arbitration.generation()
					if attemptErr != nil {
						outcome, detail = "error", "provider drive attempt state is unavailable"
					} else {
						currentEvents := make([]job.EffectPermitEvent, 0, 2)
						if current && (providerDriveStrongOutcome(effectOutcome) || providerDriveStrongDetail(effectDetail)) {
							currentEvents = append(currentEvents, job.EffectPermitEvent{Kind: providerLatchEventKind, Detail: map[string]any{
								"kind": "no_positive_effects", "safety_domain": permit.SafetyDomainID,
							}})
						}
						if current && (effectOutcome == "not_pdf" || effectOutcome == "cancelled") {
							currentEvents = append(currentEvents, job.EffectPermitEvent{Kind: "browser.provider_drive_epoch_offered", Detail: map[string]any{
								"drive_attempt_id": driveAttemptID, "ordinal": ordinal + 1,
								"strategy": strategy, "revision": revision, "safety_domain": permit.SafetyDomainID,
							}})
						}
						settleGeneration := b.arbitration.generation()
						if !currentHolder {
							settleGeneration = -1
						}
						settledPermit, settleOutcome, settleErr := b.jobs.SettleEffectPermit(ctx, job.EffectPermitSettleInput{
							Identity:                       identity,
							RequiredEvents:                 required,
							CurrentAttemptRevision:         permit.JobAttemptRevision,
							CurrentBrowserHolderGeneration: settleGeneration,
							CurrentEvents:                  currentEvents,
						})
						switch {
						case settleErr != nil && errors.Is(settleErr, job.ErrEffectPermitStale):
							outcome, detail = "stale", "drive epoch result does not match a started tuple"
						case settleErr != nil:
							outcome, detail = "error", "provider drive epoch result could not be recorded"
						case settleOutcome == job.EffectPermitSettleDuplicate:
							outcome, detail = "duplicate", ""
						default:
							outcome, detail = "applied", ""
						}
						if currentHolder && settleErr == nil && settledPermit != nil && settledPermit.CurrentAtSettlement &&
							!settledPermit.OperatorOverridden &&
							(settleOutcome == job.EffectPermitApplied || settleOutcome == job.EffectPermitSettleDuplicate) {
							b.reofferPending[jobID] = true
						}
						if current && settleErr == nil && settleOutcome == job.EffectPermitApplied &&
							settledPermit != nil && settledPermit.CurrentAtSettlement && !settledPermit.OperatorOverridden {
							switch {
							case effectOutcome == "success":
								b.awaitClaimedDownload(ctx, settledPermit, downloads)
							case providerDriveResultAwaitsOutcome(effectOutcome):
								b.driveOutcomeDue[jobID] = driveOutcomeWait{
									due: b.now().Add(providerDriveOutcomeGrace), outcome: effectOutcome,
								}
							}
						}
					}
				}
			}
			b.providerDriveEpochMu.Unlock()
		}
	}
	frame, err := b.frame(protocol.MsgProviderDriveEpochResult, jobID, protocol.ProviderDriveEpochResultPayload{
		RequestID: requestID, DriveAttemptID: driveAttemptID, Ordinal: ordinal, Strategy: strategy, Revision: revision, Outcome: outcome, Detail: detail,
	})
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

func providerDriveEpochState(events []map[string]any, tuple string) (current string, started, applied, superseded bool, domain string) {
	for _, event := range events {
		d, _ := event["detail"].(map[string]any)
		eventTuple := providerDriveEpochKey(stringDetail(d, "drive_attempt_id"), int64(intDetail(d, "ordinal")), stringDetail(d, "strategy"), stringDetail(d, "revision"))
		switch event["kind"] {
		case "browser.provider_drive_epoch_offered":
			if validProviderDriveEpochTuple(stringDetail(d, "drive_attempt_id"), int64(intDetail(d, "ordinal")), stringDetail(d, "strategy"), stringDetail(d, "revision")) {
				current = eventTuple
				if eventTuple == tuple {
					domain = strings.TrimSpace(stringDetail(d, "safety_domain"))
				}
			}
		case "browser.provider_drive_epoch_superseded":
			if eventTuple == tuple {
				superseded = true
			}
		case "browser.provider_drive_epoch_started":
			if eventTuple == tuple {

				started = true
			}
		case "browser.provider_drive_epoch_result":
			if eventTuple == tuple {
				applied = true
			}
		}
	}
	return
}

func providerDriveEpochResultDetail(events []map[string]any, tuple string) (map[string]any, bool) {
	for _, event := range events {
		if event["kind"] != "browser.provider_drive_epoch_result" {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		strategy := stringDetail(detail, "strategy")
		revision := stringDetail(detail, "revision")
		if strategy == "" || revision == "" {
			continue
		}
		if providerDriveEpochKey(
			stringDetail(detail, "drive_attempt_id"),
			int64(intDetail(detail, "ordinal")),
			strategy,
			revision,
		) == tuple {
			return detail, true
		}
	}
	return nil, false
}

// providerDriveSafetyDomain derives the current provider safety domain only
// from durable provider-drive offer history. Client-supplied terms metadata is
// never a safety-domain authority.
func (b *Bridge) providerDriveSafetyDomain(ctx context.Context, jobID string) (string, error) {
	if b == nil || b.jobs == nil || strings.TrimSpace(jobID) == "" {
		return "", job.ErrMaterializationStale
	}
	events, err := b.jobs.Events(ctx, jobID)
	if err != nil {
		return "", err
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i]["kind"] != "browser.provider_drive_epoch_offered" {
			continue
		}
		detail, _ := events[i]["detail"].(map[string]any)
		if domain := strings.TrimSpace(stringDetail(detail, "safety_domain")); domain != "" {
			return domain, nil
		}
	}
	return "", job.ErrMaterializationStale
}

func (b *Bridge) termsEffectStart(ctx context.Context, jobID string, p *protocol.TermsEffectStartRequestPayload) ([]json.RawMessage, error) {
	requestID := ""
	var outcome, detail string
	var permitID, occurrenceID string
	if p != nil {
		requestID = p.RequestID
	}
	if !b.effectPermitAvailable() {
		outcome, detail = "unsupported", "durable effect permits are not negotiated by the current holder"
	} else if p == nil {
		outcome, detail = "error", "terms effect request is missing"
	} else if authorized, authErr := b.providerDriveEpochAuthorized(ctx, jobID, ""); authErr != nil {
		outcome, detail = "error", "terms effect handoff state is unavailable"
	} else if !authorized {
		outcome, detail = "stale", "terms effect handoff is no longer live"
	} else {
		attempt, attemptErr := b.jobs.MaterializationAttemptRevision(ctx, jobID)
		if attemptErr != nil {
			outcome, detail = "error", "terms effect attempt state is unavailable"
		} else {
			domain, domainErr := b.providerDriveSafetyDomain(ctx, jobID)
			if domainErr != nil {
				if errors.Is(domainErr, job.ErrMaterializationStale) {
					outcome, detail = "stale", "terms effect has no current provider safety domain"
				} else {
					outcome, detail = "error", "terms effect safety domain is unavailable"
				}
			} else if reason := b.controlSuppression(domain, p.AdapterID+"@"+p.AdapterVersion, nil); reason != "" {
				outcome, detail = "unsupported", controlRefusalDetail(reason)
			} else {
				key, keyErr := b.jobs.InstitutionAuthorityKey(ctx)
				if keyErr != nil {
					outcome, detail = "error", "terms effect authority is unavailable"
				} else {
					occurrenceID = materializationMAC(key, "terms_occurrence", jobID, p.AdapterID, p.AdapterVersion, p.AuthorityDigest)
					identity := job.EffectPermitIdentity{
						JobID: jobID, Kind: job.EffectKindTerms,
						TermsOccurrenceID: occurrenceID,
					}
					permit, acquireOutcome, acquireErr := b.jobs.AcquireEffectPermit(ctx, job.EffectPermitAcquireInput{
						Identity: identity, JobAttemptRevision: attempt,
						BrowserHolderGeneration: b.arbitration.generation(), SafetyDomainID: domain,
						LeaseUntil: b.now().UTC().Add(b.actionExpiry()),
						Authorization: job.EffectPermitEvent{Kind: "browser.terms_effect_authorized", Detail: map[string]any{
							"terms_occurrence_id": occurrenceID,
							"adapter_id":          p.AdapterID, "adapter_version": p.AdapterVersion,
							"authority_digest": p.AuthorityDigest, "safety_domain": domain,
						}},
					})
					switch {
					case acquireErr != nil && errors.Is(acquireErr, job.ErrEffectPermitBusy):
						outcome, detail = "busy", "the effect lane is occupied"
					case acquireErr != nil && errors.Is(acquireErr, job.ErrEffectPermitStale):
						outcome, detail = "stale", "the terms effect authorization fence was lost"
					case acquireErr != nil:
						outcome, detail = "error", "terms effect authorization is unavailable"
					case acquireOutcome == job.EffectPermitAcquired:
						outcome, detail, permitID = "started", "", permit.ID
					case acquireOutcome == job.EffectPermitDuplicate &&
						permit.Status == job.EffectPermitHeld &&
						permit.JobAttemptRevision == attempt &&
						permit.BrowserHolderGeneration == b.arbitration.generation() &&
						permit.SafetyDomainID == domain:
						// The start response may have been lost before the
						// extension persisted the tuple. Re-issue the same
						// authorization only to its original holder and
						// attempt; the extension's effect governor serializes
						// live callers, and no new permit is minted.
						outcome, detail, permitID = "started", "", permit.ID
					case acquireOutcome == job.EffectPermitDuplicate:
						outcome, detail = "duplicate", "terms effect was already resolved or fenced"
					case acquireOutcome == job.EffectPermitBusyOutcome:
						outcome, detail = "busy", "the effect lane is occupied"
					default:
						outcome, detail = "stale", "terms effect authorization is stale"
					}
				}
			}
		}
	}
	result := protocol.TermsEffectStartResultPayload{
		RequestID: requestID, Outcome: outcome, Detail: truncate(detail, 500),
	}
	if outcome == "started" {
		result.PermitID, result.TermsOccurrenceID = permitID, occurrenceID
	}
	frame, err := b.frame(protocol.MsgTermsEffectStartResult, jobID, result)
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

func (b *Bridge) termsEffectResult(ctx context.Context, jobID string, p *protocol.TermsEffectResultRequestPayload) ([]json.RawMessage, error) {
	requestID := ""
	permitID, occurrenceID := "", ""
	var outcome, detail string
	if p != nil {
		requestID, permitID, occurrenceID = p.RequestID, p.PermitID, p.TermsOccurrenceID
	}
	if p == nil {
		outcome, detail = "error", "terms effect result is missing"
	} else {
		permit, lookupErr := b.jobs.GetEffectPermit(ctx, p.PermitID)
		switch {
		case lookupErr != nil:
			outcome, detail = "error", "terms effect permit state is unavailable"
		case permit == nil || permit.Kind != job.EffectKindTerms || permit.JobID != jobID ||
			permit.TermsOccurrenceID != p.TermsOccurrenceID:
			outcome, detail = "stale", "terms effect result does not match a permit"
		default:
			_, settleOutcome, settleErr := b.jobs.SettleEffectPermit(ctx, job.EffectPermitSettleInput{
				Identity: job.EffectPermitIdentity{
					JobID: jobID, Kind: job.EffectKindTerms,
					TermsOccurrenceID: p.TermsOccurrenceID,
				},
				RequiredEvents: []job.EffectPermitEvent{{Kind: "browser.terms_effect_result", Detail: map[string]any{
					"permit_id": permit.ID, "terms_occurrence_id": permit.TermsOccurrenceID,
					"outcome": p.Outcome,
				}}},
			})
			switch {
			case settleErr != nil && errors.Is(settleErr, job.ErrEffectPermitStale):
				outcome, detail = "stale", "terms effect result does not match a permit"
			case settleErr != nil:
				outcome, detail = "error", "terms effect result could not be recorded"
			case settleOutcome == job.EffectPermitSettleDuplicate:
				outcome, detail = "duplicate", ""
			default:
				outcome, detail = "applied", ""
			}
		}
	}
	frame, err := b.frame(protocol.MsgTermsEffectResult, jobID, protocol.TermsEffectResultPayload{
		RequestID: requestID, PermitID: permitID, TermsOccurrenceID: occurrenceID,
		Outcome: outcome, Detail: truncate(detail, 500),
	})
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

// providerDriveOutcomeGrace bounds the gap between a generic drive's terminal
// result and the provider outcome that ends its handoff. The extension sends
// the outcome right after the result is applied (an agent that takes over a
// candidate settles only when it stops), so this covers transport and a tab
// lookup, not a drive.
const providerDriveOutcomeGrace = 30 * time.Second

type driveOutcomeWait struct {
	due     time.Time
	outcome string
}

// providerDriveResultAwaitsOutcome reports whether a generic drive result
// ends the drive without a daemon successor. not_pdf and cancelled append the
// next ordinal, and success hands off to delivery; every other result leaves
// the extension owing one provider outcome.
func providerDriveResultAwaitsOutcome(outcome string) bool {
	switch outcome {
	case "success", "not_pdf", "cancelled":
		return false
	default:
		return true
	}
}

// retireSilentProviderDrives ends generic drives whose terminal result was
// followed by no provider outcome within providerDriveOutcomeGrace. The
// provider outcome is what retires the navigated claim and resolves the
// handoff; without it the claim holds its safety domain until lease expiry.
// Measured live 2026-09-23 (job_2c3c6f40ad69e1e4282a272d25): an `html`
// result on a Nature page, then silence, kept publisher:doi.org held for the
// whole 30-minute lease while two sibling papers were never authorized. The
// daemon records the ending the extension owed, through the one outcome path.
func (b *Bridge) retireSilentProviderDrives(ctx context.Context) {
	now := b.now()
	for jobID, wait := range b.driveOutcomeDue {
		if now.Before(wait.due) {
			continue
		}
		delete(b.driveOutcomeDue, jobID)
		row, err := b.jobs.Get(ctx, jobID)
		if err != nil || row.State != job.StateAwaitingHuman {
			continue
		}
		actions, err := b.jobs.ListOpenHumanActionsForJobs(ctx, []string{jobID})
		if err != nil || !slices.ContainsFunc(actions, func(a job.HumanAction) bool { return a.Kind == handoffActionKind }) {
			continue
		}
		outcome := "ui_changed"
		if wait.outcome == "wrong_work" {
			outcome = "wrong_work"
		}
		detail := fmt.Sprintf("papio daemon: no provider outcome followed the generic drive's %s result within %s; the drive ended", wait.outcome, providerDriveOutcomeGrace)
		msgID := fmt.Sprintf("drive-outcome-silence-%s-%d", jobID, wait.due.UnixNano())
		if err := b.outcome(ctx, jobID, msgID, &protocol.ProviderOutcomePayload{Outcome: outcome, Detail: detail}); err != nil {
			log.Printf("papio: ending silent provider drive for %s: %v", jobID, err)
			continue
		}
		log.Printf("papio: ended provider drive for %s: no provider outcome followed its %s result within %s", jobID, wait.outcome, providerDriveOutcomeGrace)
	}
}

func providerDriveStrongOutcome(outcome string) bool {
	switch outcome {
	case "wrong_work", "validation_failed", "failed_validation", "unexpected_effect", "envelope_invalid", "invalid_envelope":
		return true
	default:
		return false
	}
}

func providerDriveStrongDetail(detail string) bool {
	lower := strings.ToLower(detail)
	return strings.Contains(lower, "validation") ||
		strings.Contains(lower, "envelope") ||
		strings.Contains(lower, "unexpected effect")
}

func providerDriveEpochKey(driveAttemptID string, ordinal int64, strategy, revision string) string {
	return driveAttemptID + "\x00" + strconv.FormatInt(ordinal, 10) + "\x00" + strategy + "\x00" + revision
}
func validProviderDriveEpochTuple(driveAttemptID string, ordinal int64, strategy, revision string) bool {
	return driveAttemptID != "" && ordinal >= 0 && strategy != "" && revision != ""
}

// handoffLink mints the same fresh route used by `papio actions open`.
// Routine misses are returned as structured outcomes; only frame construction
// can return a transport error.
func (b *Bridge) handoffLink(ctx context.Context, request *protocol.HandoffLinkRequestPayload) ([]json.RawMessage, error) {
	result := func(outcome, detail, target string) ([]json.RawMessage, error) {
		frame, err := b.frame(protocol.MsgHandoffLinkResult, "", protocol.HandoffLinkResultPayload{
			RequestID: request.RequestID,
			Outcome:   outcome,
			URL:       target,
			Detail:    truncate(detail, 1000),
		})
		if err != nil {
			return nil, err
		}
		return []json.RawMessage{frame}, nil
	}
	if b.jobs == nil {
		return result("unavailable", "handoff links are temporarily unavailable", "")
	}
	var authorized []json.RawMessage
	var frameErr error
	var frameOutcome, frameDetail, frameTarget string
	// WithOpenRouteJob, not WithOpenHandoffJob: a manual download needs the
	// same freshly minted route, and this mint is per-gesture and returns the
	// URL to the caller rather than opening anything itself.
	err := b.jobs.WithOpenRouteJob(ctx, request.JobID, func(open job.OpenHandoffJob) error {
		setResult := func(outcome, detail, target string) error {
			frameOutcome, frameDetail, frameTarget = outcome, detail, target
			authorized, frameErr = result(outcome, detail, target)
			return frameErr
		}
		target, ok := b.resolveHumanActionURL(open.Action, open.Row)
		if !ok {
			return setResult("not_openurl", "no usable handoff URL is configured for this job", "")
		}
		target, ok = protocol.WireURL(target)
		if !ok {
			return setResult("unavailable", "the generated handoff URL is unavailable", "")
		}
		return setResult("opened", "", target)
	})
	if err == nil {
		return authorized, nil
	}
	if frameErr != nil {
		// Keep frame construction inside the authorization transaction so an
		// action cannot close before an "opened" response exists. Rebuilding
		// only the already-failed frame here preserves the direct frame-builder
		// error shape pinned by failclosed_test; no response can escape.
		return result(frameOutcome, frameDetail, frameTarget)
	}
	if errors.Is(err, sql.ErrNoRows) {
		// A second read exists only to make routine refusal copy precise; it
		// can never mint a URL.
		row, getErr := b.jobs.Get(ctx, request.JobID)
		if errors.Is(getErr, sql.ErrNoRows) {
			return result("job_gone", "the requested job is no longer available", "")
		}
		if getErr != nil {
			return result("unavailable", "handoff links are temporarily unavailable", "")
		}
		if row.State != job.StateAwaitingHuman {
			return result("not_open_action", "the job is no longer awaiting a handoff", "")
		}
		return result("not_open_action", "the job has no open handoff action", "")
	}
	return result("unavailable", "handoff links are temporarily unavailable", "")
}

// pageCapHostRE validates the page-capture ingress host as a bare origin
// (hostname + optional :port, no scheme/path/query/spaces). It must stay in
// lock-step with captures.captureHostRE — the same grammar the store uses to
// guarantee injective bucketing — so validated hosts round-trip faithfully.
var pageCapHostRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*(:[0-9]{1,5})?$`)

func isValidPageCaptureHost(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	if strings.ContainsAny(host, " /?#") || strings.Contains(host, "://") {
		return false
	}
	return pageCapHostRE.MatchString(host)
}

// pageCaptureStorer is the subset of *captures.Store that page-capture
// ingress uses. It is an interface so a test can substitute a store whose
// write blocks: proving that the write no longer runs under b.mu is
// otherwise only reachable with a genuinely slow disk.
type pageCaptureStorer interface {
	StoreSanitizedPinned(ctx context.Context, jobID, host, scenario, adapterID, adapterVersion string, html []byte) (string, error)
	ReleaseJob(ctx context.Context, jobID string) error
}

// pageCaptureStore resolves the page-capture write target. The seam field is
// nil in production, and the fallback goes through the concrete typed field
// on purpose: assigning a nil *captures.Store into an interface field would
// yield a non-nil interface wrapping a nil pointer, defeating the
// captures-disabled check below.
func (b *Bridge) pageCaptureStore() pageCaptureStorer {
	if b.pageCaptures != nil {
		return b.pageCaptures
	}
	if b.captureStore == nil {
		return nil
	}
	return b.captureStore
}

// pageCapture treats diagnostic content failures as local losses: disconnecting
// the native session over a bad fixture would discard the handoff it was meant
// to help diagnose.
//
// The caller holds b.mu (dispatch runs inside one Sync batch), and this
// function releases it around every durable write. The capture payload is
// bounded (2 MiB decompressed) but the write DURATION is not: the store does
// MkdirAll, a path scan, two fsynced atomic writes, pin/index writes and a
// per-host prune that stats every file for the host. Holding the session lock
// across that makes a slow disk present to the user as session loss, because
// Sessions/Claim/Capture/AnyFocused and every other Sync queue behind the
// same mutex — the same failure class AGENTS.md records for adoption scans
// wedging every daemon RPC. b.mu is held again on return, so Sync's own
// invariants are unchanged; its scheduler window (see Sync) is the precedent.
func (b *Bridge) pageCapture(ctx context.Context, sessionID, jobID string, payload *protocol.PageCapturePayload) {
	store := b.pageCaptureStore()
	if !b.cfg.Captures.Enabled || store == nil {
		return
	}
	if !isValidPageCaptureHost(payload.Host) {
		log.Printf("papio: ignoring page capture with invalid host %q", payload.Host)
		if pending := b.pendingCaptures[sessionID]; pending != nil && payload.RequestID != "" && pending.payload.RequestID == payload.RequestID {
			delete(b.pendingCaptures, sessionID)
			pending.result <- CaptureResult{
				RequestID: pending.payload.RequestID,
				Outcome:   "not_permitted",
				Detail:    "page capture host must be a bare origin (hostname, optional port)",
			}
		}
		return
	}
	html, err := decodePageCapture(payload)
	if err != nil {
		log.Printf("papio: ignoring page capture from %s: %v", payload.Host, err)
		return
	}
	// Correlate strictly on the echoed request id. A requested capture carries
	// the RequestID of the page_capture_request it answers; an UNSOLICITED one
	// (the developer capture panel's captureFixture, which answers no pending
	// request at all) carries none, so it can no longer satisfy a
	// CLI-initiated `papio adapter capture` waiting on the same session for
	// the same provider/scenario and hand that caller the wrong file path
	// (papio-85a7420f4cd2564f). This is the same key page_capture_request_result
	// already correlates on, so both halves of one requested capture now bind
	// through one identity.
	//
	// No provider+scenario fallback: that pair is exactly the ambiguous match
	// this replaces, and keeping it as a backstop would reopen the bug for
	// every frame that omits the id. Matching the pending request's
	// REQUESTED-URL host against payload.Host is not an alternative either —
	// it was tried and reverted (bc3f4b2). payload.Host comes from the content
	// frame's location.origin, the host the tab actually LANDED on, so any
	// ordinary cross-host redirect (www canonicalization, a CDN host swap, an
	// SSO round-trip) makes the two differ and turns a real "captured" into a
	// reported "nav_failed" with no path.
	//
	// The correlation is resolved HERE, under the lock, and revalidated after
	// the write: identity is only meaningful as of a single critical section.
	var pending *pendingPageCapture
	if candidate := b.pendingCaptures[sessionID]; candidate != nil &&
		payload.RequestID != "" &&
		candidate.payload.RequestID == payload.RequestID {
		pending = candidate
	}
	epochAtStore := b.arbitration.generation()

	b.mu.Unlock()
	path, storeErr := store.StoreSanitizedPinned(ctx, jobID, payload.Host, payload.Scenario, payload.AdapterID, payload.AdapterVersion, html)
	b.mu.Lock()
	if storeErr != nil {
		log.Printf("papio: storing page capture from %s: %v", payload.Host, storeErr)
		return
	}
	// Revalidate the identity the write was started for. release() drops the
	// pending capture and sets the generation to the vacancy sentinel, promote()
	// takes a fresh durable generation, and Capture's timeout arm deletes the
	// pending entry — any of which can happen inside the window above. Entry
	// identity keeps pending.path off a NEW request; the epoch additionally
	// keeps this capture's receipt off a REPLACEMENT holder's job.
	staleCorrelation := pending != nil &&
		(b.pendingCaptures[sessionID] != pending || pending.payload.RequestID != payload.RequestID)
	if b.arbitration.generation() != epochAtStore || staleCorrelation {
		log.Printf("papio: discarding page capture from %s: the request it answers is no longer current", payload.Host)
		b.releaseStoredCaptureUnlocked(ctx, store, jobID)
		return
	}
	if pending != nil {
		pending.path = path
	}
	if jobID == "" || b.jobs == nil {
		return
	}
	detail := map[string]any{
		"host":            payload.Host,
		"scenario":        payload.Scenario,
		"adapter_id":      payload.AdapterID,
		"adapter_version": payload.AdapterVersion,
		"path":            path,
		"size_bytes":      len(html),
	}
	b.mu.Unlock()
	recordErr := b.jobs.RecordEvent(ctx, jobID, "browser.page_capture", detail)
	b.mu.Lock()
	if recordErr != nil {
		log.Printf("papio: recording page capture for job %s: %v", jobID, recordErr)
	}
}

// releaseStoredCaptureUnlocked drops the provisional lease on a capture whose
// correlation expired while it was being written. Without it the pinned file
// would survive every prune with no request and no receipt to claim it. The
// caller holds b.mu; it is released around the write and held again on return.
func (b *Bridge) releaseStoredCaptureUnlocked(ctx context.Context, store pageCaptureStorer, jobID string) {
	if jobID == "" {
		return // an unpinned capture is ordinary prunable diagnostic content
	}
	b.mu.Unlock()
	err := store.ReleaseJob(ctx, jobID)
	b.mu.Lock()
	if err != nil {
		log.Printf("papio: releasing discarded page capture for job %s: %v", jobID, err)
	}
}

func decodePageCapture(payload *protocol.PageCapturePayload) ([]byte, error) {
	const maxPageCaptureBytes int64 = 2 << 20
	if payload.Bytes < 1 || payload.Bytes > maxPageCaptureBytes {
		return nil, fmt.Errorf("declared page capture size %d is out of range", payload.Bytes)
	}
	compressed, err := base64.StdEncoding.Strict().DecodeString(payload.Body)
	if err != nil {
		return nil, fmt.Errorf("decoding page capture body: %w", err)
	}
	reader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, fmt.Errorf("opening page capture gzip body: %w", err)
	}
	html, err := io.ReadAll(io.LimitReader(reader, payload.Bytes+1))
	if err != nil {
		_ = reader.Close()
		return nil, fmt.Errorf("reading page capture gzip body: %w", err)
	}
	if err := reader.Close(); err != nil {
		return nil, fmt.Errorf("closing page capture gzip body: %w", err)
	}
	if int64(len(html)) != payload.Bytes {
		return nil, fmt.Errorf("decoded page capture size %d does not match declared %d", len(html), payload.Bytes)
	}
	return html, nil
}

// handleHello arbitrates a hello from sessionID. The holder keeps the
// session; a hello from another browser waits as pending unless the holder
// has gone silent. Legacy hosts (no session_id) cannot be arbitrated and keep
// the historical last-hello-wins behavior in both directions.
func (b *Bridge) handleHello(sessionID string, p *protocol.HelloPayload) ([]json.RawMessage, error) {
	now := b.now()
	session := &browserSession{
		ID:                          sessionID,
		ExtensionVersion:            p.ExtensionVersion,
		Browser:                     p.Browser,
		AdapterVersions:             p.AdapterVersions,
		Features:                    slices.Clone(p.Features),
		HelloAt:                     now,
		LastSyncAt:                  now,
		Outdated:                    compareVersion(p.ExtensionVersion, MinExtensionVersion) < 0,
		affinity:                    b.hostDeclared[sessionID].affinity,
		adapterUpgradeRepairPending: len(p.AdapterVersions) != 0,
	}
	decision := b.arbitration.hello(session, now, b.materializationGenerationUnavailable.Load())
	if decision.role == sessionRolePending {
		holder := b.arbitration.holderSession()
		log.Printf("papio: browser session %s (v%s) denied: session held by %s (v%s)",
			shortSession(sessionID), session.ExtensionVersion, shortSession(holder.ID), holder.ExtensionVersion)
		busy, err := b.sessionBusy("")
		if err != nil {
			return nil, err
		}
		// An extension without session roles reads any hello_ack as holdership
		// and the released one rejects the role field outright, so it hears
		// only the refusal.
		if compareVersion(session.ExtensionVersion, SessionRolesMinExtensionVersion) < 0 {
			return busy, nil
		}
		// Ack first, then refuse holdership. A pending browser still serves
		// user-initiated, holder-independent requests.
		ack, err := b.helloAck(sessionRolePending, session.ExtensionVersion, session.Features, b.hostDeclared[sessionID].features...)
		if err != nil {
			return nil, err
		}
		return append([]json.RawMessage{ack}, busy...), nil
	}

	transition := decision.transition
	if decision.releasedForReload {
		b.finishReloadRelease(transition.previous)
	}
	if transition.previous != nil && transition.previous.ID != sessionID && !decision.releasedForReload {
		log.Printf("papio: browser session %s (v%s) took over from previous holder",
			shortSession(sessionID), session.ExtensionVersion)
	}
	if transition.generationErr != nil {
		b.materializationAuthorityUncertain = true
		b.materializationGenerationUnavailable.Store(true)
		log.Printf("papio: materialization holder generation unavailable: %v", transition.generationErr)
	} else if transition.generationAttempted {
		b.materializationGenerationUnavailable.Store(false)
	}
	if transition.changed {
		b.resetSessionEvidence()
		b.materializationScheduleCursor = job.CandidateScheduleCursor{}
		b.scheduleCursorPending = job.CandidateScheduleCursor{}
		b.scheduleHasMorePending = false
		b.materializationScheduleBlocked = false
		b.materializationScheduleProcessed = false
		b.materializationScheduleInFlight = false
		b.materializationScheduleVersion++
	}
	b.materializationRecoveryPending = true
	b.offered = map[string]bool{}
	b.queuedOffers = map[string]bool{}
	b.rediscovering = nil
	b.permissionOffers = nil
	b.cancelSent = map[string]bool{}
	b.cancelAnnounced = map[string]bool{}
	// Offers made to the departed browser no longer occupy the offer budget.
	// Their jobs stay tracked, so a cancel recorded in between is still sent.
	b.materializationTracked = map[string]bool{}
	for id := range b.materializationOffered {
		b.materializationTracked[id] = true
	}
	b.materializationOffered = map[string]materializationOffer{}
	// The owed focus frame goes to this new holder too; see applyPromotion.
	b.focusSent = map[string]bool{}
	b.authReleased = map[int64]bool{}
	b.confirmedQueue = nil
	b.reofferPending = map[string]bool{}
	b.discardQueuedReoffers()
	b.reofferSourceJobID = map[string]string{}
	b.lastPacedHeld = 0
	if b.jobs != nil {
		key, keyErr := b.jobs.InstitutionAuthorityKey(context.Background())
		if keyErr != nil {
			b.materializationProfileAuthorityUnavailable = true
			b.materializationAuthorityUncertain = true
			log.Printf("papio: institution materialization authority key unavailable: %v", keyErr)
		} else if profileErr := b.reconcileMaterializationProfiles(context.Background(), key); profileErr != nil {
			b.materializationProfileAuthorityUnavailable = true
			b.materializationAuthorityUncertain = true
			log.Printf("papio: institution profile reconciliation failed: %v", profileErr)
		} else {
			b.materializationProfileAuthorityUnavailable = false
			b.reconcileMaterializationGeneration(context.Background())
		}
	}
	if session.Outdated {
		return b.extensionOutdatedError()
	}
	ack, err := b.helloAck(sessionRoleHolder, session.ExtensionVersion, session.Features, b.hostDeclared[sessionID].features...)
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{ack}, nil
}

// sessionByID resolves holder or pending. The caller holds b.mu.
func (b *Bridge) sessionByID(sessionID string) *browserSession {
	return b.arbitration.session(sessionID)
}

// sessionBusy tells a non-holder browser who owns the bridge and how to
// switch. Delivered as an ordinary error frame so old extensions log it
// instead of breaking.
func (b *Bridge) sessionBusy(jobID string) ([]json.RawMessage, error) {
	holderVersion := b.arbitration.holderVersion()
	frame, err := b.frame(protocol.MsgError, jobID, protocol.ErrorPayload{
		Code:    "session_busy",
		Message: "another browser holds the papio session (v" + holderVersion + "); run 'papio browser sessions' then 'papio browser use' to switch",
	})
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

// triageSnapshot answers only an explicit request. It progressively lowers the
// requested page size before framing so a maximal page cannot breach the native
// messaging cap; each retry asks the service for a real page so its cursor
// remains valid for exactly the returned item count.
func (b *Bridge) triageSnapshot(ctx context.Context, request *protocol.TriageSnapshotRequestPayload) ([]json.RawMessage, error) {
	if b.triage == nil {
		return b.unavailable(request.RequestID, "triage_unavailable", "the triage inbox is temporarily unavailable", "triage snapshot", nil)
	}
	limit := request.Limit
	if limit == 0 {
		limit = 50
	}
	for {
		snapshot, err := b.triage.Snapshot(ctx, triage.SnapshotRequest{Limit: int(limit), Cursor: request.Cursor, Schema: int(request.SchemaVersions[0])})
		if err != nil {
			return b.unavailable(request.RequestID, "triage_unavailable", "the triage inbox is temporarily unavailable", "triage snapshot", err)
		}
		payload := b.triageSnapshotPayload(ctx, request.RequestID, request.SchemaVersions[0], snapshot)
		size, fits := b.frameSize(protocol.MsgTriageSnapshotResponse, payload)
		if fits {
			frame, err := b.frame(protocol.MsgTriageSnapshotResponse, "", payload)
			if err != nil {
				return nil, err
			}
			return []json.RawMessage{frame}, nil
		}
		if len(snapshot.Items) <= 1 {
			return b.unavailable(request.RequestID, "triage_snapshot_too_large", "the triage inbox item is too large to display", "triage snapshot",
				fmt.Errorf("triage snapshot item exceeds browser frame cap %d", protocol.MaxBrowserMessageBytes))
		}
		limit = int64(nextSnapshotLimit(len(snapshot.Items), size))
	}
}

// nextSnapshotLimit proposes the page size to retry an overflowing snapshot
// with. Retiring one item per pass is what this replaces, and it was quadratic
// in the worst case: every pass re-queries the service AND re-validates every
// surviving item through a full protocol round trip, so a page three times over
// the cap paid ~2/3 of len(items)^2 validations to walk down one item at a time.
// Scaling by the observed overage lands on a fitting page in a pass or two.
//
// This changes only how fast the search converges, never what ships: the caller
// still asks the service for a real page at the proposed size and still
// re-validates and re-measures it, so an estimate that is too generous simply
// costs one more pass. The floor of one guarantees progress, and the caller
// refuses a single item that cannot fit on its own.
func nextSnapshotLimit(items, size int) int {
	if items <= 1 || size <= 0 {
		return 1
	}
	scaled := items * protocol.MaxBrowserMessageBytes / size
	if scaled >= items {
		scaled = items - 1
	}
	if scaled < 1 {
		scaled = 1
	}
	return scaled
}

// triageSnapshotPayload builds one schema's wire shape from a triage
// snapshot. Schema 3 additionally populates attention/route_class/
// auth_requirement (dev/post-build-followups.md item 7) and, for a
// document_delivery human_action, looks up its live delivery_requests row.
// Lookup failures are intentionally represented by an absent optional
// delivery field; outbound frame-construction errors remain fatal to the
// request.
func (b *Bridge) triageSnapshotPayload(ctx context.Context, requestID string, schema int64, snapshot triage.Snapshot) protocol.TriageSnapshotResponsePayload {
	items := make([]protocol.TriageSnapshotItem, 0, len(snapshot.Items))
	counts := triageCountsPayload(snapshot.Counts)
	if schema < 5 {
		counts.TurnsRequired, counts.TurnsWorking = nil, nil
		counts.FamilyBreakdownComplete, counts.RequiredTurnsComplete = nil, nil
		counts.FamilyRuns, counts.RequiredTurns = nil, nil
	}
	omit := func(item protocol.TriageSnapshotItem, reason error) {
		log.Printf("papio: omitting triage snapshot item %s: %v",
			triageSnapshotItemIdentity(item), reason)
		// v4 counts are global and floor-bound, while legacy counts are
		// frame-identity counts, so omission decrements only the latter.
		counts = triageCountsAfterOmission(counts, item, schema)
	}
	for _, item := range snapshot.Items {
		payload := protocol.TriageSnapshotItem{
			Kind: item.Kind, ID: item.ID, Rank: int64(item.Rank), Title: item.Title,
			Facts: triageFacts(item.Facts), Links: triageLinks(item.Links), Ops: append([]string(nil), item.Ops...),
		}
		switch item.Kind {
		case triage.KindWatchHit:
			hit := item.WatchHit
			if hit != nil {
				payload.Work = &protocol.TriageWork{
					DOI: hit.Work.DOI, Title: hit.Work.Title, Authors: hit.Work.Authors,
					Year: int64(hit.Work.Year), IsOA: hit.Work.IsOA,
				}
				payload.Abstract = hit.Abstract
				payload.Watches = make([]protocol.TriageWatch, 0, len(hit.Watches))
				for _, watched := range hit.Watches {
					payload.Watches = append(payload.Watches, protocol.TriageWatch{ID: watched.ID, Label: watched.Label})
				}
				payload.FirstSeenAt = hit.FirstSeenAt
			}
			if schema >= 3 {
				// A new watch hit is informational — nothing is blocked, and
				// papio is not doing anything on the operator's behalf yet.
				payload.Attention = "advisory"
			}
		case triage.KindHumanAction:
			action := item.HumanAction
			if action != nil {
				payload.ActionID, payload.JobID = action.ActionID, action.JobID
				payload.ActionKind, payload.JobState = action.ActionKind, action.JobState
			}
			// Schema 3's route_class vocabulary is closed. An unrepresentable
			// action kind must be omitted rather than invalidating the whole
			// snapshot frame.
			if action != nil && schema == 3 && !slices.Contains(protocol.TriageRouteClasses(), action.ActionKind) {
				omit(payload, fmt.Errorf("human_action.route_class %q is not representable in schema 3", action.ActionKind))
				continue
			}
			if action != nil && schema >= 5 && !slices.Contains(protocol.TriageRouteClassesV5(), action.ActionKind) {
				omit(payload, fmt.Errorf("human_action.route_class %q is not representable in schema 5", action.ActionKind))
				continue
			}
			if action != nil {
				payload.ActionID, payload.JobID = action.ActionID, action.JobID
				payload.ActionKind, payload.JobState = action.ActionKind, action.JobState
				payload.Revision, payload.SHA256, payload.SizeBytes = action.Revision, action.SHA256, action.SizeBytes
				if schema >= 6 {
					payload.ReviewEvidence = action.ReviewEvidence
				}
				if schema >= 2 && action.BlockedBy != "" {
					payload.RequiresAuth, payload.BlockedBy = action.RequiresAuth, action.BlockedBy
				}
				if schema >= 3 {
					payload.RouteClass = action.ActionKind
					payload.AuthRequirement = triageAuthRequirement(action.RequiresAuth)
					if action.ActionKind == job.ActionKindDocumentDelivery {
						payload.Delivery = b.triageDeliveryFor(ctx, action.JobID)
						// Decision 4's three named reconciliation operations
						// replace the generic dismiss/open ops a document_delivery
						// action would otherwise inherit — the delivery
						// sub-object already carries the request to display,
						// and there is no generic "open" destination.
						payload.Ops = []string{"open_request_history", "confirm_request_exists", "confirm_request_absent"}
					}
					payload.Attention = triageHumanActionAttention(action, payload.Delivery)
					if schema >= 5 && item.Family != nil {
						payload.RunKey, payload.NextActor = item.Family.RunKey, item.Family.NextActor
						payload.GuidanceVariant, payload.OperationVariant = item.Family.GuidanceVariant, item.Family.OperationVariant
					}
				}
			}
		case triage.KindRetraction:
			retraction := item.Retraction
			if retraction != nil {
				payload.DOI, payload.Nature = retraction.DOI, retraction.Nature
				payload.NoticedAt = retraction.NoticedAt.UTC().Format(time.RFC3339Nano)
				payload.NoticeDOI = retraction.NoticeDOI
			}
			if schema >= 3 {
				// A retraction/correction/concern notice: informational, not
				// blocking anything (r5's "integrity notice = advisory").
				payload.Attention = "advisory"
			}
		case triage.KindPdfGrab:
			if schema < 4 || item.PdfGrab == nil {
				continue
			}
			payload.Kind = triage.KindPdfGrab
			payload.Label = item.Title
			payload.Grab = &protocol.TriageGrab{GrabID: item.PdfGrab.GrabID, State: item.PdfGrab.State}
			payload.RouteClass = "pdf_identifier_needed"
			payload.BlockedBy = "identifier_missing"
			payload.Attention = "required"
			payload.Ops = []string{"provide_identifier", "dismiss"}
			if schema >= 5 && item.Family != nil {
				payload.RunKey, payload.NextActor = item.Family.RunKey, item.Family.NextActor
				payload.GuidanceVariant, payload.OperationVariant = item.Family.GuidanceVariant, item.Family.OperationVariant
			}
		}
		if reason := triageSnapshotItemValidationError(schema, payload); reason != nil {
			omit(payload, reason)
			continue
		}
		items = append(items, payload)
	}
	return protocol.TriageSnapshotResponsePayload{
		RequestID: requestID, Schema: schema, GeneratedAt: snapshot.GeneratedAt,
		Counts: counts, Items: items, Cursor: snapshot.Cursor,
		HasMore: snapshot.HasMore, UnsupportedItemsCount: int64(snapshot.UnsupportedItemsCount),
	}
}

// triageAuthRequirement is ADR-0016 Decision 4's tri-state carrier, derived
// from the existing RequiresAuth pointer without changing what that pointer
// means: nil is "unknown" (no auth classification has been observed for
// this action yet), and a non-nil value is the classified read.
func triageAuthRequirement(requiresAuth *bool) string {
	if requiresAuth == nil {
		return "unknown"
	}
	if *requiresAuth {
		return "true"
	}
	return "false"
}

func triageSnapshotItemIdentity(item protocol.TriageSnapshotItem) string {
	if item.ActionID > 0 {
		return fmt.Sprintf("action_id=%d job_id=%s", item.ActionID, item.JobID)
	}
	if item.ID != "" {
		return "item_id=" + item.ID
	}
	if item.Grab != nil {
		return "grab_id=" + item.Grab.GrabID
	}
	return "kind=" + item.Kind
}

func triageCountsAfterOmission(counts protocol.TriageCounts, item protocol.TriageSnapshotItem, schema int64) protocol.TriageCounts {
	if schema >= 4 {
		return counts
	}
	switch item.Kind {
	case triage.KindWatchHit:
		if counts.WatchHits > 0 {
			counts.WatchHits--
		}
	case triage.KindHumanAction:
		if counts.Actions > 0 {
			counts.Actions--
		}
		if counts.ActionsRequiresAuth != nil && item.RequiresAuth != nil && *item.RequiresAuth && *counts.ActionsRequiresAuth > 0 {
			(*counts.ActionsRequiresAuth)--
		}
	case triage.KindRetraction:
		if counts.Retractions > 0 {
			counts.Retractions--
		}
	}
	if counts.PendingTotal > 0 {
		counts.PendingTotal--
	}
	return counts
}

func triageSnapshotItemValidationError(schema int64, item protocol.TriageSnapshotItem) error {
	counts := protocol.TriageCounts{PendingTotal: 1}
	switch item.Kind {
	case triage.KindWatchHit:
		counts.WatchHits = 1
	case triage.KindHumanAction:
		counts.Actions = 1
	case triage.KindRetraction:
		counts.Retractions = 1
	}
	return validateTriageSnapshotPayload(protocol.TriageSnapshotResponsePayload{
		RequestID: "snapshot-item-validate", Schema: schema, GeneratedAt: "2026-01-01T00:00:00Z",
		Counts: counts, Items: []protocol.TriageSnapshotItem{item}, HasMore: false,
	})
}

func validateTriageSnapshotPayload(payload protocol.TriageSnapshotResponsePayload) error {
	raw, err := json.Marshal(map[string]any{
		"protocol": protocol.BrowserProtocolVersion,
		"type":     protocol.MsgTriageSnapshotResponse,
		"msg_id":   "snapshot-validate",
		"seq":      1,
		"payload":  payload,
	})
	if err != nil {
		return err
	}
	_, err = protocol.DecodeBrowserMessage(raw)
	return err
}

// triageHumanActionAttention implements the settled attention mapping from
// dev/post-build-followups.md item 7: an unknown-auth openurl handoff (a
// library-link route papio has not yet observed a session state for) and a
// document_delivery item the provider already fulfilled proceed on their
// own (working); a document_delivery item still needing reconciliation, or
// any other action, needs a human decision (required). A known login/MFA
// boundary (RequiresAuth == true) is covered by the same "required" default.
func triageHumanActionAttention(action *triage.HumanAction, delivery *protocol.TriageDelivery) string {
	if action.ActionKind == job.ActionKindDocumentDelivery {
		if delivery != nil && delivery.State == "fulfilled" {
			return "working"
		}
		return "required"
	}
	if action.ActionKind == handoffActionKind && action.RequiresAuth == nil {
		return "working"
	}
	return "required"
}

// triageDeliveryFor looks up the live delivery_requests row for a
// document_delivery human action's job and maps it onto the wire's closed
// delivery sub-object. Both a missing row (nil, nil from GetByJobID — the
// action closed between the snapshot query and this lookup) and a lookup
// error degrade to an absent Delivery rather than failing the whole
// snapshot: propagating a routine SQLite hiccup out of triageSnapshot would
// abort the whole native-messaging session over one item, the exact
// reviewPreview-class footgun AGENTS.md warns against (a non-nil error from
// a browser-bridge RPC handler kills the session, not just the request).
func (b *Bridge) triageDeliveryFor(ctx context.Context, jobID string) *protocol.TriageDelivery {
	if b.svc == nil || b.svc.Delivery == nil {
		return nil
	}
	req, err := b.svc.Delivery.GetByJobID(ctx, jobID)
	if err != nil {
		log.Printf("papio: delivery lookup unavailable (job_id=%s): %s",
			truncate(jobID, 128), truncate(err.Error(), 256))
		return nil
	}
	if req == nil {
		return nil
	}
	return &protocol.TriageDelivery{
		Provider: req.Provider, ProviderReference: req.ProviderReference, State: string(req.State),
	}
}

func triageFacts(facts []triage.Fact) []protocol.TriageFact {

	result := make([]protocol.TriageFact, 0, len(facts))
	for _, fact := range facts {
		result = append(result, protocol.TriageFact{Label: fact.Label, Text: fact.Text})
	}
	return result
}
func (b *Bridge) surfacePresence(_ context.Context, request *protocol.SurfacePresencePayload) ([]json.RawMessage, error) {
	now := b.now()
	clientAt, err := time.Parse(time.RFC3339, request.At)
	if err != nil {
		clientAt = time.Time{}
	}
	if b.presence == nil {
		b.presence = make(map[string]presenceLease)
	}
	b.anyFocusedLocked(now)
	b.compactPresenceOrderLocked()
	if _, exists := b.presence[request.InstanceID]; !exists {
		for len(b.presence) >= maxPresenceLeases {
			if len(b.presenceOrder) == 0 {
				for id := range b.presence {
					delete(b.presence, id)
					break
				}
				break
			}
			delete(b.presence, b.presenceOrder[0])
			b.presenceOrder = b.presenceOrder[1:]
		}
		b.presenceOrder = append(b.presenceOrder, request.InstanceID)
	}
	b.presence[request.InstanceID] = presenceLease{
		surface: request.Surface, focused: request.Focused, received: now, clientAt: clientAt,
	}
	frame, err := b.frame(protocol.MsgSurfacePresenceAck, "", protocol.SurfacePresenceAckPayload{
		RequestID: request.RequestID, Accepted: true,
	})
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

func triageLinks(links []triage.Link) []protocol.TriageLink {
	result := make([]protocol.TriageLink, 0, len(links))
	for _, link := range links {
		result = append(result, protocol.TriageLink{Rel: link.Rel, URL: link.URL})
	}
	return result
}

func triageCountsPayload(counts triage.Counts) protocol.TriageCounts {
	payload := protocol.TriageCounts{
		PendingTotal: int64(counts.PendingTotal), WatchHits: int64(counts.WatchHits), Actions: int64(counts.Actions),
		Retractions: int64(counts.Retractions), JobsWorking: int64(counts.JobsWorking),
		JobsNeedsReview: int64(counts.JobsNeedsReview), FailureGroups7d: int64(counts.FailureGroups7d),
	}
	if counts.TurnsRequired != nil {
		payload.TurnsRequired = new(int64(*counts.TurnsRequired))
	}
	if counts.TurnsWorking != nil {
		payload.TurnsWorking = new(int64(*counts.TurnsWorking))
	}
	if counts.FamilyBreakdownComplete != nil {
		payload.FamilyBreakdownComplete = new(*counts.FamilyBreakdownComplete)
	}
	if counts.RequiredTurnsComplete != nil {
		payload.RequiredTurnsComplete = new(*counts.RequiredTurnsComplete)
	}
	for _, run := range counts.FamilyRuns {
		payload.FamilyRuns = append(payload.FamilyRuns, protocol.TriageFamilyRun{
			RunKey: run.RunKey, FirstRank: int64(run.FirstRank), RouteClass: run.RouteClass, ActionKind: run.ActionKind,
			NextActor: run.NextActor, GuidanceVariant: run.GuidanceVariant, OperationVariant: run.OperationVariant, Count: int64(run.Count),
		})
	}
	for _, turn := range counts.RequiredTurns {
		wire := protocol.TriageRequiredTurn{ItemID: turn.ItemID, ItemKind: turn.ItemKind, RouteClass: turn.RouteClass, GateClaimID: turn.GateClaimID, DependentJobs: int64(turn.DependentJobs)}
		if turn.ActionID > 0 {
			wire.ActionID, wire.JobID = new(int64(turn.ActionID)), turn.JobID
		} else {
			wire.GrabID = turn.GrabID
		}
		payload.RequiredTurns = append(payload.RequiredTurns, wire)
	}
	return payload
}

func triageCountsPayloadV2(counts triage.Counts) protocol.TriageCounts {
	payload := triageCountsPayload(counts)
	auth := int64(counts.ActionsRequiresAuth)
	payload.ActionsRequiresAuth = &auth
	return payload
}
func (b *Bridge) triageCounts(ctx context.Context, request *protocol.TriageCountsRequestPayload) ([]json.RawMessage, error) {
	if b.triage == nil {
		return b.triageUnavailable(request.RequestID, nil)
	}
	schema := 0
	if len(request.SchemaVersions) == 1 {
		schema = int(request.SchemaVersions[0])
	}
	counts, err := b.triage.Counts(ctx, schema)
	if err != nil {
		return b.triageUnavailable(request.RequestID, err)
	}
	payload := triageCountsPayload(counts)
	if schema == 2 {
		payload = triageCountsPayloadV2(counts)
	}
	if schema != 3 {
		payload.TurnsRequired, payload.TurnsWorking = nil, nil
		payload.FamilyBreakdownComplete, payload.RequiredTurnsComplete = nil, nil
		payload.FamilyRuns, payload.RequiredTurns = nil, nil
	}
	frame, err := b.frame(protocol.MsgTriageCountsResponse, "", protocol.TriageCountsResponsePayload{
		RequestID: request.RequestID, Counts: payload,
	})
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

// unavailable reports a routine read-model failure (no triage service
// configured, or the query failed) as an ordinary error frame instead of a
// raw Go error. Neither TriageCountsResponsePayload nor StatsResponsePayload
// has an outcome/detail field and neither may gain one: both protocol
// decoders fail closed on unknown fields, so a new field on an existing
// message breaks every already-shipped extension. This mirrors
// sessionBusy/helloRequired/extensionOutdatedError instead. The cause is
// logged rather than sent: the extension gets a stable code it can render as
// "temporarily unavailable", the operator keeps the diagnosis.
const unavailableLogSummaryWindow = 5 * time.Minute

type unavailableLogState struct {
	firstAt    time.Time
	suppressed int
}

const unavailableLogKeySep = "\x1e"

func unavailableLogKey(surface string, cause error) string {
	if cause == nil {
		return surface + unavailableLogKeySep + "no-triage-service"
	}
	return surface + unavailableLogKeySep + cause.Error()
}

func (b *Bridge) logUnavailable(surface string, cause error) {
	key := unavailableLogKey(surface, cause)
	now := time.Now()
	b.unavailableLogMu.Lock()
	defer b.unavailableLogMu.Unlock()
	prev, seen := b.unavailableLog[key]
	if seen && now.Sub(prev.firstAt) < unavailableLogSummaryWindow {
		prev.suppressed++
		b.unavailableLog[key] = prev
		return
	}
	if seen && prev.suppressed > 0 {
		log.Printf("papio: %s unavailable: suppressed %d identical errors in 5m", surface, prev.suppressed)
	}
	if cause != nil {
		log.Printf("papio: %s unavailable: %v", surface, cause)
	} else {
		log.Printf("papio: %s unavailable: no triage service configured", surface)
	}
	b.unavailableLog[key] = unavailableLogState{firstAt: now, suppressed: 0}
}

func (b *Bridge) unavailable(requestID, code, message, surface string, cause error) ([]json.RawMessage, error) {
	b.logUnavailable(surface, cause)
	frame, err := b.frame(protocol.MsgError, "", protocol.ErrorPayload{
		Code: code, Message: message, RequestID: requestID,
	})
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

func (b *Bridge) triageUnavailable(requestID string, cause error) ([]json.RawMessage, error) {
	return b.unavailable(requestID, "triage_unavailable", "the triage inbox is temporarily unavailable", "triage counts", cause)
}

func statsPayload(requestID string, generatedAt string, stats triage.Stats) protocol.StatsResponsePayload {
	series := make([]protocol.StatsBucket, len(stats.Series))
	for i, bucket := range stats.Series {
		series[i] = protocol.StatsBucket{
			PeriodStart: bucket.PeriodStart.UTC().Format(time.RFC3339), Acquired: int64(bucket.Acquired),
		}
	}
	return protocol.StatsResponsePayload{
		RequestID: requestID, GeneratedAt: generatedAt,
		AcquiredTotal: int64(stats.AcquiredTotal), FailedTotal: int64(stats.FailedTotal),
		HandoffsRequired: int64(stats.HandoffsRequired),
		Access: protocol.StatsAccess{
			OpenAccess: int64(stats.Access.OpenAccess), Institutional: int64(stats.Access.Institutional),
			LicensedAPI: int64(stats.Access.LicensedAPI), Other: int64(stats.Access.Other),
		},
		Series: series,
	}
}

func (b *Bridge) stats(ctx context.Context, request *protocol.StatsRequestPayload) ([]json.RawMessage, error) {
	if b.triage == nil {
		return b.statsUnavailable(request.RequestID, nil)
	}
	stats, err := b.triage.Stats(ctx)
	if err != nil {
		return b.statsUnavailable(request.RequestID, err)
	}
	frame, err := b.frame(protocol.MsgStatsResponse, "",
		statsPayload(request.RequestID, b.now().UTC().Format(time.RFC3339), stats))
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}
func (b *Bridge) statsUnavailable(requestID string, cause error) ([]json.RawMessage, error) {
	return b.unavailable(requestID, "stats_unavailable", "acquisition stats are temporarily unavailable", "acquisition stats", cause)
}

// activity returns a bounded, display-only read model. A store read failure
// is routine from the browser's point of view, so it is logged and represented
// as a structured unavailable error rather than tearing down the session.
func (b *Bridge) activity(ctx context.Context, request *protocol.ActivityRequestPayload) ([]json.RawMessage, error) {
	limit := request.Limit
	if limit < 1 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}
	if b.jobs == nil || b.jobs.S == nil {
		return b.unavailable(request.RequestID, "activity_unavailable", "activity history is temporarily unavailable", "activity feed", nil)
	}
	recent, err := b.jobs.S.RecentEvents(int(limit), 0)
	if err != nil {
		return b.unavailable(request.RequestID, "activity_unavailable", "activity history is temporarily unavailable", "activity feed", err)
	}
	entries := make([]protocol.ActivityEntryPayload, 0, limit)
	for _, event := range recent {
		entry := protocol.ActivityEntryPayload{
			Seq: event.Seq, At: event.At.UTC().Format(time.RFC3339),
			Kind: activityKind(event.Kind), Text: store.ActivityText(event.Kind, event.Detail),
		}
		if event.JobID != "" {
			entry.JobID = event.JobID
		}
		if event.JobTitle != "" {
			entry.Title = activityTitle(event.JobTitle)
		}
		entries = append(entries, entry)
		if len(entries) == 50 {
			break
		}
	}
	frame, err := b.frame(protocol.MsgActivityResponse, "", protocol.ActivityResponsePayload{
		RequestID: request.RequestID, GeneratedAt: b.now().UTC().Format(time.RFC3339), Entries: entries,
	})
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

// SetPulseService wires the daemon's authoritative pulse read model after
// construction, preserving the existing NewBridge call signature.
func (b *Bridge) SetPulseService(service *pulse.Service) { b.pulse = service }

func (b *Bridge) workPulse(ctx context.Context, request *protocol.WorkPulseRequestPayload) ([]json.RawMessage, error) {
	if b.pulse == nil {
		return b.unavailable(request.RequestID, "pulse_unavailable", "live progress is temporarily unavailable", "work pulse", nil)
	}
	snapshot, err := b.pulse.Read(ctx)
	if err != nil {
		return b.unavailable(request.RequestID, "pulse_unavailable", "live progress is temporarily unavailable", "work pulse", err)
	}
	snapshot.RequestID = request.RequestID
	if !b.effectPermitAvailable() {
		// effect_permits was added to the strict work_pulse_v1 payload with
		// effect_permit_v1 as its compatibility gate. Older peers must never
		// see the additive field.
		snapshot.EffectPermits = nil
	}
	frame, err := b.frame(protocol.MsgWorkPulseResponse, "", snapshot)
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

func (b *Bridge) activityPage(ctx context.Context, request *protocol.ActivityPageRequestPayload) ([]json.RawMessage, error) {
	limit := int(request.Limit)
	if limit <= 0 || limit > 50 {
		limit = 50
	}
	before := int64(0)
	if request.BeforeSeq != "" {
		if parsed, err := strconv.ParseInt(request.BeforeSeq, 10, 64); err == nil && parsed > 0 {
			before = parsed
		}
	}
	entries := make([]protocol.ActivityEntryPayload, 0, limit)
	var hasMore, gap bool
	var latest, earliest, newCount int64
	if b.jobs == nil || b.jobs.S == nil {
		return b.unavailable(request.RequestID, "activity_page_unavailable", "activity history is temporarily unavailable", "activity page", nil)
	}
	// The watermark and the unread count cover the rows the page shows, so
	// scheduler selections are in neither.
	if err := b.jobs.S.DB().QueryRowContext(ctx,
		"SELECT COALESCE((SELECT MAX(seq) FROM events WHERE kind <> ?),0), COALESCE((SELECT MIN(seq) FROM events),0)",
		store.EventKindSchedulerSelected).Scan(&latest, &earliest); err != nil {
		return b.unavailable(request.RequestID, "activity_page_unavailable", "activity history is temporarily unavailable", "activity page", err)
	}
	if request.SeenThroughSeq != "" {
		if seen, err := strconv.ParseInt(request.SeenThroughSeq, 10, 64); err == nil && seen > 0 {
			if earliest > 0 && seen < earliest-1 {
				gap = true
			} else if err := b.jobs.S.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM events WHERE seq > ? AND kind <> ?", seen, store.EventKindSchedulerSelected).Scan(&newCount); err != nil {
				return b.unavailable(request.RequestID, "activity_page_unavailable", "activity history is temporarily unavailable", "activity page", err)
			}
		}
	}
	recent, truncated, err := b.jobs.S.RecentEventsPage(limit, before, "")
	if err != nil {
		return b.unavailable(request.RequestID, "activity_page_unavailable", "activity history is temporarily unavailable", "activity page", err)
	}
	hasMore = truncated
	for _, event := range recent {
		entry := protocol.ActivityEntryPayload{
			Seq: event.Seq, At: event.At.UTC().Format(time.RFC3339),
			Kind: activityKind(event.Kind), Text: store.ActivityText(event.Kind, event.Detail),
		}
		if event.JobID != "" {
			entry.JobID = event.JobID
		}
		if event.JobTitle != "" {
			entry.Title = activityTitle(event.JobTitle)
		}
		entries = append(entries, entry)
	}
	payload := protocol.ActivityPageResponsePayload{
		RequestID: request.RequestID, GeneratedAt: b.now().UTC().Format(time.RFC3339),
		Entries: entries, HasMore: hasMore, LatestSeq: latest,
	}
	if len(entries) > 0 && hasMore {
		payload.Cursor = strconv.FormatInt(entries[len(entries)-1].Seq, 10)
	}
	zero := int64(0)
	payload.NewCountSince = &zero
	if request.SeenThroughSeq != "" {
		if gap {
			payload.NewCountSince = nil
			payload.Gap = &gap
		} else {
			payload.NewCountSince = &newCount
		}
	}
	frame, err := b.frame(protocol.MsgActivityPageResponse, "", payload)
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

func activityKind(value string) string {
	value = store.StripTerminalControls(value)
	runes := []rune(value)
	if len(runes) == 0 {
		return "unknown"
	}
	if len(runes) > 100 {
		return string(runes[:100])
	}
	return value
}

// activityTitle feeds the browser activity feed; it shares
// store.StripTerminalControls with the CLI/store paths so a title carrying
// ESC, BEL, or a raw C1 byte cannot inject escape sequences into whatever
// terminal later renders this feed — NUL-only stripping was the same gap the
// CLI row had before it was closed.
func activityTitle(value string) string {
	value = store.StripTerminalControls(value)
	runes := []rune(value)
	if len(runes) <= 500 {
		return value
	}
	return string(runes[:500])
}

func (b *Bridge) triageDecide(ctx context.Context, request *protocol.TriageDecidePayload) ([]json.RawMessage, error) {
	if b.triage == nil || b.watchRunner == nil {
		return b.triageDecisionResult(request.RequestID, "error", "triage mutations are not configured")
	}
	scope := triage.WatchScope{}
	// A pdf_grab dismissal names one durable grab row, not a set of watches,
	// so it carries no watch scope to decode.
	if request.Op == string(triage.DecisionDismiss) && !strings.HasPrefix(request.ItemID, triage.PdfGrabIDPrefix) {
		var err error
		scope, err = decodeTriageDismissScope(request.WatchScope)
		if err != nil {
			return b.triageDecisionResult(request.RequestID, "error", err.Error())
		}
	}
	result, err := b.triage.Decide(ctx, triage.DecisionInput{
		ItemID: request.ItemID, Operation: triage.DecisionOperation(request.Op), Scope: scope,
		ExpectedRevision: request.ExpectedRevision,
	}, b.watchRunner)
	if err != nil {
		return b.triageDecisionResult(request.RequestID, "error", err.Error())
	}
	outcome := string(result.Outcome)
	if result.Outcome == triage.DecisionInvalid {
		outcome = "error"
	}
	return b.triageDecisionResult(request.RequestID, outcome, result.Detail)
}

// decodeTriageDismissScope owns browser JSON decoding. The triage service
// receives the normalized scope and validates it against the current hit.
func decodeTriageDismissScope(raw json.RawMessage) (triage.WatchScope, error) {
	if len(raw) == 0 {
		return triage.WatchScope{}, errors.New("watch_scope is required for dismiss")
	}
	var all string
	if err := json.Unmarshal(raw, &all); err == nil {
		if all != "all" {
			return triage.WatchScope{}, errors.New("watch_scope must be all or watch IDs")
		}
		return triage.WatchScope{All: true}, nil
	}
	var ids []int64
	if err := json.Unmarshal(raw, &ids); err != nil || len(ids) == 0 || len(ids) > 100 {
		return triage.WatchScope{}, errors.New("watch_scope must be all or 1 to 100 watch IDs")
	}
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id <= 0 || id > protocol.MaxBrowserInteger || seen[id] {
			return triage.WatchScope{}, errors.New("watch_scope contains an invalid watch ID")
		}
		seen[id] = true
	}
	return triage.WatchScope{WatchIDs: ids}, nil
}

func (b *Bridge) triageDecisionResult(requestID, outcome, detail string) ([]json.RawMessage, error) {
	frame, err := b.frame(protocol.MsgTriageDecideResult, "", protocol.TriageDecideResultPayload{
		RequestID: requestID, Outcome: outcome, Detail: truncate(detail, 1000),
	})
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

// cancelJob and dismissAction route the browser's own terminal gestures through
// app.Service, which additionally orphans any live document-delivery request
// the job was driving (ADR-0017 Decision 4). Calling job.Store directly — as
// this file used to — left such a row looking submitted/pending forever, while
// the CLI and RPC paths reconciled it. The store fallback keeps tests and any
// service-less bridge working.
func (b *Bridge) cancelJob(ctx context.Context, jobID string, reason job.TerminalReason) error {
	if b.svc != nil {
		return b.svc.CancelJob(ctx, jobID, reason)
	}
	return b.jobs.Cancel(ctx, jobID, reason)
}

func (b *Bridge) dismissAction(ctx context.Context, actionID, expectedRevision int64) (string, error) {
	if b.svc != nil {
		return b.svc.DismissAction(ctx, actionID, expectedRevision)
	}
	return b.jobs.DismissHumanAction(ctx, actionID, expectedRevision)
}

func (b *Bridge) humanActionResolve(ctx context.Context, request *protocol.HumanActionResolvePayload) ([]json.RawMessage, error) {
	if b.jobs == nil {
		return b.humanActionResolveResult(request.RequestID, "error", "jobs are not configured")
	}
	if request.Verdict == "dismiss" {
		// No pre-listing of open actions: an action that another dismissal or
		// resolution already closed must reach dismissAction's compare-and-swap,
		// which reports it as job.ErrConflict and so as a "conflict" outcome
		// the inbox answers by refreshing, not as an "error".
		_, err := b.dismissAction(ctx, request.ActionID, request.ExpectedRevision)
		if err != nil {
			if errors.Is(err, app.ErrCompensationIncomplete) {
				// The dismissal COMMITTED and only releasing the job's
				// document-delivery request failed. The recorded change
				// stands — retrying the dismissal would conflict against
				// the action this very attempt resolved — so report
				// "applied", exactly as the API failure() arm reports the
				// fixed template instead of "operation failed". The
				// stranded delivery request is an operator concern with an
				// operator surface — the daemon log names it and `papio
				// delivery` resolves it — not a property of this item.
				// This check MUST come before the conflict check: the
				// compensation wrapper carries the action's job id while a
				// conflicting close carries none, but a wrapped cause can
				// still match ErrConflict, and the API handler fixed the
				// same precedence for the same reason (failure() checks
				// the compensation sentinel first).
				log.Printf("papio: %v", err)
				if b.preview != nil {
					b.preview.Revoke(request.ActionID)
				}
				return b.humanActionResolveResult(request.RequestID, "applied", "")
			}
			if errors.Is(err, job.ErrConflict) {
				return b.humanActionResolveResult(request.RequestID, "conflict", "")
			}
			return b.humanActionResolveResult(request.RequestID, "error", err.Error())
		}
		if b.preview != nil {
			b.preview.Revoke(request.ActionID)
		}
		return b.humanActionResolveResult(request.RequestID, "applied", "")
	}
	resolution, err := b.jobs.ResolveReviewCAS(ctx, job.ResolveReviewInput{
		ActionID: request.ActionID, Verdict: request.Verdict,
		ExpectedRevision: request.ExpectedRevision, ExpectedSHA256: request.ExpectedSHA256,
	})
	if err != nil {
		if errors.Is(err, job.ErrConflict) {
			return b.humanActionResolveResult(request.RequestID, "conflict", "")
		}
		return b.humanActionResolveResult(request.RequestID, "error", err.Error())
	}
	if b.preview != nil && (resolution.Outcome == job.ReviewApplied || resolution.Outcome == job.ReviewAlreadyApplied) {
		b.preview.Revoke(request.ActionID)
	}
	return b.humanActionResolveResult(request.RequestID, string(resolution.Outcome), "")
}

func (b *Bridge) humanActionResolveResult(requestID, outcome, detail string) ([]json.RawMessage, error) {
	frame, err := b.frame(protocol.MsgHumanActionResolveResult, "", protocol.HumanActionResolveResultPayload{
		RequestID: requestID, Outcome: outcome, Detail: truncate(detail, 1000),
	})
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

// deliveryReconcile delegates both Decision 4 mutations to app.Service. The
// bridge owns only result-frame encoding. Every ordinary domain failure stays
// inside a structured result frame so it cannot terminate the browser session.
func (b *Bridge) deliveryReconcile(ctx context.Context, request *protocol.DeliveryReconcilePayload) ([]json.RawMessage, error) {
	if b.svc == nil {
		return b.deliveryReconcileResult(request.RequestID, "error", "document delivery is not configured")
	}
	_, err := b.svc.ReconcileDelivery(ctx, app.DeliveryReconciliationInput{
		JobID: request.JobID, Operation: app.DeliveryReconciliationOperation(request.Operation), ProviderReference: request.ProviderReference,
	})
	if err != nil {
		switch {
		case errors.Is(err, app.ErrDeliveryNotConfigured):
			return b.deliveryReconcileResult(request.RequestID, "error", "document delivery is not configured")
		case errors.Is(err, app.ErrDeliveryRequestNotFound), errors.Is(err, app.ErrDeliveryReconciliationNotFound):
			return b.deliveryReconcileResult(request.RequestID, "already_applied", err.Error())
		default:
			return b.deliveryReconcileResult(request.RequestID, "error", err.Error())
		}
	}
	return b.deliveryReconcileResult(request.RequestID, "applied", "")
}

func (b *Bridge) deliveryReconcileResult(requestID, outcome, detail string) ([]json.RawMessage, error) {
	frame, err := b.frame(protocol.MsgDeliveryReconcileResult, "", protocol.DeliveryReconcileResultPayload{
		RequestID: requestID, Outcome: outcome, Detail: truncate(detail, 1000),
	})
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

func (b *Bridge) reviewPreview(ctx context.Context, request *protocol.ReviewPreviewRequestPayload) ([]json.RawMessage, error) {
	if b.jobs == nil || b.preview == nil {
		return b.reviewPreviewError(request.RequestID, "review preview is not configured")
	}
	actions, err := b.jobs.ListHumanActions(ctx, true)
	if err != nil {
		return b.reviewPreviewError(request.RequestID, "review preview is temporarily unavailable")
	}
	var action *job.HumanAction
	for i := range actions {
		if actions[i].ID == request.ActionID {
			action = &actions[i]
			break
		}
	}
	if action == nil || action.Kind != "verify_identity" {
		return b.reviewPreviewError(request.RequestID, fmt.Sprintf("review action %d is unavailable", request.ActionID))
	}
	info, err := os.Stat(action.QuarantinePath)
	if err != nil || !info.Mode().IsRegular() {
		return b.reviewPreviewError(request.RequestID, fmt.Sprintf("review action %d preview is unavailable", request.ActionID))
	}
	row, err := b.jobs.Get(ctx, action.JobID)
	if err != nil {
		return b.reviewPreviewError(request.RequestID, fmt.Sprintf("review action %d preview is unavailable", request.ActionID))
	}
	url, err := b.preview.Issue(preview.IssueInput{
		ActionID: action.ID, Path: action.QuarantinePath, SHA256: action.QuarantineSHA256, Size: info.Size(),
		ExpectedRevision: action.Revision,
		Citation:         preview.Citation{Title: row.Work.Title, Authors: row.Work.Authors, Year: row.Work.Year},
		TTL:              previewCapabilityTTL,
	})
	if err != nil {
		return b.reviewPreviewError(request.RequestID, "preview could not be issued")
	}
	frame, err := b.frame(protocol.MsgReviewPreviewResult, "", protocol.ReviewPreviewResultPayload{
		RequestID: request.RequestID, Outcome: "ok", URL: url, SHA256: action.QuarantineSHA256, SizeBytes: info.Size(),
		ExpiresAt: b.now().UTC().Add(previewCapabilityTTL).Format(time.RFC3339Nano),
	})
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

// reviewPreviewError reports an ordinary, expected preview failure (not
// configured, action gone, file missing, issuance failure) as a structured
// review_preview_result frame instead of a raw Go error. The host's explicit
// application-failure disposition keeps even an unexpected daemon error from
// tearing down the native-messaging connection.
func (b *Bridge) reviewPreviewError(requestID, detail string) ([]json.RawMessage, error) {
	frame, err := b.frame(protocol.MsgReviewPreviewResult, "", protocol.ReviewPreviewResultPayload{
		RequestID: requestID, Outcome: "error", Detail: truncate(detail, 1000),
	})
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

// frameSize reports the encoded size of one outbound frame and whether it fits
// the native-messaging cap. The size is what lets an overflowing page be
// resized in proportion to its overage instead of one item at a time.
func (b *Bridge) frameSize(msgType string, payload any) (int, bool) {
	raw, err := json.Marshal(map[string]any{
		"protocol": protocol.BrowserProtocolVersion,
		"type":     msgType,
		"msg_id":   "AAAAAAAAAAAAAAAAAAAAAA",
		"seq":      int64(math.MaxInt64), // the longest; a file run sizes its answer without b.mu, before its seq is known
		"payload":  payload,
	})
	if err != nil {
		return 0, false
	}
	return len(raw), len(raw) <= protocol.MaxBrowserMessageBytes
}

func (b *Bridge) frameFits(msgType string, payload any) bool {
	_, fits := b.frameSize(msgType, payload)
	return fits
}
func (b *Bridge) pageAcquire(ctx context.Context, payload *protocol.PageAcquirePayload) ([]json.RawMessage, error) {
	request, err := pageAcquireRequest(payload)
	if err != nil {
		return b.pageAcquireError(err)
	}
	jobID, outcome, err := b.submitBrowserWork(ctx, request, "doi", request.Identifiers.DOI, app.SubmitOptions{})
	if err != nil {
		return b.pageAcquireError(err)
	}
	ack, err := b.frame(protocol.MsgPageAcquireAck, "", protocol.PageAcquireAckPayload{
		JobID: jobID, Duplicate: outcome != "submitted", Outcome: outcome,
	})
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{ack}, nil
}

func pageAcquireRequest(payload *protocol.PageAcquirePayload) (protocol.WorkRequest, error) {
	doi := strings.TrimSpace(payload.DOI)
	if doi == "" {
		return protocol.WorkRequest{}, errors.New("page has no DOI")
	}
	normalizedDOI, err := work.NormalizeDOI(doi)
	if err != nil {
		return protocol.WorkRequest{}, fmt.Errorf("invalid page DOI: %w", err)
	}
	request := protocol.WorkRequest{
		SchemaVersion:  protocol.WorkRequestSchemaVersion,
		DesiredVersion: "any",
		Identifiers:    &protocol.Identifiers{DOI: normalizedDOI},
	}
	request.Title = usableTitle(payload.Title)
	identity := "doi:" + normalizedDOI
	sum := sha256.Sum256([]byte(identity))
	request.RequestID = "page_acquire_" + hex.EncodeToString(sum[:])
	return request, nil
}

// usableTitle returns a title WorkRequest accepts, or "". Characters, not
// bytes: WorkRequest validation counts characters, and a title it refuses fails
// the whole request although the identifier is enough.
func usableTitle(title string) string {
	title = strings.TrimSpace(title)
	if n := utf8.RuneCountInString(title); n >= 3 && n <= 500 {
		return title
	}
	return ""
}

func (b *Bridge) pageAcquireError(err error) ([]json.RawMessage, error) {
	ack, frameErr := b.frame(protocol.MsgPageAcquireAck, "", protocol.PageAcquireAckPayload{
		Error: truncate(err.Error(), 1000),
	})
	if frameErr != nil {
		return nil, frameErr
	}
	return []json.RawMessage{ack}, nil
}

// pageBulkStatus resolves the ownership/job status of up to 200 page-detected
// identifiers (ADR-0019 Decision 5). It keeps no daemon-side scan-state: scan_id
// is opaque correlation supplied by the caller and is only ever echoed back
// (Decision 4 — the selection sheet lives in the extension, never the daemon).
// A positive zotio claim (see pageBulkStatusItem) is consulted before a live
// or previously-unavailable job verdict; every other case follows the prior
// job-history-first order. A nil provider, partial lookup, or failed lookup
// is unknown rather than not-owned (ADR-0008 invariant 2).
func (b *Bridge) pageBulkStatus(ctx context.Context, request *protocol.PageBulkStatusRequestPayload) ([]json.RawMessage, error) {
	zotioLookup := b.pageBulkZotioLookup(ctx, request.Identifiers)
	items := make([]protocol.PageBulkStatusItem, 0, len(request.Identifiers))
	for _, id := range request.Identifiers {
		items = append(items, b.pageBulkStatusItem(ctx, id, zotioLookup))
	}
	if err := b.recordPageBulkScan(ctx, request, items, b.now().UTC()); err != nil {
		// The measurement row is local-only funnel telemetry (ADR-0019
		// Decision 10), not part of the status contract: losing it must
		// never turn an otherwise-successful lookup into a bridge error.
		log.Printf("papio: recording page-bulk scan: %v", err)
	}
	truncated := false
	for {
		payload := protocol.PageBulkStatusResultPayload{
			RequestID: request.RequestID, ScanID: request.ScanID, Items: items, Truncated: truncated,
		}
		if b.frameFits(protocol.MsgPageBulkStatusResult, payload) {
			frame, err := b.frame(protocol.MsgPageBulkStatusResult, "", payload)
			if err != nil {
				// b.frame performs the final protocol self-validation. A
				// malformed item must still become a structured refusal, not
				// an RPC error that can take down the browser session.
				log.Printf("papio: page-bulk status frame self-validation failed: %v", err)
				fallback := protocol.PageBulkStatusResultPayload{
					RequestID: request.RequestID, ScanID: request.ScanID, Truncated: true,
				}
				frame, fallbackErr := b.frame(protocol.MsgPageBulkStatusResult, "", fallback)
				if fallbackErr != nil {
					return nil, fallbackErr
				}
				return []json.RawMessage{frame}, nil
			}
			return []json.RawMessage{frame}, nil
		}
		// Detect an item that cannot fit even by itself before dropping valid
		// neighbors to satisfy the aggregate frame cap. "frame_too_large" is
		// the renderable refusal state; clearing the canonical identity
		// prevents the workspace from offering it for submission.
		//
		// Every loop path below MUST shrink either the payload or the item
		// count, or this loop never terminates. Marking an item refused shrinks
		// it only once, so an already-refused item that still does not fit is
		// dropped instead of re-marked: with all protocol fields bounded (a
		// refused item is a <=128-char local_id and a status) that is
		// unreachable today, and it stays unreachable by construction rather
		// than by arithmetic on the caps.
		refused := false
		for i, item := range items {
			if b.frameFits(protocol.MsgPageBulkStatusResult, protocol.PageBulkStatusResultPayload{
				RequestID: request.RequestID, ScanID: request.ScanID,
				Items: []protocol.PageBulkStatusItem{item}, Truncated: true,
			}) {
				continue
			}
			if item.Status == "frame_too_large" {
				continue
			}
			log.Printf("papio: refusing oversized page-bulk status item %s", item.LocalID)
			items[i] = protocol.PageBulkStatusItem{LocalID: item.LocalID, Status: "frame_too_large"}
			refused = true
		}
		if refused {
			truncated = true
			continue
		}
		if len(items) == 0 {
			return b.unavailable(request.RequestID, "page_bulk_status_unavailable",
				"page status is temporarily unavailable", "page bulk status", nil)
		}
		// Drop the last item, including the final one: a request_id and scan_id
		// alone always fit, so an empty item list is a reachable base case and
		// the refusal above is reachable code.
		log.Printf("papio: dropping page-bulk status item %s after frame-cap exhaustion", items[len(items)-1].LocalID)
		items = items[:len(items)-1]
		truncated = true
	}
}

// recordPageBulkScan writes the local-only measurement row for one
// page_bulk_status_request (ADR-0019 Decision 10; dev/post-build-followups.md
// item 3). Unlike recordPageBulkRun (one row per submit attempt, keyed by a
// real batch_id), this row's batch_id stays "": pageBulkStatus and
// pageBulkSubmit still keep no daemon-side scan-state to correlate a status
// call with a later submit call (their own doc comments), so this is a
// genuinely separate row, not a two-phase update of one. That lets it
// honestly report the funnel counts a status call actually computed —
// detected_raw, canonical_unique, and the per-status breakdown — instead of
// leaving them at the schema's zero default, which recordPageBulkRun's own
// doc comment already accepts for submit-only rows. detector_id and
// source_origin stay "": page_bulk_status_request carries neither (ADR-0019
// keeps origin extension-side until submit), so this is an honest "unknown",
// never fabricated. RenderedRecordCountHint (nil when the page's structure
// was not recognized) is stored as-is — a null denominator, never a guess.
func (b *Bridge) recordPageBulkScan(ctx context.Context, request *protocol.PageBulkStatusRequestPayload, items []protocol.PageBulkStatusItem, at time.Time) error {
	canonicalKeys := make(map[string]bool, len(items))
	var eligible, ownedWithPDF, ownedMissingPDF, queued, ownershipIncomplete, invalid int
	for _, item := range items {
		if item.CanonicalKey != "" {
			canonicalKeys[item.CanonicalKey] = true
		}
		switch item.Status {
		case "eligible", "previously_unavailable":
			// previously_unavailable is historical, not a durable exclusion
			// (ADR-0019 Decision 5) and is not one of the funnel's fixed
			// columns; it folds into eligible, the bucket that already
			// means "still selectable".
			eligible++
		case "owned_with_pdf":
			ownedWithPDF++
		case "owned_missing_pdf":
			ownedMissingPDF++
		case "queued":
			queued++
		case "invalid":
			invalid++
		default:
			// ownership_incomplete and ownership_unknown (ADR-0008: an
			// unavailable/stale lookup is never a plain negative fact)
			// share one bucket here: neither is a confident classification,
			// and folding any future status into it fails closed rather
			// than silently dropping counts.
			ownershipIncomplete++
		}
	}
	ts := store.FormatTime(at)
	_, err := b.jobs.S.DB().ExecContext(ctx, `
		INSERT INTO page_bulk_runs
			(detector_id, source_origin, detected_raw, canonical_unique, eligible, owned_with_pdf, owned_missing_pdf, queued, ownership_incomplete, invalid, batch_id, opened_at, rendered_record_count_hint)
		VALUES ('', '', ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?)`,
		len(request.Identifiers), len(canonicalKeys), eligible, ownedWithPDF, ownedMissingPDF, queued, ownershipIncomplete, invalid, ts,
		request.RenderedRecordCountHint)
	return err
}

// zotioLookupChunkSize is zotio.Service.LookupWorks' batch bound (1-50). A
// page can report up to 200 identifiers, so a full page chunks into up to 4
// zotio calls.
const zotioLookupChunkSize = 50

// zotioOwnership is one identifier's zotio classification, keyed by
// canonical key ("<kind>:<value>", matching PageBulkStatusItem.CanonicalKey).
// stale marks a classification that must never be painted as a plain
// negative: either its whole batch call failed, or zotio's mirror sync
// could not complete this round (status is then a best-effort, possibly
// zero, value).
type zotioOwnership struct {
	status  string
	itemKey string
	stale   bool
}

// pageBulkZotioLookup classifies every DOI/arXiv/PMID identifier from one
// status request against the user's Zotero library via zotio.Service,
// chunked to LookupWorks' bound, and logs the round's latency once. A nil
// service is the supported "not configured" mode (ADR-0008: zotio and the
// generic holdings registry never mix) and short-circuits without ever
// calling zotio, so page_bulk_status behaves exactly as it did before zotio
// ownership was wired in.
func (b *Bridge) pageBulkZotioLookup(ctx context.Context, ids []protocol.PageBulkIdentifier) map[string]zotioOwnership {
	if b.zotio == nil {
		return nil
	}
	type entry struct {
		key  string
		work zotio.LookupWork
	}
	entries := make([]entry, 0, len(ids))
	for _, id := range ids {
		kind, value, err := normalizePageBulkIdentifier(id.Kind, id.Value)
		if err != nil {
			continue
		}
		var work zotio.LookupWork
		switch kind {
		case ownership.KindDOI:
			work.DOI = value
		case ownership.KindArXiv:
			work.ArXiv = value
		case ownership.KindPMID:
			work.PMID = value
		default:
			// zotio.LookupWork has no W-id field — DOI/ArXiv/PMID only — so an
			// "openalex" or "pmcid" row (a real, reachable kind since normalizePageBulk
			// Identifier learned it) is deliberately never entered here. It
			// never reaches zotio at all; pageBulkStatusItem's default
			// ownership branch skips the generic holdings registry for it
			// too, so its completeness follows neither source (bridge_test.go's
			// TestPageBulkStatusOpenAlexWOnlyRowSkipsZotioAndFollowsLedger).
			continue
		}
		entries = append(entries, entry{key: kind + ":" + value, work: work})
	}
	if len(entries) == 0 {
		return nil
	}
	start := b.now()
	result := make(map[string]zotioOwnership, len(entries))
	for offset := 0; offset < len(entries); offset += zotioLookupChunkSize {
		end := offset + zotioLookupChunkSize
		if end > len(entries) {
			end = len(entries)
		}
		chunk := entries[offset:end]
		// LocalOnly: the workspace privacy line promises this check makes
		// no network request; zotio's refresh sync would be one.
		request := zotio.LookupWorksRequest{LocalOnly: true, Works: make([]zotio.LookupWork, len(chunk))}
		for i, e := range chunk {
			request.Works[i] = e.work
		}
		lookup, err := b.zotio.LookupWorks(ctx, request)
		stale := err != nil || (lookup != nil && strings.TrimSpace(lookup.StalenessWarning) != "")
		for i, e := range chunk {
			if err != nil || lookup == nil || i >= len(lookup.Works) {
				result[e.key] = zotioOwnership{stale: true}
				continue
			}
			work := lookup.Works[i]
			result[e.key] = zotioOwnership{status: work.Status, itemKey: work.ItemKey, stale: stale}
		}
	}
	log.Printf("papio: page-bulk zotio lookup: %d works in %s", len(entries), b.now().Sub(start).Round(time.Millisecond))
	return result
}

// pageBulkStatusItem resolves one identifier. Job-store or holdings failures
// are reported as ownership_incomplete rather than propagated as Go errors:
// routine read-model failures must not tear down the native-messaging
// session. zotioLookup (nil when zotio is unconfigured) is merged with
// papio's own job/holdings state under a fixed precedence: papio ready
// bundle, then zotio owned_with_pdf, then zotio owned_missing_pdf (carrying
// the Zotero item key), then a live canonical job (queued), then a past
// terminal-unavailable verdict, then a complete negative lookup (eligible);
// an unavailable/stale zotio round is reported as ownership_unknown, never
// collapsed into a plain not-owned/"eligible" claim (ADR-0008 invariant 2).
func (b *Bridge) pageBulkStatusItem(ctx context.Context, id protocol.PageBulkIdentifier, zotioLookup map[string]zotioOwnership) protocol.PageBulkStatusItem {
	kind, value, err := normalizePageBulkIdentifier(id.Kind, id.Value)
	if err != nil {
		return protocol.PageBulkStatusItem{LocalID: id.LocalID, Status: "invalid"}
	}
	item := protocol.PageBulkStatusItem{LocalID: id.LocalID, CanonicalKey: kind + ":" + value}
	liveJobID, readyJobID, previouslyUnavailable, lookupErr := b.canonicalJobStatus(ctx, kind, value)
	zotioResult, hasZotio := zotioLookup[item.CanonicalKey]
	switch {
	case lookupErr != nil:
		item.Status = "ownership_incomplete"
	case readyJobID != "":
		// papio already holds a validated bundle for this work: the freshest
		// possible PDF-present claim, complete by construction. The wire
		// contract reserves job_id for queued rows (the one a user can
		// watch), so the ready job's id stays daemon-side.
		item.Status = "owned_with_pdf"
		item.OwnershipComplete = true
	case hasZotio && zotioResult.status == zotio.OwnershipOwnedWithPDF:
		item.Status = "owned_with_pdf"
		item.OwnershipComplete = true
	case hasZotio && zotioResult.status == zotio.OwnershipOwnedMissingPDF:
		item.Status = "owned_missing_pdf"
		item.OwnershipComplete = true
		item.ZotioItemKey = zotioResult.itemKey
	case liveJobID != "":
		item.Status, item.JobID = "queued", liveJobID
	case previouslyUnavailable:
		item.Status = "previously_unavailable"
	default:
		if kind != ownership.KindDOI && kind != ownership.KindArXiv && kind != ownership.KindPMID && kind != ownership.KindPMCID {
			// Neither zotio (pageBulkZotioLookup's LookupWork carries only
			// DOI/ArXiv/PMID — an openalex row never reaches zotioLookup at
			// all) nor the generic holdings registry (pageBulkOwnershipQuery
			// below answers those three kinds and PMCID) can classify this
			// identifier — an OpenAlex-only row today. Report the ordinary
			// not-yet-checked state without ever calling either source: its
			// completeness follows the same unchecked-source semantics as any
			// other identifier no configured source covers, and this can
			// never manufacture a false eligible-and-complete claim.
			item.Status = "ownership_incomplete"
			break
		}
		decision, complete := b.pageBulkOwnership(ctx, pageBulkOwnershipQuery(kind, value))
		// zotioConfident is true only when this round actually reached zotio
		// and got back a trustworthy (non-stale) answer, which — having
		// fallen through the owned_with_pdf/owned_missing_pdf cases above —
		// can only be a confident not-owned verdict here.
		zotioConfident := hasZotio && !zotioResult.stale
		item.OwnershipComplete = complete || zotioConfident
		switch {
		case decision.Suppress:
			item.Status = "owned_with_pdf"
		case decision.RecordPresent:
			item.Status = "owned_missing_pdf"
		case hasZotio && zotioResult.stale:
			item.Status = "ownership_unknown"
		case complete || zotioConfident:
			item.Status = "eligible"
		default:
			item.Status = "ownership_incomplete"
		}
	}
	return item
}

// pageBulkOwnershipQuery preserves the ownership package's deliberately
// different identity normalization while asking about the canonical
// acquisition identifier.
func pageBulkOwnershipQuery(kind, value string) ownership.Query {
	switch kind {
	case ownership.KindDOI:
		return ownership.QueryFor(value, "", "", ownership.VersionAny, ownership.EntityUnknown)
	case ownership.KindArXiv:
		return ownership.QueryFor("", value, "", ownership.VersionAny, ownership.EntityUnknown)
	case ownership.KindPMID:
		return ownership.QueryFor("", "", value, ownership.VersionAny, ownership.EntityUnknown)
	case ownership.KindPMCID:
		return ownership.QueryFor("", "", "", ownership.VersionAny, ownership.EntityUnknown).WithPMCID(value)
	default:
		return ownership.Query{}
	}
}

// pageBulkOwnership applies the shared ADR-0008 suppression rules to one
// lookup. complete is false for nil/disabled providers, partial results, and
// malformed implementations. Positive claims remain usable even when another
// source failed, but absence licenses "eligible" only when complete is true.
func (b *Bridge) pageBulkOwnership(ctx context.Context, query ownership.Query) (ownership.Decision, bool) {
	if b.holdings == nil || !b.holdings.Enabled() {
		return ownership.Decision{}, false
	}
	result := b.holdings.Lookup(ctx, []ownership.Query{query})
	if len(result.Works) != 1 {
		return ownership.Decision{}, false
	}
	return ownership.Decide(query, result.Works[0]), result.Complete()
}

// normalizePageBulkIdentifier canonicalizes one browser-reported identifier
// with the daemon's existing normalizers — the only canonical validators
// (ADR-0019 Decision 3) — and reports the identifiers-table kind alongside it.
func normalizePageBulkIdentifier(kind, value string) (string, string, error) {
	switch kind {
	case "doi":
		normalized, err := work.NormalizeDOI(value)
		return kind, normalized, err
	case "pmid":
		normalized, err := work.NormalizePMID(value)
		return kind, normalized, err
	case "pmcid":
		normalized, err := work.NormalizePMCID(value)
		return kind, normalized, err
	case "arxiv":
		normalized, err := work.NormalizeArXiv(value)
		return kind, normalized, err
	case "openalex":
		normalized, err := work.NormalizeOpenAlex(value)
		return kind, normalized, err
	default:
		return "", "", fmt.Errorf("unsupported identifier kind %q", kind)
	}
}

// canonicalJobStatus looks up the given canonical identity directly against
// the jobs/identifiers tables the bridge already reaches (the same join
// liveJobForCanonicalWork uses internally in internal/job, unexported there).
// Each status class gets its own bounded probe. A global LIMIT could hide an
// older live job behind newer terminal history for other request IDs.
//
// The most recent live job wins; failing that, the most recent READY or
// IMPORTED job — papio's own validated bundle is the strongest artifact-present
// claim there is, and the only one that exists under a zotio configuration,
// where the generic holdings registry is deliberately empty (ADR-0008: zotio
// and generic sources never mix) and every external lookup honestly reports
// incomplete; failing that, any past terminal "unavailable" verdict
// (ADR-0019 Decision 5).
func (b *Bridge) canonicalJobStatus(ctx context.Context, kind, value string) (liveJobID, readyJobID string, previouslyUnavailable bool, err error) {
	liveJobID, err = b.canonicalJobProbe(ctx, kind, value,
		"j.state NOT IN ('ready','imported','failed','cancelled','unavailable')")
	if err != nil || liveJobID != "" {
		return liveJobID, "", false, err
	}
	readyJobID, err = b.canonicalJobProbe(ctx, kind, value, "j.state IN ('ready','imported')")
	if err != nil || readyJobID != "" {
		return "", readyJobID, false, err
	}
	unavailableJobID, err := b.canonicalJobProbe(ctx, kind, value, "j.state = 'unavailable'")
	if err != nil {
		return "", "", false, err
	}
	return "", "", unavailableJobID != "", nil
}

func (b *Bridge) canonicalJobProbe(ctx context.Context, kind, value, stateClause string) (string, error) {
	var jobID string
	err := b.jobs.S.DB().QueryRowContext(ctx, `
		SELECT j.id
		FROM jobs j
		JOIN identifiers i ON i.work_request_id = j.work_request_id
		WHERE i.kind = ? AND i.value = ? AND `+job.IdentifierNamesWork+` AND `+stateClause+`
		ORDER BY j.created_at DESC
		LIMIT 1`, kind, value).Scan(&jobID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return jobID, nil
}

// pageBulkSubmit creates one ordinary batch of jobs from up to 50 canonical
// keys a prior page_bulk_status_request already resolved. Like pageBulkStatus
// it keeps no daemon-side scan-state: a stale or unknown scan_id is accepted
// and simply echoed back, and a canonical_key from any source — even one this
// daemon run never issued — is honoured as long as it still decodes to a valid
// identifier (ADR-0019 Decision 7).
//
// Each key becomes one ordinary SubmitWithOptionsAs call — the same
// application-service entry point acquire.submit_v3 uses (internal/api) —
// carrying the daemon-assigned consumer. This is not a second acquisition
// policy surface: a job created here enters the same waterfall as any other
// submission, including LibKey-routed institutional handoff where configured
// (ADR-0016 Decision 1).
//
// Every valid key rechecks holdings immediately before submission. Only a
// fresh artifact-present claim suppresses the ordinary app submission; the
// result is counted as already_owned (ADR-0008 invariant 2).
// submitPageBulkMembers submits one canonical key per member. It returns a
// non-nil error only when a member cannot be classified as valid or invalid:
// a daemon-side submit failure carries no per-key verdict, so the caller must
// fail the chunk instead of caching a per-key outcome. Callers that aggregate
// across keys (the V1 non-cohort path) keep every classifiable member and
// fold the failure into invalid with a log line; only the V2 cohort path
// propagates the error.
func (b *Bridge) submitPageBulkMembers(ctx context.Context, keys []string) ([]batch.MemberOutcome, error) {
	ctx = b.routingContext(ctx)
	outcomes := make([]batch.MemberOutcome, 0, len(keys))
	for _, key := range keys {
		outcome := batch.MemberOutcome{CanonicalKey: key}
		wr, ok := pageBulkWorkRequest(key)
		if !ok {
			outcome.Outcome = "invalid"
			outcomes = append(outcomes, outcome)
			continue
		}
		if kind, value, ok := pageBulkIdentifierOf(wr); ok {
			if _, readyJobID, _, statusErr := b.canonicalJobStatus(ctx, kind, value); statusErr == nil && readyJobID != "" {
				outcome.Outcome = "already_owned"
				outcomes = append(outcomes, outcome)
				continue
			}
		}
		query := ownership.QueryFor(wr.Identifiers.DOI, wr.Identifiers.ArXiv, wr.Identifiers.PMID, wr.DesiredVersion, ownership.EntityUnknown).WithPMCID(wr.Identifiers.PMCID)
		decision, _ := b.pageBulkOwnership(ctx, query)
		if decision.Suppress {
			outcome.Outcome = "already_owned"
			outcomes = append(outcomes, outcome)
			continue
		}
		if b.svc == nil {
			return outcomes, errors.New("page-bulk submit unavailable: no application service")
		}
		result, err := b.svc.SubmitWithOptionsAs(ctx, job.PrincipalUnknown, wr, app.SubmitOptions{Consumer: pageBulkConsumer})
		if err != nil {
			var invalid *app.InvalidRequestError
			if errors.As(err, &invalid) {
				// Page-bulk requests never select a resolver. An unknown default
				// therefore belongs to daemon configuration, not this member.
				if name := strings.TrimSpace(b.svc.Config.Browser.DefaultResolver); name != "" {
					if _, ok := b.svc.Config.OpenURLBaseFor(name); !ok {
						return outcomes, fmt.Errorf("page-bulk default resolver: %w", err)
					}
				}
				outcome.Outcome = "invalid"
				outcomes = append(outcomes, outcome)
				continue
			}
			log.Printf("papio: page-bulk submit for %s failed: %v", key, err)
			return outcomes, err
		}
		outcome.JobID = result.JobID
		if result.Existing {
			outcome.Outcome = "joined"
		} else {
			outcome.Outcome = "submitted"
		}
		outcomes = append(outcomes, outcome)
	}
	return outcomes, nil
}

func memberCounts(outcomes []batch.MemberOutcome) (submitted, joined, owned, invalid int64) {
	for _, outcome := range outcomes {
		switch outcome.Outcome {
		case "submitted":
			submitted++
		case "joined":
			joined++
		case "already_owned":
			owned++
		default:
			invalid++
		}
	}
	return
}

func (b *Bridge) pageBulkSubmit(ctx context.Context, request *protocol.PageBulkSubmitRequestPayload) ([]json.RawMessage, error) {
	// V1 has no request-id cache to replay against, so a daemon-side failure
	// keeps the legacy accounting: the failed key counts invalid and later
	// keys still submit.
	outcomes := make([]batch.MemberOutcome, 0, len(request.CanonicalKeys))
	for _, key := range request.CanonicalKeys {
		members, err := b.submitPageBulkMembers(ctx, []string{key})
		outcomes = append(outcomes, members...)
		if err != nil {
			log.Printf("papio: page-bulk submit for %s failed: %v", key, err)
			outcomes = append(outcomes, batch.MemberOutcome{CanonicalKey: key, Outcome: "invalid"})
		}
	}
	submitted, joined, alreadyOwned, invalid := memberCounts(outcomes)
	batchID := newMsgID()
	at := b.now().UTC()
	if recErr := b.recordPageBulkRun(ctx, request.Source, len(request.CanonicalKeys), submitted, invalid, batchID, at); recErr != nil {
		log.Printf("papio: recording page-bulk run: %v", recErr)
	}
	frame, err := b.frame(protocol.MsgPageBulkSubmitResult, "", protocol.PageBulkSubmitResultPayload{
		RequestID: request.RequestID, ScanID: request.ScanID,
		Submitted: submitted, Joined: joined, AlreadyOwned: alreadyOwned, Invalid: invalid,
		BatchID: batchID,
	})
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

func (b *Bridge) pageBulkSubmitV2(ctx context.Context, request *protocol.PageBulkSubmitV2RequestPayload) ([]json.RawMessage, error) {
	if b.cohorts == nil {
		return b.unavailable(request.RequestID, "page_bulk_cohort_unavailable", "page-bulk cohorts are temporarily unavailable", "page bulk cohort", nil)
	}
	result, err := b.cohorts.SubmitChunk(b.routingContext(ctx), batch.ChunkRequest{
		RequestID: request.RequestID, CohortID: request.CohortID,
		Source:      batch.Source{Kind: request.Source.Kind, Label: request.Source.Origin, Detector: request.Source.Detector, ScanID: request.ScanID},
		CohortTotal: int(request.CohortTotal), ChunkIndex: int(request.ChunkIndex),
		FinalChunk: request.FinalChunk, CanonicalKeys: request.CanonicalKeys,
	}, func(submitCtx context.Context, keys []string) ([]batch.MemberOutcome, error) {
		return b.submitPageBulkMembers(submitCtx, keys)
	})
	if err != nil {
		conflict := &batch.ConflictError{}
		if errors.As(err, &conflict) {
			return b.unavailable(request.RequestID, "page_bulk_cohort_conflict", conflict.Error(), "page bulk cohort", err)
		}
		return b.unavailable(request.RequestID, "page_bulk_cohort_unavailable", "page-bulk cohort submission is temporarily unavailable", "page bulk cohort", err)
	}
	payload := protocol.PageBulkSubmitV2ResultPayload{
		RequestID: request.RequestID, ScanID: request.ScanID, CohortID: request.CohortID,
		ChunkIndex: request.ChunkIndex, FinalChunk: request.FinalChunk, BatchID: result.BatchID,
		Membership: result.Membership, PersistedMembers: int64(result.PersistedMembers),
		Submitted: int64(result.Submitted), Joined: int64(result.Joined),
		AlreadyOwned: int64(result.AlreadyOwned), Invalid: int64(result.Invalid),
	}
	if result.CohortTotal != nil {
		v := int64(*result.CohortTotal)
		payload.CohortTotal = &v
	}
	frame, err := b.frame(protocol.MsgPageBulkSubmitV2Result, "", payload)
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

// pageBulkIdentifierOf extracts the identifiers-table (kind, value) pair a
// canonical-key-derived work request names, mirroring pageBulkWorkRequest's
// own key vocabulary.
func pageBulkIdentifierOf(wr protocol.WorkRequest) (string, string, bool) {
	ids := wr.Identifiers
	if ids == nil {
		return "", "", false
	}
	switch {
	case ids.DOI != "":
		return "doi", ids.DOI, true
	case ids.ArXiv != "":
		return "arxiv", ids.ArXiv, true
	case ids.PMID != "":
		return "pmid", ids.PMID, true
	case ids.PMCID != "":
		return "pmcid", ids.PMCID, true
	case ids.OpenAlex != "":
		return "openalex", ids.OpenAlex, true
	}
	return "", "", false
}

// pageBulkWorkRequest maps one status-issued canonical key back to a work
// request. false means the key no longer resolves — either it is stale or it
// never came from this daemon — which the caller counts as invalid rather than
// treating as a Go error (ADR-0019 Decision 7: page-bulk submit is a thin
// transport adapter, not a second validation surface).
func pageBulkWorkRequest(canonicalKey string) (protocol.WorkRequest, bool) {
	kind, value, ok := strings.Cut(canonicalKey, ":")
	if !ok || value == "" {
		return protocol.WorkRequest{}, false
	}
	normKind, normValue, err := normalizePageBulkIdentifier(kind, value)
	if err != nil {
		return protocol.WorkRequest{}, false
	}
	ids := &protocol.Identifiers{}
	switch normKind {
	case "doi":
		ids.DOI = normValue
	case "pmid":
		ids.PMID = normValue
	case "pmcid":
		ids.PMCID = normValue
	case "arxiv":
		ids.ArXiv = normValue
	case "openalex":
		ids.OpenAlex = normValue
	}
	sum := sha256.Sum256([]byte(canonicalKey))
	return protocol.WorkRequest{
		SchemaVersion:  protocol.WorkRequestSchemaVersion,
		RequestID:      "page_bulk_" + hex.EncodeToString(sum[:]),
		DesiredVersion: "any",
		Identifiers:    ids,
	}, true
}

// recordPageBulkRun writes the local-only measurement row for one submitted
// batch (ADR-0019 Decision 10). Funnel counts upstream of submit — detected,
// canonical_unique, eligible, owned_with_pdf, owned_missing_pdf, queued,
// ownership_incomplete — are left at their schema default of 0: the daemon
// keeps no scan-side state to pair them with (see pageBulkStatus and
// pageBulkSubmit's doc comments), so this row honestly reports only what the
// submit call itself observed.
func (b *Bridge) recordPageBulkRun(ctx context.Context, source protocol.PageBulkSubmitSource, selected int, submitted, invalid int64, batchID string, at time.Time) error {
	ts := store.FormatTime(at)
	_, err := b.jobs.S.DB().ExecContext(ctx, `
		INSERT INTO page_bulk_runs (detector_id, source_origin, selected, submitted, invalid, batch_id, opened_at, submitted_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		source.Detector, source.Origin, selected, submitted, invalid, batchID, ts, ts)
	return err
}

// pdfGrabRefusalReason reports why sessionID may not start a PDF grab, or ""
// when it may. It is the whole admission test for the grab path.
//
// It deliberately does NOT compare sessionID against the holder, and the
// conjunct that used to (`b.arbitration.holderSession().ID != sessionID`) was wrong three times
// over:
//
//   - handle's non-holder whitelist already admits MsgPdfGrabRequest (the
//     `case protocol.MsgPdfGrabRequest, ...` arm around bridge.go:2026), so
//     the dispatcher and this function contradicted each other and the
//     stricter one silently won.
//   - A grab is user-initiated and self-routed: the requesting session gets
//     its own steering_path and runs its own chrome.downloads.download into
//     it, and the sweep adopts by directory, not by session. Nothing in the
//     flow needs the daemon to know how to reach this browser unprompted,
//     which is the only thing holdership buys.
//   - Concurrency is fenced by the single effect-permit lane (AllocateEffect
//     below), not by holdership. Refusing a non-holder narrowed nothing and
//     merely made the user's second browser useless.
//
// Holdership still routes DAEMON-initiated work — offers and handoffs — and
// the whitelist's default arm still refuses those from a non-holder.
//
// This is NOT the same as pdfGrabAbandonSession's originator scoping, which
// is correct and stays: "the session that created this grab" is a per-grab
// fact carried by the effect request id, not a claim on the bridge. Do not
// collapse the two — dropping holdership here says nothing about who may
// cancel a grab already in flight.
func (b *Bridge) pdfGrabRefusalReason(sessionID string) string {
	if b == nil {
		return grabReasonInternal
	}
	session := b.sessionByID(sessionID)
	if session == nil {
		return grabReasonNoSession
	}
	if session.Outdated ||
		!slices.Contains(session.Features, pdfGrabV1Feature) ||
		!slices.Contains(session.Features, effectPermitFeature) {
		return grabReasonExtensionOutdated
	}
	return ""
}

func (b *Bridge) pdfGrabGeneration() int64 {
	generation := b.arbitration.generation()
	if generation < 1 || b.arbitration.holderSession() == nil {
		return 0
	}
	return generation
}

// pdfGrab allocates a PDF grab (ADR-0020 Decision 3): a grab id and a
// steering directory under the reserved grabs/ namespace. It never touches
// the requested URL itself — only chrome.downloads.download, steered by the
// extension, ever fetches those bytes, riding the user's own session.
// Allocation is a single daemon-durable transaction: grab row + held PDF
// permit + URL-free authorization event, with the landing directory prepared
// before commit. Steering is returned only for a newly acquired allocation;
// an existing active grab returns "existing" with no steering, and anything
// that cannot be served returns structured "unavailable" carrying both a
// closed-enum reason the UI switches on and a human-readable detail.
// Structured refusal only, never a raw error: an unhandled outcome here
// would decode fine on the extension side but defeat the whole point of a
// closed outcome enum a UI can safely switch on.
func (b *Bridge) pdfGrab(ctx context.Context, sessionID string, request *protocol.PdfGrabRequestPayload) ([]json.RawMessage, error) {
	if reason := b.pdfGrabRefusalReason(sessionID); reason != "" {
		detail := "papio is not connected to this browser yet"
		if reason != grabReasonNoSession {
			detail = "this browser extension cannot save PDFs yet; reload it to finish updating"
		}
		return b.pdfGrabRefusal(request.RequestID, "", "unavailable", reason, detail)
	}
	if b.grabs == nil {
		return b.pdfGrabRefusal(request.RequestID, "", "unavailable", grabReasonNotConfigured, "papio is not set up to save PDFs")
	}
	if b.adoptionLatchUnhealthy() {
		return b.pdfGrabRefusal(request.RequestID, "", "unavailable", grabReasonAdoptionUnhealthy,
			"the downloads folder is not responding (macOS privacy consent?); try again after granting access")
	}
	normalizedHost := strings.ToLower(strings.TrimSpace(request.Host))
	normalizedHost = strings.TrimSuffix(normalizedHost, ".")
	safetyDomain := hostSafetyDomain("pdf_grab", "https://"+normalizedHost)
	if safetyDomain == "" {
		return b.pdfGrabRefusal(request.RequestID, "", "unavailable", grabReasonTabUnusable, "this tab is not a PDF papio can save")
	}
	title := truncate(request.Title, 500)
	var preparedDir string
	prepare := func(grabID string) error {
		dir := filepath.Join(b.cfg.EffectiveAdoptionRoot(), grabsDirName, grabID)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		preparedDir = dir
		return nil
	}
	holderGeneration := b.pdfGrabGeneration()
	g, err := b.grabs.AllocateEffect(ctx, normalizedHost, title, holderGeneration, safetyDomain, b.now().Add(b.actionExpiry()), prepare, request.RequestID)
	if err != nil {
		if preparedDir != "" {
			_ = os.RemoveAll(preparedDir)
		}
		if errors.Is(err, grab.ErrBusy) || errors.Is(err, job.ErrEffectPermitBusy) {
			return b.pdfGrabRefusal(request.RequestID, "", "unavailable", grabReasonBusy, "papio is already busy with another download; try again in a moment")
		}
		log.Printf("papio: pdf grab allocation failed: %v", err)
		return b.pdfGrabRefusal(request.RequestID, "", "unavailable", grabReasonInternal, "could not start this download")
	}
	if g.Outcome == "existing" {
		return b.pdfGrabRefusal(request.RequestID, g.ID, "existing", "", "")
	}
	return b.pdfGrabSteeringResult(request.RequestID, g.ID, preparedDir)
}

// pdfGrabRefusal answers one grab request without allocating anything.
// reason is the closed-enum machine tag; the protocol permits it only on the
// "unavailable" and "not_supported" outcomes, so "existing" passes "".
func (b *Bridge) pdfGrabRefusal(requestID, grabID, outcome, reason, detail string) ([]json.RawMessage, error) {
	frame, err := b.frame(protocol.MsgPdfGrabResult, "", protocol.PdfGrabResultPayload{
		RequestID: requestID, GrabID: grabID, Outcome: outcome, Reason: reason, Detail: detail,
	})
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

func (b *Bridge) pdfGrabSteeringResult(requestID, grabID, preparedDir string) ([]json.RawMessage, error) {
	cleanup := true
	defer func() {
		if cleanup && preparedDir != "" {
			_ = os.RemoveAll(preparedDir)
		}
	}()
	frame, err := b.frame(protocol.MsgPdfGrabResult, "", protocol.PdfGrabResultPayload{
		RequestID: requestID, GrabID: grabID, Outcome: "steering",
		SteeringPath: "papio/" + grabsDirName + "/" + grabID + "/",
	})
	if err != nil {
		return nil, err
	}
	cleanup = false
	return []json.RawMessage{frame}, nil
}

func (b *Bridge) pdfGrabStatus(ctx context.Context, request *protocol.PdfGrabStatusRequestPayload) ([]json.RawMessage, error) {
	result := protocol.PdfGrabStatusResultPayload{
		RequestID: request.RequestID,
		GrabID:    request.GrabID,
	}
	if b.grabs == nil {
		result.Outcome = "unavailable"
		result.Detail = "papio is not set up to save PDFs"
	} else {
		g, err := b.grabs.Get(ctx, request.GrabID)
		if err != nil {
			log.Printf("papio: pdf grab status lookup failed: %v", err)
			result.Outcome = "unavailable"
			result.Detail = "could not read grab status"
		} else if g == nil || g.State == grab.StateDismissing {
			result.Outcome = "not_found"
		} else {
			result.State = string(g.State)
			result.Outcome = g.Outcome
			result.Detail = g.Detail
			result.JobID = g.JobID
		}
	}
	frame, err := b.frame(protocol.MsgPdfGrabStatusResult, "", result)
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

func (b *Bridge) pdfGrabAbandon(ctx context.Context, request *protocol.PdfGrabAbandonRequestPayload) ([]json.RawMessage, error) {
	return b.pdfGrabAbandonWith(ctx, request, "", func() error {
		return b.grabs.MarkAbandoned(ctx, request.GrabID, "The PDF grab download was interrupted")
	})
}

// pdfGrabAbandonSession cancels a grab on behalf of the browser that started
// it. The admission test is the same capability check the grab path uses —
// holdership is irrelevant here too — and the originator fence lives where it
// belongs, in MarkAbandonedForRequest: only the effect request id that
// allocated a capture may release its occupancy.
func (b *Bridge) pdfGrabAbandonSession(ctx context.Context, sessionID string, request *protocol.PdfGrabAbandonRequestPayload) ([]json.RawMessage, error) {
	if b.pdfGrabRefusalReason(sessionID) != "" {
		// "unavailable", not "conflict": a conflict names a durable grab
		// state, and this refusal reads no grab row at all. The old code
		// emitted conflict with an empty state, which fails the outbound
		// self-validation the frame builder runs — so the refusal did not
		// refuse one request, it errored out of Sync and disconnected the
		// browser.
		frame, err := b.frame(protocol.MsgPdfGrabAbandonResult, "", protocol.PdfGrabAbandonResultPayload{
			RequestID: request.RequestID, GrabID: request.GrabID,
			Outcome: "unavailable", Detail: "only the browser that started this download can cancel it",
		})
		if err != nil {
			return nil, err
		}
		return []json.RawMessage{frame}, nil
	}
	return b.pdfGrabAbandonWith(ctx, request, request.RequestID, func() error {
		err := b.grabs.MarkAbandonedForRequest(ctx, request.GrabID, request.RequestID, b.pdfGrabGeneration(), "The PDF grab download was interrupted")
		if err == nil {
			return nil
		}
		// The fenced path deliberately covers only occupying captures, so a
		// capture whose permit is already settled falls through to here with
		// nothing in flight. Refusing it would leave the row — and every retry
		// for that paper, allocation being idempotent per host and title — waiting on
		// AbandonStaleAwaiting's cutoff hours later for no safety gain.
		return b.grabs.MarkAbandonedUnoccupied(ctx, request.GrabID, "The PDF grab download was interrupted")
	})
}

func (b *Bridge) pdfGrabAbandonWith(ctx context.Context, request *protocol.PdfGrabAbandonRequestPayload, expectedRequestID string, abandon func() error) ([]json.RawMessage, error) {
	result := protocol.PdfGrabAbandonResultPayload{
		RequestID: request.RequestID,
		GrabID:    request.GrabID,
		State:     string(grab.StateAbandoned),
		Outcome:   "abandoned",
	}
	if b.grabs == nil {
		result.State = ""
		result.Outcome = "unavailable"
		result.Detail = "papio is not set up to save PDFs"
	} else if err := abandon(); err != nil {
		// A lost acknowledgment is ambiguous: inspect the durable row before
		// deciding whether the retry succeeded, found nothing, or conflicts
		// with a later grab lifecycle transition.
		g, getErr := b.grabs.Get(ctx, request.GrabID)
		if getErr != nil {
			log.Printf("papio: pdf grab abandon lookup failed: %v", getErr)
			result.State = ""
			result.Outcome = "unavailable"
			result.Detail = "could not inspect grab"
		} else if g == nil || g.State == grab.StateDismissing {
			result.State = ""
			result.Outcome = "not_found"
		} else if g.State == grab.StateAbandoned && (expectedRequestID == "" || g.EffectRequestID == expectedRequestID) {
			result.State = string(grab.StateAbandoned)
			result.Outcome = "abandoned"
			result.Detail = g.Detail
		} else {
			result.State = string(g.State)
			result.Outcome = "conflict"
			result.Detail = "this download has already finished, or a different browser started it"
		}
	}
	frame, err := b.frame(protocol.MsgPdfGrabAbandonResult, "", result)
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

// pdfGrabSuggest serves pdf_grab_suggest_request, the inbox's read-only
// "which pending job is this?" ranking for one parked, DOI-less grab. It is
// a thin wire adapter over Bridge.SuggestGrabCandidates — the same method
// `papio grabs suggest` and the grabs.suggest RPC already call — so the
// ranking is built from exactly one decision path, never redecided per
// surface.
//
// SuggestGrabCandidates re-validates the quarantined PDF through the worker
// on every call (see its own doc comment for why a cached report would be
// wrong), which is materially slower than an ordinary frame handler, so it
// runs outside Sync like every other file request: answerFileRequest bounds a
// burst of them and sends each answer when its validation ends.
//
// Every routine failure SuggestGrabCandidates reports through its closed
// Outcome enum is carried straight to the wire outcome; nothing here may
// become a raw Go error, or a stale inbox click would tear down the whole
// browser session (the reviewPreview footgun AGENTS.md documents).
//
// Frame size: 25 suggestions at their field caps encode to roughly 156 KiB of
// ASCII, but the caps count characters, so text that needs several bytes for
// each can pass MaxBrowserMessageBytes (256 KiB). An oversized frame ends the
// session, so the lowest-ranked rows are dropped until it fits and Truncated
// says so. drainFileReplies keeps several late answers from sharing a response
// they would overflow.
func (b *Bridge) pdfGrabSuggest(ctx context.Context, sessionID string, request *protocol.PdfGrabSuggestRequestPayload) ([]json.RawMessage, error) {
	return b.answerFileRequest(ctx, sessionID,
		&fileReply{msgType: protocol.MsgPdfGrabSuggestResponse, requestID: request.RequestID}, request.GrabID,
		protocol.PdfGrabSuggestResponsePayload{
			RequestID: request.RequestID, GrabID: request.GrabID, Outcome: "unavailable", Detail: fileRequestsBusy,
			Suggestions: []protocol.PdfGrabSuggestionRow{},
		},
		func(ctx context.Context) any {
			return b.grabSuggestPayload(request.RequestID, b.SuggestGrabCandidates(ctx, request.GrabID, int(request.Limit)))
		})
}

func (b *Bridge) grabSuggestPayload(requestID string, result GrabSuggestResult) protocol.PdfGrabSuggestResponsePayload {
	identifiers := make([]protocol.PdfGrabDocumentIdentifier, 0, len(result.DocumentIdentifiers))
	for _, id := range result.DocumentIdentifiers {
		if len(identifiers) == maxGrabDocumentIdentifiers {
			break
		}
		identifiers = append(identifiers, protocol.PdfGrabDocumentIdentifier{
			Kind: id.Kind, Value: id.Value, Source: id.Source,
		})
	}
	// Authors deliberately does not travel on this wire (see
	// PdfGrabSuggestionRow's doc comment): title/year/DOI plus the verdict
	// and its evidence are the minimum a human needs to tell candidates
	// apart, not a mirror of the internal RPC shape.
	suggestions := make([]protocol.PdfGrabSuggestionRow, 0, len(result.Suggestions))
	for _, row := range result.Suggestions {
		evidence := make([]string, 0, len(row.Evidence))
		for _, line := range row.Evidence[:min(len(row.Evidence), maxGrabSuggestionEvidence)] {
			evidence = append(evidence, boundedText(line, 300))
		}
		suggestions = append(suggestions, protocol.PdfGrabSuggestionRow{
			JobID: row.JobID, Title: boundedText(row.Title, 500), Year: int64(row.Year), DOI: row.DOI,
			Verdict: row.Verdict, Reason: boundedText(row.Reason, 500), Evidence: evidence,
		})
	}
	payload := protocol.PdfGrabSuggestResponsePayload{
		RequestID: requestID, GrabID: result.GrabID, Outcome: result.Outcome, Detail: result.Detail,
		DocumentIdentifiers: identifiers, Suggestions: suggestions, Truncated: result.Truncated,
	}
	for len(payload.Suggestions) > 0 && !b.frameFits(protocol.MsgPdfGrabSuggestResponse, payload) {
		payload.Suggestions, payload.Truncated = payload.Suggestions[:len(payload.Suggestions)-1], true
	}
	return payload
}

// pdfGrabConfirm serves pdf_grab_confirm_request, the write counterpart to
// pdf_grab_suggest_request: the operator has picked one ranked candidate in
// the inbox and this binds the parked grab to it. It is a thin wire adapter
// over Bridge.ConfirmGrabCandidate — the same method `papio grabs confirm`
// and the grabs.confirm RPC already call, through the same
// MarkBoundToJobFenced fence autonomous binding uses — so there is exactly
// one place that decision is made.
//
// Confirmation runs outside Sync, in order with the picked job's other files:
// it validates the PDF, and adoption staging can block behind macOS privacy
// consent. The durable bind fence arbitrates competing picks.
//
// Every routine failure ConfirmGrabCandidate reports, including the
// refused_identity veto, is carried straight to the wire outcome; nothing
// here may become a raw Go error.
func (b *Bridge) pdfGrabConfirm(ctx context.Context, sessionID string, request *protocol.PdfGrabConfirmRequestPayload) ([]json.RawMessage, error) {
	payload := func(result GrabConfirmResult) any {
		return protocol.PdfGrabConfirmResponsePayload{
			RequestID: request.RequestID, GrabID: result.GrabID, JobID: result.JobID, Outcome: result.Outcome, Detail: result.Detail,
		}
	}
	return b.answerFileRequest(ctx, sessionID,
		&fileReply{msgType: protocol.MsgPdfGrabConfirmResponse, requestID: request.RequestID}, request.JobID,
		payload(GrabConfirmResult{GrabID: request.GrabID, JobID: request.JobID, Outcome: "unavailable", Detail: fileRequestsBusy}),
		func(ctx context.Context) any {
			return payload(b.ConfirmGrabCandidate(ctx, request.GrabID, request.JobID))
		})
}

// pruneDeliveryMetadata drops unpaired frames after the short handoff window.
// The maps carry only job/download correlation and bounded route evidence.
func (b *Bridge) pruneDeliveryMetadata(now time.Time) {
	for key, pending := range b.pendingDownloads {
		if now.Sub(pending.ReceivedAt) > deliveryContextTTL {
			delete(b.pendingDownloads, key)
		}
	}
	for key, pending := range b.deliveryContexts {
		if now.Sub(pending.ReceivedAt) > deliveryContextTTL {
			delete(b.deliveryContexts, key)
		}
	}
}

func browserDeliveryContext(payload *protocol.DeliveryContextPayload) *app.BrowserDeliveryContext {
	if payload == nil {
		return nil
	}
	return &app.BrowserDeliveryContext{
		Route:           payload.Route,
		PageHost:        payload.PageHost,
		SessionEvidence: payload.SessionEvidence,
	}
}

// deliveryContext records the job/download-scoped route and, when the
// completion frame has already arrived, applies it to the browser candidate.
func (b *Bridge) deliveryContext(ctx context.Context, jobID string, payload *protocol.DeliveryContextPayload) error {
	// Older extensions equate requires_auth=false with open access. A
	// LibKey link with unknown session state confers no such licence. The
	// completion may already have closed its action when this frame arrives.
	if payload.Route == "oa" {
		var detail string
		err := b.jobs.S.DB().QueryRowContext(ctx, `SELECT detail FROM human_actions
			WHERE job_id=? AND kind='openurl_handoff' ORDER BY id DESC LIMIT 1`, jobID).Scan(&detail)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if job.IsLibKeyHandoff(detail) {
			corrected := *payload
			corrected.Route = "resolver"
			payload = &corrected
		}
	}
	b.pruneDeliveryMetadata(b.now())
	key := browserDownloadKey{JobID: jobID, DownloadID: payload.DownloadID}
	detail := map[string]any{
		"download_id":      payload.DownloadID,
		"route":            payload.Route,
		"session_evidence": payload.SessionEvidence,
	}
	if payload.PageHost != "" {
		detail["page_host"] = payload.PageHost
	}
	if err := b.jobs.S.AppendEvent(ctx, jobID, "browser.delivery_context", detail); err != nil {
		return err
	}
	pending, ok := b.pendingDownloads[key]
	if !ok {
		unconfirmed, err := b.deliveryProvenanceUnconfirmed(ctx, key)
		if err != nil {
			return err
		}
		if unconfirmed {
			delete(b.deliveryContexts, key)
			return nil
		}
	}
	b.deliveryContexts[key] = pendingDeliveryContext{Payload: *payload, ReceivedAt: b.now()}
	if !ok {
		return nil
	}
	if pending.Adopting {
		return nil
	}
	provenance := browserDeliveryContext(payload)
	if pending.CandidateID != 0 {
		applied, err := b.jobs.ApplyBrowserDeliveryContextToCandidate(ctx, jobID, pending.CandidateID, payload.Route, payload.SessionEvidence, pageHostURL(payload.PageHost))
		if err != nil {
			return err
		}
		if !applied {
			// The candidate binding disappeared; keep both frames briefly so a
			// directory sweep can retry adoption instead of annotating a
			// different browser candidate.
			return nil
		}
		delete(b.deliveryContexts, key)
		delete(b.pendingDownloads, key)
		return nil
	}
	pending.Adopting = true
	pending.run = &adoptionRun{}
	b.pendingDownloads[key] = pending
	wait, stopWaiting := context.WithTimeout(ctx, b.adoptionGrace)
	defer stopWaiting()
	b.startAdoption(wait, jobID, pending, provenance,
		func(ctx context.Context, candidateID int64, err error) {
			if err := b.settleDeliveryContext(ctx, key, pending, candidateID, err); err != nil {
				log.Printf("papio: applying browser delivery context: %v", err)
			}
		})
	return nil
}

func pageHostURL(host string) string {
	if host == "" {
		return ""
	}
	return "https://" + host
}

// errArtifactSuperseded reports bytes that lost the insert-only artifact-winner
// decision for the job attempt. The delivery is not a transport failure and not
// a deferrable environmental failure: another materialization already produced
// the artifact for this attempt, so these bytes must never be attached.
var errArtifactSuperseded = errors.New("artifact winner already decided for this job attempt")

// adoptionPath resolves the reported download strictly under the job's adoption
// directory. The filename has already passed protocol validation (no path
// separators); this adds IsLocal and a symlink-resolved prefix guard before
// app-side confinement. It walks cfg.AdoptionRoots so a file that landed in
// the superseded <data_dir>/adoptions root before the default moved under the
// browser's download directory is still adoptable.
//
// When no root holds the job's directory, the error names the effective root
// unless a later root failed for an operational reason. The drain-only legacy
// root is normally absent, and reporting its lstat hid where the landing
// directory actually went.
func (b *Bridge) adoptionPath(jobID, filename string) (string, error) {
	if !filepath.IsLocal(filename) {
		return "", fmt.Errorf("adoption filename %q is not a local name", filename)
	}
	var rootErr error
	for _, base := range b.cfg.AdoptionRoots() {
		realRoot, err := filepath.EvalSymlinks(filepath.Join(base, jobID))
		if err != nil {
			rootErr = preferredAdoptionRootError(rootErr, err)
			continue
		}
		full := filepath.Join(realRoot, filename)
		rel, err := filepath.Rel(realRoot, full)
		if err != nil || rel != filename || strings.Contains(rel, "..") {
			return "", fmt.Errorf("adoption path escapes %s", realRoot)
		}
		return full, nil
	}
	return "", fmt.Errorf("adoption root unavailable: %w", rootErr)
}

// preferredAdoptionRootError keeps the first root's resolution failure (the
// effective root comes first in cfg.AdoptionRoots) unless it is a plain
// absence and next is an operational failure worth surfacing instead.
func preferredAdoptionRootError(current, next error) error {
	if current == nil || errors.Is(current, os.ErrNotExist) && !errors.Is(next, os.ErrNotExist) {
		return next
	}
	return current
}

func fileDigest(path string) (string, error) {
	digest, _, err := fileDigestAndSize(path)
	return digest, err
}

func fileDigestAndSize(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	sum := sha256.New()
	size, err := io.Copy(sum, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(sum.Sum(nil)), size, nil
}

// artifactFence carries the winner decision for one delivery across
// validation. digest is the exact bytes weighed; claim/candidate are nil when
// the attempt has no institutional history and the legacy path applies.
type artifactFence struct {
	attempt   int64
	digest    string
	size      int64
	claim     *job.MaterializationClaim
	candidate *job.BrowserCandidate
	governed  bool // the attempt is institutional; winning is mandatory
	replay    bool // this exact artifact already won; do not CAS again
}

// weighArtifact decides whether these bytes may be adopted, WITHOUT committing
// the winner. Committing before validation was a real defect: rejected bytes
// (an HTML interstitial, a wrong-work PDF) permanently won the attempt, and the
// correct file that landed afterwards hashed differently and was refused as
// superseded. The winner must describe bytes that passed validation, so the CAS
// moved to commitArtifact and only the refusal decision happens here.
//
// "Institutional" is any attempt with materialization history, not merely a
// currently live claim: a claim that expired or was abandoned before the file
// landed must not silently fall back to unfenced legacy adoption.
func (b *Bridge) weighArtifact(ctx context.Context, jobID, filename string) (*artifactFence, error) {
	if b.jobs == nil {
		return &artifactFence{}, nil
	}
	full, err := b.adoptionPath(jobID, filename)
	if err != nil {
		return nil, err
	}
	// Completed adoption can bypass the app's validation path, so enforce
	// its regular-file confinement before weighing replayed bytes too.
	if err := artifact.ConfineRegularFile(filepath.Dir(full), full); err != nil {
		return nil, err
	}
	digest, size, err := fileDigestAndSize(full)
	if err != nil {
		return nil, err
	}
	if b.materializationGenerationUnavailable.Load() {
		return &artifactFence{digest: digest, size: size}, nil
	}
	attempt, err := b.jobs.MaterializationAttemptRevision(ctx, jobID)
	if err != nil {
		return nil, err
	}
	decided, hasWinner, err := b.jobs.ArtifactWinner(ctx, jobID, attempt)
	if err != nil {
		return nil, err
	}
	claim, candidate, err := b.jobs.LiveMaterializationClaimForJob(ctx, jobID, attempt, b.arbitration.generation())
	if err != nil {
		return nil, err
	}
	governed := hasWinner || claim != nil
	if candidate == nil {
		// No live claim: fall back to the attempt's candidate history, which
		// both decides that the attempt is institutional and attributes the
		// winner when the claim that produced the bytes has already expired.
		historic, histErr := b.jobs.CandidateForAttempt(ctx, jobID, attempt)
		if histErr != nil {
			return nil, histErr
		}
		if historic != nil {
			candidate = historic
			governed = true
		}
	}
	// Hash every file before adoption, including ordinary generic/direct
	// effects. Their permits are still exact producer correlations even
	// though they do not create an institutional artifact winner.
	// Hashing is intentionally performed before any adoption. The digest is
	// the only byte-level key that can authorize producer recovery.
	if !governed {
		return &artifactFence{attempt: attempt, digest: digest, size: size}, nil
	}
	fence := &artifactFence{
		attempt: attempt, digest: digest, size: size,
		claim: claim, candidate: candidate, governed: true,
	}
	if hasWinner {
		// Replaying the artifact this attempt already committed is idempotent;
		// different bytes are a late producer and must not be attached.
		if decided.SHA256 != digest {
			if eventErr := b.jobs.RecordEvent(ctx, jobID, "browser.artifact_superseded", nil); eventErr != nil {
				log.Printf("papio: recording superseded artifact: %v", eventErr)
			}
			return nil, errArtifactSuperseded
		}
		fence.replay = true
	}
	return fence, nil
}

func artifactProducerIdentity(p *protocol.ArtifactProducerPayload) *job.ArtifactProducerIdentity {
	if p == nil {
		return nil
	}
	producer := &job.ArtifactProducerIdentity{
		Kind:           job.EffectKind(p.EffectKind),
		DriveAttemptID: p.DriveAttemptID, Ordinal: p.Ordinal,
		Strategy: p.Strategy, Revision: p.Revision,
		ClaimID: p.ClaimID, BindingID: p.BindingID,
		EffectOrdinal:          p.EffectOrdinal,
		InstitutionalRequestID: p.InstitutionalRequestID,
	}
	return producer
}

func artifactProducersMatch(a, b *job.ArtifactProducerIdentity) bool {
	if a == nil || b == nil || a.Kind != b.Kind ||
		a.DriveAttemptID != b.DriveAttemptID || a.Strategy != b.Strategy ||
		a.Revision != b.Revision || a.ClaimID != b.ClaimID ||
		a.BindingID != b.BindingID ||
		a.InstitutionalRequestID != b.InstitutionalRequestID {
		return false
	}
	if (a.Ordinal == nil) != (b.Ordinal == nil) ||
		(a.EffectOrdinal == nil) != (b.EffectOrdinal == nil) {
		return false
	}
	if a.Ordinal != nil && *a.Ordinal != *b.Ordinal {
		return false
	}
	return a.EffectOrdinal == nil || *a.EffectOrdinal == *b.EffectOrdinal
}

func (b *Bridge) recoverArtifactProducerExact(ctx context.Context, jobID, filename, digest string) (*job.ArtifactProducerIdentity, error) {
	// Durable filename+SHA correlation is authoritative, including after a
	// daemon restart. Callers that need cleanup must see ambiguity rather than
	// silently treating it as an unrelated artifact.
	return b.jobs.ArtifactProducerForArtifact(ctx, jobID, filename, digest)
}

func (b *Bridge) recoverArtifactProducer(ctx context.Context, jobID, filename, digest string, supplied *job.ArtifactProducerIdentity) *job.ArtifactProducerIdentity {
	producer, err := b.recoverArtifactProducerExact(ctx, jobID, filename, digest)
	if err != nil {
		log.Printf("papio: recovering artifact producer correlation: %v", err)
		return nil
	}
	if producer == nil || (supplied != nil && !artifactProducersMatch(supplied, producer)) {
		return nil
	}
	return producer
}

// persistArtifactCorrelation records the exact bytes and producer tuple
// before adoption. The initial download_complete event may have been emitted
// before Chrome's file rename, so this second durable observation is what
// allows a restart sweep to repair a settled winner without guessing from a
// job or filename.
func (b *Bridge) persistArtifactCorrelation(ctx context.Context, jobID, filename, digest string, producer *job.ArtifactProducerIdentity) error {
	if producer == nil || digest == "" {
		return nil
	}
	return b.jobs.S.AppendEvent(ctx, jobID, "browser.download_complete", map[string]any{
		"filename": filename,
		"sha256":   digest,
		"producer": producer,
	})
}

// queueReoffer marks a job for priority re-offer at the next poll. Adoption
// reaches commitArtifact both while Sync holds b.mu and without it (grab
// confirmation, the adoption sweeper, startAdoption), so
// neither taking b.mu here nor writing reofferPending directly is safe: the
// first deadlocks the session, the second is a concurrent map access that ends
// the process. Commit-side additions land in their own small queue instead,
// and poll folds them into reofferPending under b.mu before it reads it.
func (b *Bridge) queueReoffer(jobID string) {
	b.reofferQueueMu.Lock()
	defer b.reofferQueueMu.Unlock()
	b.reofferQueued[jobID] = true
}

// drainQueuedReoffers folds commit-side additions into reofferPending. The
// caller holds b.mu.
func (b *Bridge) drainQueuedReoffers() {
	b.reofferQueueMu.Lock()
	defer b.reofferQueueMu.Unlock()
	for id := range b.reofferQueued {
		b.reofferPending[id] = true
		delete(b.reofferQueued, id)
	}
}

// discardQueuedReoffers drops commit-side additions that a session reset has
// made meaningless, so a stale job cannot reappear after reofferPending is
// cleared. The caller holds b.mu.
func (b *Bridge) discardQueuedReoffers() {
	b.reofferQueueMu.Lock()
	defer b.reofferQueueMu.Unlock()
	clear(b.reofferQueued)
}

// commitArtifact records the winner for bytes that have just passed validation,
// and settles only the exact effect producer. The winner and occupancy release
// share one SQLite transaction; a restart can recover the producer from the
// pre-adoption download event and repair an already committed winner.
func (b *Bridge) commitArtifact(
	ctx context.Context,
	jobID, filename string,
	fence *artifactFence,
	supplied *job.ArtifactProducerIdentity,
) error {
	if fence == nil {
		return nil
	}
	producer := b.recoverArtifactProducer(ctx, jobID, filename, fence.digest, supplied)
	if !fence.governed {
		if producer != nil {
			settled, err := b.jobs.SettleArtifactProducer(ctx, jobID, *producer)
			if err != nil {
				log.Printf("papio: settling exact ungoverned artifact producer: %v", err)
			} else if settled {
				b.queueReoffer(jobID)
			}
		}
		return nil
	}
	if fence.candidate != nil {
		_, won, settled, err := b.jobs.CommitArtifactWinnerAndProducer(ctx, job.ArtifactWinner{
			JobID: jobID, JobAttemptRevision: fence.attempt, CandidateID: fence.candidate.ID,
			BrowserHolderGeneration: b.arbitration.generation(), SHA256: fence.digest,
		}, producer)
		switch {
		case errors.Is(err, job.ErrMaterializationStale):
			// An uncorrelated artifact still needs a live claim to establish a
			// winner. If exact filename+SHA producer evidence appeared between
			// recovery and commit, release only that historical occupancy;
			// never mutate the stale claim or current offer state.
			lateProducer, recoveryErr := b.recoverArtifactProducerExact(ctx, jobID, filename, fence.digest)
			if recoveryErr != nil {
				log.Printf("papio: late artifact producer recovery refused: %v", recoveryErr)
				return nil
			}
			if lateProducer == nil {
				return nil
			}
			if _, settleErr := b.jobs.SettleArtifactProducer(ctx, jobID, *lateProducer); settleErr != nil {
				log.Printf("papio: late artifact producer settlement refused: %v", settleErr)
			}
			return nil
		case err != nil:
			log.Printf("papio: recording atomic artifact winner for %s: %v", jobID, err)
			if eventErr := b.jobs.RecordEvent(ctx, jobID, "browser.artifact_unfenced",
				map[string]any{"job_attempt_revision": fence.attempt}); eventErr != nil {
				log.Printf("papio: recording unfenced adoption: %v", eventErr)
			}
		case !won:
			if eventErr := b.jobs.RecordEvent(ctx, jobID, "browser.artifact_superseded", nil); eventErr != nil {
				log.Printf("papio: recording superseded artifact: %v", eventErr)
			}
		case settled:
			b.queueReoffer(jobID)
		}
	} else if producer != nil {
		settled, err := b.jobs.SettleArtifactProducer(ctx, jobID, *producer)
		if err != nil {
			log.Printf("papio: settling exact artifact producer: %v", err)
		} else if settled {
			b.queueReoffer(jobID)
		}
	}
	if fence.claim == nil || fence.candidate == nil {
		return nil
	}
	if err := b.jobs.SettleMaterialization(ctx, fence.claim.ID, fence.claim.BindingID,
		int64(b.arbitration.generation()), fence.candidate.InstitutionProfileRevision); err != nil &&
		!errors.Is(err, job.ErrMaterializationStale) &&
		!errors.Is(err, job.ErrMaterializationConflict) {
		log.Printf("papio: settling materialization after adoption: %v", err)
	}
	return nil
}

// ingestAdoptedFile is the single institutional-aware entry point for every
// browser-delivered file, correlated or swept. SweepAdoptions used to call
// b.adopt directly, so a file that landed during daemon downtime or after a
// lost download_complete was adopted with no winner at all — the timer path
// is precisely the one that runs when correlation was missed.
func (b *Bridge) ingestAdoptedFile(
	ctx context.Context,
	jobID, filename string,
	provenance *app.BrowserDeliveryContext,
	producer *job.ArtifactProducerIdentity,
) (int64, error) {
	return b.ingestBrowserDownload(ctx, jobID, pendingBrowserDownload{Filename: filename, Producer: producer}, provenance)
}

func (b *Bridge) ingestBrowserDownload(ctx context.Context, jobID string, download pendingBrowserDownload, provenance *app.BrowserDeliveryContext) (int64, error) {
	filename, producer := download.Filename, download.Producer
	if adm := b.nativeAdmissionForFile(ctx, jobID, filename); adm != nil {
		// Bytes a native admission produced settle only the attempt that
		// admitted them, however they reach the adoption path.
		current, err := b.jobs.MaterializationAttemptRevision(ctx, jobID)
		if err != nil {
			return 0, err
		}
		if current != adm.JobAttemptRevision {
			return 0, job.ErrMaterializationStale
		}
		ctx = app.WithExpectedAttempt(ctx, adm.JobAttemptRevision)
		if producer == nil {
			p := adm.Producer
			producer = &p
		}
	}
	fence, err := b.weighArtifact(ctx, jobID, filename)
	if err != nil {
		return 0, err
	}
	if candidateID, err := b.completedAdoption(ctx, jobID, filename, fence, provenance, producer); err != nil || candidateID != 0 {
		return candidateID, err
	}
	if err := b.persistArtifactCorrelation(ctx, jobID, filename, fence.digest, producer); err != nil {
		return 0, err
	}
	if r := download.Receipt; r != nil && producer == nil && !fence.replay && r.attempt == fence.attempt &&
		r.receipt.BrowserHolderGeneration == b.arbitration.generation() && fence.size == download.SizeBytes {
		ctx = job.WithAdapterDownload(ctx, r.completionSeq, fence.digest, r.receipt.AdapterID, r.receipt.AdapterVersion)
	}
	var candidateID int64
	if provenance != nil {
		candidateID, err = b.adoptWithContext(ctx, jobID, filename, provenance)
	} else {
		candidateID, err = b.adopt(ctx, jobID, filename)
	}
	if err != nil {
		// The sweep can finish between the first ready check and the app's
		// state/lease check. Re-read durable evidence instead of deferring a
		// completion whose exact bytes have now been accepted.
		if recoveredID, recoveryErr := b.completedAdoption(ctx, jobID, filename, fence, provenance, producer); recoveryErr != nil || recoveredID != 0 {
			return recoveredID, recoveryErr
		}
		return candidateID, err
	}
	if commitErr := b.commitArtifact(ctx, jobID, filename, fence, producer); commitErr != nil {
		return candidateID, commitErr
	}
	return candidateID, nil
}

// helloRequired tells a still-connected extension that the daemon lost its
// in-memory browser session (for example, after a daemon restart). The existing
// error frame keeps papio-browser/1 unchanged while instructing the extension
// to reconnect and send the mandatory first hello.
func (b *Bridge) helloRequired() ([]json.RawMessage, error) {
	frame, err := b.frame(protocol.MsgError, "", protocol.ErrorPayload{
		Code:    "expected_hello",
		Message: "hello required before browser session can resume",
	})
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

func (b *Bridge) extensionOutdatedError() ([]json.RawMessage, error) {
	frame, err := b.frame(protocol.MsgError, "", protocol.ErrorPayload{
		Code:    "extension_outdated",
		Message: "update the extension from the store, then reconnect",
	})
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

func compareVersion(left, right string) int {
	parse := func(value string) [3]int {
		var parts [3]int
		for i, raw := range strings.SplitN(value, ".", 3) {
			parts[i], _ = strconv.Atoi(raw)
		}
		return parts
	}
	a, b := parse(left), parse(right)
	for i := range a {
		if a[i] < b[i] {
			return -1
		}
		if a[i] > b[i] {
			return 1
		}
	}
	return 0
}

// extensionVersionNewer rejects malformed versions before using the legacy
// comparison helper: an unparseable hello must never be treated as evidence
// that a previously parked job's provider failure has been fixed.
func extensionVersionNewer(previous, current string) bool {
	return validExtensionVersion(previous) &&
		validExtensionVersion(current) &&
		compareVersion(previous, current) < 0
}

func validExtensionVersion(value string) bool {
	parts := strings.Split(value, ".")
	if len(parts) != 3 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		for _, char := range part {
			if char < '0' || char > '9' {
				return false
			}
		}
		if _, err := strconv.Atoi(part); err != nil {
			return false
		}
	}
	return true
}

const profileEvidenceTTL = 30 * time.Minute

// uncorrelatedEvidenceQuarantine is how long after a profile revision changes
// an uncorrelated observation is refused. A frame with no job correlation
// carries no proof of which revision produced it, so immediately after an
// authority edit there is no way to tell a fresh observation of the new
// identity from a buffered one describing the old. Refusing briefly is the
// fail-closed reading; correlated frames are unaffected because they carry
// their candidate's revision.
const uncorrelatedEvidenceQuarantine = 2 * time.Minute

// recordProfileEvidence persists one institutional-session observation and
// reports whether it was accepted. The observation is fenced to the current
// browser holder generation and to the exact profile revision it was produced
// under; receipt time, not producer time, controls expiry.
//
// For a job-correlated observation the produced-under revision is the revision
// snapshotted on that job's browser candidate, looked up through the attempt's
// candidate HISTORY. Using the "current candidate" query here was a silent
// hole: that query hides a candidate whose profile revision is no longer
// current, so a frame buffered across a profile edit found nothing, fell back
// to the revision live at receipt, and was stored as though the new identity
// had been observed. The whole point of the fence is that it must not be.
//
// Callers that mutate gates or authentication leases MUST check the accepted
// result: acting on a rejected observation reintroduces the same promotion one
// layer up.
// The returned storedID is the durable profile_evidence key, which differs
// from the caller's observationID because it is hashed with the profile,
// revision and holder. Anything that references the evidence row by foreign
// key must use this value, not the input.
func (b *Bridge) recordProfileEvidence(ctx context.Context, observationID, resolverName, jobID string, verdict job.ProfileEvidenceVerdict, source job.ProfileEvidenceSource, producerObservedAt string) (accepted bool, storedID string, err error) {
	if b.jobs == nil {
		return false, "", nil
	}
	if b.materializationGenerationUnavailable.Load() {
		return false, "", errors.New("browser holder generation is unavailable")
	}
	profile, profileErr := b.jobs.InstitutionProfileByConfiguredName(ctx, resolverProfileKey(resolverName))
	if profileErr != nil || profile == nil || profile.TombstonedAt != "" {
		return false, "", profileErr
	}
	observedRevision := profile.Revision
	correlated := strings.TrimSpace(jobID) != ""
	if correlated {
		attempt, attemptErr := b.jobs.MaterializationAttemptRevision(ctx, jobID)
		if attemptErr != nil {
			return false, "", attemptErr
		}
		candidate, candidateErr := b.jobs.CandidateForAttempt(ctx, jobID, attempt)
		if candidateErr != nil {
			return false, "", candidateErr
		}
		if candidate != nil {
			observedRevision = candidate.InstitutionProfileRevision
		}
	} else if profile.Revision > 1 {
		// Only an authority CHANGE is ambiguous. A profile at its first
		// revision has no superseded identity for a buffered frame to be
		// describing, and quarantining that case would refuse warm evidence
		// for the whole window after every daemon start, when profiles are
		// reconciled fresh.
		if changed, parseErr := time.Parse(time.RFC3339Nano, profile.UpdatedAt); parseErr == nil &&
			b.now().UTC().Sub(changed.UTC()) < uncorrelatedEvidenceQuarantine {
			return false, "", nil
		}
	}
	received := b.now().UTC()
	if strings.TrimSpace(producerObservedAt) == "" {
		producerObservedAt = store.FormatTime(received)
	}
	idParts := []string{
		profile.ID, strconv.FormatInt(observedRevision, 10),
		strconv.FormatInt(b.arbitration.generation(), 10), string(verdict), string(source),
	}
	if strings.TrimSpace(observationID) == "" {
		idParts = append(idParts, producerObservedAt)
	} else {
		idParts = append(idParts, observationID)
	}
	sum := sha256.Sum256([]byte(strings.Join(idParts, "\x00")))
	observationID = hex.EncodeToString(sum[:])
	recordErr := b.jobs.RecordProfileEvidence(ctx, job.ProfileEvidenceObservation{
		ObservationID: observationID, BrowserHolderGeneration: b.arbitration.generation(),
		InstitutionProfileID: profile.ID, InstitutionProfileRevision: observedRevision,
		Verdict: verdict, Source: source, ProducerObservedAt: producerObservedAt,
		DaemonReceivedAt: store.FormatTime(received),
		ExpiresAt:        store.FormatTime(received.Add(profileEvidenceTTL)),
	})
	if errors.Is(recordErr, job.ErrProfileEvidenceStale) {
		// The observation describes a superseded profile identity. Discarding
		// it is the fence, not a transport failure — but the caller must not
		// then act on it, so this is reported as not accepted rather than as
		// success.
		return false, "", nil
	}
	if recordErr != nil {
		return false, "", recordErr
	}
	return true, observationID, nil
}

func evidenceVerdict(value string) job.ProfileEvidenceVerdict {

	switch strings.TrimSpace(value) {
	case "warm_verified", "warm", "fresh_auth":
		return job.ProfileEvidenceWarmVerified
	case "auth_returned":
		return job.ProfileEvidenceAuthReturned
	case "signed_out", "signed-out", "logged_out":
		return job.ProfileEvidenceSignedOut
	case "unknown":
		return job.ProfileEvidenceUnknown
	default:
		return job.ProfileEvidenceInconclusive
	}
}
func (b *Bridge) reserveAuthenticationEntry(ctx context.Context, resolverName, jobID string) error {
	profile, err := b.jobs.InstitutionProfileByConfiguredName(ctx, resolverProfileKey(resolverName))
	if err != nil || profile == nil || profile.TombstonedAt != "" || profile.AuthenticationClaimID == "" {
		return err
	}
	leaseID := evidenceObservationID("authentication_entry", profile.AuthenticationClaimID,
		jobID, strconv.FormatInt(b.arbitration.generation(), 10))
	_, err = b.jobs.ReserveAuthenticationEntryLease(ctx, job.AuthenticationEntryLeaseInput{
		AuthenticationClaimID:   profile.AuthenticationClaimID,
		LeaseID:                 leaseID,
		OwnerID:                 jobID,
		BrowserHolderGeneration: b.arbitration.generation(),
		LeaseUntil:              b.now().UTC().Add(profileEvidenceTTL),
	})
	if errors.Is(err, job.ErrAuthenticationEntryLeaseBusy) {
		return nil
	}
	return err
}

func evidenceObservationID(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

// recordAuth appends a timing-only auth event. The AuthPayload structurally
// cannot carry a URL, host, title, query, or fragment, so an identity-provider
// address cannot enter the event stream through this path.
// profilesSharingOneClaim keeps the origin-scoped attribution set only when
// every configured profile on that origin belongs to the SAME authentication
// claim. One claim is one human sign-in entry, so a session observed at that
// origin is a fact about that entry and holds for each profile grouped under
// it. Two claims behind one origin are two entries, and evidence for one is
// never evidence for the other: that case returns nothing and the caller
// fails closed. A profile with no live (untombstoned) row is dropped rather
// than treated as a second claim.
func (b *Bridge) profilesSharingOneClaim(ctx context.Context, names []string) ([]string, error) {
	claim := ""
	var profiles []string
	for _, name := range names {
		key := resolverProfileKey(name)
		profile, err := b.jobs.InstitutionProfileByConfiguredName(ctx, key)
		if err != nil {
			return nil, err
		}
		if profile == nil || profile.TombstonedAt != "" || profile.AuthenticationClaimID == "" {
			continue
		}
		if claim == "" {
			claim = profile.AuthenticationClaimID
		} else if claim != profile.AuthenticationClaimID {
			return nil, nil
		}
		profiles = append(profiles, key)
	}
	return profiles, nil
}

// probeWindowSuffix marks the lastSessionEvidenceAt key of a profile's probe
// window.
const probeWindowSuffix = "\x00probe"
const returnWindowSuffix = "\x00return"

// sessionEvidence records the first attributable profile observation within
// each throttle window, then applies activity/reoffer side effects. Distinct
// profiles remain independently attributable within one sync.
//
// An origin hint attributes to every profile that origin serves, but ONLY
// while those profiles share one authentication claim - the daemon's identity
// for one human sign-in entry; see dev/adr/0028-surface-lifecycle-ownership.md "Decision 2":
// corrected cardinality rule: "a claim may group profiles sharing one human entry",
// and resolving one claim never asserts evidence for another). Two distinct
// claims behind one origin are two human entries, so that frame stays
// unattributable and fails closed exactly as before.
//
// Resolving the hint to a single profile instead made a shared origin
// ambiguous, and the operator's own institution is routinely configured twice
// - once at the top level, once named so a job can request it - so every
// uncorrelated frame for their own library was dropped: a real sign-in
// recorded nothing and released nothing (measured live 2026-08-20).
func (b *Bridge) sessionEvidence(ctx context.Context, p *protocol.SessionEvidencePayload, msgIDs ...string) error {
	if b.lastSessionEvidenceAt == nil {
		b.lastSessionEvidenceAt = map[string]time.Time{}
	}
	if b.reofferRanThisSync == nil {
		b.reofferRanThisSync = map[string]bool{}
	}
	hinted := strings.TrimSpace(p.OriginHint) != ""
	wantedProfiles := []string{resolverProfileKey("")}
	if hinted {
		profiles, err := b.profilesSharingOneClaim(ctx, b.cfg.ResolverProfilesForOrigin(p.OriginHint))
		if err != nil {
			return err
		}
		wantedProfiles = profiles
	}
	now := b.now()
	if p.Evidence != "signed_out" && b.hasResolverAffinity() {
		// Keep origin and claim attribution above authoritative. A profile
		// mapping can never turn an ambiguous probe into evidence, nor can a
		// shared browser's probe release a different browser's queue.
		wantedProfiles = slices.DeleteFunc(wantedProfiles, func(profile string) bool {
			return b.resolverSession(profile, false, now) != b.arbitration.holderSession()
		})
	}
	msgID := ""
	if len(msgIDs) > 0 {
		msgID = msgIDs[0]
	}
	// The frame is validated as RFC3339 before it reaches here.
	observedAt, err := time.Parse(time.RFC3339Nano, p.At)
	if err != nil {
		return err
	}
	// A sign-out withdraws what was shared (job.SharedSignInPredicate), so it
	// is recorded at once, outside the throttle, and releases nothing. The
	// windows open again: the confirmation after the next sign-in is news.
	if p.Evidence == "signed_out" {
		for _, profile := range wantedProfiles {
			obsID := evidenceObservationID("session_evidence", msgID, profile, p.Evidence, p.At)
			if _, _, err := b.recordProfileEvidence(ctx, obsID, profile, "", job.ProfileEvidenceSignedOut, job.ProfileEvidenceProbe, p.At); err != nil {
				return err
			}
			delete(b.lastSessionEvidenceAt, profile)
			delete(b.lastSessionEvidenceAt, profile+probeWindowSuffix)
			delete(b.lastSessionEvidenceAt, profile+returnWindowSuffix)
			delete(b.reofferSourceJobID, profile)
			delete(b.confirmedQueue, profile)
		}
		return nil
	}
	// Recorded profiles drive the side effects. A throttled or unprovable
	// profile is not an error and does not veto its siblings: each profile
	// carries its own evidence row, throttle window and reoffer pin.
	var recorded []string
	throttled := func(key string) bool {
		last := b.lastSessionEvidenceAt[key]
		age := now.Sub(last)
		return !last.IsZero() && age >= 0 && age < sessionEvidenceThrottle
	}
	for _, profile := range wantedProfiles {
		// The resolver probe that confirms a sign-in arrives seconds after the
		// sign-in's own auth_returned frame, inside that frame's window. It is
		// recorded on its own window, which each return opens again (recordAuth),
		// because sharing the sign-in depends on it. Only a paper the browser
		// parked tabless again after that return needs another release.
		probeWindow := profile + probeWindowSuffix
		confirms := false
		if throttled(profile) {
			if p.Evidence != "warm_verified" || throttled(probeWindow) {
				continue
			}
			confirms = true
		}
		obsID := evidenceObservationID("session_evidence", msgID, profile, p.Evidence, p.At)
		accepted, _, err := b.recordProfileEvidence(ctx, obsID, profile, "", evidenceVerdict(p.Evidence), job.ProfileEvidenceProbe, p.At)
		if err != nil {
			return err
		}
		if !accepted {
			// Uncorrelated and unprovable against the current revision. It is
			// not recorded, so it must not release parked work either.
			continue
		}
		// A page read before the last return confirms nothing about it, so it
		// must not hold back the check that does.
		// The uncorrelated return can arrive without a job frame, or later
		// than it. A probe read before that receipt cannot satisfy readiness
		// and must not consume this profile's confirmation window.
		returnWindow := profile + returnWindowSuffix
		if p.Evidence == "auth_returned" {
			b.lastSessionEvidenceAt[returnWindow] = b.now()
		}
		if p.Evidence == "warm_verified" && observedAt.After(b.lastSignInReturnAt) && observedAt.After(b.lastSessionEvidenceAt[returnWindow]) {
			if b.lastSessionEvidenceAt[probeWindow].IsZero() {
				if err := b.resumeConfirmedQueue(ctx, profile); err != nil {
					return err
				}
			}
			b.lastSessionEvidenceAt[probeWindow] = now
		}
		if confirms {
			continue
		}
		b.lastSessionEvidenceAt[profile] = now
		recorded = append(recorded, profile)
	}
	if len(recorded) == 0 {
		return nil
	}
	if err := b.jobs.S.AppendEvent(ctx, "", "browser.session_evidence", nil); err != nil {
		return err
	}
	for _, profile := range recorded {
		if b.reofferRanThisSync[profile] {
			continue
		}
		if err := b.reofferInstitutionalSiblingsForEvidence(ctx, profile, hinted); err != nil {
			return err
		}
		b.reofferRanThisSync[profile] = true
	}
	return nil
}

// reofferInstitutionalSiblingsForEvidence chooses an open institutional
// handoff as the source for the existing sibling reoffer routine. The caller
// has already attributed the observation, so this takes the resolved profile
// key: both the source and every candidate must belong to it. An origin-less
// frame keeps its narrower authority below.
func (b *Bridge) reofferInstitutionalSiblingsForEvidence(ctx context.Context, wantedProfile string, hinted bool) error {
	if !hinted {
		for profile, sourceJobID := range b.reofferSourceJobID {
			if profile != resolverProfileKey("") && sourceJobID != "" {
				// An origin-less frame cannot retire a named-profile pin or
				// prove that the default institution is the authenticated one.
				return nil
			}
		}
	}
	if sourceJobID := b.reofferSourceJobID[wantedProfile]; sourceJobID != "" {
		return b.reofferInstitutionalSiblings(ctx, sourceJobID)
	}
	handoffs, _, err := b.jobs.ListOpenHandoffJobsPage(ctx, handoffPageLimit)
	if err != nil {
		return err
	}
	var fallback string
	for _, item := range handoffs {
		if !item.Action.RequiresAuth ||
			item.Action.Quiesced(b.now()) ||
			resolverProfileKey(item.Row.Policy.Resolver) != wantedProfile {
			continue
		}
		if fallback == "" {
			fallback = item.Row.ID
		}
		if b.offered[item.Row.ID] {
			return b.reofferInstitutionalSiblings(ctx, item.Row.ID)
		}
	}
	if fallback == "" {
		return nil
	}
	return b.reofferInstitutionalSiblings(ctx, fallback)
}
func (b *Bridge) reofferProfileForSource(ctx context.Context, sourceJobID string) (string, bool, error) {
	for profile, pinned := range b.reofferSourceJobID {
		if pinned == sourceJobID {
			return profile, true, nil
		}
	}
	handoffs, _, err := b.jobs.ListOpenHandoffJobsPage(ctx, handoffPageLimit)
	if err != nil {
		return "", false, err
	}
	for _, item := range handoffs {
		if item.Row.ID == sourceJobID && item.Action.RequiresAuth {
			return resolverProfileKey(item.Row.Policy.Resolver), true, nil
		}
	}
	return "", false, nil
}

func (b *Bridge) upsertProfileGate(ctx context.Context, observationKey, resolverName, jobID string, gateType job.HumanGateType, status job.HumanGateStatus, detail string) error {
	if b.jobs == nil {
		return nil
	}
	profile, err := b.jobs.InstitutionProfileByConfiguredName(ctx, resolverProfileKey(resolverName))
	if err != nil || profile == nil || profile.TombstonedAt != "" {
		return err
	}
	scopeClass := string(job.HumanGateScopeInstitutionProfile)
	profileFence := strconv.FormatInt(profile.Revision, 10)
	scopeKey := profile.ID + "\x00" + profileFence
	claimID := ""
	if gateType == job.HumanGateLogin || gateType == job.HumanGateMFA || gateType == job.HumanGateCaptchaOrSecurity {
		claimID = profile.AuthenticationClaimID
		if claimID != "" {
			scopeClass = string(job.HumanGateScopeAuthenticationClaim)
			// Authentication ownership and its one attention surface are
			// shared by claim across profile revisions.
			scopeKey = claimID
		}
	}
	current, err := b.jobs.CurrentHumanGateObservations(ctx, scopeClass, scopeKey)
	if err != nil {
		return err
	}
	if status == job.HumanGateResolved {
		for _, currentGate := range current {
			if currentGate.GateType != gateType || currentGate.Status != job.HumanGateOpen ||
				(!slices.Contains(currentGate.DependentJobIDs, jobID) && !slices.Contains(currentGate.ClaimMemberJobIDs, jobID)) {
				continue
			}
			currentGate.Status = job.HumanGateResolved
			if err := b.jobs.ResolveHumanGateObservation(ctx, currentGate); err != nil && !errors.Is(err, job.ErrConflict) {
				return err
			}
			return nil
		}
		return nil
	}
	// The observation key must identify the OCCURRENCE, not just the job.
	// This early return is what makes exact replay idempotent, and it fires on
	// the id alone regardless of the row's status — so any two genuinely
	// distinct occurrences that hash alike collapse into one, and the second
	// silently fails to reopen a resolved gate. That happened: auth_pending
	// frames without elapsed_ms all keyed on (kind, job) alone, so after a
	// login resolved the gate, the next sign-out for that job was discarded
	// and every sibling stayed parked with no attention surface. Callers now
	// mix the per-frame msg_id in; keep it that way.
	id := evidenceObservationID("human_gate", observationKey, string(gateType), scopeClass, scopeKey)
	for _, row := range current {
		if row.GateType == gateType && row.ID == id {
			return nil
		}
	}
	// A report that arrives while this gate's occurrence is still open
	// belongs to that same open cycle: the IdP hop bounces across several
	// page loads and the legacy auth_pending frame fires on each one.
	// Minting a fresh occurrence id per frame rolls the gate under the
	// extension's in-flight grant, so every claim_observation stamped with
	// the grant's occurrence arrives stale and its drive evidence is
	// dropped. Reuse the open occurrence — id AND revision, making the
	// repeat a true idempotent no-op (the members below derive from the
	// same candidates either way) — instead. A genuinely new cycle has no
	// open occurrence (the resolve path above already returned), so the
	// post-resolve reopen the msg_id mixing exists for still mints.
	openRevision := int64(0)
	if status == job.HumanGateOpen {
		for _, row := range current {
			if row.GateType == gateType && row.Status == job.HumanGateOpen {
				id = row.ID
				openRevision = row.ObservationRevision
				break
			}
		}
	}
	var revision int64 = 1
	for _, row := range current {
		if row.GateType == gateType && row.ObservationRevision >= revision {
			revision = row.ObservationRevision + 1
		}
	}
	if openRevision > 0 {
		revision = openRevision
	}
	if detail == "" {
		detail = "{}"
	}
	return b.jobs.UpsertHumanGateObservation(ctx, job.HumanGateObservation{
		ID: id, GateType: gateType, ScopeClass: scopeClass, ScopeKey: scopeKey,
		InstitutionProfileID: profile.ID, AuthenticationClaimID: claimID,
		// ClaimMemberJobIDs identifies the full claim and its deterministic
		// owner; dependent siblings are derived by the gate authority.
		ClaimMemberJobIDs:   []string{jobID},
		ObservationRevision: revision, Status: status, DetailJSON: detail,
		CreatedAt: store.FormatTime(b.now()), UpdatedAt: store.FormatTime(b.now()),
	})
}

func (b *Bridge) resolveProfileGatesForJob(ctx context.Context, observationKey, resolverName, jobID string, gateTypes ...job.HumanGateType) error {
	for _, gateType := range gateTypes {
		if err := b.upsertProfileGate(ctx, observationKey, resolverName, jobID,
			gateType, job.HumanGateResolved, `{"source":"browser_progress"}`); err != nil {
			return err
		}
	}
	return nil
}

// renewMaterializationLease extends the live claim for a job the human is
// demonstrably still working. RenewMaterializationClaim had no production
// caller, so a login, MFA prompt or CAPTCHA that outlived the action expiry
// let reconciliation abandon the claim underneath the user: the eventual
// callback arrived stale, the candidate went back to eligible, and the bytes
// that finally landed could not be fenced because the store refuses a winner
// to a holder that can no longer prove it owns the effect.
//
// Authentication traffic is the precise signal — it is exactly the slow,
// human-paced interaction that outruns the lease.
func (b *Bridge) renewMaterializationLease(ctx context.Context, jobID string) {
	if b.jobs == nil || strings.TrimSpace(jobID) == "" || b.materializationGenerationUnavailable.Load() {
		return
	}
	attempt, err := b.jobs.MaterializationAttemptRevision(ctx, jobID)
	if err != nil {
		return
	}
	claim, _, err := b.jobs.LiveMaterializationClaimForJob(ctx, jobID, attempt, int64(b.arbitration.generation()))
	if err != nil || claim == nil {
		return
	}
	renewErr := b.jobs.RenewMaterializationClaim(ctx, claim.ID, int64(b.arbitration.generation()), b.now().Add(b.actionExpiry()))
	if renewErr != nil && !errors.Is(renewErr, job.ErrMaterializationStale) {
		log.Printf("papio: renewing materialization lease for %s: %v", jobID, renewErr)
	}
}

func (b *Bridge) recordAuth(ctx context.Context, msg *protocol.BrowserMessage) error {

	kind := "browser.auth_pending"
	if msg.Type == protocol.MsgAuthReturned {
		kind = "browser.auth_returned"
	}
	if b.reofferRanThisSync == nil {
		b.reofferRanThisSync = map[string]bool{}
	}

	detail := map[string]any{}
	elapsed := ""
	if p := msg.Payload.(*protocol.AuthPayload); p.ElapsedMS != nil {
		detail["elapsed_ms"] = *p.ElapsedMS
		elapsed = strconv.FormatInt(*p.ElapsedMS, 10)
	}
	if err := b.jobs.S.AppendEvent(ctx, msg.JobID, kind, detail); err != nil {
		return err
	}
	row, err := b.jobs.Get(ctx, msg.JobID)
	if err != nil {
		return err
	}
	if job.Terminal(row.State) {
		return nil
	}
	// A queued paper can start driving without another offer or accept.
	// Its own sign-in frame, unlike profile evidence, names a real surface.
	delete(b.queuedOffers, msg.JobID)
	b.resumePermissionOffer(msg)
	// Authentication traffic proves the human is still on this job, so the
	// materialization lease must not expire underneath them.
	b.renewMaterializationLease(ctx, msg.JobID)
	resolverName := resolverProfileKey(row.Policy.Resolver)
	if msg.Type == protocol.MsgAuthReturned {
		// The GATE id must identify the occurrence, so it carries msg_id. The
		// EVIDENCE id must not: profile_evidence is append-only with no pruning,
		// and auth_pending arrives with an empty payload and can toggle several
		// times per tab, so keying it per frame grows the table with browsing
		// activity instead of with distinct facts.
		accepted, _, err := b.recordProfileEvidence(ctx, evidenceObservationID("auth_returned", msg.JobID, elapsed), resolverName, msg.JobID, job.ProfileEvidenceAuthReturned, job.ProfileEvidenceAuthReturn, store.FormatTime(b.now()))
		if err != nil {
			return err
		}
		if !accepted {
			// The observation describes a superseded profile identity. Resolving
			// the login gate or promoting the authentication lease on it would
			// assert that the CURRENT identity is authenticated, which is the
			// promotion the evidence fence exists to prevent.
			return nil
		}
		// The first probe after this return decides whether the sign-in is
		// shared, so an earlier probe's window must not swallow it.
		b.lastSignInReturnAt = b.now()
		maps.DeleteFunc(b.lastSessionEvidenceAt, func(key string, _ time.Time) bool {
			return strings.HasSuffix(key, probeWindowSuffix)
		})
		if err := b.upsertProfileGate(ctx, evidenceObservationID("auth_returned", msg.MsgID, msg.JobID, elapsed), resolverName, msg.JobID, job.HumanGateLogin, job.HumanGateResolved, `{"source":"auth_returned"}`); err != nil {
			return err
		}
		if profile, profileErr := b.jobs.InstitutionProfileByConfiguredName(ctx, resolverName); profileErr == nil && profile != nil && profile.AuthenticationClaimID != "" {
			if lease, found, leaseErr := b.jobs.GetAuthenticationEntryLease(ctx, profile.AuthenticationClaimID); leaseErr == nil && found &&
				lease.State == job.AuthenticationEntryLeaseReserved && lease.OwnerID == msg.JobID &&
				lease.BrowserHolderGeneration == int64(b.arbitration.generation()) {
				if evidence, evidenceFound, evidenceErr := b.jobs.CurrentProfileEvidence(ctx, profile.ID, profile.Revision, int64(b.arbitration.generation())); evidenceErr == nil && evidenceFound {
					if convertErr := b.jobs.ConvertAuthenticationEntryLeaseToHuman(ctx, profile.AuthenticationClaimID, lease.LeaseID, msg.JobID, int64(b.arbitration.generation()), evidence); convertErr != nil &&
						!errors.Is(convertErr, job.ErrAuthenticationEntryLeaseDenied) && !errors.Is(convertErr, job.ErrAuthenticationEntryLeaseStale) {
						return convertErr
					}
				}
			}
		}
		if err := b.resolveProfileGatesForJob(ctx,
			evidenceObservationID("auth_returned", msg.MsgID, msg.JobID, elapsed), resolverName, msg.JobID,
			job.HumanGateMFA, job.HumanGateCaptchaOrSecurity); err != nil {
			return err
		}
	} else {
		accepted, _, err := b.recordProfileEvidence(ctx, evidenceObservationID("auth_pending", msg.JobID, elapsed), resolverName, msg.JobID, job.ProfileEvidenceUnknown, job.ProfileEvidenceAuthReturn, store.FormatTime(b.now()))
		if err != nil {
			return err
		}
		if !accepted {
			return nil
		}
		if err := b.upsertProfileGate(ctx, evidenceObservationID("auth_pending", msg.MsgID, msg.JobID, elapsed), resolverName, msg.JobID, job.HumanGateLogin, job.HumanGateOpen, `{"source":"auth_pending"}`); err != nil {
			return err
		}
		if err := b.reserveAuthenticationEntry(ctx, resolverName, msg.JobID); err != nil {
			return err
		}
	}
	if msg.Type != protocol.MsgAuthReturned {
		return nil
	}
	if b.reofferSourceJobID == nil {
		b.reofferSourceJobID = map[string]string{}
	}
	profile, ok, err := b.reofferProfileForSource(ctx, msg.JobID)
	if err != nil {
		return err
	}
	if !ok || b.reofferRanThisSync[profile] {
		return nil
	}
	if err := b.reofferInstitutionalSiblings(ctx, msg.JobID); err != nil {
		return err
	}
	b.reofferRanThisSync[profile] = true
	return nil
}

// handoffQuiescedByEvidence reads what each accepted drive of this action
// actually did and reports whether it has burned its fruitless-epoch budget,
// appending the one audit event that makes the decision visible.
//
// Both the ordinary offer drain and the institutional reoffer release MUST
// consult this, not `HumanAction.Quiesced` alone. Age and fruitlessness are
// different failures: the verified field incident aged only 3.07 days into
// QuiesceAfter's seven-day fence while being offered 38 times with zero
// terminal outcomes. A path that filters on age and then overrides the
// fruitless gate launders a permanently-dead action past it — measured live
// 2026-08-21, where four already-quiesced papers held the entire four-slot
// reoffer budget across 424 releases while 58 healthy papers behind them were
// never volunteered once.
func (b *Bridge) handoffQuiescedByEvidence(
	ctx context.Context,
	id string,
	action job.HumanAction,
) (bool, int, error) {
	events, err := b.jobs.Events(ctx, id)
	if err != nil {
		return false, 0, err
	}
	state := job.ProjectHandoffOfferState(events, action.CreatedAt, b.now())
	if !state.Quiesced {
		return false, state.FruitlessEpochs, nil
	}
	// Only an audit newer than the last repair counts as already-recorded: a
	// paper whose streak was reset and then genuinely re-quiesced must say so
	// again, or the repair would silence every future verdict for it.
	audited := false
	for _, ev := range events {
		switch kind, _ := ev["kind"].(string); kind {
		case job.HandoffEpochsResetEvent:
			audited = false
		case "browser.handoff_quiesced":
			audited = true
		}
	}
	if audited {
		return true, state.FruitlessEpochs, nil
	}
	if err := b.jobs.S.AppendEvent(ctx, id, "browser.handoff_quiesced",
		map[string]any{"reason": "fruitless_drive_limit", "drive_epochs": state.FruitlessEpochs}); err != nil {
		return false, state.FruitlessEpochs, err
	}
	return true, state.FruitlessEpochs, nil
}

// reofferInstitutionalSiblings lets poll reopen only the handoffs that a
// returned institutional session can actually unlock. The caller holds b.mu.
//
// The source is exempt from its own release only because a browser surface
// carries it forward: auth_returned names the tab that just came back, and
// the evidence sweep prefers an already-offered handoff for that reason. A
// source whose latest job_accept said "queued" has no such surface - the
// extension parked it tabless, and with a fresh-link offer it no longer holds
// the URL to open it - so it is released like any sibling. Measured live
// 2026-09-24: a reloaded extension re-accepted the only open institutional
// handoff as queued, both sign-in evidence frames picked it as the source and
// skipped it, and the paper waited for an operator open.
func (b *Bridge) reofferInstitutionalSiblings(ctx context.Context, sourceJobID string) error {
	if b.arbitration.holderSession() == nil || b.now().Sub(b.arbitration.holderSession().LastSyncAt) > sessionStaleAfter {
		return nil
	}
	if b.reofferSourceJobID == nil {
		b.reofferSourceJobID = map[string]string{}
	}

	handoffJobs, _, err := b.jobs.ListOpenHandoffJobsPage(ctx, handoffPageLimit)
	if err != nil {
		return err
	}
	var source *job.Row
	var sourceActionID int64
	for i := range handoffJobs {
		item := &handoffJobs[i]
		if item.Row.ID == sourceJobID {
			row := item.Row
			source = &row
			if item.Action.RequiresAuth {
				sourceActionID = item.Action.ID
			}
			break
		}
	}
	sourceQueued := b.offered[sourceJobID] && b.queuedOffers[sourceJobID]
	sourceProfile := ""
	if source != nil {
		sourceProfile = resolverProfileKey(source.Policy.Resolver)
	}
	profile := sourceProfile
	if profile == "" {
		for candidateProfile, pinned := range b.reofferSourceJobID {
			if pinned == sourceJobID {
				profile = candidateProfile
				break
			}
		}
	}
	if profile == "" {
		return nil
	}
	pinnedSource := b.reofferSourceJobID[profile]
	if source == nil {
		if pinnedSource != sourceJobID {
			return nil
		}
	} else {
		if pinnedSource != "" && pinnedSource != sourceJobID {
			return nil
		}
		if pinnedSource == "" && sourceActionID != 0 {
			b.reofferSourceJobID[profile] = sourceJobID
		}
		if sourceActionID != 0 && !sourceQueued {
			b.authReleased[sourceActionID] = true
		}
	}
	if b.reofferSourceJobID[profile] != sourceJobID {
		return nil
	}

	handoff := make(map[string]job.HumanAction, len(handoffJobs))
	rows := make(map[string]job.Row, len(handoffJobs))
	for _, item := range handoffJobs {
		handoff[item.Row.ID] = item.Action
		rows[item.Row.ID] = item.Row
	}

	inFlight := outstandingOffers(b.offered, b.materializationOffered, b.queuedOffers, b.permissionOffers, handoff, rows, b.pendingDownloads)
	available := maxOutstandingOffers - len(inFlight)
	if available < 0 {
		available = 0
	}

	type candidate struct {
		action job.HumanAction
		row    job.Row
	}
	candidates := make([]candidate, 0, len(handoffJobs))
	for _, item := range handoffJobs {
		action := item.Action
		// Quiesced siblings are excluded for the same reason the seed is: a
		// fresh institutional login must not resurrect a handoff nobody has
		// completed. An explicit `papio actions open` still does. Both
		// quiescence rules apply — the cheap age one here, the evidence one
		// below once the cheap filters have narrowed the set.
		// Never replace a working tab or an unanswered offer. The pinned
		// sweep sees a later queued acknowledgement on the next poll.
		if (item.Row.ID == sourceJobID && !sourceQueued) ||
			inFlight[item.Row.ID] || (b.offered[item.Row.ID] && b.permissionOffers[item.Row.ID].yielded) ||
			!action.RequiresAuth || action.Quiesced(b.now()) {
			continue
		}
		if b.authReleased[action.ID] {
			spent, confirmed := b.confirmedQueue[profile][action.ID]
			if !confirmed || spent || !b.offered[item.Row.ID] || !b.queuedOffers[item.Row.ID] {
				continue
			}
		}
		row := item.Row
		if resolverProfileKey(row.Policy.Resolver) != profile ||
			row.LeaseActive(b.now()) ||
			hasSettledDownload(b.pendingDownloads, row.ID) {
			continue
		}
		if _, offerable := b.offerableAccessMode(row); !offerable {
			delete(b.reofferPending, row.ID)
			continue
		}
		requeued, err := b.institutionalRouteRequeued(ctx, row.ID)
		if err != nil {
			return err
		}
		if requeued {
			continue
		}
		quiesced, _, err := b.handoffQuiescedByEvidence(ctx, row.ID, action)
		if err != nil {
			return err
		}
		if quiesced {
			delete(b.reofferPending, row.ID)
			continue
		}
		candidates = append(candidates, candidate{action: action, row: row})
	}
	// A session going live is not a reason to redrive a paper parked on its
	// own terms step: the new surface lands on the same terms page and takes
	// the institution back from the siblings this release is for.
	ids := make([]string, len(candidates))
	for i, c := range candidates {
		ids[i] = c.row.ID
	}
	termsPending, err := b.termsPendingJobs(ctx, ids)
	if err != nil {
		return err
	}
	candidates = slices.DeleteFunc(candidates, func(c candidate) bool { return termsPending[c.row.ID] })
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].row.CreatedAt == candidates[j].row.CreatedAt {
			return candidates[i].row.ID < candidates[j].row.ID
		}
		return candidates[i].row.CreatedAt < candidates[j].row.CreatedAt
	})
	released := 0
	// The pinned source is kept through a pause, so a later poll releases its
	// siblings after resume.
	paused := b.pause.Paused(ctx)
	for _, candidate := range candidates {
		if paused || released >= maxInstitutionalReoffers ||
			b.arbitration.holderSession() == nil ||
			b.now().Sub(b.arbitration.holderSession().LastSyncAt) > sessionStaleAfter {
			break
		}
		if available <= 0 {
			break
		}
		// Legacy offers can acquire a claim after dispatch. Tracking alone
		// survives a reload, so check the current attempt and generation.
		attempt, err := b.jobs.MaterializationAttemptRevision(ctx, candidate.row.ID)
		if err != nil {
			return err
		}
		claim, _, err := b.jobs.LiveMaterializationClaimForJob(ctx, candidate.row.ID, attempt, b.arbitration.generation())
		if err != nil {
			return err
		}
		if claim != nil {
			continue
		}
		if err := b.jobs.RecordEvent(ctx, candidate.row.ID, "browser.handoff_reoffered",
			map[string]any{"reason": "institutional_session_live"}); err != nil {
			return err
		}
		// Keep the old offer until dispatch. A drive, auth or permission
		// frame later in this same batch can still take ownership of it.
		available--
		// An action first released after confirmation already gets the
		// confirmed turn. A repeated return must not buy it another one.
		if confirmed := b.confirmedQueue[profile]; confirmed != nil {
			confirmed[candidate.action.ID] = true
		}
		b.reofferPending[candidate.row.ID] = true
		b.authReleased[candidate.action.ID] = true
		released++
	}
	return nil
}

// outstandingOffers names the handoff offers IN FLIGHT — not the offers that
// have been sent. maxOutstandingOffers bounds the browser surfaces papio is
// driving concurrently, so a paper the extension has parked in its own queue,
// or one waiting on a human, is not what that bound is for.
//
// Counting sent offers instead deadlocked the operator's whole queue: four
// papers with zero browser candidates held all four slots, answering "queued"
// while they waited behind a single library sign-in, and 128 papers - one of
// them an explicit focus request - could not be offered at all. Concurrency is
// still bounded twice over without them: the extension enforces its own
// HANDOFF_DRIVE_LIMIT, and one sign-in per institution is arbitrated by the
// authentication entry lease.
//
// Legacy URL offers (offered) and claim-paced candidate offers
// (materializationOffered) share the one budget, so both are counted. A
// candidate offer drops out of the scheduler's eligible page once claimed,
// and counting only legacy offers let every later poll spend the whole
// budget again on top of surfaces still being driven.
func outstandingOffers(
	offered map[string]bool,
	materializationOffered map[string]materializationOffer,
	queued map[string]bool,
	permissions map[string]permissionOffer,
	actions map[string]job.HumanAction,
	rows map[string]job.Row,
	settled map[browserDownloadKey]pendingBrowserDownload,
) map[string]bool {
	inFlight := map[string]bool{}
	count := func(jobID string) {
		action, ok := actions[jobID]
		if !ok || action.Kind != handoffActionKind || hasSettledDownload(settled, jobID) {
			return
		}
		row, ok := rows[jobID]
		if ok && row.State == job.StateAwaitingHuman {
			inFlight[jobID] = true
		}
	}
	for jobID := range offered {
		// A queued legacy acknowledgement cannot release a separate
		// candidate reservation or claim for the same paper.
		if !queued[jobID] && !permissions[jobID].yielded {
			count(jobID)
		}
	}
	for jobID := range materializationOffered {
		count(jobID)
	}
	return inFlight
}

func hasSettledDownload(settled map[browserDownloadKey]pendingBrowserDownload, jobID string) bool {
	for key := range settled {
		if key.JobID == jobID {
			return true
		}
	}
	return false
}

// resolverProfileKey keeps the two configured spellings of the default
// institution from being treated as separate authenticated sessions.
func resolverProfileKey(profile string) string {
	if profile == "" || profile == "default" {
		return "default"
	}
	return profile
}

func (b *Bridge) updateCaptureLease(ctx context.Context, jobID string) error {
	if b.captureStore == nil || strings.TrimSpace(jobID) == "" {
		return nil
	}
	events, err := b.jobs.Events(ctx, jobID)
	if err != nil {
		return err
	}
	first, latest := "", ""
	for _, event := range events {
		if event["kind"] != "browser.page_capture" {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		if strings.TrimSpace(stringDetail(detail, "scenario")) == "observed" {
			continue
		}
		path := strings.TrimSpace(stringDetail(detail, "path"))
		if path == "" {
			continue
		}
		if first == "" {
			first = path
		}
		latest = path
	}
	if first == "" || latest == "" {
		return nil
	}
	return b.captureStore.UpdateJob(ctx, jobID, first, latest)
}

// providerDetailRedaction removes URL-shaped and credential-shaped substrings
// from extension-supplied free text before it reaches durable storage.
var providerDetailRedaction = regexp.MustCompile(
	`(?i)([a-z][a-z0-9+.-]*://\S+|[?&][^\s=]{1,64}=[^\s&]+|\b(?:[a-z0-9-]+\.)+[a-z]{2,}(?:/\S*)?|\b[A-Za-z0-9_-]{24,}\.[A-Za-z0-9_-]{8,}\b|\b[A-Fa-f0-9]{32,}\b)`)

// redactProviderDetail keeps a provider's free text diagnosable without making
// the durable event a place where a URL, query token, or credential can land.
// The text is adapter-authored and travels through the extension, so it is
// untrusted input: truncation alone does not sanitise it. Closed outcome codes
// carry the meaning; this string is only ever a human hint.
func redactProviderDetail(detail string) string {
	cleaned := providerDetailRedaction.ReplaceAllString(strings.TrimSpace(detail), "[redacted]")
	if len(cleaned) > 200 {
		cleaned = cleaned[:200]
	}
	return cleaned
}

// suppressCurrentRoute records a durable, exactly-keyed suppression for the
// route this job attempt is currently using, so the scheduler's suppression
// anti-join stops re-selecting the identical tuple. The producer side of
// route_suppressions had no caller at all, which left that anti-join with no
// rows to consume: a route that proved it had no entitlement, or that answered
// with a challenge, was re-offered on the next pass exactly as before.
//
// The key is the candidate's own tuple, so a rediscovery pass that mints a new
// route revision is unaffected — only the route that actually failed is fenced.
// A job with no institutional candidate is not institutional and is skipped.
func (b *Bridge) suppressCurrentRoute(ctx context.Context, jobID string, reason job.RouteSuppressionReason, observationID string) error {
	if b.jobs == nil {
		return nil
	}
	attempt, err := b.jobs.MaterializationAttemptRevision(ctx, jobID)
	if err != nil {
		return err
	}
	candidate, err := b.jobs.CandidateForAttempt(ctx, jobID, attempt)
	if err != nil || candidate == nil {
		return err
	}
	return b.jobs.AddRouteSuppression(ctx, job.RouteSuppression{
		RouteSuppressionKey: job.RouteSuppressionKey{
			JobID: jobID, JobAttemptRevision: candidate.JobAttemptRevision,
			InstitutionProfileID:       candidate.InstitutionProfileID,
			InstitutionProfileRevision: candidate.InstitutionProfileRevision,
			RouteRevision:              candidate.RouteRevision,
			SafetyDomainID:             candidate.SafetyDomainID,
			AdapterRevision:            candidate.AdapterRevision,
			IdentifierStrategy:         candidate.IdentifierStrategy,
		},
		EvidenceObservationID: observationID,
		Reason:                reason,
	})
}

// heldOutcome is a route ending that waits for the job's running adoption. The
// attempt and the handoff name the route it ended.
type heldOutcome struct {
	msgID    string
	payload  *protocol.ProviderOutcomePayload
	attempt  int64
	actionID int64
	detail   string
}

// carryAdoptionAcks marks the acks a session is owed as part of the reply this
// Sync builds, and returns the step that ends the Sync. A reply that was not
// delivered leaves them owed. The caller holds b.mu for both.
func (b *Bridge) carryAdoptionAcks(sessionID string) func(delivered bool) {
	acks := b.adoptionAcks[sessionID]
	for _, ack := range acks {
		b.acksInReply[ack]++
	}
	return func(delivered bool) {
		for _, ack := range acks {
			if b.acksInReply[ack]--; b.acksInReply[ack] == 0 {
				delete(b.acksInReply, ack)
			}
			if !delivered {
				b.oweAck(&adoptionRun{sessionID: sessionID, attempt: ack.attempt}, ack.jobID)
			}
		}
	}
}

// adoptionUnsettled reports whether a new attempt of the job would cost an
// adoption: its file run has not settled, or the ack of this attempt has not
// reached the browser that reported the file. A browser that stopped polling
// waits for nothing. The caller holds b.mu.
func (b *Bridge) adoptionUnsettled(jobID string, attempt int64) bool {
	ack := adoptionAck{jobID: jobID, attempt: attempt}
	if b.adoptions[jobID] != nil || b.acksInReply[ack] > 0 {
		return true
	}
	for sessionID, owed := range b.adoptionAcks {
		session := b.arbitration.session(sessionID)
		if session != nil && b.now().Sub(session.LastSyncAt) <= sessionStaleAfter && slices.Contains(owed, ack) {
			return true
		}
	}
	return false
}

// holdOutcomeForAdoption keeps a route ending until the job's file settles and
// its ack is delivered. A fallback starts a new attempt, which would make the
// adoption stale: the PDF would be refused and its ack dropped. Validation
// closes the handoff, so without an open one the ending has no route left to
// move. The caller holds b.mu.
func (b *Bridge) holdOutcomeForAdoption(ctx context.Context, jobID, msgID string, attempt int64, p *protocol.ProviderOutcomePayload) error {
	action, err := b.openHandoffForJob(ctx, jobID)
	if errors.Is(err, sql.ErrNoRows) {
		return b.recordSupersededOutcome(ctx, jobID, p.Outcome)
	}
	if err != nil {
		return err
	}
	b.heldOutcomes[jobID] = heldOutcome{msgID: msgID, payload: p, attempt: attempt, actionID: action.ID, detail: action.Detail}
	return nil
}

// applyHeldOutcomes applies the held endings whose adoption has settled. An
// adopted file, a retry or another route supersedes the ending. An ending that
// a cancelled Sync could not apply waits for the next one. The caller holds
// b.mu.
func (b *Bridge) applyHeldOutcomes(ctx context.Context) {
	for jobID, held := range b.heldOutcomes {
		if ctx.Err() != nil {
			return
		}
		if b.adoptionUnsettled(jobID, held.attempt) {
			continue
		}
		err := b.applyHeldOutcome(ctx, jobID, held)
		if err != nil && ctx.Err() != nil {
			return
		}
		delete(b.heldOutcomes, jobID)
		if err != nil {
			log.Printf("papio: applying the provider outcome held for %s: %v", jobID, err)
		}
	}
}

func (b *Bridge) applyHeldOutcome(ctx context.Context, jobID string, held heldOutcome) error {
	row, err := b.jobs.Get(ctx, jobID)
	if err != nil {
		return err
	}
	attempt, err := b.jobs.MaterializationAttemptRevision(ctx, jobID)
	if err != nil {
		return err
	}
	action, err := b.openHandoffForJob(ctx, jobID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if row.State != job.StateAwaitingHuman || attempt != held.attempt ||
		action == nil || action.ID != held.actionID || action.Detail != held.detail {
		return b.recordSupersededOutcome(ctx, jobID, held.payload.Outcome)
	}
	return b.applyOutcome(ctx, jobID, held.msgID, held.payload)
}

func (b *Bridge) recordSupersededOutcome(ctx context.Context, jobID, outcome string) error {
	return b.jobs.RecordEvent(ctx, jobID, "browser.route_outcome_superseded", map[string]any{"outcome": outcome})
}

// outcome records a terminal provider observation and applies it.
func (b *Bridge) outcome(ctx context.Context, jobID, msgID string, p *protocol.ProviderOutcomePayload) error {
	// The extension spoke for this drive; nothing is owed any longer.
	delete(b.driveOutcomeDue, jobID)
	if p.Outcome == "native_viewer_download_required" {
		row, readErr := b.jobs.Get(ctx, jobID)
		if readErr != nil {
			return readErr
		}
		if row.State != job.StateAwaitingHuman {
			return nil
		}
		actions, readErr := b.jobs.ListOpenHumanActionsForJobs(ctx, []string{jobID})
		if readErr != nil {
			return readErr
		}
		if !slices.ContainsFunc(actions, func(a job.HumanAction) bool { return a.Kind == handoffActionKind }) {
			return nil // duplicate or superseded handoff; do not replace another task
		}
	}
	sourceExtensionVersion := ""
	if b.arbitration.holderSession() != nil {
		sourceExtensionVersion = b.arbitration.holderSession().ExtensionVersion
	}
	detail := map[string]any{
		"outcome":           p.Outcome,
		"adapter_version":   p.AdapterVersion,
		"detail":            redactProviderDetail(p.Detail),
		"extension_version": sourceExtensionVersion,
	}
	if p.AdapterID != "" {
		detail["adapter_id"] = p.AdapterID
	}
	// Durable attribution. Without this the ranked repair queue cannot name a
	// provider: 124 of 160 historical outcomes carry no adapter and no host, so
	// the pages that defeated papio are unknowable after the fact.
	if host := strings.ToLower(strings.TrimSpace(p.Host)); host != "" {
		detail["host"] = host
	}
	if err := b.jobs.RecordEvent(ctx, jobID, "browser.provider_outcome", detail); err != nil {
		return err
	}
	return b.applyOutcome(ctx, jobID, msgID, p)
}

// applyOutcome maps a recorded provider outcome onto a policy-legal transition.
func (b *Bridge) applyOutcome(ctx context.Context, jobID, msgID string, p *protocol.ProviderOutcomePayload) (err error) {
	defer func() {
		if b.captureStore == nil {
			return
		}
		row, getErr := b.jobs.Get(ctx, jobID)
		if getErr != nil || row.State == job.StateAwaitingHuman {
			return
		}
		if releaseErr := b.captureStore.ReleaseJob(ctx, jobID); err == nil {
			err = releaseErr
		}
	}()
	rowForEvidence, rowErr := b.jobs.Get(ctx, jobID)
	if rowErr != nil {
		return rowErr
	}
	if job.Terminal(rowForEvidence.State) {
		return nil
	}
	if routeEndingOutcome(p.Outcome) {
		// A route fallback installed by an earlier outcome is a new attempt.
		// The outcome names no attempt, so one that arrives before the
		// browser began the new attempt repeats the old route's ending (two
		// page callbacks can classify one refusal page): record it and change
		// nothing, or it would close the fallback before it ran.
		awaiting, err := b.jobs.RouteFallbackAwaitingBrowser(ctx, jobID)
		if err != nil {
			return err
		}
		if awaiting {
			return b.recordSupersededOutcome(ctx, jobID, p.Outcome)
		}
		if p.Outcome == "no_entitlement" || p.Outcome == "document_delivery_available" {
			// The page asked for the user's consent after this route began.
			// A refusal that arrives while the user still owes it is late:
			// it must not close that step or spend the route behind it.
			terms, err := b.termsPendingJobs(ctx, []string{jobID})
			if err != nil {
				return err
			}
			if terms[jobID] {
				return b.recordSupersededOutcome(ctx, jobID, p.Outcome)
			}
		}
		attempt, err := b.jobs.MaterializationAttemptRevision(ctx, jobID)
		if err != nil {
			return err
		}
		if b.adoptionUnsettled(jobID, attempt) {
			return b.holdOutcomeForAdoption(ctx, jobID, msgID, attempt, p)
		}
		// An old page can still report a refusal while the user signs in
		// or the browser delivers a PDF. Check before clearing the login
		// gate or retiring the binding, not just before the switch.
		// A permission yield clears queuedOffers but keeps the tab. Its
		// queued accept is not evidence that the new route started.
		if b.offered[jobID] && b.permissionOffers[jobID].yielded {
			return b.recordSupersededOutcome(ctx, jobID, p.Outcome)
		}
		// The last library still owns its user steps and pending delivery.
		if b.automaticResolverSearch(*rowForEvidence) && p.Outcome != "native_viewer_download_required" {
			if b.cancelSent[jobID] || b.queuedOffers[jobID] || hasSettledDownload(b.pendingDownloads, jobID) {
				return b.recordSupersededOutcome(ctx, jobID, p.Outcome)
			}
			pending, err := b.jobs.ResolverStepPending(ctx, jobID)
			if err != nil {
				return err
			}
			if pending {
				return b.recordSupersededOutcome(ctx, jobID, p.Outcome)
			}
		}
	}
	if (p.Outcome == "human_auth_required" || p.Outcome == "terms_acceptance_required") &&
		!rowForEvidence.Work.HasInstitutionalIdentifier() {
		if err := b.resolveHandoff(ctx, jobID, "resolved"); err != nil {
			return err
		}
		return b.leaveHandoff(ctx, jobID, job.StateUnavailable, string(job.TerminalReasonNoIdentifier))
	}
	verdict := job.ProfileEvidenceInconclusive
	if p.Outcome == "human_auth_required" {
		verdict = job.ProfileEvidenceSignedOut
	}
	outcomeObservationKey := evidenceObservationID("provider_outcome", msgID, jobID, p.Outcome, p.AdapterID, p.AdapterVersion)
	progressObservationKey := evidenceObservationID("provider_progress", msgID, jobID, p.Outcome)
	evidenceAccepted, storedEvidenceID, err := b.recordProfileEvidence(ctx,
		outcomeObservationKey,
		rowForEvidence.Policy.Resolver, jobID, verdict, job.ProfileEvidenceProviderOutcome,
		store.FormatTime(b.now()))
	if err != nil {
		return err
	}
	// A rejected observation describes a superseded identity, so it must not
	// move gates or the authentication lease on the current one. The job's own
	// routing below still runs: refusing to route would strand the job over an
	// authority question that says nothing about whether the work can proceed.
	if evidenceAccepted {
		switch p.Outcome {
		case "human_auth_required":
			// The explicit login gate remains current.
		case "terms_acceptance_required":
			if err := b.resolveProfileGatesForJob(ctx, progressObservationKey,
				rowForEvidence.Policy.Resolver, jobID, job.HumanGateLogin, job.HumanGateMFA, job.HumanGateCaptchaOrSecurity); err != nil {
				return err
			}
		default:
			if err := b.resolveProfileGatesForJob(ctx, progressObservationKey,
				rowForEvidence.Policy.Resolver, jobID, job.HumanGateLogin, job.HumanGateMFA,
				job.HumanGateCaptchaOrSecurity, job.HumanGateTermsRequired); err != nil {
				return err
			}
		}
		switch p.Outcome {
		case "human_auth_required":
			if err := b.upsertProfileGate(ctx, outcomeObservationKey,
				rowForEvidence.Policy.Resolver, jobID, job.HumanGateLogin, job.HumanGateOpen, `{"source":"provider_outcome"}`); err != nil {
				return err
			}
			if err := b.reserveAuthenticationEntry(ctx, rowForEvidence.Policy.Resolver, jobID); err != nil {
				return err
			}
		case "terms_acceptance_required":
			if err := b.upsertProfileGate(ctx, outcomeObservationKey,
				rowForEvidence.Policy.Resolver, jobID, job.HumanGateTermsRequired, job.HumanGateOpen, `{"source":"provider_outcome"}`); err != nil {
				return err
			}
		case "ui_changed":
			lower := strings.ToLower(p.Detail)
			if strings.Contains(lower, "captcha") || strings.Contains(lower, "security") {
				if err := b.upsertProfileGate(ctx, outcomeObservationKey,
					rowForEvidence.Policy.Resolver, jobID, job.HumanGateCaptchaOrSecurity, job.HumanGateOpen, `{"source":"provider_outcome"}`); err != nil {
					return err
				}
				if err := b.reserveAuthenticationEntry(ctx, rowForEvidence.Policy.Resolver, jobID); err != nil {
					return err
				}
				// A challenge is a property of this route, not of the work, so
				// fence the tuple as well as opening the human gate. Without a
				// suppression the scheduler re-selects the identical route the
				// moment the gate resolves.
				if err := b.suppressCurrentRoute(ctx, jobID, job.RouteSuppressionProviderChallenge, storedEvidenceID); err != nil {
					log.Printf("papio: suppressing challenged route for %s: %v", jobID, err)
				}
			}
		}
	}
	if err := b.updateCaptureLease(ctx, jobID); err != nil {
		return err
	}
	if err := b.recordProviderLatch(ctx, jobID, p); err != nil {
		return err
	}
	switch p.Outcome {
	case "cancelled":
		if err := b.resolveHandoff(ctx, jobID, "cancelled"); err != nil {
			return err
		}
		b.cancelSent[jobID] = true
		b.releaseAuthenticationClaimsHeldByJob(ctx, jobID, p.Outcome)
		return b.cancelJob(ctx, jobID, job.TerminalReasonBrowserCancelled)

	case "no_entitlement", "document_delivery_available":
		// The provider has ended this browser drive. Release its exact
		// institution occupancy before rediscovery can move the job into a new
		// active state: the extension's later `job_inactive`/surface close used
		// to lose that race, leaving one resolved no-entitlement page holding
		// the library's only sign-in slot while every sibling waited behind it.
		//
		// This cleanup is best-effort like route suppression below. The outcome
		// still has to resolve the user's handoff if bookkeeping is unavailable;
		// doctor will continue to expose any lease that could not be retired.
		b.retireFinishedProviderBinding(ctx, jobID, p.Outcome)
		// This exact route proved it cannot serve this work. Fence it before
		// any requeue so a rediscovery pass cannot re-select the same tuple.
		if err := b.suppressCurrentRoute(ctx, jobID, job.RouteSuppressionNoEntitlement, storedEvidenceID); err != nil {
			log.Printf("papio: suppressing route after %s for %s: %v", p.Outcome, jobID, err)
		}
		requeued, err := b.institutionalRouteRequeued(ctx, jobID)
		if err != nil {
			return err
		}
		if !requeued {
			// The institutional route has not been disproven yet: a
			// library-first job's library refusal hands the job to its
			// publisher route once, an OA browser action still earns its one
			// institutional fallback, a publisher-first refusal earns the
			// library route, and an institutional action earns one
			// rediscovery pass.
			if fellBack, err := b.fallbackLibraryFirstHandoff(ctx, jobID, p.Outcome); err != nil || fellBack {
				return err
			}
			if fellBack, err := b.fallbackOAHandoff(ctx, jobID, p.Outcome); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				return err
			} else if fellBack {
				return nil
			}
			if handled, err := b.fallbackResolver(ctx, *rowForEvidence, nil, p); err != nil || handled {
				return err
			}
			// Without a library, the refusal can be an open-access route's own.
			// Rediscovery must not offer that route again.
			if _, _, err := b.spendOpenAccessHandoff(ctx, jobID, p.Outcome); err != nil {
				return err
			}
			if err := b.jobs.RecordNoEntitlementRequeue(ctx, jobID, p.Outcome); err != nil {
				return err
			}
			if err := b.resolveHandoff(ctx, jobID, "resolved"); err != nil {
				return err
			}
			return b.leaveHandoff(ctx, jobID, job.StateResolving, "no_entitlement_rediscovery")
		}
		// The route already proved empty. Never convert a rediscovered OA
		// action back to that institutional route and never requeue again.
		// A library route that reports it once more (a redrive or restart
		// offered it again) proves nothing about an open-access route the
		// job still holds. Live 2026-09-24, a paper with a PMC route ended
		// unavailable here. Such a job returns to resolving, where
		// exhaustion re-derives the open-access handoff, or settles the job
		// no_entitlement once no route remains. An open-access action that
		// reported no entitlement leaves only the other open-access routes,
		// and parks terminally when there is none.
		openAccessReported, openAccessRemains, err := b.spendOpenAccessHandoff(ctx, jobID, p.Outcome)
		if err != nil {
			return err
		}
		if !openAccessReported && b.svc != nil {
			if openAccessRemains, err = b.svc.OpenAccessRouteRemains(ctx, jobID); err != nil {
				return err
			}
		}
		if err := b.resolveHandoff(ctx, jobID, "resolved"); err != nil {
			return err
		}
		if openAccessRemains {
			return b.leaveHandoff(ctx, jobID, job.StateResolving, "open_access_route_remains")
		}
		return b.leaveHandoff(ctx, jobID, job.StateUnavailable, p.Outcome)

	case "wrong_work", "ui_changed", "native_viewer_download_required":
		// A diagnosed page failure ended this drive too. Keeping its live
		// binding would block an explicit publisher retry until lease expiry.
		// A security challenge remains owned by the human gate instead.
		lowerDetail := strings.ToLower(p.Detail)
		driveEnded := p.Outcome == "wrong_work" || p.Outcome == "native_viewer_download_required" || (!strings.Contains(lowerDetail, "captcha") && !strings.Contains(lowerDetail, "security"))
		if p.Outcome != "native_viewer_download_required" && b.automaticResolverSearch(*rowForEvidence) && pageFailureNeedsUser(lowerDetail) {
			// A sign-in or challenge also rules out a local fallback.
			driveEnded = false
		}
		if driveEnded && p.Outcome != "native_viewer_download_required" {
			if changed, err := b.fallbackBlockedHandoff(ctx, jobID, p.Outcome); err != nil || changed {
				return err
			}
			if left, err := b.leaveSpentOpenAccessRoute(ctx, jobID, p.Outcome, false); err != nil || left {
				return err
			}
		}
		if driveEnded {
			b.retireFinishedProviderBinding(ctx, jobID, p.Outcome)
		}
		requiresAuth := true
		publisherRoute, publisherFirst := false, false
		var libraryRoute string
		actions, err := b.jobs.ListOpenHumanActionsForJobs(ctx, []string{jobID})
		if err != nil {
			return err
		}
		// A missing handoff must not promise access: the user may still need to
		for _, action := range actions {
			if action.Kind == handoffActionKind {
				requiresAuth = action.RequiresAuth
				publisherRoute = job.IsPublisherHandoff(action)
				publisherFirst = action.Detail == job.PublisherFirstHandoffDetail
				if job.IsLibKeyHandoff(action.Detail) || action.Detail == job.OpenURLFallbackDetail {
					libraryRoute = action.Detail
				}
				break
			}
		}
		// A failed publisher-first DOI offer is not the job's last route: the
		// institution's resolver is next. A library-first job's failed library
		// route likewise hands the job to its one publisher fallback. A PDF
		// viewer means the route reached the paper, so that outcome keeps its
		// manual step.
		if driveEnded && p.Outcome != "native_viewer_download_required" {
			if publisherFirst {
				if fellBack, err := b.fallbackOAHandoff(ctx, jobID, p.Outcome); err != nil || fellBack {
					return err
				}
			} else if !publisherRoute {
				if fellBack, err := b.fallbackLibraryFirstHandoff(ctx, jobID, p.Outcome); err != nil || fellBack {
					return err
				}
			}
			// This institution has no route left. An unused one goes before
			// the manual download, unless a step still belongs to the user.
			if handled, err := b.fallbackResolver(ctx, *rowForEvidence, actions, p); err != nil || handled {
				return err
			}
		}
		if err := b.resolveHandoff(ctx, jobID, "resolved"); err != nil {
			return err
		}
		// Three genuinely different reasons reach this one action kind, and
		// which one it is decides the inbox task family. Take the answer from
		// structure, never prose: the extension emits ui_changed WITH an
		// adapter_id when a known adapter stopped matching its page (drift),
		// and WITHOUT one when no adapter claimed the page at all. Reading the
		// English sentence instead is how all 27 live manual downloads came to
		// share one instruction.
		detail, diagnosis := "papio reached a different work; find and download the requested PDF yourself", job.DiagnosisReasonWrongWork
		if p.Outcome == "ui_changed" {
			if p.AdapterID != "" {
				detail, diagnosis = "papio could not drive the provider page; download the PDF yourself and papio will adopt it", job.DiagnosisReasonProviderAdapterDrift
			} else {
				detail, diagnosis = "papio has no adapter for this provider yet; download the PDF yourself for now", job.DiagnosisReasonProviderAdapterMissing
				// Copy only: whether a capture was kept decorates the
				// sentence and never selects the diagnosis above.
				if strings.Contains(p.Detail, "A sanitized diagnostic was saved locally") {
					detail += "; a sanitized page diagnostic is saved locally; run 'papio adapter captures' to inspect it"
				}
			}
		}
		if p.Outcome == "native_viewer_download_required" {
			detail = "In the PDF viewer, choose Send this PDF in papio, then use the viewer Download button; on Firefox, open the PDF in Chrome first"
			diagnosis = job.DiagnosisReasonNativeViewerDownload
		}
		if publisherRoute {
			detail = job.PublisherHandoffDetail + "\n" + detail
		} else if libraryRoute != "" {
			detail = libraryRoute + "\n" + detail
		}
		// The page, rather than the original paywall, now blocks papio; whether
		// that page needs a sign-in remains the resolved handoff's classification.
		_, err = b.jobs.OpenHumanAction(ctx, jobID, "manual_download", detail,
			job.Access(requiresAuth, "landing_page"), job.WithHumanActionDiagnosis(diagnosis))
		if err == nil {
			// An Open belongs to the route that just finished, not the new
			// manual task. Reusing it immediately re-offers the retired job
			// while the browser is relinquishing its drive and tab binding.
			b.clearMaterializationTracking(jobID)
			delete(b.reofferPending, jobID)
		}
		return err

	case "rate_limited":
		// The provider refused the browser (a block or rate-limit page). The
		// drive is over and the route is not disproven: release its binding,
		// record the host's cooldown where the daemon's own drivers can read
		// it, and retry the job after the cooldown. No drift latch is written
		// (recordProviderLatch ignores this outcome): the adapter did not drift.
		b.retireFinishedProviderBinding(ctx, jobID, p.Outcome)
		if err := b.resolveHandoff(ctx, jobID, "resolved"); err != nil {
			return err
		}
		if host := strings.ToLower(strings.TrimSpace(p.Host)); host != "" {
			if err := b.jobs.RecordEvent(ctx, jobID, job.ProviderCooldownEvent, map[string]any{
				"host":    host,
				"until":   b.now().Add(b.actionExpiry()).UTC().Format(time.RFC3339Nano),
				"outcome": p.Outcome,
			}); err != nil {
				return err
			}
		}
		return b.leaveHandoff(ctx, jobID, job.StateRetryWait, p.Outcome)

	case "human_auth_required", "terms_acceptance_required":
		row, err := b.jobs.Get(ctx, jobID)
		if err != nil {
			return err
		}
		if !row.Work.HasInstitutionalIdentifier() {
			// An OA anti-bot offer can still download a title-matched work, but
			// an auth wall cannot turn a missing identifier into fetchable work.
			if err := b.resolveHandoff(ctx, jobID, "resolved"); err != nil {
				return err
			}
			return b.leaveHandoff(ctx, jobID, job.StateUnavailable, string(job.TerminalReasonNoIdentifier))
		}
		// Still legitimately in progress: keep the job parked and add the
		// specific human action the extension observed.
		//
		// Both outcomes classify as requiring authentication, but only one of
		// them is knowable. human_auth_required is explicit — the extension has
		// observed an auth wall — and recording it unclassified left the field
		// meaning "no sign-in needed" for the one action that most certainly
		// needs one. terms_acceptance_required is genuinely ambiguous: terms can
		// sit behind institutional auth, on a public page, or behind a free
		// account, and the payload carries nothing to tell them apart. It fails
		// closed rather than becoming a third stored value, because wrongly
		// asking a human to sign in costs a prompt while wrongly asserting none
		// is needed is what this field exists to prevent.
		if _, err = b.jobs.OpenHumanAction(ctx, jobID, p.Outcome,
			"the provider requires a human step before the download can proceed",
			job.Access(true, "paywall")); err != nil {
			return err
		}
		if p.Outcome == "human_auth_required" {
			// The browser now has evidence for a previously unknown gate.
			if _, err := b.jobs.S.DB().ExecContext(ctx, `UPDATE human_actions
				SET requires_auth=1, blocked_by='paywall', revision=revision+1
				WHERE job_id=? AND status='open' AND kind='openurl_handoff'
				AND requires_auth=0 AND detail IN (?,?,?)`, jobID,
				job.LibKeyHandoffDetail, job.LibKeyLandingDetail, job.LibKeyResolverDetail); err != nil {
				return err
			}
		}
		if p.Outcome == "terms_acceptance_required" {
			// Opened first: the open action is what keeps this job from being
			// offered again once its claim stops holding the candidate.
			b.parkProviderBindingForHuman(ctx, jobID, p.Outcome)
		}
		return nil

	default:
		return fmt.Errorf("unknown provider outcome %q", p.Outcome)
	}
}

const providerLatchEventKind = "job.latch"

func routeSafetyDomain(routeRevision string) string {
	routeRevision = strings.TrimSpace(routeRevision)
	if routeRevision == "" {
		return ""
	}
	family, _, ok := strings.Cut(routeRevision, "/")
	if !ok || family == "" {
		return ""
	}
	return "route:" + family
}

func hostSafetyDomain(prefix, target string) string {
	parsed, err := url.Parse(target)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" {
		return ""
	}
	return prefix + ":" + strings.ToLower(parsed.Hostname())
}

// retireFinishedProviderBinding releases the completed route's occupancy: the
// job's live materialization claim and every institution sign-in its drive
// held without an entitled landing, so the papers waiting on that sign-in are
// admitted on the next scheduling pass (spec agent-actions-v2 §7 item 3). The
// outcome is recorded as the reason. Effect permits are untouched: an
// unresolved effect still prevents a retry and keeps the entry occupied.
func (b *Bridge) retireFinishedProviderBinding(ctx context.Context, jobID, outcome string) {
	bindingID := ""
	if !b.materializationGenerationUnavailable.Load() {
		attempt, attemptErr := b.jobs.MaterializationAttemptRevision(ctx, jobID)
		if attemptErr != nil {
			log.Printf("papio: reading materialization attempt after %s for %s: %v", outcome, jobID, attemptErr)
		} else {
			claim, _, claimErr := b.jobs.LiveMaterializationClaimForJob(ctx, jobID, attempt, b.arbitration.generation())
			switch {
			case claimErr != nil:
				log.Printf("papio: reading materialization claim after %s for %s: %v", outcome, jobID, claimErr)
			case claim != nil:
				bindingID = claim.BindingID
			}
		}
	}
	if retireErr := b.jobs.RetireMaterializationBindingAfterOutcome(ctx, jobID, bindingID, outcome); retireErr != nil {
		log.Printf("papio: retiring materialization binding after %s for %s: %v", outcome, jobID, retireErr)
	}
}

// releaseAuthenticationClaimsHeldByJob ends the sign-in a job's drive held
// when the drive ends without one of the outcomes that retire its binding.
// Best-effort like retireFinishedProviderBinding: the job's own transition
// still has to happen, and the terminal sweep retries on the next poll.
func (b *Bridge) releaseAuthenticationClaimsHeldByJob(ctx context.Context, jobID, reason string) {
	if b.jobs == nil {
		return
	}
	if _, err := b.jobs.ReleaseAuthenticationClaimsHeldByJob(ctx, jobID, reason); err != nil {
		log.Printf("papio: releasing the institution sign-in held by %s after %s: %v", jobID, reason, err)
	}
}

// parkProviderBindingForHuman parks the job's bound materialization when the
// provider waits on a decision only the operator can make on that tab. The
// tab stays bound so the operator can finish the step there; the institution's
// sign-in slot and the safety domain are freed for sibling papers. A sign-in
// that has not returned, or an in-flight institutional effect, keeps today's
// occupancy (job.ParkMaterializationBindingForHuman). Best-effort like
// retireFinishedProviderBinding: the human action is already durable, and the
// extension repeats the outcome while the page still shows the step.
func (b *Bridge) parkProviderBindingForHuman(ctx context.Context, jobID, outcome string) {
	if b.materializationGenerationUnavailable.Load() {
		return
	}
	attempt, err := b.jobs.MaterializationAttemptRevision(ctx, jobID)
	if err != nil {
		log.Printf("papio: reading materialization attempt after %s for %s: %v", outcome, jobID, err)
		return
	}
	claim, _, err := b.jobs.LiveMaterializationClaimForJob(ctx, jobID, attempt, b.arbitration.generation())
	if err != nil {
		log.Printf("papio: reading materialization claim after %s for %s: %v", outcome, jobID, err)
		return
	}
	if claim == nil {
		return
	}
	if _, err := b.jobs.ParkMaterializationBindingForHuman(ctx, claim.BindingID); err != nil {
		log.Printf("papio: parking materialization binding after %s for %s: %v", outcome, jobID, err)
	}
}

func (b *Bridge) handoffURL(row job.Row, action job.HumanAction) string {
	inst, _ := b.cfg.InstitutionFor(row.Policy.Resolver)
	if job.IsPublisherHandoff(action) {
		target, _ := app.PublisherHandoffURL(action, row, inst)
		return target
	}
	if target, ok := app.OABrowserHandoffURL(action.Detail); ok {
		return target
	}
	if target, ok := app.DocumentDeliveryRetrievalHandoffURL(action.Detail); ok {
		return target
	}
	if target, ok := b.resolveHumanActionURL(action, row); ok {
		return target
	}
	return RouteURL(inst, row.Work)
}

// publisherSafetyDomain is the one provider fence for every DOI browser route.
// It names the route class, not the transport: a plain doi.org link and the
// institution's OpenAthens redirector or EZproxy (app.PublisherHandoffURL) are
// the same DOI route, so a job's offer, its effect permits and its candidate
// (candidateSafetyDomain) agree on one value whichever URL carried it, and a
// config change between two of them cannot split the fence.
const publisherSafetyDomain = "publisher:doi.org"

func actionSafetyDomain(cfg config.Config, row job.Row, action job.HumanAction) string {
	publisherInst, _ := cfg.InstitutionFor(row.Policy.Resolver)
	if _, ok := app.PublisherHandoffURL(action, row, publisherInst); ok {
		return publisherSafetyDomain
	}
	if target, ok := app.OABrowserHandoffURL(action.Detail); ok {
		return hostSafetyDomain("oa", target)
	}
	if target, ok := app.DocumentDeliveryRetrievalHandoffURL(action.Detail); ok {
		return hostSafetyDomain("delivery", target)
	}
	inst, ok := cfg.InstitutionFor(row.Policy.Resolver)
	if !ok {
		return ""
	}
	if action.Detail == job.OpenURLFallbackDetail || !row.Policy.SourceAllowed(config.SourceLibKey) {
		inst.LibKeyMode = config.LibKeyModeOff
	}
	return hostSafetyDomain("institution", RouteURL(inst, row.Work))
}

// recordProviderLatch turns provider observations into durable, job-scoped
// circuit-breaker evidence. The provider outcome frame deliberately has no
// host field; when available, the preceding page-capture event supplies the
// landed provider host without widening the strict wire contract.
func (b *Bridge) recordProviderLatch(ctx context.Context, jobID string, p *protocol.ProviderOutcomePayload) error {
	if b == nil || b.jobs == nil || p == nil {
		return nil
	}
	kind := ""
	switch p.Outcome {
	case "wrong_work", "unexpected_effect", "validation_failed", "failed_validation":
		kind = "no_positive_effects"
	case "ui_changed", "unknown":
		kind = "drift"
	default:
		return nil
	}
	events, err := b.jobs.Events(ctx, jobID)
	if err != nil {
		return err
	}
	domain := ""
	for i := len(events) - 1; i >= 0; i-- {
		detail, _ := events[i]["detail"].(map[string]any)
		switch events[i]["kind"] {
		case "browser.direct_route":
			if stringDetail(detail, "phase") == "offered" || stringDetail(detail, "phase") == "result" {
				domain = stringDetail(detail, "safety_domain")
				if domain == "" {
					domain = routeSafetyDomain(stringDetail(detail, "route_revision"))
				}
			}
		case "browser.provider_drive_epoch_offered", "browser.provider_drive_epoch_started", "browser.provider_drive_epoch_result":
			domain = stringDetail(detail, "safety_domain")
		case "browser.handoff_offered":
			domain = stringDetail(detail, "safety_domain")
		}
		if domain != "" {
			break
		}
	}
	if domain == "" {
		row, rowErr := b.jobs.Get(ctx, jobID)
		if rowErr != nil {
			return rowErr
		}
		actions, actionErr := b.jobs.ListOpenHumanActionsForJobs(ctx, []string{jobID})
		if actionErr != nil {
			return actionErr
		}
		for _, action := range actions {
			if action.Kind == handoffActionKind {
				domain = actionSafetyDomain(b.cfg, *row, action)
				break
			}
		}
		// An observation without an offered route cannot identify a safety
		// domain. Keep the ordinary provider outcome durable, but do not create
		// a latch that would accidentally suspend unrelated browser routes.
		if domain == "" {
			return nil
		}
	}
	// The payload's own host is authoritative when present: the extension made
	// the observation and knows where it stood. The capture scan below is the
	// fallback for older extensions, and it cannot serve the case that most
	// needs attribution — no adapter matched, so no capture was taken.
	host := strings.ToLower(strings.TrimSpace(p.Host))
	if host == "" {
		host = providerOutcomeHost(events, p.AdapterID, p.AdapterVersion)
	}
	for _, event := range events {
		if event["kind"] != providerLatchEventKind {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		if detail["kind"] != kind || stringDetail(detail, "safety_domain") != domain {
			continue
		}
		storedHost := stringDetail(detail, "host")
		// An empty stored host matches any host. Every latch written before the
		// extension reported one carries "", and treating that as a distinct
		// value would write a second latch for the same drift the first time an
		// attributed outcome arrives — measured as one duplicate already in the
		// live store. Gating is unaffected either way (browserOfferLatched
		// skips latches with no adapter id), so this is log hygiene, not
		// correctness.
		if kind == "no_positive_effects" ||
			(stringDetail(detail, "adapter_id") == p.AdapterID &&
				stringDetail(detail, "adapter_version") == p.AdapterVersion &&
				(storedHost == host || storedHost == "")) {
			return nil
		}
	}
	detail := map[string]any{
		"kind":          kind,
		"safety_domain": domain,
	}
	if kind == "drift" {
		detail["adapter_id"] = p.AdapterID
		detail["adapter_version"] = p.AdapterVersion
		detail["host"] = host
	}
	return b.jobs.RecordEvent(ctx, jobID, providerLatchEventKind, detail)
}

func (b *Bridge) appendProviderNoPositiveLatch(ctx context.Context, jobID, domain string) error {
	if b == nil || b.jobs == nil || strings.TrimSpace(domain) == "" {
		return nil
	}
	events, err := b.jobs.Events(ctx, jobID)
	if err != nil {
		return err
	}
	for _, event := range events {
		if event["kind"] != providerLatchEventKind {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		if stringDetail(detail, "kind") == "no_positive_effects" &&
			stringDetail(detail, "safety_domain") == domain {
			return nil
		}
	}
	return b.jobs.RecordEvent(ctx, jobID, providerLatchEventKind, map[string]any{
		"kind": "no_positive_effects", "safety_domain": domain,
	})
}

// recordAdoptionConclusiveLatch distinguishes a rejected adopted file from
// environmental adoption deferral. The app parks an identity rejection with a
// durable transition reason; only that conclusive reason trips the current
// handoff domain, never an unreadable or still-renaming file.
func (b *Bridge) recordAdoptionConclusiveLatch(ctx context.Context, jobID string) error {
	events, err := b.jobs.Events(ctx, jobID)
	if err != nil {
		return err
	}
	domain := ""
	conclusive := false
	for _, event := range events {
		detail, _ := event["detail"].(map[string]any)
		if event["kind"] == "browser.handoff_offered" {
			domain = stringDetail(detail, "safety_domain")
		}
		if event["kind"] == "job.transition" && stringDetail(detail, "reason") == "wrong_work" {
			conclusive = true
		}
	}
	if !conclusive || domain == "" {
		return nil
	}
	return b.appendProviderNoPositiveLatch(ctx, jobID, domain)
}
func providerOutcomeHost(events []map[string]any, adapterID, adapterVersion string) string {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i]["kind"] != "browser.page_capture" {
			continue
		}
		detail, _ := events[i]["detail"].(map[string]any)
		if id := stringDetail(detail, "adapter_id"); id != "" && id != adapterID {
			continue
		}
		if adapterVersion != "" {
			if version := stringDetail(detail, "adapter_version"); version != "" && version != adapterVersion {
				continue
			}
		}
		return strings.ToLower(strings.TrimSpace(stringDetail(detail, "host")))
	}
	return ""
}

func stringDetail(detail map[string]any, key string) string {
	value, _ := detail[key].(string)
	return value
}
func intDetail(detail map[string]any, key string) int {
	switch value := detail[key].(type) {
	case int:
		return value
	case int64:
		return int(value)
	case float64:
		return int(value)
	default:
		return -1
	}
}

// institutionalRouteRequeued reports whether this job already left an
// institutional handoff for an OA rediscovery pass. The event is the durable
// one-shot guard shared with app.exhaustedCandidates.
func (b *Bridge) institutionalRouteRequeued(ctx context.Context, jobID string) (bool, error) {
	events, err := b.jobs.Events(ctx, jobID)
	if err != nil {
		return false, err
	}
	for _, event := range events {
		if kind, _ := event["kind"].(string); kind == "browser.no_entitlement_requeue" {
			return true, nil
		}
	}
	return false, nil
}

// leaveHandoff transitions a parked handoff job out of awaiting_human. It is
// idempotent: if the job already left awaiting_human, it does nothing.
func (b *Bridge) leaveHandoff(ctx context.Context, jobID, to, reason string) error {
	row, err := b.jobs.Get(ctx, jobID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if row.State != job.StateAwaitingHuman {
		return nil
	}
	detail := map[string]any{"reason": reason}
	var opts []job.TransitionOpt
	switch to {
	case job.StateUnavailable:
		// Provider outcomes are dynamic; classify at this boundary while the
		// original observation remains in the transition detail.
		opts = append(opts, job.WithTerminalReason(job.NormalizeTerminalReason(reason)))
	case job.StateRetryWait:
		opts = append(opts, job.WithRetryAt(b.now().Add(b.actionExpiry())))
	}
	if err := b.jobs.Transition(ctx, jobID, job.StateAwaitingHuman, to, detail, opts...); err != nil {
		if errors.Is(err, job.ErrConflict) {
			return nil
		}
		return err
	}
	if to == job.StateResolving {
		if b.rediscovering == nil {
			b.rediscovering = map[string]bool{}
		}
		b.rediscovering[jobID] = true
	}
	return nil
}

// releaseRediscoveredOffers makes the next handoff of a rediscovered job a new
// offer. The offer marks are per job, not per action, so the mark of the route
// that ended withheld every later handoff for the rest of the holder session
// (live 2026-12-30, an open-access handoff waited 15 minutes and never reached
// the browser). It reads only the parked jobs poll already listed, so a job
// that never parks again costs no query. The caller holds b.mu.
func (b *Bridge) releaseRediscoveredOffers(awaiting []job.Row, handoffs []job.OpenHandoffJob) {
	if len(b.rediscovering) == 0 {
		return
	}
	release := func(id string) {
		if !b.rediscovering[id] {
			return
		}
		// An explicit open of the new handoff (focusPending) stays owed.
		delete(b.offered, id)
		delete(b.queuedOffers, id)
		delete(b.materializationOffered, id)
		delete(b.materializationTracked, id)
		delete(b.cancelSent, id)
		delete(b.cancelAnnounced, id)
		delete(b.rediscovering, id)
	}
	for i := range awaiting {
		release(awaiting[i].ID)
	}
	for i := range handoffs {
		release(handoffs[i].Row.ID)
	}
}

// spendOpenAccessHandoff records that the job's open handoff, when it is an
// open-access route, failed. It reports whether it is one and whether the job
// holds another open-access route.
func (b *Bridge) spendOpenAccessHandoff(ctx context.Context, jobID, failure string) (openAccess, remains bool, err error) {
	actions, err := b.jobs.ListOpenHumanActionsForJobs(ctx, []string{jobID})
	if err != nil {
		return false, false, err
	}
	for _, action := range actions {
		if action.Kind != handoffActionKind {
			continue
		}
		target, ok := app.OABrowserHandoffURL(action.Detail)
		if !ok || b.svc == nil {
			return ok, false, nil
		}
		remains, err = b.svc.SpendOpenAccessRoute(ctx, jobID, target, failure)
		return true, remains, err
	}
	return false, false, nil
}

// leaveSpentOpenAccessRoute returns a delegated job to resolving when its
// open-access browser route failed, no library route can follow, and another
// open-access route remains. Exhaustion owns the choice of that route. With
// settle the job leaves even when none remains, and exhaustion settles it.
func (b *Bridge) leaveSpentOpenAccessRoute(ctx context.Context, jobID, failure string, settle bool) (bool, error) {
	row, err := b.jobs.Get(ctx, jobID)
	if err != nil {
		return false, err
	}
	// A finished download still needs the parked job to adopt it.
	if row.State != job.StateAwaitingHuman || hasSettledDownload(b.pendingDownloads, jobID) ||
		b.cfg.EffectiveAccessMode(row.Policy.AccessMode) != config.ModeDelegated {
		return false, nil
	}
	if base, ok := b.cfg.OpenURLBaseFor(row.Policy.Resolver); ok && base != "" {
		if requeued, err := b.institutionalRouteRequeued(ctx, jobID); err != nil || !requeued {
			return false, err
		}
	}
	openAccess, remains, err := b.spendOpenAccessHandoff(ctx, jobID, failure)
	if err != nil || !openAccess || !remains && !settle {
		return false, err
	}
	b.retireFinishedProviderBinding(ctx, jobID, failure)
	if err := b.resolveHandoff(ctx, jobID, "resolved"); err != nil {
		return false, err
	}
	reason := "open_access_route_remains"
	if !remains {
		reason = "open_access_route_spent"
	}
	return true, b.leaveHandoff(ctx, jobID, job.StateResolving, reason)
}

// adopt resolves the reported download strictly under the job's adoption
// directory and hands it to the app for validation.
func (b *Bridge) adopt(ctx context.Context, jobID, filename string) (int64, error) {
	full, err := b.adoptionPath(jobID, filename)
	if err != nil {
		return 0, err
	}
	return b.svc.AdoptDownloadCandidate(ctx, jobID, full)
}

func (b *Bridge) adoptWithContext(ctx context.Context, jobID, filename string, provenance *app.BrowserDeliveryContext) (int64, error) {
	full, err := b.adoptionPath(jobID, filename)
	if err != nil {
		return 0, err
	}
	return b.svc.AdoptDownloadWithContextCandidate(ctx, jobID, full, provenance)
}

// AdoptionScanDeadline bounds one adoption-directory ReadDir syscall. A
// TCC-protected root (for example a download_adoption_root under
// ~/Downloads on macOS) can make open(2) block in-kernel indefinitely: tccd
// is waiting on a consent decision only an interactive process can supply,
// and papio is a background daemon. 2s is far past any real filesystem
// latency but short enough that one hung scan costs at most one poll tick.
//
// It is a var, not a const, solely so the tests that prove the hung-syscall
// behaviour can compress it: they block a ReadDir seam forever, so at the
// production value each one costs a real 2s of wall clock. Production never
// assigns it.
var AdoptionScanDeadline = 2 * time.Second

// ErrAdoptionScanTimeout marks adoption filesystem work that did not return within
// AdoptionScanDeadline — the signature of the TCC consent wall described on
// scanAdoptionDir. Never wrapped, so callers compare it with errors.Is.
var ErrAdoptionScanTimeout = errors.New("adoption directory scan timed out")

// BoundedReadDir runs readDir(dir) — os.ReadDir when readDir is nil — on its
// own goroutine and returns ErrAdoptionScanTimeout if it has not completed
// within AdoptionScanDeadline. Go cannot cancel a syscall already blocked
// in-kernel, so on timeout the goroutine is left running; when afterTimeout
// is non-nil, a second goroutine (which only waits on a channel, never on
// the syscall itself) reports its eventual real result to afterTimeout
// exactly once. Bridge and doctor retain ownership of each operation until
// its worker returns, so repeated timeouts never accumulate blocked syscalls.
func BoundedReadDir(dir string, readDir func(string) ([]os.DirEntry, error), afterTimeout func([]os.DirEntry, error)) ([]os.DirEntry, error) {
	if readDir == nil {
		readDir = os.ReadDir
	}
	type result struct {
		entries []os.DirEntry
		err     error
	}
	done := make(chan result, 1)
	go func() {
		entries, err := readDir(dir)
		done <- result{entries, err}
	}()
	select {
	case r := <-done:
		return r.entries, r.err
	case <-time.After(AdoptionScanDeadline):
		if afterTimeout != nil {
			go func() {
				r := <-done
				afterTimeout(r.entries, r.err)
			}()
		}
		return nil, ErrAdoptionScanTimeout
	}
}

// readAdoptionDir bounds one adoption-directory listing against
// AdoptionScanDeadline and, on a timeout, latches adoption scanning off for
// the whole bridge — not just this job — until the hung call eventually
// returns. A short-circuited or timed-out call reports the same shape of
// error a missing directory does, which every caller here already treats as
// "not adoptable": a scan papio could not complete must never be read as
// evidence a settled file is present (fail-closed adoption semantics). The
// two log lines fire exactly once per transition.
func (b *Bridge) readAdoptionDir(dir string) ([]os.DirEntry, error) {
	return b.readAdoptionDirWith(dir, b.readDir)
}

// readAdoptionDirWith keeps inspection of job landing bytes inside the same
// deadline and single-flight gate as the listing. A blocked open/read must not
// strand the session or start another filesystem call on every poll.
func (b *Bridge) readAdoptionDirWith(dir string, fn func(string) ([]os.DirEntry, error)) ([]os.DirEntry, error) {
	b.adoptionScanMu.Lock()
	if b.adoptionScanGate == nil {
		b.adoptionScanGate = make(chan struct{}, 1)
	}
	gate := b.adoptionScanGate
	suspended := b.adoptionScanSuspended
	b.adoptionScanMu.Unlock()
	if suspended {
		return nil, ErrAdoptionScanTimeout // a prior call is still hung; never stack another
	}

	// Single-flight: acquire the gate for the whole lifetime of the
	// underlying call. If the current holder is itself hung, waiting the
	// full deadline here is pointless — it will latch the bridge; report
	// the same fail-closed timeout without touching the latch.
	select {
	case gate <- struct{}{}:
	case <-time.After(AdoptionScanDeadline):
		return nil, ErrAdoptionScanTimeout
	}

	if fn == nil {
		fn = os.ReadDir
	}
	// Completion and timeout share this lock so a late completion cannot
	// clear the latch just before the caller sets it permanently.
	completed := false
	held := func(d string) ([]os.DirEntry, error) {
		defer func() {
			b.adoptionScanMu.Lock()
			completed = true
			if b.adoptionScanSuspended {
				b.adoptionScanSuspended = false
				log.Printf("papio: adoption scans resumed")
			}
			<-gate
			b.adoptionScanMu.Unlock()
		}()
		return fn(d)
	}
	entries, err := BoundedReadDir(dir, held, nil)
	if errors.Is(err, ErrAdoptionScanTimeout) {
		b.adoptionScanMu.Lock()
		if !completed {
			b.adoptionScanSuspended = true
			log.Printf("papio: adoption scans suspended: %s not responding (macOS privacy consent?)", dir)
		}
		b.adoptionScanMu.Unlock()
	}
	return entries, err
}

// adoptionLatchUnhealthy reports whether the adoption-scan latch
// (adoptionScanSuspended) is currently tripped: prior filesystem work under
// the adoption root missed AdoptionScanDeadline and has not yet returned. It is
// the daemon-side signature of the macOS TCC consent wall AGENTS.md
// documents, and recordAdoptionDeferred uses it to decide whether a failed
// adoption is plausibly that wall (worth a human grant prompt) rather than
// an ordinary transient miss.
func (b *Bridge) adoptionLatchUnhealthy() bool {
	b.adoptionScanMu.Lock()
	defer b.adoptionScanMu.Unlock()
	return b.adoptionScanSuspended
}

// recordAdoptionDeferred appends the durable browser.adoption_deferred event
// for one failed adoption attempt (a completed download whose bytes are not
// yet — or never — going to land in the artifact store) and, only when the
// adoption-scan latch is currently unhealthy, opens or refreshes a
// downloads_access_required human action naming the adoption root.
//
// An ordinary transient defer — the file has not finished writing, a Chrome
// rename race, a confinement violation — leaves the latch healthy and opens
// nothing: those are not fixed by a Full Disk/Files-and-Folders grant, and a
// user should never be sent chasing a permission that was never the
// problem. OpenHumanAction is itself idempotent per (job, kind), so polling
// this on every deferred adoption — download_complete, the periodic
// directory sweep, or the poll-time scan — never opens a second action; it
// just refreshes the one already open. The action resolves the same way
// every other non-advisory action does, on the job's next terminal
// transition (job.Store's transition), which fires the moment adoption
// eventually succeeds.
func (b *Bridge) recordAdoptionDeferred(ctx context.Context, jobID, filename string, cause error) error {
	if err := b.jobs.S.AppendEvent(ctx, jobID, "browser.adoption_deferred",
		map[string]any{"filename": filename, "reason": truncate(cause.Error(), 200)}); err != nil {
		return err
	}
	if !b.adoptionLatchUnhealthy() {
		return nil
	}
	if _, err := b.jobs.OpenHumanAction(ctx, jobID, job.ActionKindDownloadsAccessRequired,
		b.cfg.EffectiveAdoptionRoot(), job.Access(false, "")); err != nil {
		return err
	}
	return nil
}

func (b *Bridge) preserveDeferredAdoption(jobID, filename, stagedPath string) error {
	rejectDir := filepath.Join(b.cfg.EffectiveAdoptionRoot(), "rejected", jobID)
	if err := os.MkdirAll(rejectDir, 0o700); err != nil {
		return err
	}
	dest := filepath.Join(rejectDir, filename)
	if _, err := os.Stat(dest); err == nil {
		dest = uniqueAdoptionDest(rejectDir, filename)
	}
	return b.moveGrabFile(stagedPath, dest)
}

// recoverDeferredAutoBind is the sweep-time second chance for an auto-bind
// whose bytes were committed to a job but never ingested. It returns nil only
// when there is nothing to recover (missing job, terminal job, no deferred
// filename, no staged file) or when recovery succeeded. Operational failures
// (store reads, MkdirAll, move/copy staging, a failed defer write) and any
// ingestion failure that could not be recorded durably are returned so the
// sweep reports the tick as failed instead of silent.
func (b *Bridge) recoverDeferredAutoBind(ctx context.Context, grabID, jobID string) error {
	if b.jobs == nil {
		return nil
	}
	row, err := b.jobs.Get(ctx, jobID)
	if err != nil {
		return err
	}
	if row == nil {
		return nil
	}
	if job.Terminal(row.State) {
		return nil
	}
	// Find the latest deferred filename for this job.
	events, err := b.jobs.Events(ctx, jobID)
	if err != nil {
		return err
	}
	var target string
	for i := len(events) - 1; i >= 0; i-- {
		if events[i]["kind"] != "browser.adoption_deferred" {
			continue
		}
		detail, _ := events[i]["detail"].(map[string]any)
		if f, _ := detail["filename"].(string); f != "" {
			target = f
			break
		}
	}
	if target == "" {
		return nil
	}
	// Prefer the staged file in the adoption directory; fall back to the
	// rejected/ copy written for terminal jobs.
	rejectDir := filepath.Join(b.cfg.EffectiveAdoptionRoot(), "rejected", jobID)
	dirs := []string{filepath.Join(b.cfg.EffectiveAdoptionRoot(), jobID), rejectDir}
	// rejected/ also holds files validation refused, kept for the user. Moving
	// one of those back would validate and refuse it again on every sweep.
	recoverable := func(path string) (bool, error) {
		if filepath.Dir(path) != rejectDir {
			return true, nil
		}
		refused, err := b.refusedByValidation(ctx, jobID, path)
		return !refused, err
	}
	var staged string
	for _, d := range dirs {
		candidate := filepath.Join(d, target)
		info, err := os.Stat(candidate)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			ok, err := recoverable(candidate)
			if err != nil {
				return err
			}
			if ok {
				staged = candidate
				break
			}
		}
		matches, err := filepath.Glob(filepath.Join(d, target+"*"))
		if err != nil {
			return err
		}
		for _, m := range matches {
			if m == candidate {
				continue // weighed above
			}
			info, err := os.Stat(m)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if err == nil && info.Mode().IsRegular() && info.Size() > 0 {
				ok, err := recoverable(m)
				if err != nil {
					return err
				}
				if ok {
					staged = m
					break
				}
			}
		}
		if staged != "" {
			break
		}
	}
	if staged == "" {
		return nil
	}
	// If the file is in rejected/, move it back to the adoption directory
	// before ingestion (adoption requires confinement under the job's dir).
	adoptDir := filepath.Join(b.cfg.EffectiveAdoptionRoot(), jobID)
	if filepath.Dir(staged) != adoptDir {
		if err := os.MkdirAll(adoptDir, 0o700); err != nil {
			return err
		}
		dest := uniqueAdoptionDest(adoptDir, target)
		if moveErr := b.moveGrabFile(staged, dest); moveErr != nil {
			if copyErr := b.copyGrabFile(staged, dest); copyErr != nil {
				return errors.Join(moveErr, copyErr)
			}
		}
		target = filepath.Base(dest)
	}
	if _, err := b.ingestAdoptedFile(ctx, jobID, target, nil, nil); err != nil {
		if evErr := b.recordAdoptionDeferred(ctx, jobID, target, err); evErr != nil {
			return errors.Join(err, evErr)
		}
		return err
	}
	// Clean up grab staging if still present; grab row already job_created.
	if grabRow, _ := b.grabs.Get(ctx, grabID); grabRow != nil {
		_ = os.RemoveAll(filepath.Join(b.cfg.EffectiveAdoptionRoot(), "grabs", grabID))
		if grabRow.QuarantinePath != "" {
			_ = os.Remove(grabRow.QuarantinePath)
		}
	}
	return nil
}

// keptFile identifies one state of a file under rejected/.
type keptFile struct {
	path  string
	size  int64
	mtime time.Time
}

// keptFileDigest hashes a kept file once: the sweep asks every few seconds for
// as long as the job waits.
func (b *Bridge) keptFileDigest(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	key := keptFile{path: path, size: info.Size(), mtime: info.ModTime()}
	if digest, ok := b.keptDigests.Load(key); ok {
		return digest.(string), nil
	}
	digest, err := fileDigest(path)
	if err != nil {
		return "", err
	}
	b.keptDigests.Store(key, digest)
	return digest, nil
}

// refusedByValidation reports whether this job already validated exactly these
// bytes and refused them. The verdict sits on the candidate that adoption keys
// by the file's digest, so a different file under the same name is unaffected.
func (b *Bridge) refusedByValidation(ctx context.Context, jobID, path string) (bool, error) {
	digest, err := b.keptFileDigest(path)
	if err != nil {
		return false, err
	}
	id, err := b.jobs.CandidateIDByKey(ctx, jobID, "browser-adopt:sha256:"+digest)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	candidate, err := b.jobs.GetCandidate(ctx, id)
	if err != nil || candidate == nil {
		return false, err
	}
	return candidate.Status == job.CandidateInvalid, nil
}

// scanAdoptionDir looks for exactly one settled candidate file in an
// adoptable job's adoption directory. Dotfiles (.DS_Store) are invisible; any
// .crdownload/.download marks an in-progress Chrome write and .part a
// Firefox one; either defers the whole scan. A zero-byte file is the browser's
// placeholder target (Firefox creates the final name empty while streaming
// into name.part), never a settled download, so it defers the scan too. More
// than one visible file is ambiguous and adopts nothing. The returned name
// must also pass a bounded PDF-header probe before it feeds adopt(), which
// re-applies full confinement and validation checks. Roots are tried in
// cfg.AdoptionRoots order, so the effective root wins and the drain-only
// legacy root is only consulted when it holds the job's directory.
func (b *Bridge) scanAdoptionDir(ctx context.Context, jobID string) (string, bool) {
	name, waiting := b.adoptionCandidate(ctx, jobID)
	if waiting != nil {
		return "", false
	}
	return name, name != ""
}

// A worker can only send download_started and download_complete after the
// drive result reply. Allow two native-host polls and one slow-file reply
// grace, without sleeping in Sync or keeping the effect lane occupied.
const claimedDownloadGrace = 5 * time.Second

type downloadWait struct {
	permit *job.EffectPermit
	due    time.Time // zero until the Sync carrying this result returns
}

func (wait downloadWait) expired(now time.Time) bool {
	return !wait.due.IsZero() && !now.Before(wait.due)
}

// A Sync can release b.mu during scheduling. Only the reply that installed
// a wait can start its clock, never another poll or a duplicate result.
type downloadReply struct {
	permits []*job.EffectPermit
}

func (reply downloadReply) finish(b *Bridge, delivered bool) {
	if len(reply.permits) == 0 {
		return
	}
	b.providerDriveEpochMu.Lock()
	defer b.providerDriveEpochMu.Unlock()
	due := b.now().Add(claimedDownloadGrace)
	for _, permit := range reply.permits {
		wait := b.downloadDue[permit.JobID]
		if wait.permit != permit {
			continue // a retry or a newer drive retired this wait
		}
		if !delivered || permit.BrowserHolderGeneration != b.arbitration.generation() {
			delete(b.downloadDue, permit.JobID)
			continue
		}
		wait.due = due
		b.downloadDue[permit.JobID] = wait
	}
}

// awaitClaimedDownload gives a newly applied success one chance to report
// its file. Adopting a tracked materialization in the result's own poll sends
// cancel with that reply, making the worker forget the download. Neither a
// replay nor a historical settlement may open or extend this window.
// The caller holds providerDriveEpochMu across settlement and publication.
func (b *Bridge) awaitClaimedDownload(ctx context.Context, permit *job.EffectPermit, downloads *downloadReply) {
	claim, _, err := b.jobs.LiveMaterializationClaimForJob(ctx, permit.JobID, permit.JobAttemptRevision, permit.BrowserHolderGeneration)
	if err != nil || claim == nil || claim.Phase == "claimed" {
		return
	}
	events, err := b.jobs.Events(ctx, permit.JobID)
	if err != nil {
		return
	}
	tuple := providerDriveEpochKey(permit.DriveAttemptID, *permit.Ordinal, permit.Strategy, permit.Revision)
	current, _, _, superseded, _ := providerDriveEpochState(events, tuple)
	if current != tuple || superseded {
		return
	}
	now := b.now()
	maps.DeleteFunc(b.downloadDue, func(_ string, wait downloadWait) bool { return wait.expired(now) })
	b.downloadDue[permit.JobID] = downloadWait{permit: permit}
	downloads.permits = append(downloads.permits, permit)
}

// adoptionCandidate also tells the sweep which receipt the poll awaits.
// Only the sweep can check a published native file without blocking Sync.
func (b *Bridge) adoptionCandidate(ctx context.Context, jobID string) (string, *job.EffectPermit) {
	name, ok := b.scanAdoptionDirWithProbe(jobID, probeAdoptionPDF)
	if !ok {
		return "", nil
	}
	// Serialize only the decision, never the filesystem probe. In particular
	// the sweep must not see a freed lane before the result installs its wait.
	b.providerDriveEpochMu.Lock()
	defer b.providerDriveEpochMu.Unlock()
	if wait, ok := b.downloadDue[jobID]; ok {
		if !wait.expired(b.now()) && wait.permit.BrowserHolderGeneration == b.arbitration.generation() {
			attempt, err := b.jobs.MaterializationAttemptRevision(ctx, jobID)
			if err != nil {
				return "", nil
			}
			if attempt == wait.permit.JobAttemptRevision {
				return name, wait.permit
			}
		}
		delete(b.downloadDue, jobID)
	}
	// Chrome publishes the final filename before the worker can report the
	// download. Winning that race closes the job and can strand its permit.
	// Give the exact result first refusal, but keep disk recovery independent
	// of the worker. A deadline never identifies a producer or frees a permit.
	permit, err := b.jobs.LiveEffectPermit(ctx)
	if err != nil {
		return "", nil
	}
	if permit != nil && permit.JobID == jobID && permit.Kind == job.GenericDrive && permit.Status == job.EffectPermitHeld {
		now := b.now()
		if b.receiptPermitID != permit.ID {
			b.receiptPermitID = permit.ID
			b.receiptDeadline = now.Add(10 * time.Second)
		}
		if now.Before(b.receiptDeadline) {
			return name, permit
		}
	}
	return name, nil
}

// settledFileIn is scanAdoptionDir's directory-scan rule, factored out so
// SweepGrabs's per-grab landing directory (ADR-0020) shares the exact same
// settled-file heuristic as ordinary job adoption. A missing or unreadable
// directory is plain "nothing settled" (ok false). The listing's error is
// still returned, because any failed listing — ErrAdoptionScanTimeout, a
// permission denial, any other I/O error — means the directory was never
// listed rather than that it is empty, and the caller must not act on that.
// Only os.ErrNotExist is conclusive: the directory is confirmed absent.
func (b *Bridge) settledFileIn(dir string) (string, bool, error) {
	entries, err := b.readAdoptionDir(dir)
	if err != nil {
		return "", false, err
	}
	name, ok := settledFileName(entries)
	return name, ok, nil
}

// settledFileName preserves the shared job/grab ambiguity and partial-write
// rules. Only job-folder scans add a byte probe after this selection.
func settledFileName(entries []os.DirEntry) (string, bool) {
	var name string
	for _, e := range entries {
		n := e.Name()
		if strings.HasPrefix(n, ".") {
			continue
		}
		if strings.HasSuffix(n, ".crdownload") || strings.HasSuffix(n, ".download") || strings.HasSuffix(n, ".part") {
			return "", false // the browser is still writing; wait for the rename
		}
		if !e.Type().IsRegular() {
			continue
		}
		if info, err := e.Info(); err != nil || info.Size() == 0 {
			return "", false // placeholder target of an in-progress write
		}
		if name != "" {
			return "", false // ambiguous: stays with the user
		}
		name = n
	}
	return name, name != ""
}

// SweepAdoptions adopts any settled file sitting in an adoptable job's
// adoption directory, independently of whether the extension is connected,
// has said hello, or has an open handoff action. A browser download can arrive
// while a page-acquired job is still live; the adoption path parks that job at
// awaiting_human and this job-scoped directory is the durable pickup signal.
// This makes directory adoption self-driving: the daemon owns completion, the
// browser plane is only a delivery hint. It scans the adoption root directly
// rather than the newest-N job list, so a settled download is never missed
// behind a large handoff backlog. It never emits frames or opens offers. Safe
// to call on a timer.
//
// It walks every root in cfg.AdoptionRoots, not just the effective one, so an
// install that was adopting into the superseded <data_dir>/adoptions root
// before the default moved under the browser's download directory keeps
// draining. Errors remain observable without blocking unrelated downloads.
func (b *Bridge) SweepAdoptions(ctx context.Context) error {
	// An orphaned effect permit settles here from what its job's directories
	// show, or names the PDF the scan below must attribute to it.
	orphan := b.recoverOrphanedEffectPermit(ctx)
	var sweepErrs []error
	for _, root := range b.cfg.AdoptionRoots() {
		if err := b.sweepAdoptionsIn(ctx, root, orphan); err != nil {
			sweepErrs = append(sweepErrs, err)
		}
	}
	return errors.Join(sweepErrs...)
}

// sweepAdoptableState is the set of job states whose adoption directory the
// sweep adopts from.
func sweepAdoptableState(state string) bool {
	switch state {
	case job.StateQueued, job.StateResolving, job.StateFetching, job.StateAwaitingHuman:
		return true
	}
	return false
}

func (b *Bridge) sweepAdoptionsIn(ctx context.Context, root string, orphan *job.EffectPermit) error {
	entries, err := b.readAdoptionDir(root)
	if errors.Is(err, ErrAdoptionScanTimeout) {
		return nil // root not responding (TCC); latch already logged, skip this tick
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	itemErrs := []error{b.recoverAdmittedNativeStages(ctx, root, entries)}
	for _, e := range entries {
		if !e.IsDir() || e.Name() == "rejected" || e.Name() == grabsDirName || e.Name() == app.SuppliedPDFDownloadDirName {
			continue
		}
		jobID := e.Name()
		row, err := b.jobs.Get(ctx, jobID)
		if err != nil {
			itemErrs = append(itemErrs, err)
			continue
		}
		if row == nil {
			continue
		}
		if !sweepAdoptableState(row.State) {
			continue
		}
		b.reclaimNativePart(ctx, root, jobID)
		name, waiting := b.adoptionCandidate(ctx, jobID)
		if waiting != nil {
			// Native publication follows durable admission. After a crash the
			// exact bytes already have their receipt, even if the permit is
			// still held. Ingest rechecks the admission and fences the attempt.
			adm := b.nativeAdmissionForFile(ctx, jobID, name)
			if adm == nil || adm.PermitID != waiting.ID || adm.JobAttemptRevision != waiting.JobAttemptRevision {
				name = ""
			}
		}
		if name == "" {
			// The directory is ambiguous (e.g. contains a pre-existing file
			// alongside a deferred auto-bind staging). Try the filename-keyed
			// deferred recovery, which names the exact file the committed claim
			// meant to adopt and bypasses the single-file heuristic.
			g, err := b.grabs.ByJobID(ctx, jobID)
			if err != nil {
				itemErrs = append(itemErrs, err)
				continue
			}
			if g != nil && g.State == grab.StateJobCreated {
				if err := b.recoverDeferredAutoBind(ctx, g.ID, jobID); err != nil {
					itemErrs = append(itemErrs, err)
				}
			}
			continue
		}
		var producer *job.ArtifactProducerIdentity
		if orphan != nil && orphan.JobID == jobID {
			producer = b.attributeOrphanedArtifact(ctx, orphan, name)
		}
		if _, err := b.ingestAdoptedFile(ctx, jobID, name, nil, producer); err != nil {
			if errors.Is(err, job.ErrMaterializationStale) {
				continue // a native PDF admitted for an earlier attempt: left for the human
			}
			if errors.Is(err, errArtifactSuperseded) {
				// Another delivery already won this attempt. Re-scanning would
				// refuse the same bytes every tick, so the job is latched out
				// of the sweep rather than deferred.
				if latchErr := b.recordAdoptionConclusiveLatch(ctx, jobID); latchErr != nil {
					itemErrs = append(itemErrs, latchErr)
				}
				continue
			}
			if evErr := b.recordAdoptionDeferred(ctx, jobID, name, err); evErr != nil {
				itemErrs = append(itemErrs, errors.Join(err, evErr))
			}
		} else if latchErr := b.recordAdoptionConclusiveLatch(ctx, jobID); latchErr != nil {
			itemErrs = append(itemErrs, latchErr)
		}
	}
	return errors.Join(itemErrs...)
}

// SweepTerminalAdoptions removes the per-job adoption landing directory of any
// terminal job. A ready job's PDF has already been promoted into the immutable
// artifact store (Zotero imports from there, never from the landing copy), and
// cancelled/failed/unavailable jobs never produced anything the user needs from
// this directory, so the landing bytes are pure disk growth. Non-terminal jobs
// are load-bearing and never swept: awaiting_human handoffs may still receive a
// download, and needs_review inspection files are referenced by open actions.
// The rejected/ sibling directory, which deliberately preserves files a human
// must re-supply, is left untouched. So is the grabs/ sibling (ADR-0020): it
// is a reserved namespace of its own, holding one directory per grab id
// rather than per job id, and SweepGrabs owns its lifecycle — treating it as
// an unknown job directory here would try (and, since it is never empty
// while a grab is live, harmlessly fail to) rmdir a live grab every tick.
// Best-effort, idempotent, and safe on a timer.
//
// It runs over every root in cfg.AdoptionRoots, but the drain-only legacy
// root gets a deliberately narrower rule: only a job whose bytes are provably
// in the artifact store (ready or imported) has its directory collected
// there. That root predates the current default and was never swept while it
// was unreachable, so it can hold a file a human downloaded by hand for a job
// that then failed — and an upgrade is the worst possible moment to delete
// the only copy of something on the strength of a state transition made
// before this directory was in scope. Those husks stay, and doctor's
// adoption_root_legacy check tells the operator the folder is theirs to
// remove.
//
// The effective root also carries native-download staging
// (native_stage_<reservation>.tmp). SweepAdoptions republishes staging whose
// size and SHA256 equal a durable admission; leftover staging no live
// reservation owns (no admission, or a mismatch) is removed here once it is
// older than any reservation could be, and is never imported.
func (b *Bridge) SweepTerminalAdoptions(ctx context.Context) error {
	effective := b.cfg.EffectiveAdoptionRoot()
	for _, root := range b.cfg.AdoptionRoots() {
		collectible := job.Terminal
		var liveStages map[string]bool
		if root != effective {
			collectible = artifactSafelyStored
		} else {
			liveStages = b.liveNativeStages()
		}
		if err := b.sweepTerminalAdoptionsIn(ctx, root, collectible, liveStages); err != nil {
			return err
		}
	}
	return nil
}

// artifactSafelyStored reports whether a job's landing bytes are provably
// redundant: the content-addressed artifact store already holds them.
func artifactSafelyStored(state string) bool {
	return state == job.StateReady || state == job.StateImported
}

// adoptionDirMayHoldBytes reports whether dir must be treated as still holding
// bytes nothing else has a copy of. Only a listing that completed proves the
// answer: a missing directory holds nothing (os.ErrNotExist — the ordinary case
// for the rejected/ sibling, which usually does not exist at all), and any
// other failure — ErrAdoptionScanTimeout from the TCC consent wall, a
// permission denial, any transient I/O error — is inconclusive and counts as
// holding bytes. Deleting the only copy of a human-supplied or committed
// auto-bind PDF on the strength of a listing papio could not complete is the
// fail-closed rule inverted, and the bytes are not recoverable afterwards.
func (b *Bridge) adoptionDirMayHoldBytes(dir string) bool {
	entries, err := b.readAdoptionDir(dir)
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	return len(entries) > 0
}

func (b *Bridge) sweepTerminalAdoptionsIn(ctx context.Context, root string, collectible func(string) bool, liveStages map[string]bool) error {
	entries, err := b.readAdoptionDir(root)
	if errors.Is(err, ErrAdoptionScanTimeout) {
		return nil // root not responding (TCC); latch already logged, skip this tick
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if liveStages != nil && abandonedNativeStage(e, liveStages, b.now()) {
			if b.nativeStageReclaimable(ctx, e.Name()) {
				_ = os.Remove(filepath.Join(root, e.Name()))
			}
			continue
		}
		if !e.IsDir() || e.Name() == "rejected" || e.Name() == grabsDirName || e.Name() == app.SuppliedPDFDownloadDirName {
			continue
		}
		row, err := b.jobs.Get(ctx, e.Name())
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			continue // store hiccup: not evidence the job is unknown — leave it
		}
		if err != nil || row == nil {
			// Confirmed-unknown dir (prior database era, crashed run): never
			// delete contents a human may need, but an EMPTY stray is pure
			// clutter. os.Remove has rmdir semantics — it fails atomically if
			// a file lands concurrently, so this can never eat a real
			// download.
			_ = os.Remove(filepath.Join(root, e.Name()))
			continue
		}
		if !collectible(row.State) {
			continue
		}
		if g, _ := b.grabs.ByJobID(ctx, e.Name()); g != nil && g.State == grab.StateJobCreated && !artifactSafelyStored(row.State) {
			// Committed auto-bind whose job never reached ready: bytes are
			// in adoption/ or rejected/ and recovery keys on the exact filename.
			// Ready/imported bytes are already in the immutable artifact store.
			if b.adoptionDirMayHoldBytes(filepath.Join(root, e.Name())) {
				continue
			}
			if b.adoptionDirMayHoldBytes(filepath.Join(root, "rejected", e.Name())) {
				continue
			}
		}
		if b.supplementLandingHeld(ctx, e.Name()) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(root, e.Name()))
	}
	return nil
}

// SweepGrabs advances every PDF grab whose settled file has landed in its
// own grabs/<grab-id>/ landing directory (ADR-0020 Decision 3/4),
// independently of whether the extension is connected. It shares
// readAdoptionDir's bounded, latch-aware reader with
// SweepAdoptions/SweepTerminalAdoptions, so a TCC consent wall on the
// adoption root defers grab sweeping exactly the way it defers ordinary
// adoption — a latch-hung root skips this tick entirely, same as those. Like
// those sweeps it walks every root in cfg.AdoptionRoots so a grab whose
// landing directory was minted under the superseded <data_dir>/adoptions root
// still settles; the stale backstop runs once, after every root.
func (b *Bridge) SweepGrabs(ctx context.Context) error {
	if b.grabs == nil {
		return nil
	}
	if !b.adoptionLatchUnhealthy() {
		b.recoverCommittedGrabStaging(ctx)
	}
	roots := b.cfg.AdoptionRoots()
	processed := make(map[string]bool)
	var sweepErrs []error
	for _, base := range roots {
		if err := b.sweepGrabsIn(ctx, filepath.Join(base, grabsDirName), processed); err != nil {
			sweepErrs = append(sweepErrs, err)
		}
	}
	// Old crashes may leave only the quarantine copy. Dismissal claims also
	// survive independently of landing directories and must always be retried.
	pending, err := b.grabs.PendingRecovery(ctx)
	if err != nil {
		sweepErrs = append(sweepErrs, err)
	}
	source := parkedGrabItemSource{store: b.jobs.S, grabs: b.grabs}
	for _, g := range pending {
		if g.State == grab.StateDismissing {
			if _, err := source.DismissPdfGrab(ctx, g.ID); err != nil && !errors.Is(err, sql.ErrNoRows) {
				sweepErrs = append(sweepErrs, err)
			}
			continue
		}
		if processed[g.ID] || b.adoptionLatchUnhealthy() || g.QuarantinePath == "" {
			continue
		}
		info, err := os.Stat(g.QuarantinePath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			sweepErrs = append(sweepErrs, err)
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if err := b.processSettledGrab(ctx, g, "", ""); err != nil {
			sweepErrs = append(sweepErrs, err)
		}
	}
	// Run the stale backstop only after scanning/processing landing files so
	// daemon downtime cannot abandon bytes that arrived while it was offline.
	if err := b.grabs.AbandonStaleAwaiting(ctx, time.Now().Add(-staleAwaitingGrabBudget)); err != nil {
		log.Printf("papio: stale PDF grab sweep failed: %v", err)
	}
	return errors.Join(sweepErrs...)
}

func (b *Bridge) sweepGrabsIn(ctx context.Context, root string, processed map[string]bool) error {
	entries, err := b.readAdoptionDir(root)
	if errors.Is(err, ErrAdoptionScanTimeout) {
		return nil // root not responding (TCC); latch already logged, skip this tick
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		id := e.Name()
		g, err := b.grabs.Get(ctx, id)
		if err != nil {
			continue // store hiccup: not evidence the grab is unknown — leave it
		}
		if g == nil {
			// Confirmed-unknown dir: the same hygiene SweepTerminalAdoptions
			// applies to a stray job directory — remove only if empty, never
			// touch contents a human may need. os.Remove has rmdir
			// semantics, so a concurrently landing file can never be eaten.
			_ = os.Remove(filepath.Join(root, id))
			continue
		}
		if g.State != grab.StateAwaitingFile && g.State != grab.StateQuarantined {
			continue // already terminal; nothing left to do here
		}
		dir := filepath.Join(root, id)
		name, ok, err := b.settledFileIn(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			// The landing directory was never listed: latched, gate held or
			// blocked (ErrAdoptionScanTimeout), or a transient permission/IO
			// failure. That is not "empty": a quarantined grab would be
			// processed from quarantine and its landing directory removed
			// unseen. Leave the grab — quarantine-only fallback included —
			// for the next tick. Only a confirmed-absent directory
			// (os.ErrNotExist, removed under us) proves there is nothing here
			// to examine, which is the one case the fallback may act on.
			processed[g.ID] = true
			if !errors.Is(err, ErrAdoptionScanTimeout) {
				// The timeout path already logged its latch transition once.
				log.Printf("papio: pdf grab %s landing directory not readable, deferring: %v", id, err)
			}
			continue
		}
		if !ok && g.State == grab.StateAwaitingFile {
			continue
		}
		processed[g.ID] = true
		if err := b.processSettledGrab(ctx, g, dir, name); err != nil {
			log.Printf("papio: pdf grab %s processing failed: %v", id, err)
		}
	}
	return nil
}

// processSettledGrab runs ADR-0020 Decision 4's identification pipeline on
// one settled grab file: quarantine, structural validation, then
// front-matter DOI extraction. No network fetch is ever needed for the
// artifact itself — MatchIdentity and documentDOIs both read local text.
func (b *Bridge) processSettledGrab(ctx context.Context, g *grab.Grab, dir, name string) error {
	if b.svc == nil || b.svc.Artifacts == nil || b.svc.Validate == nil {
		return errors.New("acquisition service is not configured")
	}
	path := ""
	if name != "" && dir != "" {
		path = filepath.Join(dir, name)
	}
	temp := g.QuarantinePath
	if g.State != grab.StateQuarantined || temp == "" {
		qdir, err := b.svc.Artifacts.QuarantineDir(g.ID)
		if err != nil {
			return err
		}
		temp = filepath.Join(qdir, "grab.pdf")
		if err := copyFile(path, temp); err != nil {
			_ = os.Remove(temp)
			return err
		}
		if err := b.grabs.MarkQuarantined(ctx, g.ID, temp); err != nil {
			_ = os.Remove(temp)
			return err
		}
	}
	report, err := b.svc.Validate(ctx, temp, "application/pdf", work.Work{})
	if err != nil {
		// Infrastructure failure (worker unavailable, deadline): leave the
		// row in quarantined for the next tick to retry, rather than
		// declaring the file invalid on a bounds failure that says nothing
		// about the PDF itself.
		return err
	}
	active := report.Structural.Encrypted || report.Structural.HasJavaScript || report.Structural.HasEmbeddedFiles
	// Encrypted/JS/embedded publisher PDFs are held for review after a job
	// exists (validateCandidate parks unsafe_pdf). Keep their captured bytes.
	if !active && (!report.Payload.OK || !report.Structural.Valid) {
		if err := b.grabs.MarkFailedValidation(ctx, g.ID, "the captured file is not a valid PDF"); err != nil {
			return err
		}
		_ = os.Remove(temp)
		if dir != "" {
			_ = os.RemoveAll(dir)
		}
		return nil
	}
	// No target work.Work exists yet, so only the front-matter DOI pattern
	// applies — corroboratingIdentifier's arXiv/PMID markers compare against
	// a KNOWN identifier and do not apply here (see pdf.FrontMatterDOIs).
	dois := pdf.FrontMatterDOIs(report.Text.Excerpt)
	if len(dois) == 0 {
		// AUTONOMOUS CANDIDATE BINDING IS ENABLED (2026-08-18, operator's
		// decision). A settled DOI-less grab is bound to the single pending
		// job it qualifies against, and parks when none does.
		//
		// WHY it was off, and what changed. The identifier gate reads a
		// page-one occurrence of the candidate's identifier as the document
		// identifying ITSELF, and corroboratingIdentifier accepts a CITED DOI
		// exactly as readily. So a journal expansion printing "Extended from
		// DOI <target>" corroborates the target while its own DOI sits past
		// the 1 KiB blind window — nothing contradicts, every gate passes,
		// and a DIFFERENT work is filed under a right citation. That is this
		// project's cardinal failure, silent and permanent, against a park
		// that costs one human decision.
		//
		// Two things now bound that risk, and neither is an argument.
		//
		// First, measurement against the population this path actually sees.
		// A grab exists because a researcher clicked Send PDF with the
		// document open in front of them, so the human has already excluded
		// the wrong-kind-of-document families (supplements, cover sheets,
		// obvious errata) that no predicate reliably catches. That is what
		// makes the operator's own library a representative sample here
		// rather than a convenient one. Over ~9,800 trials at pool sizes
		// 2/5/10/25 across the random, same-author, same-year, title-superset
		// and same-venue-year arms: ZERO wrong binds, per-document one-sided
		// 95% bound 0.94%, and 65 of 318 documents (20.4%) correctly bound —
		// above the 10% viability floor. Pool size is not a risk axis: N=2
		// and N=25 are identical, because a randomly drawn distractor
		// essentially never clears title AND author AND year.
		//
		// Second, the one family that does fail is now named rather than
		// hypothetical. A document printing another work's title, authors,
		// year AND identifier with no correction word is bound as that work
		// 311 times out of 311 in the measurement's synthetic "conjunction"
		// arm. Adversarial review found real instances — an Oxford Academic
		// Editor's Note, an eNeuro "See related article" commentary — and
		// both phrases are now correctionMarkers, so labelled instances park.
		// An UNLABELLED instance remains the one way this rule can still file
		// the wrong paper, and no vocabulary closes it; only the structural
		// work in dev/active/structural-front-matter-parser.md does.
		//
		// What makes that survivable rather than reckless: every bind is
		// committed inside the eligibility fence with a provenance row
		// recording all candidates in order, each one's verdict, the winner's
		// evidence, the rule version, and a digest of exactly what the
		// predicate read — so a wrong bind can be found and reconstructed
		// afterwards instead of being indistinguishable from a right one.
		candidates, err := b.jobs.ListCandidateEligibleJobs(ctx)
		if err != nil {
			return err
		}
		logAbnormalEligibilityPoolSize(g.ID, len(candidates))
		autoBindAttempted := autoBindDecisionEnabled
		autoBindOutcome := grab.AutoBindOutcomeNotAttempted()
		if autoBindDecisionEnabled {
			bound, err := b.attemptAutoBind(ctx, g, dir, name, temp, pdf.BindDocument{Excerpt: report.Text.Excerpt, Metadata: report.Metadata})
			if err != nil {
				return err
			}
			if bound {
				return nil
			}
			autoBindOutcome = grab.AutoBindOutcomeAbstained()
		}
		snap := grab.NewEligibilityPoolSnapshot(candidates, grab.SnapshotPhasePreBind, autoBindDecisionEnabled, autoBindAttempted, autoBindOutcome)
		if err := b.grabs.MarkParkedNoIdentifierWithEligibilitySnapshot(ctx, g.ID, snap); err != nil {
			return err
		}
		if dir != "" {
			_ = os.RemoveAll(dir)
		}
		return nil
	}
	var mismatch error
	for _, doi := range dois {
		err := b.createGrabJob(ctx, g, doi, temp, dir, name, report.Text.Excerpt)
		if errors.Is(err, errGrabIdentityMismatch) {
			mismatch = err
			continue
		}
		return err
	}
	if mismatch != nil {
		return b.grabs.MarkParkedNoIdentifier(ctx, g.ID)
	}
	return nil
}

func logAbnormalEligibilityPoolSize(grabID string, poolSize int) {
	if poolSize > 1000 {
		log.Printf("papio: eligibility pool size %d for grab %s exceeds normal bounds", poolSize, grabID)
	}
}

// autoBindDecisionEnabled gates the autonomous candidate-binding decision — see
// the WHY at the call site in processSettledGrab for the measurement that
// authorised turning it on, and for the one failure family it does not close.
//
// It stays a plain var rather than a config knob. The original reason was that
// an unsafe rule must not be switchable back ON from a TOML file; the reason it
// is still not config is the mirror of that, and weaker: nobody has asked for an
// off switch, and a `[browser]` field cannot be added without the strict-config
// deploy dance (AGENTS.md). If an operator ever needs to disable this without a
// rebuild, that is the change to make, and it is a config addition rather than a
// new mechanism. Tests flip it in both directions through the helpers in
// grab_autobind_test.go, so both paths stay exercised.
var autoBindDecisionEnabled = true

// attemptAutoBind runs the candidate-binding decision for one settled DOI-less
// grab and, on success, stages and ingests its validated bytes. It reports
// whether the grab was bound and fully handled; (false, nil) is abstention and
// the caller must park.
//
// Abstention is the default: an empty pool, a tie, a Review verdict, or a
// fence rejection all return (false, nil). The only path that returns true is
// a committed bind.
func (b *Bridge) attemptAutoBind(ctx context.Context, g *grab.Grab, dir, name, temp string, doc pdf.BindDocument) (bool, error) {
	candidates, err := b.jobs.ListCandidateEligibleJobs(ctx)
	if err != nil {
		return false, err
	}
	if len(candidates) == 0 {
		log.Printf("papio: auto-bind abstained for grab %s: no candidates", g.ID)
		return false, nil
	}
	bindCandidates := make([]pdf.BindCandidate, 0, len(candidates))
	for _, c := range candidates {
		bindCandidates = append(bindCandidates, pdf.BindCandidate{
			Key:   c.JobID,
			Work:  c.Work,
			Bound: c.BoundDOIs,
		})
	}
	winner, ok, abstainReason := pdf.SelectAutoBindCandidate(doc, bindCandidates)
	if !ok {
		if abstainReason != "" {
			log.Printf("papio: auto-bind abstained for grab %s: %s (candidates %d)", g.ID, abstainReason, len(bindCandidates))
		}
		return false, nil
	}
	if beforeAutoBindTxForTest != nil {
		if err := beforeAutoBindTxForTest(); err != nil {
			return false, err
		}
	}
	// The provenance is built by the decision that runs INSIDE the binding
	// transaction, never by this pre-transaction one. Carrying provenance
	// across the fence and comparing only the winner's KEY let a pool that
	// changed under an unchanged key commit stale evidence, a stale loser set
	// and a stale candidate count — an audit trail describing a decision that
	// did not happen.
	decide := func(ctx context.Context, tx *sql.Tx) (grab.BindProvenance, error) {
		if beforeAutoBindFenceForTest != nil {
			if err := beforeAutoBindFenceForTest(); err != nil {
				return grab.BindProvenance{}, err
			}
		}
		// Re-read through the transaction's connection only — the pool is a
		// single connection the transaction already holds, so a pool read
		// here would deadlock. A recompute outside the serialization point
		// fences nothing, because another writer can change eligibility
		// between the decision and the CAS.
		fresh, err := job.ListCandidateEligibleJobsTx(ctx, tx)
		if err != nil {
			return grab.BindProvenance{}, err
		}
		freshCandidates := make([]pdf.BindCandidate, 0, len(fresh))
		for _, c := range fresh {
			freshCandidates = append(freshCandidates, pdf.BindCandidate{
				Key:   c.JobID,
				Work:  c.Work,
				Bound: c.BoundDOIs,
			})
		}
		freshWinner, freshOK, _ := pdf.SelectAutoBindCandidate(doc, freshCandidates)
		if !freshOK || freshWinner.Key != winner.Key {
			return grab.BindProvenance{}, grab.ErrFenceRejected
		}
		fencedSnap := grab.NewEligibilityPoolSnapshot(fresh, grab.SnapshotPhaseFencedCommit, true, true, grab.AutoBindOutcomeBound())
		logAbnormalEligibilityPoolSize(g.ID, fencedSnap.PoolSize)
		if err := grab.RecordEligibilitySnapshotTx(ctx, tx, g.ID, grab.SnapshotPhaseFencedCommit, fencedSnap); err != nil {
			return grab.BindProvenance{}, err
		}
		return autoBindProvenance(doc, freshCandidates, freshWinner), nil
	}
	defer b.beginGrabStaging(g.ID)()
	if err := b.grabs.MarkBoundToJobFenced(ctx, g.ID, winner.Key, "job_created", decide); err != nil {
		if errors.Is(err, grab.ErrFenceRejected) {
			log.Printf("papio: auto-bind abstained for grab %s: fence rejected (winner %s)", g.ID, winner.Key)
			return false, nil
		}
		return false, err
	}
	if afterAutoBindCommitForTest != nil {
		if err := afterAutoBindCommitForTest(g.ID, winner.Key); err != nil {
			log.Printf("papio: afterAutoBindCommit hook: %v", err)
		}
	}
	// Private staging is the validated immutable quarantine copy (temp).
	// It is the only source that reaches the winner's adoption directory,
	// and only after the claim is durable. This closes TOCTOU (mutable
	// landing file), the name=="" directory-copy bug, and the pre-commit
	// orphan-adoption window in one: no bytes are visible to
	// SweepAdoptions until the bind has committed. A crash or staging
	// failure here keeps temp, which recoverCommittedGrabStaging re-stages.
	jobDir := filepath.Join(b.cfg.EffectiveAdoptionRoot(), winner.Key)
	fallbackName := name
	if fallbackName == "" || !filepath.IsLocal(fallbackName) || fallbackName == "." || fallbackName == string(filepath.Separator) {
		fallbackName = "grab.pdf"
	}
	boundName, _, _, err := b.stageGrabCopy(temp, jobDir, fallbackName)
	if err != nil {
		if evErr := b.recordAdoptionDeferred(ctx, winner.Key, fallbackName, err); evErr != nil {
			return true, evErr
		}
		return true, nil
	}
	dest := filepath.Join(jobDir, boundName)
	if _, err := b.ingestAdoptedFile(ctx, winner.Key, boundName, nil, nil); err != nil {
		if evErr := b.recordAdoptionDeferred(ctx, winner.Key, boundName, err); evErr != nil {
			return true, evErr
		}
		// Keep temp and the staged dest for filename-keyed recovery;
		// do NOT RemoveAll(dir) yet — the orphan would be cleaned on
		// success only. A terminal winner's directory is normally
		// collectible, so move the staged copy to rejected/ to keep it
		// human-visible when the job cannot be adopted.
		if row, getErr := b.jobs.Get(ctx, winner.Key); getErr == nil && row != nil && job.Terminal(row.State) {
			_ = b.preserveDeferredAdoption(winner.Key, boundName, dest)
		}
		return true, nil
	}
	_ = os.Remove(temp)
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
	return true, nil
}

// autoBindProvenance serialises one 1-of-N binding decision into an audit
// record a human can reconstruct: the ordered candidates that were on the
// table with each one's terminal verdict, the winner's evidence, the exact
// rule version, and a hash pinning the bytes the predicate read.
//
// It stores no scholarly text. The document is identified by digest, not
// copied: the document itself is already durable in the artifact store, and a
// second copy in an audit column would be content nothing manages the lifetime
// of. Losing candidates contribute their machine reason code only — the
// winner's evidence is the one place document-derived strings belong, because
// it is the justification for the row that was written.
//
// The digest covers everything the predicate read, which under
// candidate_auto_bind/3 is the excerpt AND the file's allowlisted embedded
// metadata — see pdf.BindDocument.Digest, which keeps a document with no
// metadata digesting to exactly its excerpt hash so the common case stays
// comparable with rows written by earlier rules.
func autoBindProvenance(doc pdf.BindDocument, candidates []pdf.BindCandidate, winner pdf.CandidateQualification) grab.BindProvenance {
	verdicts := make([]grab.CandidateVerdict, 0, len(candidates))
	for _, c := range candidates {
		q := pdf.QualifyCandidate(doc, c)
		v := grab.CandidateVerdict{JobID: c.Key}
		switch {
		case q.Qualifies:
			v.Verdict = "qualifies"
		case q.Review:
			v.Verdict = "review"
			v.Reason = q.Reason
		default:
			v.Verdict = "rejected"
			v.Reason = q.Reason
		}
		verdicts = append(verdicts, v)
	}
	return grab.BindProvenance{
		Method:               "candidate_auto_bind",
		Rule:                 pdf.CandidateBindingRule,
		Winner:               winner.Key,
		CandidatesConsidered: len(candidates),
		Evidence:             winner.Evidence,
		Candidates:           verdicts,
		ExcerptSHA256:        doc.Digest(),
	}
}

// errGrabIdentityMismatch means this front-matter DOI names a ready bundle
// that MatchIdentity says is a different work. The caller tries the next DOI
// rather than claiming already_owned or creating a duplicate job.
var errGrabIdentityMismatch = errors.New("grab front-matter DOI does not match the ready work")

func uniqueAdoptionDest(dir, filename string) string {
	if filename == "" || !filepath.IsLocal(filename) || filename == "." || filename == string(filepath.Separator) {
		filename = "grab.pdf"
	}
	dest := filepath.Join(dir, filename)
	if _, err := os.Stat(dest); err != nil {
		return dest
	}
	ext := filepath.Ext(filename)
	stem := strings.TrimSuffix(filename, ext)
	for n := 2; n < 1000; n++ {
		candidate := filepath.Join(dir, fmt.Sprintf("%s-%d%s", stem, n, ext))
		if _, err := os.Stat(candidate); err != nil {
			return candidate
		}
	}
	return filepath.Join(dir, fmt.Sprintf("%s-%d%s", stem, time.Now().UnixNano(), ext))
}

// stageGrabCopy places src's bytes in the job adoption directory dir under
// filename, or a unique sibling when that name is taken, and returns the
// staged base name and source digest. A regular file already in dir with the same bytes is
// reused instead (created is false): a retried or recovered stage must never
// mint a second identical copy, because the single-file adoption scan reads
// two files as ambiguous and adopts neither.
func (b *Bridge) stageGrabCopy(src, dir, filename string) (string, bool, string, error) {
	var name, digest string
	var created bool
	_, err := b.readAdoptionDirWith(dir, func(dir string) ([]os.DirEntry, error) {
		var err error
		name, created, digest, err = b.stageGrabCopyUnbounded(src, dir, filename)
		return nil, err
	})
	if err != nil {
		// The worker still owns its result after a timeout. Recovery reuses a
		// late copy by digest once the gate opens; keep quarantine until then.
		return "", false, "", err
	}
	return name, created, digest, nil
}

// stageGrabCopyUnbounded runs only while the adoption gate is held. All of
// mkdir, listing, hashing, open, copy, and sync share the same deadline.
func (b *Bridge) stageGrabCopyUnbounded(src, dir, filename string) (string, bool, string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", false, "", err
	}
	digest, err := fileDigest(src)
	if err != nil {
		return "", false, "", err
	}
	readDir := b.readDir
	if readDir == nil {
		readDir = os.ReadDir
	}
	entries, err := readDir(dir)
	if err != nil {
		return "", false, "", err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") || !e.Type().IsRegular() {
			continue
		}
		if existing, err := fileDigest(filepath.Join(dir, e.Name())); err == nil && existing == digest {
			return e.Name(), false, digest, nil
		}
	}
	dest := uniqueAdoptionDest(dir, filename)
	if err := b.copyGrabFile(src, dest); err != nil {
		return "", false, "", err
	}
	return filepath.Base(dest), true, digest, nil
}

// beginGrabStaging retains one live owner's recovery exclusion until its
// returned release runs. Concurrent owners release only their own reference.
func (b *Bridge) beginGrabStaging(grabID string) func() {
	b.grabStageMu.Lock()
	defer b.grabStageMu.Unlock()
	if b.grabStaging == nil {
		b.grabStaging = map[string]int{}
	}
	b.grabStaging[grabID]++
	return func() {
		b.grabStageMu.Lock()
		defer b.grabStageMu.Unlock()
		if b.grabStaging[grabID] == 1 {
			delete(b.grabStaging, grabID)
		} else {
			b.grabStaging[grabID]--
		}
	}
}

// recoverCommittedGrabStaging re-drives committed grab binds whose captured
// bytes never reached ingestion in the bound job's adoption directory.
// attemptAutoBind, IdentifyGrab and ConfirmGrabCandidate commit before staging.
// A crash in that window, or a failed mkdir or copy, leaves the only copy at
// the grab's QuarantinePath with the row already job_created; nothing else
// reads it. A reused copy (created false) is ingested exactly like a fresh
// stage: the match is by digest, so the bytes are the grab's bytes, and a
// crash between staging and ingestion strands them the same way a crash
// before staging does. Treating a reused copy as proof another path owns the
// file stranded such grabs: the two-file directory fails the single-file
// adoption scan, and the filename-keyed deferred recovery has no event naming
// the file. Ingestion itself stays idempotent — bytes that already won the
// attempt replay through completedAdoption instead of adopting twice — and a
// failed ingest records its own deferred event, which is what arms the
// filename-keyed path for the next tick.
func (b *Bridge) recoverCommittedGrabStaging(ctx context.Context) {
	if b.grabs == nil || b.jobs == nil {
		return
	}
	pending, err := b.grabs.ListBoundWithQuarantine(ctx, job.StateQueued, job.StateResolving, job.StateFetching, job.StateAwaitingHuman)
	if err != nil {
		log.Printf("papio: reading committed pdf grabs for staging recovery: %v", err)
		return
	}
	for _, g := range pending {
		b.grabStageMu.Lock()
		live := b.grabStaging[g.ID] != 0
		b.grabStageMu.Unlock()
		if live {
			continue
		}
		if info, err := os.Stat(g.QuarantinePath); err != nil || !info.Mode().IsRegular() {
			continue
		}
		jobDir := filepath.Join(b.cfg.EffectiveAdoptionRoot(), g.JobID)
		name, _, _, err := b.stageGrabCopy(g.QuarantinePath, jobDir, filepath.Base(g.QuarantinePath))
		if err != nil {
			log.Printf("papio: re-staging pdf grab %s for job %s: %v", g.ID, g.JobID, err)
			continue
		}
		if _, err := b.ingestAdoptedFile(ctx, g.JobID, name, nil, nil); err != nil {
			if evErr := b.recordAdoptionDeferred(ctx, g.JobID, name, err); evErr != nil {
				log.Printf("papio: recording deferred adoption for pdf grab %s: %v", g.ID, evErr)
			}
			continue
		}
		_ = os.Remove(g.QuarantinePath)
		_ = os.Remove(filepath.Dir(g.QuarantinePath))
		for _, root := range b.cfg.AdoptionRoots() {
			_ = os.RemoveAll(filepath.Join(root, grabsDirName, g.ID))
		}
	}
}

// createGrabJob implements ADR-0020 Decision 4's "identifier found" branch.
// Ledger dedupe (ADR-0010) applies naturally through the same
// CreateRequestForWork every other submission path uses, but ready is terminal
// and therefore invisible to that dedupe. Mirror IdentifyGrab: a ready bundle
// is already_owned and discards the captured bytes, while a live (non-terminal)
// job reuses those bytes via its own adoption directory (job_created).
func (b *Bridge) createGrabJob(ctx context.Context, g *grab.Grab, doi, quarantinePath, landingDir, filename, excerpt string) error {
	if _, readyJobID, _, err := b.canonicalJobStatus(ctx, "doi", doi); err != nil {
		return err
	} else if readyJobID != "" {
		row, err := b.jobs.Get(ctx, readyJobID)
		if err != nil {
			return err
		}
		switch pdf.MatchIdentity(excerpt, row.Work).Result {
		case pdf.IdentityPass:
			// Keep the only copy until the grab row is durably terminal.
			if err := b.grabs.MarkJobCreated(ctx, g.ID, readyJobID, "already_owned"); err != nil {
				return err
			}
			_ = os.Remove(quarantinePath)
			if landingDir != "" {
				_ = os.RemoveAll(landingDir)
			}
			return nil
		case pdf.IdentityReview:
			// An erratum/comment can print the ready paper's DOI. Do not
			// claim already_owned or discard the capture.
			return b.grabs.MarkParkedNoIdentifier(ctx, g.ID)
		default:
			return errGrabIdentityMismatch
		}
	}
	mode, err := b.cfg.RequireAccessMode()
	if err != nil {
		return err
	}
	result, err := b.jobs.CreateRequestForWork(ctx, job.NewID("wr"), work.Work{DOI: doi}, "", "",
		job.Policy{AccessMode: mode, DesiredVersion: "any", FetchMaxBytes: b.cfg.Fetch.MaxBytes, ImportTags: protocol.NormalizeTags(b.cfg.Zotio.ImportTags)},
		nil, job.Attribution{Principal: job.PrincipalUnknown, Consumer: pdfGrabConsumerPrefix + g.URLHost}, false)
	if err != nil {
		return err
	}
	// The copy lands before the terminal CAS, so a crash between them makes
	// the next sweep stage these bytes again; stageGrabCopy reuses the first
	// copy rather than minting an identical sibling the scan cannot adopt.
	jobDir := filepath.Join(b.cfg.EffectiveAdoptionRoot(), result.JobID)
	src := quarantinePath
	if landingDir != "" && filename != "" {
		landing := filepath.Join(landingDir, filename)
		if info, err := os.Stat(landing); err == nil && info.Mode().IsRegular() {
			src = landing
		}
	}
	boundName, created, _, err := b.stageGrabCopy(src, jobDir, filename)
	if err != nil {
		return err
	}
	if err := b.grabs.MarkJobCreated(ctx, g.ID, result.JobID, "job_created"); err != nil {
		if created {
			_ = os.Remove(filepath.Join(jobDir, boundName))
		}
		return err
	}
	_ = os.Remove(quarantinePath)
	if landingDir != "" {
		_ = os.RemoveAll(landingDir)
	}
	if _, err := b.ingestAdoptedFile(ctx, result.JobID, boundName, nil, nil); err != nil {
		if evErr := b.recordAdoptionDeferred(ctx, result.JobID, boundName, err); evErr != nil {
			return evErr
		}
	}
	return nil
}

// GrabIdentifyResult is the structured outcome of binding an operator-supplied
// identifier to a quarantined browser grab. Routine refusals stay on this wire
// as outcomes rather than becoming local-RPC failures.
type GrabIdentifyResult struct {
	GrabID string `json:"grab_id"`
	JobID  string `json:"job_id,omitempty"`

	Outcome string `json:"outcome"`
	Detail  string `json:"detail,omitempty"`
}

// GrabConfirmResult is the structured outcome of binding an operator-chosen
// pending job to a parked, DOI-less grab. It sits beside GrabIdentifyResult
// on the same closed wire vocabulary — routine refusals stay outcomes, never
// local-RPC failures — but where IdentifyGrab keys on an IDENTIFIER,
// ConfirmGrabCandidate keys on a JOB the human already picked from
// grabs.suggest, which is required because a pending job need not carry any
// identifier at all.
type GrabConfirmResult struct {
	GrabID string `json:"grab_id"`
	JobID  string `json:"job_id,omitempty"`

	Outcome string `json:"outcome"`
	Detail  string `json:"detail,omitempty"`
}

// GrabSuggestResult is the structured outcome of grabs.suggest: a ranked
// "which pending job is this?" answer for a parked DOI-less grab, built by
// scoring every candidate-eligible job with the SAME predicate and the SAME
// document construction attemptAutoBind uses. It is read-only by
// construction — there is no field here that binds anything — which is what
// lets ranking use signals the acceptance rule itself is deliberately too
// strict to accept on: a bad rank only wastes a human's glance, where a bad
// accept would misfile a paper.
type GrabSuggestResult struct {
	GrabID string `json:"grab_id"`

	Outcome string `json:"outcome"`
	Detail  string `json:"detail,omitempty"`

	// DocumentIdentifiers is what the FILE says about itself, surfaced so a
	// human is not asked to retype an identifier papio already read out of
	// the PDF's own embedded metadata. This is the "target-aware only,
	// never mint" metadata rule (see internal/pdf/metadata.go) applied to
	// DISPLAY rather than to acceptance: nothing here is compared against a
	// candidate or fed back into QualifyCandidate, so a wrong or aggregator-
	// mangled value costs a glance, not a misfile.
	DocumentIdentifiers []DocumentIdentifier `json:"document_identifiers,omitempty"`

	// Suggestions is the ranked candidate pool. Empty and Outcome=="ok"
	// together mean the grab is genuinely parked with nobody to offer —
	// distinct from every non-ok outcome, which means the ranking could not
	// be computed at all.
	Suggestions []GrabSuggestionRow `json:"suggestions,omitempty"`
	// Truncated reports whether the eligible pool was larger than the
	// effective limit, exactly like grabs.binds' own Truncated: a caller
	// asking for 5 must be able to tell "these are the only 5" from "these
	// are the top 5 of more".
	Truncated bool `json:"truncated,omitempty"`
}

// DocumentIdentifier is one allowlisted embedded-metadata value the
// quarantined file carries about itself, spelled the same way
// work.NormalizeDOI/NormalizeArXiv/NormalizePMID would accept it back from a
// human, so a value shown here is exactly what `grabs identify` needs typed.
type DocumentIdentifier struct {
	Kind   string `json:"kind"`   // "doi", "arxiv", or "pmid"
	Value  string `json:"value"`  // normalized, ready to retype
	Source string `json:"source"` // allowlisted field name, e.g. "xmp/prism:doi"
}

// GrabSuggestionRow is one candidate-eligible job scored against a parked
// grab's bytes. Verdict/Reason/Evidence are CandidateQualification carried
// through verbatim (see pdf.QualifyCandidate) — this row makes no claim
// QualifyCandidate itself did not already make.
type GrabSuggestionRow struct {
	JobID   string   `json:"job_id"`
	Title   string   `json:"title,omitempty"`
	Authors []string `json:"authors,omitempty"`
	Year    int      `json:"year,omitempty"`
	DOI     string   `json:"doi,omitempty"`

	Verdict  string   `json:"verdict"` // "qualifies", "review", or "rejected"
	Reason   string   `json:"reason,omitempty"`
	Evidence []string `json:"evidence,omitempty"`
}

// grabSuggestDefaultLimit and grabSuggestMaxLimit bound grabs.suggest's
// ranked list the same way grabsBindsDefaultLimit/grabsBindsMaxLimit (see
// internal/api/grabs.go) bound grabs.binds: an unspecified limit still
// returns a usable page, and an oversized one clamps down rather than
// resetting to the default, so asking for more never returns fewer rows
// than asking for less.
const (
	grabSuggestDefaultLimit = 5
	grabSuggestMaxLimit     = 25
)

func clampSuggestLimit(limit int) int {
	switch {
	case limit <= 0:
		return grabSuggestDefaultLimit
	case limit > grabSuggestMaxLimit:
		return grabSuggestMaxLimit
	default:
		return limit
	}
}

// SuggestGrabCandidates answers "which pending job is this?" for one parked
// DOI-less grab: it scores every candidate-eligible job against the parked
// bytes with the production predicate and returns a ranked, human-readable
// list. It is read-only end to end — no state transition, no file movement,
// no bind — because a bad RANK only costs a wasted glance while a bad ACCEPT
// misfiles a paper; see the ranking-vs-acceptance split at the top of
// pdf/candidate_select.go.
//
// A suggestion list is computed fresh on every call rather than persisted,
// because the pending-job pool it scores against changes independently of
// this grab: a job that qualified an hour ago may since have been filed by
// another grab or abandoned by the operator, and a stored suggestion could
// not know that. The parked grab keeps its bytes at QuarantinePath for
// exactly this reason — recomputing is always possible and always current.
//
// The guard order and outcome vocabulary mirror IdentifyGrab, which this
// suggestion is a preview for: the same grab must be found, in the same
// state, with the same bytes on disk, before either RPC can do anything.
func (b *Bridge) SuggestGrabCandidates(ctx context.Context, grabID string, limit int) GrabSuggestResult {
	result := GrabSuggestResult{GrabID: grabID}
	if b == nil || b.grabs == nil || b.jobs == nil || b.svc == nil || b.svc.Validate == nil {
		result.Outcome, result.Detail = "unavailable", "pdf grabs are not configured"
		return result
	}
	g, err := b.grabs.Get(ctx, grabID)
	if err != nil {
		result.Outcome, result.Detail = "unavailable", "pdf grab is temporarily unavailable"
		return result
	}
	if g == nil {
		result.Outcome, result.Detail = "unknown_grab", "pdf grab not found"
		return result
	}
	if g.State != grab.StateParkedNoIdentifier {
		result.Outcome, result.Detail = "wrong_state", "pdf grab is not parked awaiting an identifier"
		return result
	}
	if g.QuarantinePath == "" {
		result.Outcome, result.Detail = "failed", "pdf grab has no quarantined file"
		return result
	}
	// Re-run the same structural validation processSettledGrab already ran
	// over these exact bytes, rather than trusting a cached report: nothing
	// persists that report, and the daemon may have restarted since the
	// park. This reproduces the identical pdf.ValidationReport the
	// production decision would build were this grab settling right now —
	// the whole point of reusing it instead of drifting a second decision
	// path that scores different inputs than a real bind would.
	report, err := b.svc.Validate(ctx, g.QuarantinePath, "application/pdf", work.Work{})
	if err != nil {
		// Infrastructure failure (worker unavailable, deadline), exactly
		// like processSettledGrab's own Validate call: it says nothing
		// about whether the file is valid, so "failed" — a terminal
		// verdict on this grab — would be wrong. The caller should retry.
		result.Outcome, result.Detail = "unavailable", "pdf grab could not be re-validated"
		return result
	}
	candidates, err := b.jobs.ListCandidateEligibleJobs(ctx)
	if err != nil {
		result.Outcome, result.Detail = "unavailable", "eligible job pool is temporarily unavailable"
		return result
	}
	doc := pdf.BindDocument{Excerpt: report.Text.Excerpt, Metadata: report.Metadata}
	rows := make([]GrabSuggestionRow, 0, len(candidates))
	for _, c := range candidates {
		// QualifyCandidate, deliberately never SelectAutoBindCandidate:
		// SelectAutoBindCandidate answers "may I bind unattended" and
		// abstains the moment more than one candidate qualifies or the
		// pool is ambiguous — exactly the situation a ranked list exists to
		// help a human resolve. QualifyCandidate scores every candidate
		// independently, which a ranking needs and a bind decision must not
		// have (see the file header's 1-of-1-vs-1-of-N distinction).
		q := pdf.QualifyCandidate(doc, pdf.BindCandidate{Key: c.JobID, Work: c.Work, Bound: c.BoundDOIs})
		verdict := "rejected"
		switch {
		case q.Qualifies:
			verdict = "qualifies"
		case q.Review:
			verdict = "review"
		}
		rows = append(rows, GrabSuggestionRow{
			JobID:    c.JobID,
			Title:    c.Work.Title,
			Authors:  c.Work.Authors,
			Year:     c.Work.Year,
			DOI:      c.Work.DOI,
			Verdict:  verdict,
			Reason:   q.Reason,
			Evidence: q.Evidence,
		})
	}
	// Deterministic per the grabs.suggest contract: qualifies before review
	// before rejected; within a tier, more evidence first (a candidate a
	// human can confirm faster belongs first); ties broken by job id so two
	// calls against an unchanged pool always render identically.
	sort.SliceStable(rows, func(i, j int) bool {
		ri, rj := suggestVerdictRank(rows[i].Verdict), suggestVerdictRank(rows[j].Verdict)
		if ri != rj {
			return ri < rj
		}
		if len(rows[i].Evidence) != len(rows[j].Evidence) {
			return len(rows[i].Evidence) > len(rows[j].Evidence)
		}
		return rows[i].JobID < rows[j].JobID
	})
	limit = clampSuggestLimit(limit)
	if len(rows) > limit {
		rows, result.Truncated = rows[:limit], true
	}
	result.Suggestions = rows
	result.DocumentIdentifiers = extractDocumentIdentifiers(report.Metadata)
	result.Outcome = "ok"
	return result
}

func suggestVerdictRank(verdict string) int {
	switch verdict {
	case "qualifies":
		return 0
	case "review":
		return 1
	default:
		return 2
	}
}

// extractDocumentIdentifiers renders a file's allowlisted embedded metadata
// (pdf.MetadataFields — the same fields QualifyCandidate's gate 5 reads for
// corroboration) as a list of identifiers for DISPLAY.
//
// This is deliberately the one place in this codebase that reads an
// identifier OUT of metadata rather than checking metadata AGAINST one: see
// "TARGET-AWARE ONLY" in internal/pdf/metadata.go, which forbids exactly that
// for acceptance, because a template error or aggregator rewrite would then
// mint a wrong identity with nothing to catch it — the same hazard
// FrontMatterDOIs carries for page-one text. Showing the raw value to a human
// who is about to pick among a list of named candidates is a different
// operation with a different failure mode: at worst they see a value that
// is not theirs and ignore it. Nothing this returns may be compared against a
// candidate or threaded into QualifyCandidate/SelectAutoBindCandidate.
func extractDocumentIdentifiers(fields pdf.MetadataFields) []DocumentIdentifier {
	ordered := make(pdf.MetadataFields, len(fields))
	copy(ordered, fields)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].Field != ordered[j].Field {
			return ordered[i].Field < ordered[j].Field
		}
		return ordered[i].Value < ordered[j].Value
	})
	out := make([]DocumentIdentifier, 0, len(ordered))
	for _, f := range ordered {
		kind, value := classifyMetadataIdentifier(f.Value)
		if kind == "" {
			continue
		}
		out = append(out, DocumentIdentifier{Kind: kind, Value: value, Source: f.Field})
	}
	return out
}

// classifyMetadataIdentifier normalizes one raw metadata value the same way
// IdentifyGrab normalizes a human-typed one, so a value surfaced here is
// spelled exactly as `grabs identify`/`grabs confirm` would need it retyped.
// DOI is tried first because every field in identifierFields (metadata.go)
// is a documented DOI container in production practice; arXiv and PMID are
// checked after because dc:identifier/dcterms:identifier are generic Dublin
// Core slots some publishers populate with either instead.
func classifyMetadataIdentifier(raw string) (kind, value string) {
	if doi, err := work.NormalizeDOI(raw); err == nil {
		return "doi", doi
	}
	if id, err := work.NormalizeArXiv(raw); err == nil {
		return "arxiv", id
	}
	if pmid, err := work.NormalizePMID(raw); err == nil {
		return "pmid", pmid
	}
	return "", ""
}

// copyGrabFile copies src's bytes to dst, which only ever exists complete and
// is never written over. The bytes are written to a dot-prefixed temporary
// beside dst and fsynced first, because dst is an adoption name a scanner may
// read at any moment: a daemon killed mid-copy used to leave a TRUNCATED file
// at the final name, where scanAdoptionDir reads it as the user's settled
// download — it passes the bounded PDF-header probe, fails validation, and
// parks the job asking a human to re-supply a file papio already holds in
// quarantine, while the leftover stump makes every later scan of that
// directory ambiguous. Every scanner skips dot-prefixed names
// (settledFileName, stageGrabCopyUnbounded's digest reuse), so an abandoned
// temporary is invisible rather than ambiguous.
//
// The finished temporary is published under dst by an operation that refuses
// an existing name atomically, so a name created by anyone after
// uniqueAdoptionDest chose it is refused with ErrExist rather than
// overwritten; a plain rename would replace it, and a check-then-rename leaves
// exactly that window open. The first choice is a hard link, the no-replace
// primitive incident keys, CLI exports and filed copies use. A volume without
// hard links falls back to the platform's exclusive rename (renameNoReplace).
// Neither is guaranteed: macOS exFAT (checked on macOS 27.2 with an hdiutil
// ExFAT image) refuses both with ENOTSUP, so an adoption root there is a
// compatibility limit, not a working fallback. When neither primitive works
// the copy fails closed: dst is never created, the temporary is removed, and
// src — the caller's quarantine or rejected copy — is untouched for a later
// retry. Writing dst in place is never a fallback, because that is the
// partial file this function exists to prevent.
func (b *Bridge) copyGrabFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".papio-stage-*.tmp")
	if err != nil {
		_ = in.Close()
		return err
	}
	tmpName := tmp.Name()
	// After a link the temporary is only a second name for dst's bytes, and
	// after a rename it is gone, so removing it on every path leaves dst
	// intact.
	defer func() { _ = os.Remove(tmpName) }()
	_, copyErr := io.Copy(tmp, in)
	if copyErr == nil {
		copyErr = tmp.Sync()
	}
	closeTmpErr := tmp.Close()
	closeInErr := in.Close()
	for _, failure := range []error{copyErr, closeTmpErr, closeInErr} {
		if failure != nil {
			return failure
		}
	}
	link := b.linkFile
	if link == nil {
		link = os.Link
	}
	linkErr := link(tmpName, dst)
	if linkErr == nil || errors.Is(linkErr, os.ErrExist) {
		return linkErr
	}
	rename := b.renameNoReplaceFile
	if rename == nil {
		rename = renameNoReplace
	}
	if err := rename(tmpName, dst); err != nil {
		if errors.Is(err, os.ErrExist) {
			return err
		}
		return fmt.Errorf("publishing %s without replacing it: %w", dst, errors.Join(linkErr, err))
	}
	return nil
}

func (b *Bridge) moveGrabFile(src, dst string) error {
	rename := b.renameFile
	if rename == nil {
		rename = os.Rename
	}
	if err := rename(src, dst); err == nil {
		return nil
	} else if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	if err := b.copyGrabFile(src, dst); err != nil {
		return err
	}
	return os.Remove(src)
}

// IdentifyGrab validates one explicitly typed identifier, checks the ready
// bundle projection before creating any job, then joins or creates the
// canonical job while reusing the quarantined bytes.
func (b *Bridge) IdentifyGrab(ctx context.Context, grabID, kind, raw string) GrabIdentifyResult {
	result := GrabIdentifyResult{GrabID: grabID}
	var target work.Work
	var canonicalKind, canonicalValue string
	var err error
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "doi":
		target.DOI, err = work.NormalizeDOI(raw)
		canonicalKind, canonicalValue = "doi", target.DOI
	case "pmid":
		target.PMID, err = work.NormalizePMID(raw)
		canonicalKind, canonicalValue = "pmid", target.PMID
	case "arxiv":
		target.ArXiv, err = work.NormalizeArXiv(raw)
		canonicalKind, canonicalValue = "arxiv", target.ArXiv
	default:
		result.Outcome, result.Detail = "invalid_identifier", "identifier kind must be doi, pmid, or arxiv"
		return result
	}
	if err != nil {
		result.Outcome, result.Detail = "invalid_identifier", "identifier is malformed"
		return result
	}
	if b == nil || b.grabs == nil || b.jobs == nil {
		result.Outcome, result.Detail = "unavailable", "pdf grabs are not configured"
		return result
	}
	g, err := b.grabs.Get(ctx, grabID)
	if err != nil {
		result.Outcome, result.Detail = "unavailable", "pdf grab is temporarily unavailable"
		return result
	}
	if g == nil {
		result.Outcome, result.Detail = "unknown_grab", "pdf grab not found"
		return result
	}
	if g.State != grab.StateParkedNoIdentifier {
		result.Outcome, result.Detail = "wrong_state", "pdf grab is not parked awaiting an identifier"
		return result
	}
	if g.QuarantinePath == "" {
		result.Outcome, result.Detail = "failed", "pdf grab has no quarantined file"
		return result
	}
	_, readyJobID, _, err := b.canonicalJobStatus(ctx, canonicalKind, canonicalValue)
	if err != nil {
		result.Outcome, result.Detail = "unavailable", "canonical ownership is temporarily unavailable"
		return result
	}
	if readyJobID != "" {
		// The identifier is operator-typed and nothing here checks it against
		// the captured bytes, so a ready job holding that identifier proves
		// neither that these bytes are the same paper nor the same version.
		// Deleting them would make a typo irreversible. The grab stays parked
		// with its bytes; discarding it is the explicit inbox dismissal.
		return GrabIdentifyResult{
			GrabID: grabID, JobID: readyJobID, Outcome: "already_owned",
			Detail: "a ready job already holds this identifier; the capture was kept and is still parked — dismiss it from the inbox to discard it",
		}
	}
	mode, err := b.cfg.RequireAccessMode()
	if err != nil {
		result.Outcome, result.Detail = "configuration_required", "access mode is not configured"
		return result
	}
	created, err := b.jobs.CreateRequestForWork(ctx, job.NewID("wr"), target, "", "",
		job.Policy{AccessMode: mode, DesiredVersion: "any", FetchMaxBytes: b.cfg.Fetch.MaxBytes, ImportTags: protocol.NormalizeTags(b.cfg.Zotio.ImportTags)},
		nil, job.Attribution{Principal: job.PrincipalUnknown, Consumer: pdfGrabConsumerPrefix + g.URLHost}, false)
	if err != nil {
		result.Outcome, result.Detail = "failed", "canonical job could not be created"
		return result
	}
	result.JobID = created.JobID
	filename := filepath.Base(g.QuarantinePath)
	if !filepath.IsLocal(filename) || filename == "." || filename == string(filepath.Separator) {
		result.Outcome, result.Detail = "failed", "quarantined file name is invalid"
		return result
	}
	// Commit ownership before exposing bytes to adoption. Keep quarantine
	// until ingestion succeeds, so recoverCommittedGrabStaging can retry a
	// crash or staging failure after the commit.
	defer b.beginGrabStaging(grabID)()
	if err := b.grabs.MarkJobCreated(ctx, grabID, created.JobID, "job_created"); err != nil {
		if errors.Is(err, grab.ErrStateChanged) {
			result.Outcome, result.Detail = "conflict", "pdf grab changed before identification"
		} else {
			result.Outcome, result.Detail = "failed", "pdf grab could not be finalized"
		}
		return result
	}
	jobDir := filepath.Join(b.cfg.EffectiveAdoptionRoot(), created.JobID)
	boundName, _, _, err := b.stageGrabCopy(g.QuarantinePath, jobDir, filename)
	if err != nil {
		if evErr := b.recordAdoptionDeferred(ctx, created.JobID, filename, err); evErr != nil {
			result.Outcome, result.Detail = "failed", "pdf grab bound but bytes could not be staged"
			return result
		}
		result.Outcome = "job_created"
		return result
	}
	// A grab can join an already-live job, including one holding a live
	// institutional claim with a route already issued, so these bytes owe the
	// same winner decision as any other browser-delivered file.
	if _, err := b.ingestAdoptedFile(ctx, created.JobID, boundName, nil, nil); err != nil {
		if evErr := b.recordAdoptionDeferred(ctx, created.JobID, boundName, err); evErr != nil {
			result.Outcome, result.Detail = "failed", "pdf grab bound but bytes could not be adopted"
			return result
		}
		if row, getErr := b.jobs.Get(ctx, created.JobID); getErr == nil && row != nil && job.Terminal(row.State) {
			_ = b.preserveDeferredAdoption(created.JobID, boundName, filepath.Join(jobDir, boundName))
		}
		result.Outcome = "job_created"
		return result
	}
	_ = os.Remove(g.QuarantinePath)
	_ = os.Remove(filepath.Dir(g.QuarantinePath))
	result.Outcome = "job_created"
	return result
}

// ConfirmGrabCandidate binds one parked, DOI-less grab to a job the human
// chose from the grabs.suggest ranking. It is IdentifyGrab's sibling for the
// captures an identifier cannot reach — a pending job need not carry any
// identifier at all — so the human names a JOB instead, and this method
// re-derives the SAME candidate-binding decision attemptAutoBind makes for
// that one job and commits it through the SAME fence (MarkBoundToJobFenced)
// rather than opening a second door to the bind. See the file header split
// between 1-of-1 verification and 1-of-N selection: this is still 1-of-N in
// shape, just with the human doing the selecting instead of
// SelectAutoBindCandidate.
//
// The one thing a human pick cannot override is document identity. The
// bytes' own front matter is re-read and checked with
// pdf.CheckConclusiveIdentity against the CHOSEN job's bound DOIs; a
// blocking verdict refuses with refused_identity and changes nothing. A
// human is authority about WHICH pending paper they meant to click; they are
// not authority about what the bytes actually are, and papio's shipped
// precedence rule — unchanged from the autonomous path — is that extracted
// identity outranks a human pick.
//
// The caller must not hold b.mu. Staging and ingestion run without it; the
// post-staging recheck takes it before trusting the bind and retained source.
func (b *Bridge) ConfirmGrabCandidate(ctx context.Context, grabID, jobID string) GrabConfirmResult {
	result := GrabConfirmResult{GrabID: grabID, JobID: jobID}
	if b == nil || b.grabs == nil || b.jobs == nil || b.svc == nil || b.svc.Validate == nil {
		result.Outcome, result.Detail = "unavailable", "pdf grabs are not configured"
		return result
	}
	if b.adoptionLatchUnhealthy() {
		result.Outcome, result.Detail = "unavailable", "the downloads folder is not responding (macOS privacy consent?); try again after granting access"
		return result
	}
	g, err := b.grabs.Get(ctx, grabID)
	if err != nil {
		result.Outcome, result.Detail = "unavailable", "pdf grab is temporarily unavailable"
		return result
	}
	if g == nil {
		result.Outcome, result.Detail = "unknown_grab", "pdf grab not found"
		return result
	}
	if g.State != grab.StateParkedNoIdentifier {
		result.Outcome, result.Detail = "wrong_state", "pdf grab is not parked awaiting an identifier"
		return result
	}
	if g.QuarantinePath == "" {
		result.Outcome, result.Detail = "failed", "pdf grab has no quarantined file"
		return result
	}
	// Scope the verb to exactly the pool grabs.suggest ranked: a stale UI
	// showing a job that was since filed, cancelled, or closed must not be
	// able to bind bytes to an arbitrary job id.
	candidates, err := b.jobs.ListCandidateEligibleJobs(ctx)
	if err != nil {
		result.Outcome, result.Detail = "unavailable", "candidate pool is temporarily unavailable"
		return result
	}
	var boundDOIs []string
	var picked work.Work
	found := false
	for _, c := range candidates {
		if c.JobID == jobID {
			boundDOIs, picked, found = c.BoundDOIs, c.Work, true
			break
		}
	}
	if !found {
		result.Outcome, result.Detail = "unknown_job", "job is not in the candidate-eligible pool"
		return result
	}
	// Re-run the same structural validation processSettledGrab already ran
	// over these exact bytes (see SuggestGrabCandidates just above, which
	// reads this identically for the same reason: nothing persists that
	// report, and the daemon may have restarted since the park).
	report, err := b.svc.Validate(ctx, g.QuarantinePath, "application/pdf", work.Work{})
	if err != nil {
		result.Outcome, result.Detail = "unavailable", "pdf grab could not be re-validated"
		return result
	}
	active := report.Structural.Encrypted || report.Structural.HasJavaScript || report.Structural.HasEmbeddedFiles
	if !active && (!report.Payload.OK || !report.Structural.Valid) {
		result.Outcome, result.Detail = "failed", "the captured file is not a valid PDF"
		return result
	}
	doc := pdf.BindDocument{Excerpt: report.Text.Excerpt, Metadata: report.Metadata}

	// THE ONE REFUSAL THAT MATTERS. The veto is job-scoped (bound to the
	// CHOSEN job's own DOIs, not the whole pool): it is answering "is this
	// the work I said it was", not "is this any work in the pool". A
	// blocking verdict means the document conclusively names a different
	// work than the human picked, and that outranks the pick.
	if veto := pdf.CheckConclusiveIdentityOf(report.Text.Excerpt, picked, boundDOIs); veto.Blocks() {
		result.Outcome, result.Detail = "refused_identity", veto.Verdict
		return result
	}

	// The decision is recomputed INSIDE the transaction, exactly as
	// attemptAutoBind's decide does, and provenance comes only from this
	// closure — MarkBoundToJobFenced enforces that as its only door.
	// Re-checking the winner against a TX-scoped read (rather than trusting
	// the pre-transaction `found` above) is what makes this a fence and not
	// a check-then-act race: the job could leave the pool between the
	// preflight read and this commit.
	decide := func(ctx context.Context, tx *sql.Tx) (grab.BindProvenance, error) {
		fresh, err := job.ListCandidateEligibleJobsTx(ctx, tx)
		if err != nil {
			return grab.BindProvenance{}, err
		}
		freshCandidates := make([]pdf.BindCandidate, 0, len(fresh))
		winnerIdx := -1
		for i, c := range fresh {
			freshCandidates = append(freshCandidates, pdf.BindCandidate{Key: c.JobID, Work: c.Work, Bound: c.BoundDOIs})
			if c.JobID == jobID {
				winnerIdx = i
			}
		}
		if winnerIdx == -1 {
			return grab.BindProvenance{}, grab.ErrFenceRejected
		}
		return operatorConfirmProvenance(doc, freshCandidates, winnerIdx), nil
	}
	// A parked grab is in parked_no_identifier, which MarkBoundToJobFenced
	// binds from directly, in the same transaction as the fence. There is
	// deliberately no separate parked_no_identifier -> identified step first:
	// a fence rejection would roll back the bind but leave that earlier
	// commit behind, stranding the grab in a state no verb accepts.
	defer b.beginGrabStaging(grabID)()
	if err := b.grabs.MarkBoundToJobFenced(ctx, grabID, jobID, "job_created", decide); err != nil {
		if errors.Is(err, grab.ErrFenceRejected) {
			result.Outcome, result.Detail = "conflict", "job left the candidate pool before the bind committed"
			return result
		}
		if errors.Is(err, grab.ErrStateChanged) {
			result.Outcome, result.Detail = "conflict", "pdf grab changed before the pick was applied"
			return result
		}
		result.Outcome, result.Detail = "failed", "pdf grab could not be finalized"
		return result
	}
	// Stage and ingest exactly as attemptAutoBind does after its own
	// commit: the validated quarantine copy is the only source that
	// reaches the winner's adoption directory, and only after the claim is
	// durable. This is the ordering that survives a crash between commit
	// and staging; reusing it here rather than reinventing it is the
	// point. Every failure branch below still reports job_created, because
	// the bind itself already committed — recordAdoptionDeferred is how a
	// staging failure stays visible, and recoverCommittedGrabStaging
	// re-stages the kept quarantine copy instead of silently losing bytes
	// the row now claims to own.
	jobDir := filepath.Join(b.cfg.EffectiveAdoptionRoot(), jobID)
	fallbackName := filepath.Base(g.QuarantinePath)
	if fallbackName == "" || !filepath.IsLocal(fallbackName) || fallbackName == "." || fallbackName == string(filepath.Separator) {
		fallbackName = "grab.pdf"
	}
	boundName, _, digest, err := b.stageGrabCopy(g.QuarantinePath, jobDir, fallbackName)
	b.mu.Lock()
	checked := b.revalidateGrabConfirmation(ctx, g, jobID, boundName, digest)
	b.mu.Unlock()
	if checked.Outcome != "" {
		return checked
	}
	if err != nil {
		_ = b.recordAdoptionDeferred(ctx, jobID, fallbackName, err)
		result.Outcome = "job_created"
		return result
	}
	dest := filepath.Join(jobDir, boundName)
	if _, err := b.ingestAdoptedFile(ctx, jobID, boundName, nil, nil); err != nil {
		if evErr := b.recordAdoptionDeferred(ctx, jobID, boundName, err); evErr != nil {
			result.Outcome, result.Detail = "failed", "pdf grab bound but bytes could not be adopted"
			return result
		}
		if row, getErr := b.jobs.Get(ctx, jobID); getErr == nil && row != nil && job.Terminal(row.State) {
			_ = b.preserveDeferredAdoption(jobID, boundName, dest)
		}
		result.Outcome = "job_created"
		return result
	}
	_ = os.Remove(g.QuarantinePath)
	_ = os.RemoveAll(filepath.Dir(g.QuarantinePath))
	result.Outcome = "job_created"
	return result
}

// Recheck after staging, before ingestion legitimately removes the grab's
// quarantine copy. Only the retained data-dir source is inspected here:
// touching the Downloads staging directory under b.mu would restore the wedge.
func (b *Bridge) revalidateGrabConfirmation(ctx context.Context, expected *grab.Grab, jobID, filename, digest string) GrabConfirmResult {
	result := GrabConfirmResult{GrabID: expected.ID, JobID: jobID}
	current, err := b.grabs.Get(ctx, expected.ID)
	if err != nil {
		result.Outcome, result.Detail = "unavailable", "pdf grab could not be rechecked after staging"
		return result
	}
	if current == nil || current.State != grab.StateJobCreated || current.JobID != jobID || current.QuarantinePath != expected.QuarantinePath {
		result.Outcome, result.Detail = "conflict", "pdf grab changed while its bytes were being staged"
		return result
	}
	info, err := os.Stat(current.QuarantinePath)
	if errors.Is(err, os.ErrNotExist) && digest != "" {
		// Recovery may have already ingested these exact staged bytes and
		// removed quarantine. Reuse the accepted-candidate and artifact
		// checks, not merely the job's ready state.
		candidateID, recoveryErr := b.completedAdoption(ctx, jobID, filename, &artifactFence{digest: digest}, nil, nil)
		if recoveryErr != nil {
			result.Outcome, result.Detail = "unavailable", "pdf grab adoption could not be rechecked"
			return result
		}
		if candidateID != 0 {
			result.Outcome = "job_created"
			return result
		}
	}
	if errors.Is(err, os.ErrNotExist) || (err == nil && (!info.Mode().IsRegular() || info.Size() == 0)) {
		result.Outcome, result.Detail = "failed", "pdf grab bound but its quarantined file is no longer available"
		return result
	}
	if err != nil {
		result.Outcome, result.Detail = "unavailable", "pdf grab bound but its quarantined file could not be rechecked"
	}
	return result
}

// operatorConfirmProvenance mirrors autoBindProvenance's shape exactly — the
// same ordered per-candidate verdicts, the same rule and digest — with two
// deliberate differences. Method is "operator_confirm", never
// "candidate_auto_bind": grab.Service.ListAutonomousBinds filters on that
// exact string, and its whole claim is "no human was involved in this
// filing" — a row this function writes would falsify that claim if it used
// the same method name. And Evidence is taken from the CHOSEN candidate even
// when QualifyCandidate did not qualify it, because the audit value of this
// row is precisely that a human overrode a machine that declined or
// abstained; recording the predicate's own reasoning for that candidate is
// what makes the override reconstructable later.
func operatorConfirmProvenance(doc pdf.BindDocument, candidates []pdf.BindCandidate, winnerIdx int) grab.BindProvenance {
	verdicts := make([]grab.CandidateVerdict, 0, len(candidates))
	var winnerQual pdf.CandidateQualification
	for i, c := range candidates {
		q := pdf.QualifyCandidate(doc, c)
		if i == winnerIdx {
			winnerQual = q
		}
		v := grab.CandidateVerdict{JobID: c.Key}
		switch {
		case q.Qualifies:
			v.Verdict = "qualifies"
		case q.Review:
			v.Verdict = "review"
			v.Reason = q.Reason
		default:
			v.Verdict = "rejected"
			v.Reason = q.Reason
		}
		verdicts = append(verdicts, v)
	}
	return grab.BindProvenance{
		Method:               "operator_confirm",
		Rule:                 pdf.CandidateBindingRule,
		Winner:               candidates[winnerIdx].Key,
		CandidatesConsidered: len(candidates),
		Evidence:             winnerQual.Evidence,
		Candidates:           verdicts,
		ExcerptSHA256:        doc.Digest(),
	}
}

// AutonomousBinds forwards to the grab store's grabs.binds audit query. It
// exists because Bridge is the only place that holds the *grab.Service —
// bootstrap.System has no field for it — the same reason IdentifyGrab, just
// above, is the entry point api.identifyGrab calls rather than the api
// package reaching into internal/grab on its own. b.grabs unset (PDF grabs
// not configured) reports no binds rather than an error: an operator asking
// what a machine has filed on an install with grabs off should see "none",
// not a fault.
func (b *Bridge) AutonomousBinds(ctx context.Context, beforeGrabID string, limit int) ([]grab.BindRecord, error) {
	if b == nil || b.grabs == nil {
		return nil, nil
	}
	return b.grabs.ListAutonomousBindsBefore(ctx, beforeGrabID, limit)
}

// copyFile streams src into a freshly created dst. Unlike copyHashed
// (internal/app), grabs need no content hash at this stage: the copy exists
// only for structural validation and DOI extraction, ahead of any job or
// candidate that would key on it.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	_, err = io.Copy(out, in)
	return err
}

// RunSweeper calls SweepGrabs, SweepAdoptions, and SweepTerminalAdoptions on
// an interval until ctx is cancelled. SweepGrabs runs first so a grab that
// creates a job and places its file in that job's own adoption directory is
// claimed by SweepAdoptions in the very same tick, never waiting a full
// interval for a second pass.
// Cancellation is a normal shutdown and returns nil. Per-job adoption failures
// are recorded as durable browser.adoption_deferred events inside
// SweepAdoptions; a transient store-level sweep error is retried on the next
// tick rather than returned, because this goroutine is unsupervised and a dead
// sweeper silently strands every subsequently downloaded PDF.
func (b *Bridge) RunSweeper(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			if err := b.SweepGrabs(ctx); err != nil && ctx.Err() != nil {
				return nil
			}
			if err := b.SweepAdoptions(ctx); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				// Best-effort, idempotent scan: a transient store error (DB
				// busy, a momentary read failure) must NOT kill the only
				// directory-adoption loop. A dead sweeper silently strands
				// every PDF that lands afterward until a daemon restart, and
				// this goroutine is unsupervised, so its death is invisible.
				// Retry next tick; a genuinely fatal store failure also breaks
				// the supervised server and scheduler loops.
			}
			if err := b.SweepTerminalAdoptions(ctx); err != nil && ctx.Err() != nil {
				return nil
			}
		}

	}
}

// poll offers outstanding handoff jobs (once per hello-session), announces
// daemon-side cancels, and drains focus requests for the current holder.
func (b *Bridge) poll(ctx context.Context, scheduled []job.BrowserCandidateDescriptor, schedulingUnavailable bool) (out []json.RawMessage, err error) {
	// A cancel frame counts as announced only if this poll's response actually
	// reaches the caller. Any later frame in this same poll can fail, and Sync
	// then discards `out` entirely and returns the error — so marking the
	// announcement inline left `cancelSent` true for a frame the browser never
	// saw, suppressing every future re-emission, while `cancelAnnounced` let
	// the claim retire behind a tab that is still open. Applying both markers
	// only on the success path keeps the retirement gate honest by
	// construction rather than by remembering to roll back at each return.
	announced := map[string]bool{}
	// Fold in re-offers queued by artifact commits that ran outside b.mu.
	b.drainQueuedReoffers()
	defer func() {
		if err != nil {
			return
		}
		for id := range announced {
			b.cancelSent[id] = true
			b.cancelAnnounced[id] = true
		}
	}()
	if b.jobs != nil {
		b.retireSilentProviderDrives(ctx)
		if _, err := b.jobs.ReconcileMaterializationClaims(ctx, b.now()); err != nil {
			b.materializationClaimReconcileUnavailable = true
			b.materializationScheduleBlocked = true
			log.Printf("papio: reconciling expired materialization claims: %v", err)
			return nil, nil
		}
		b.materializationClaimReconcileUnavailable = false
		// close_authorizations §4.3: a token the extension never explicitly
		// consumes or acks (the daemon-driven settle/abandon paths now
		// consume theirs directly; this sweeps whatever is left — a token
		// issued for a tab the daemon never heard a removal for) must not
		// stay 'issued' forever. Best-effort, like the reconcile pass above:
		// a transient failure here must never block ordinary polling.
		if _, err := b.jobs.ExpireCloseAuthorizations(ctx, b.now().Add(-b.actionExpiry())); err != nil {
			log.Printf("papio: expiring stale close authorizations: %v", err)
		}
		// §4.5: a terminal owner already counts as an expired lease at
		// reservation time, but nothing forced that evaluation, so a dead
		// paper's institution slot stayed held until some other candidate
		// happened to contend for it — over ten hours on the operator's own
		// machine, with every read of that institution reporting a sign-in in
		// progress. Best-effort like the passes above; an unresolved
		// institutional effect permit still keeps its entry occupied.
		if _, err := b.jobs.RetireTerminalAuthenticationEntryLeases(ctx, b.now()); err != nil {
			log.Printf("papio: retiring terminal authentication entry leases: %v", err)
		}
		// A paper that left awaiting_human without finishing (a requeue, a
		// retry wait, a review) waits on nothing in the browser, so its
		// unshared sign-in holds the institution for no one. Durable state
		// decides, so a restart between the departure and this pass still
		// releases the papers behind it.
		if _, err := b.jobs.RetireDepartedAuthenticationEntryLeases(ctx, b.now()); err != nil {
			log.Printf("papio: retiring departed authentication entry leases: %v", err)
		}
		// Same class, other half: an entry that never bound a surface cannot
		// be a sign-in in progress, and one such entry refused 71 binds on
		// the operator's own machine while reporting exactly that.
		if _, err := b.jobs.ExpireUnboundAuthenticationEntryLeases(ctx, b.now()); err != nil {
			log.Printf("papio: expiring unbound authentication entry leases: %v", err)
		}
		// The third route into the same stranded slot, and the only one no
		// sweep covered: a claim retired by the holder-generation fence.
		// AbandonStaleMaterializations deliberately keeps the entry so a
		// reconnecting worker can renew it, but a bound human entry has no
		// deadline and a parked owner never goes terminal, so nothing else can
		// reach it. Observed live 2026-08-28: the fence left one entry bound to
		// a claim it had just abandoned while 42 candidates sat eligible and two
		// operator opens produced no tab. Bounded, not released: a renewal
		// restarts the window, and an in-flight institutional permit outranks it.
		if _, err := b.jobs.ExpireStrandedBoundAuthenticationEntryLeases(ctx, b.now()); err != nil {
			log.Printf("papio: expiring stranded bound authentication entry leases: %v", err)
		}
	}
	// Auth-return and session-evidence reoffers are deliberately bounded. Keep
	// walking that queue on ordinary browser ticks once capacity is available;
	// this is what drains a parked backlog without requiring another evidence
	// frame.
	for profile, sourceJobID := range b.reofferSourceJobID {
		if sourceJobID == "" || b.reofferRanThisSync[profile] {
			continue
		}
		if err := b.reofferInstitutionalSiblings(ctx, sourceJobID); err != nil {
			log.Printf("papio: browser reoffer poll unavailable: %v", err)
			continue
		}
		b.reofferRanThisSync[profile] = true
	}
	var awaiting []job.Row
	// err and out are the named results; poll's deferred cancel-announcement
	if b.listAwaitingHuman != nil {
		awaiting, err = b.listAwaitingHuman(ctx, 200)
	} else {
		awaiting, err = b.jobs.List(ctx, job.StateAwaitingHuman, 200)
	}
	if err != nil {
		b.materializationScheduleBlocked = true
		log.Printf("papio: browser offer poll unavailable: %v", err)
		return nil, nil
	}
	var handoffJobs []job.OpenHandoffJob
	if b.listOpenHandoffs != nil {
		handoffJobs, _, err = b.listOpenHandoffs(ctx, handoffPageLimit)
	} else {
		handoffJobs, _, err = b.jobs.ListOpenHandoffJobsPage(ctx, handoffPageLimit)
	}
	if err != nil {
		b.materializationScheduleBlocked = true
		log.Printf("papio: browser handoff poll unavailable: %v", err)
		return nil, nil
	}
	b.releaseRediscoveredOffers(awaiting, handoffJobs)
	b.materializationScheduleProcessed = true
	if b.captureStore != nil {
		activeLeases := make(map[string]struct{}, len(awaiting))
		for _, row := range awaiting {
			if strings.TrimSpace(row.ID) != "" {
				activeLeases[row.ID] = struct{}{}
			}
		}
		if pending, pendingErr := b.captureStore.PendingJobs(ctx); pendingErr == nil {
			awaitingIDs := make(map[string]struct{}, len(awaiting))
			for _, row := range awaiting {
				awaitingIDs[row.ID] = struct{}{}
			}
			for _, jobID := range pending {
				if _, ok := awaitingIDs[jobID]; ok {
					activeLeases[jobID] = struct{}{}
					continue
				}
				row, getErr := b.jobs.Get(ctx, jobID)
				if getErr != nil || row.State != job.StateAwaitingHuman {
					if releaseErr := b.captureStore.ReleaseJob(ctx, jobID); releaseErr != nil {
						log.Printf("papio: capture retention release for %s: %v", jobID, releaseErr)
					}
					continue
				}
				activeLeases[jobID] = struct{}{}
			}
		}
		// An interrupted provisional write leaves either an index entry
		// without its pin (retention would prune the live evidence) or a pin
		// without its index (orphan cleanup would drop it). Reconciling active
		// leases first re-indexes live pins and restores missing pins, so the
		// orphan scan below only collects pins for jobs that already left.
		// Index-first ordering makes new orphans rare, so this full tree scan
		// runs once per bridge rather than on every two-second poll; an error
		// retries on the next poll. The store holds its lock throughout each
		// scan, so no live capture can be mid-flight while leases are
		// reconciled or orphans collected.
		if !b.captureOrphanPinsReconciled {
			// The awaiting page above is capped, so an active job past the cap
			// with a pin-first crash (pin on disk, no index entry) would miss
			// reconciliation and lose its pin to the orphan scan below.
			// Complete the set from on-disk lease traces before reconciling.
			if candidates, candErr := b.captureStore.PendingLeaseCandidates(ctx); candErr != nil {
				log.Printf("papio: capture pending lease candidates: %v", candErr)
			} else {
				for _, jobID := range candidates {
					if _, ok := activeLeases[jobID]; ok {
						continue
					}
					row, getErr := b.jobs.Get(ctx, jobID)
					if getErr != nil || row.State != job.StateAwaitingHuman {
						continue
					}
					activeLeases[jobID] = struct{}{}
				}
				active := make([]string, 0, len(activeLeases))
				for jobID := range activeLeases {
					active = append(active, jobID)
				}
				if _, _, reconcileErr := b.captureStore.ReconcilePendingPins(ctx, active); reconcileErr != nil {
					log.Printf("papio: capture pending lease reconcile: %v", reconcileErr)
				} else if _, orphanErr := b.captureStore.ReleaseOrphanPendingPins(ctx); orphanErr != nil {
					log.Printf("papio: capture orphan pin release: %v", orphanErr)
				} else {
					b.captureOrphanPinsReconciled = true
				}
			}
		}
	}
	handoff := make(map[string]job.HumanAction, len(handoffJobs))
	present := map[string]bool{}
	for _, item := range handoffJobs {
		handoff[item.Row.ID] = item.Action
		present[item.Row.ID] = true
	}
	// Keep the one-turn marker only while the action can ask again. Use
	// the full page, before filtering jobs for the current browser.
	if holder := b.arbitration.holderSession(); holder != nil {
		for id := range holder.routedActions {
			if !present[id] && !b.focusPending[id] {
				delete(holder.routedActions, id)
			}
		}
	}
	settling := b.settlingJobs()
	for id := range b.heldOutcomes {
		settling[id] = true // its route has ended; the next one is not open yet
	}
	for id := range settling {
		delete(handoff, id)
	}
	// startAdoption releases b.mu; a concurrent claim/takeover in that window
	// must abort this poll — its offers would go to a demoted session and its
	// bookkeeping would pollute the new holder's maps.
	epoch := b.arbitration.generation()
	// One budget for every file this poll finds. It must stay ended once it has
	// ended, so it is a context and not a timer channel.
	wait, stopWaiting := context.WithTimeout(ctx, b.adoptionGrace)
	defer stopWaiting()
	// commit reads err, so neither may be shadowed here.
	for i := range awaiting {
		if b.pollAdopting {
			break // one slow file at a time; the sweeper takes the others
		}
		row := awaiting[i]
		if b.adoptions[row.ID] != nil {
			continue
		}
		// Directory-scan adoption: a file the user (or a steered Chrome
		// download) placed in the job's adoption directory is the strongest
		// job-scoped gesture available. Exactly one settled regular file
		// adopts; zero or several (or an in-progress .crdownload) waits —
		// ambiguity stays with the user, per the fail-closed rule.
		name, ok := b.scanAdoptionDir(ctx, row.ID)
		if !ok {
			continue
		}
		adopted := false
		b.pollAdopting = true
		settled := b.startAdoption(wait, row.ID, pendingBrowserDownload{Filename: name}, nil,
			func(ctx context.Context, _ int64, err error) {
				b.pollAdopting = false
				if b.arbitration.generation() != epoch || errors.Is(err, job.ErrMaterializationStale) {
					return
				}
				if err != nil {
					if evErr := b.recordAdoptionDeferred(ctx, row.ID, name, err); evErr != nil {
						log.Printf("papio: recording deferred browser adoption: %v", evErr)
					}
					return
				}
				adopted = true
				if latchErr := b.recordAdoptionConclusiveLatch(ctx, row.ID); latchErr != nil {
					log.Printf("papio: recording adoption safety latch: %v", latchErr)
				}
				delete(b.offered, row.ID)
				delete(b.queuedOffers, row.ID)
				delete(b.reofferPending, row.ID)
			})
		if b.arbitration.generation() != epoch {
			return out, nil
		}
		settling[row.ID] = !settled
		if !settled || adopted {
			delete(handoff, row.ID) // validating, or it has left awaiting_human
		}
	}

	// The ordinary job list is bounded for directory scans. Open handoff
	// actions are joined to their awaiting jobs in one query, so offer pacing
	// can drain backlogs larger than that page without one Get per action.
	rows := make(map[string]job.Row, len(handoffJobs))
	candidateIDs := make([]string, 0, len(handoffJobs))
	seen := make(map[string]bool, len(handoffJobs))
	addCandidate := func(row job.Row) {
		if row.State != job.StateAwaitingHuman {
			return
		}
		if _, ok := handoff[row.ID]; !ok || seen[row.ID] {
			return
		}
		seen[row.ID] = true
		rows[row.ID] = row
		candidateIDs = append(candidateIDs, row.ID)
	}
	for i := range awaiting {
		addCandidate(awaiting[i])
	}
	for _, item := range handoffJobs {
		addCandidate(item.Row)
	}
	// A route no offer can carry leaves this poll before anything is admitted
	// for it: a slot, its institution's sign-in, or the reoffer hold.
	withheld := map[string]bool{}
	for _, id := range candidateIDs {
		if err := b.routeDisconnectedResolver(ctx, rows[id], handoff[id]); err != nil {
			return nil, err
		}
		if !b.holderRoutes(rows[id], b.focusPending[id]) || b.withholdUnframeableOffer(ctx, rows[id], handoff[id]) {
			withheld[id] = true
			delete(handoff, id)
			delete(rows, id)
			delete(seen, id)
		}
	}
	candidateIDs = slices.DeleteFunc(candidateIDs, func(id string) bool { return withheld[id] })
	scheduled = slices.DeleteFunc(slices.Clone(scheduled), func(candidate job.BrowserCandidateDescriptor) bool {
		return withheld[candidate.JobID]
	})
	for id := range b.reofferPending {
		if !seen[id] {
			delete(b.reofferPending, id)
		}
	}
	sort.SliceStable(candidateIDs, func(i, j int) bool {
		priority := func(id string) int {
			switch {
			case b.focusPending[id]:
				return 0
			case b.reofferPending[id]:
				return 1
			default:
				return 2
			}
		}
		iPriority := priority(candidateIDs[i])
		jPriority := priority(candidateIDs[j])
		if iPriority != jPriority {
			return iPriority < jPriority
		}
		if rows[candidateIDs[i]].CreatedAt != rows[candidateIDs[j]].CreatedAt {
			return rows[candidateIDs[i]].CreatedAt < rows[candidateIDs[j]].CreatedAt
		}
		return candidateIDs[i] < candidateIDs[j]
	})
	inFlight := outstandingOffers(b.offered, b.materializationOffered, b.queuedOffers, b.permissionOffers, handoff, rows, b.pendingDownloads)
	outstanding := len(inFlight)
	slots := maxOutstandingOffers - outstanding
	if slots < 0 {
		slots = 0
	}
	// A paper whose own terms step is open waits for the operator on the tab
	// it parked (parkProviderBindingForHuman). Offering it again only rebuilds
	// a surface that lands on the same terms page and takes the institution
	// back from its siblings. Only an explicit Open drives it; resolving the
	// terms action releases it. A read failure withholds nothing.
	termsPending, termsErr := b.termsPendingJobs(ctx, candidateIDs)
	if termsErr != nil {
		log.Printf("papio: reading open terms actions for browser offers: %v", termsErr)
	}
	// A sign-in surface the OPERATOR closed is an answer, not a fault: the
	// action stays open and only an explicit open mints the next surface.
	// Re-offering it on a clock put a tab back in front of someone who had just
	// dismissed it (measured 2026-10-14, two minutes after the tab vanished).
	operatorClosed, closedErr := b.operatorClosedSignIns(ctx, candidateIDs, handoff, inFlight)
	if closedErr != nil {
		log.Printf("papio: reading operator-closed sign-in surfaces for browser offers: %v", closedErr)
	}
	// Slice 4 (dev/adr/0028-surface-lifecycle-ownership.md): claim-paced automatic
	// candidate offers ride the same maxOutstandingOffers transport budget
	// as legacy/direct-route offers, so their admission is computed and
	// reserved before the legacy loop below spends the remainder. Their
	// share is capped at half of maxOutstandingOffers (never all of it, and
	// never zero when automatic work exists) so a mixed poll — automatic
	// claim-paced candidates alongside legacy/direct-route offers — always
	// leaves the legacy loop room instead of a same-poll flood of distinct
	// automatic claims spending the whole transport budget.
	// A new explicit candidate must reach the holder before a session-live
	// reoffer can consume its only drive slot. Defer reoffers for this poll;
	// the next poll may release them after the candidate offer is delivered.
	deferReoffers := false
	if b.institutionalMaterializationAvailable() {
		for _, candidate := range scheduled {
			if !b.focusPending[candidate.JobID] || candidate.Status != "eligible" {
				continue
			}
			if _, sent := b.materializationOffered[candidate.JobID]; sent {
				continue
			}
			if action, ok := handoff[candidate.JobID]; ok &&
				(!handoffNeedsSignIn(action) || !b.institutionSignInHeldElsewhere(ctx, candidate)) {
				deferReoffers = true
				break
			}
		}
	}
	// While acquisition is paused papio offers nothing by itself. An explicit
	// open is still served, and the frames of papers the browser already
	// drives are unaffected.
	paused := b.pause.Paused(ctx)
	automaticAdmitted := map[string]bool{}
	automaticParked := map[string]bool{}
	automaticModes := make(map[string]string, len(scheduled))
	if b.claimBoundAutomaticMaterializationEnabled() {
		automaticCap := maxOutstandingOffers / 2
		if automaticCap < 1 {
			automaticCap = 1
		}
		if automaticCap > slots {
			automaticCap = slots
		}
		if paused {
			// Offers already in flight still refresh or expire.
			automaticCap = 0
		}
		automaticCandidates := make([]job.BrowserCandidateDescriptor, 0, len(scheduled))
		for _, candidate := range scheduled {
			id := candidate.JobID
			if !b.focusPending[id] {
				if termsPending[id] || operatorClosed[id] || (deferReoffers && b.reofferPending[id]) {
					continue
				}
				// Never reserve a sign-in for an offer the safety latch
				// forbids. A wrong-work paper used to win every free entry
				// here and only then discover it could not go on the wire.
				// Keep maintenance running even with no transport budget.
				if !b.offered[id] && (inFlight[id] || automaticCap > 0) {
					row, ok := rows[id]
					if !ok || hasSettledDownload(b.pendingDownloads, id) {
						continue
					}
					mode, offerable := b.offerableAccessMode(row)
					if !offerable {
						continue
					}
					latched, err := b.browserOfferLatched(ctx, row, handoff[id])
					if err != nil {
						log.Printf("papio: reading automatic browser safety latch for %s: %v", id, err)
						continue
					}
					if latched {
						if candidate.Status == "eligible" {
							delete(b.materializationOffered, id)
						}
						continue
					}
					automaticModes[id] = mode
				}
			}
			automaticCandidates = append(automaticCandidates, candidate)
		}
		automaticAdmitted, automaticParked = b.admitAutomaticMaterializationCandidates(ctx, automaticCandidates, handoff, inFlight, automaticCap)
		for id := range automaticAdmitted {
			// A re-offer of a candidate already in flight was counted above.
			if !inFlight[id] {
				slots--
			}
		}
		if slots < 0 {
			slots = 0
		}
	}
	held := 0
	heldIDs := make(map[string]bool)
jobLoop:
	for _, id := range candidateIDs {
		if (deferReoffers && b.reofferPending[id] || termsPending[id] || operatorClosed[id]) && !b.focusPending[id] {
			continue
		}
		if hasSettledDownload(b.pendingDownloads, id) {
			continue
		}
		if b.offered[id] {
			if !b.reofferPending[id] || !b.queuedOffers[id] || inFlight[id] {
				delete(b.reofferPending, id)
				continue
			}
		}
		if paused && !b.focusPending[id] {
			continue
		}
		row := rows[id]
		if automaticAdmitted[id] {
			// Serviced by the claim-paced materialization path below; a
			// capable holder must never fall back to a URL-bearing legacy
			// offer for it.
			continue
		}
		if automaticParked[id] {
			// The claim-paced gate parked this one because its institution's
			// sign-in slot belongs to another job. Offering it here anyway is
			// what produced a scaffold tab built and torn down 2.7 times a
			// second while a sibling held the slot.
			continue
		}
		if b.materializationTracked[id] && !b.focusPending[id] && b.institutionalMaterializationAvailable() {
			// A capable holder must never fall back to the URL-bearing legacy
			// offer after an explicit candidate has been observed. Claim expiry
			// only makes the durable candidate eligible again; a fresh explicit
			// focus/redrive is still required to surface it.
			continue
		}
		if b.focusPending[id] && b.institutionalMaterializationAvailable() {
			continue
		}
		overridden := b.focusPending[id] || b.reofferPending[id]
		quiescedByEvidence := false
		action := handoff[id]
		// The main auto-offer gate. focusPending is an explicit
		// `papio actions open`; reofferPending has already been through the
		// SAME evidence check in reofferInstitutionalSiblings, so both are
		// honoured here. A plain session-live tick is not.
		//
		// Age alone is not enough — see handoffQuiescedByEvidence.
		if !overridden {
			quiesced, _, err := b.handoffQuiescedByEvidence(ctx, id, action)
			if err != nil {
				log.Printf("papio: reading handoff history for %s: %v", id, err)
				continue
			}
			quiescedByEvidence = quiesced
		}
		if (action.Quiesced(b.now()) || quiescedByEvidence) && !overridden {
			continue
		}
		accessMode, offerable := b.offerableAccessMode(row)
		if !offerable {
			delete(b.reofferPending, id)
			continue
		}
		latched, latchErr := b.browserOfferLatched(ctx, row, action)
		if latchErr != nil {
			log.Printf("papio: reading browser safety latches for %s: %v", id, latchErr)
			delete(b.reofferPending, id)
			continue
		}
		if latched {
			delete(b.reofferPending, id)
			continue
		}
		if b.providerDriveEpochAvailable() {
			events, epochErr := b.jobs.Events(ctx, id)
			if epochErr != nil {
				log.Printf("papio: reading provider drive epoch history for %s: %v", id, epochErr)
				continue
			}
			if providerDriveEpochSuppressed(events, actionSafetyDomain(b.cfg, row, action)) {
				continue
			}
		}
		if slots <= 0 {
			held++
			heldIDs[id] = true
			continue
		}
		directAction := !job.IsPublisherHandoff(action)
		if _, ok := app.OABrowserHandoffURL(action.Detail); ok {
			directAction = false
		}
		if _, ok := app.DocumentDeliveryRetrievalHandoffURL(action.Detail); ok {
			directAction = false
		}
		if directAction && b.directRouteEligible(row, accessMode) {
			candidates, candidateErr := b.directRouteCandidates(ctx, row)
			if candidateErr != nil {
				log.Printf("papio: reading direct-route identifiers for %s: %v", id, candidateErr)
			} else if len(candidates) != 0 {
				events, eventErr := b.jobs.Events(ctx, id)
				if eventErr != nil {
					log.Printf("papio: reading direct-route history for %s: %v", id, eventErr)
				} else {
					ordinal, inFlight, pendingAttempt := directRouteProgress(events, candidates)
					if inFlight || directRouteSucceeded(events) {
						continue
					}
					for ordinal < len(candidates) {
						candidate := candidates[ordinal]
						if !validateDirectRouteEnvelope(candidate) {
							break
						}
						candidateDomain := routeSafetyDomain(candidate.RouteRevision)
						latched, latchErr := b.browserOfferLatched(ctx, row, action,
							candidateDomain, resolverHost(candidate.URL))
						if latchErr != nil {
							log.Printf("papio: reading direct-route safety latches for %s: %v", id, latchErr)
							break
						}
						if latched {
							ordinal++
							continue
						}
						if !b.providerDirectGetAvailable() || !b.effectPermitAvailable() {
							// A direct route is an explicit effect path. Do not
							// fall through to a URL-bearing alternative offer.
							continue jobLoop
						}
						attemptKey := directRouteAttemptKey(id, ordinal, candidate.RouteRevision)
						attemptID := pendingAttempt
						if attemptID == "" && b.directRouteAttempts != nil {
							attemptID = b.directRouteAttempts[attemptKey]
						}
						if attemptID == "" {
							attemptID = newMsgID()
						}
						attemptRevision, attemptErr := b.jobs.MaterializationAttemptRevision(ctx, id)
						if attemptErr != nil || attemptRevision < 1 {
							continue jobLoop
						}
						identity := job.EffectPermitIdentity{
							JobID: id, Kind: job.EffectKindDirectGet,
							DriveAttemptID: attemptID, Ordinal: int64(ordinal),
							Strategy: "direct_get", Revision: candidate.RouteRevision,
						}
						permit, permitOutcome, permitErr := b.jobs.AcquireEffectPermit(ctx, job.EffectPermitAcquireInput{
							Identity:                identity,
							JobAttemptRevision:      attemptRevision,
							BrowserHolderGeneration: int64(b.arbitration.generation()),
							SafetyDomainID:          candidateDomain,
							LeaseUntil:              b.now().UTC().Add(b.actionExpiry()),
							Authorization: job.EffectPermitEvent{Kind: "browser.direct_route", Detail: map[string]any{
								"route_revision":   candidate.RouteRevision,
								"safety_domain":    candidateDomain,
								"ordinal":          ordinal,
								"drive_attempt_id": attemptID,
								"phase":            "offered",
							}},
						})
						exactReplay := permit != nil && permit.Status == job.EffectPermitHeld &&
							permit.JobAttemptRevision == attemptRevision &&
							permit.BrowserHolderGeneration == int64(b.arbitration.generation()) &&
							permit.SafetyDomainID == candidateDomain
						if permitErr != nil || (permitOutcome != job.EffectPermitAcquired &&
							(permitOutcome != job.EffectPermitDuplicate || !exactReplay)) {
							if !errors.Is(permitErr, job.ErrEffectPermitBusy) &&
								permitOutcome != job.EffectPermitBusyOutcome {
								delete(b.directRouteAttempts, attemptKey)
							}
							continue jobLoop
						}
						frame, frameErr := b.frame(protocol.MsgProviderDirectGetRequest, id,
							protocol.ProviderDirectGetRequestPayload{
								DriveAttemptID:     attemptID,
								Ordinal:            int64(ordinal),
								RouteRevision:      candidate.RouteRevision,
								ExpectedIdentifier: candidate.Identifier,
								URL:                candidate.URL,
								AllowedOrigin:      candidate.AllowedOrigin,
								PathFamily:         candidate.PathFamily,
								TermsPolicy:        candidate.TermsPolicy,
							})
						if frameErr != nil {
							return nil, frameErr
						}
						delete(b.directRouteAttempts, attemptKey)
						out = append(out, frame)
						b.noteBrowserOffer(action, protocol.MsgProviderDirectGetRequest)
						b.offered[id] = true
						delete(b.queuedOffers, id)
						delete(b.permissionOffers, id)
						delete(b.reofferPending, id)
						slots--
						continue jobLoop
					}
				}
			}
		}
		offer, err := b.offerHandoff(ctx, row, &action, accessMode, false)
		if errors.Is(err, job.ErrConflict) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := b.jobs.S.AppendEvent(ctx, row.ID, "browser.handoff_offered",
			map[string]any{
				"requires_auth": handoffNeedsSignIn(action),
				"safety_domain": actionSafetyDomain(b.cfg, row, action),
			}); err != nil {
			log.Printf("papio: recording browser.handoff_offered for %s: %v", row.ID, err)
			continue
		}
		out = append(out, offer)
		b.noteBrowserOffer(action, protocol.MsgJobOffer)
		b.offered[row.ID] = true
		delete(b.queuedOffers, row.ID)
		delete(b.reofferPending, row.ID)
		slots--
	}
	// Announce cancellation for legacy handoff offers, materialization-only
	// candidate offers, and terminal jobs which still own a durable live claim.
	// The first two are worker-memory indexes; the third repairs their loss
	// across a daemon restart, when the extension can still hold both its local
	// job state and the tab but no in-memory map names either.
	cancelIDs := make(map[string]bool, len(b.offered)+len(b.materializationOffered)+len(b.materializationTracked))
	for id := range b.offered {
		cancelIDs[id] = true
	}
	for id := range b.materializationOffered {
		cancelIDs[id] = true
	}
	for id := range b.materializationTracked {
		cancelIDs[id] = true
	}
	// Terminal jobs whose cancel the browser has ALREADY been told about, read
	// before this poll records its own announcements, so a job appears here one
	// poll after it was told — never in the same poll that emits its frame.
	var terminalCancelled []string
	if terminalIDs, terminalErr := b.jobs.TerminalMaterializationJobIDs(ctx); terminalErr != nil {
		log.Printf("papio: reading terminal materialization jobs for browser cancellation: %v", terminalErr)
	} else {
		for _, id := range terminalIDs {
			if b.cancelAnnounced[id] {
				terminalCancelled = append(terminalCancelled, id)
			}
			cancelIDs[id] = true
		}
	}
	owed := b.answersOwed()
	for id := range cancelIDs {
		row, err := b.jobs.Get(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			delete(b.offered, id)
			delete(b.queuedOffers, id)
			b.clearMaterializationTracking(id)
			continue
		}
		if err != nil {
			log.Printf("papio: checking cancelled browser job %s: %v", id, err)
			continue
		}
		if row.State != job.StateCancelled && (owed[id] || b.adoptions[id] != nil && !job.Terminal(row.State)) {
			// The browser drops its download on a cancel, and the result of
			// that download has yet to reach it. A later poll cancels.
			continue
		}
		trackedMaterialization := b.materializationTracked[id] ||
			b.materializationOffered[id].CandidateID != ""
		actionPresent := present[id]
		if trackedMaterialization && row.State == job.StateAwaitingHuman && !actionPresent {
			// present is only the bounded poll page; a tracked job may be
			// beyond that page. Confirm its action directly before treating
			// omission as closure.
			action, actionErr := b.openHandoffForJob(ctx, id)
			switch {
			case actionErr == nil && action != nil:
				actionPresent = true
			case actionErr != nil && !errors.Is(actionErr, sql.ErrNoRows):
				log.Printf("papio: checking tracked materialization action %s: %v", id, actionErr)
				continue
			}
		}
		if (trackedMaterialization || job.Terminal(row.State)) && (row.State != job.StateAwaitingHuman || !actionPresent) {
			if !b.cancelSent[id] && !announced[id] {
				frame, frameErr := b.frame(protocol.MsgCancel, id, protocol.EmptyPayload{})
				if frameErr != nil {
					return nil, frameErr
				}
				out = append(out, frame)
				announced[id] = true
			}
			delete(b.permissionOffers, id)
			b.clearMaterializationTracking(id)
			continue
		}
		if row.State != job.StateCancelled {
			if row.State != job.StateAwaitingHuman {
				b.clearMaterializationTracking(id)
			}
			continue
		}
		if !b.cancelSent[id] && !announced[id] {
			frame, frameErr := b.frame(protocol.MsgCancel, id, protocol.EmptyPayload{})
			if frameErr != nil {
				return nil, frameErr
			}
			out = append(out, frame)
			announced[id] = true
		}
		b.clearMaterializationTracking(id)
	}
	// The row itself, last. Both reconcile paths decline to touch a claim
	// carrying any effect permit, which for a terminal job protects nothing and
	// makes the row immortal: eleven claims on cancelled jobs, tab ids days
	// dead, sat `navigated` on the operator's machine while this very loop
	// re-sent their cancel on every daemon restart. Retiring only what was
	// already told keeps the frame above as the browser's notice, and keeps this
	// best-effort like the reconcile passes: a failure must never block polling.
	// Reap dead candidate rows so the scheduler's scans stop stepping over them.
	// It runs BEFORE the claim retirement below: a retired (abandoned) claim row
	// stays observable for one poll, and the next poll's reap removes it with its
	// candidate. Best-effort and batch-limited, like the pass below.
	if _, err := b.jobs.ReapTerminalCandidates(ctx, job.DefaultCandidateReapBatch); err != nil {
		log.Printf("papio: reaping terminal browser candidates: %v", err)
	}
	if len(terminalCancelled) > 0 {
		if _, err := b.jobs.AbandonTerminalMaterializations(ctx, b.now(), terminalCancelled); err != nil {
			log.Printf("papio: abandoning terminal materialization claims: %v", err)
		}
	}
	if b.arbitration.generation() != epoch {
		return out, nil
	}
	scheduledByJob := make(map[string]job.BrowserCandidateDescriptor, len(scheduled))
	scheduledRawByJob := make(map[string]job.BrowserCandidateDescriptor, len(scheduled))
	scheduledDomainOwner := make(map[string]string, len(scheduled))
	for _, descriptor := range scheduled {
		if descriptor.JobID == "" {
			continue
		}
		scheduledRawByJob[descriptor.JobID] = descriptor
		domain := descriptor.SafetyDomainID
		if domain == "" {
			domain = descriptor.InstitutionProfileID + "\x00" + descriptor.PreRouteSafetyKey
		}
		if b.focusPending[descriptor.JobID] || automaticAdmitted[descriptor.JobID] {
			if _, exists := scheduledDomainOwner[domain]; !exists {
				scheduledDomainOwner[domain] = descriptor.JobID
				scheduledByJob[descriptor.JobID] = descriptor
			}
		}
	}
	if b.arbitration.holderSession() != nil && b.arbitration.holderSession().ID != legacySessionID && compareVersion(b.arbitration.holderSession().ExtensionVersion, HandoffFocusMinExtensionVersion) >= 0 {
		ids := make([]string, 0, len(b.focusPending))
		ordered := make(map[string]bool, len(b.focusPending))
		for _, descriptor := range scheduled {
			_, hasHandoff := handoff[descriptor.JobID]
			if descriptor.JobID != "" && b.focusPending[descriptor.JobID] && hasHandoff {
				ids = append(ids, descriptor.JobID)
				ordered[descriptor.JobID] = true
			}
		}
		var rest []string
		for id := range b.focusPending {
			if !ordered[id] {
				rest = append(rest, id)
			}
		}
		ids = append(ids, rest...)
		sort.SliceStable(ids, func(i, j int) bool {
			left, right := rows[ids[i]], rows[ids[j]]
			if left.CreatedAt != right.CreatedAt {
				return left.CreatedAt < right.CreatedAt
			}
			return ids[i] < ids[j]
		})
		focused := 0
		for _, id := range ids {
			if settling[id] {
				continue // the open is kept for the poll after it settles
			}
			if _, ok := handoff[id]; !ok {
				action, actionErr := b.openHandoffForJob(ctx, id)
				switch {
				case errors.Is(actionErr, sql.ErrNoRows):
					delete(b.focusPending, id)
					continue
				case actionErr != nil:
					log.Printf("papio: checking focused browser action %s: %v", id, actionErr)
					continue
				case action == nil:
					delete(b.focusPending, id)
					continue
				default:
					handoff[id] = *action
				}
			}
			row, getErr := b.jobs.Get(ctx, id)
			switch {
			case errors.Is(getErr, sql.ErrNoRows):
				delete(b.focusPending, id)
				continue
			case getErr != nil:
				log.Printf("papio: checking focused browser job %s: %v", id, getErr)
				continue
			case row.State != job.StateAwaitingHuman:
				delete(b.focusPending, id)
				continue
			}
			if hasSettledDownload(b.pendingDownloads, id) {
				delete(b.focusPending, id)
				continue
			}
			// A focused job can lie beyond the handoff page screened above.
			if !b.holderRoutes(*row, true) || b.withholdUnframeableOffer(ctx, *row, handoff[id]) {
				continue
			}
			accessMode, offerable := b.offerableAccessMode(*row)
			if !offerable {
				delete(b.focusPending, id)
				continue
			}
			latched, latchErr := b.offerLatched(ctx, *row, handoff[id], false)
			if latchErr != nil {
				log.Printf("papio: reading focused browser safety latch for %s: %v", id, latchErr)
				continue
			}
			if latched {
				delete(b.focusPending, id)
				continue
			}
			// Signed control withholds automatic authority, not the operator's
			// own open: a suspended job still gets the URL-bearing offer, as an
			// assisted one, and never a materialization candidate.
			controlReason, controlErr := b.actionControlSuppression(ctx, *row, handoff[id])
			if controlErr != nil {
				log.Printf("papio: reading signed control for focused job %s: %v", id, controlErr)
				continue
			}
			// Only institutional handoffs have materialization candidates. A manual
			// download needs the URL-bearing offer and focus below, even when
			// the holder supports materialization.
			if handoff[id].Kind == handoffActionKind && b.institutionalMaterializationAvailable() && controlReason == "" {
				frame, err := b.serviceMaterializationCandidate(ctx, id, row, handoff[id], accessMode, scheduledByJob, scheduledRawByJob)
				if err != nil {
					return nil, err
				}
				if frame != nil {
					out = append(out, frame)
				}
				// The focus frame is the operator's "asked for by name", and it
				// goes AFTER the candidate offer. For a claim that has already
				// navigated its surface the offer is only a lease refresh (the
				// extension reads a same-candidate offer as one), and the focus
				// raises the tab the claim drove and settles the request:
				// measured live 2026-09-24, two `papio actions open` for
				// job_cb931061ba recorded handoff.opened while its claim sat on
				// tab 9105, and no tab moved. For a candidate with no surface the
				// focus is what lets the offer build one: since the
				// presence-aware sign-in lifecycle the extension holds a bare
				// offer for a sign-in the operator closed, or while the operator
				// is away, and only the focus frame lifts that hold. Measured
				// live 2026-10-15, two `papio actions open` for job_bf6324ab
				// recorded handoff.opened against an abandoned claim and built
				// nothing, because the focus was withheld "until a surface is
				// bound". That frame goes once per request (focusSent) while the
				// request itself stays owed until the claim binds, so the
				// candidate keeps the explicit path's re-offer. A candidate the
				// scheduler did not hand us this poll (nil frame, no surface)
				// sends nothing and keeps the request owed.
				surfaced, parked, surfaceErr := b.materializationSurfaceBound(ctx, id)
				if surfaceErr != nil {
					log.Printf("papio: reading the focused materialization surface for %s: %v", id, surfaceErr)
				}
				if parked {
					// Nothing binds for this offer: it must not keep a slot.
					delete(b.materializationOffered, id)
				}
				sendFocus := surfaced || (frame != nil && !b.focusSent[id])
				if sendFocus {
					focusFrame, frameErr := b.frame(protocol.MsgHandoffFocus, id, protocol.EmptyPayload{})
					if frameErr != nil {
						return nil, frameErr
					}
					out = append(out, focusFrame)
					if surfaced {
						delete(b.focusPending, id)
						delete(b.focusSent, id)
					} else {
						b.focusSent[id] = true
					}
					focused++
					if focused >= maxFocusFramesPerPoll {
						break
					}
				}
				continue
			}
			if !b.offered[id] && b.providerDriveEpochAvailable() && controlReason == "" {
				events, epochErr := b.jobs.Events(ctx, id)
				if epochErr != nil {
					log.Printf("papio: reading focused provider epoch for %s: %v", id, epochErr)
					continue
				}
				if providerDriveEpochSuppressed(events, actionSafetyDomain(b.cfg, *row, handoff[id])) {
					continue
				}
			}
			if !b.offered[id] {
				if slots <= 0 {
					if !heldIDs[id] {
						held++
						heldIDs[id] = true
					}
					continue
				}
				action := handoff[id]
				offer, offerErr := b.offerHandoff(ctx, *row, &action, accessMode, true)
				if errors.Is(offerErr, job.ErrConflict) {
					continue
				}
				if offerErr != nil {
					return nil, offerErr
				}
				if err := b.jobs.S.AppendEvent(ctx, id, "browser.handoff_offered",
					map[string]any{
						"requires_auth": handoffNeedsSignIn(action),
						"safety_domain": actionSafetyDomain(b.cfg, *row, action),
					}); err != nil {
					log.Printf("papio: recording focused handoff offer for %s: %v", id, err)
					continue
				}
				out = append(out, offer)
				b.noteBrowserOffer(action, protocol.MsgJobOffer)
				b.offered[id] = true
				delete(b.reofferPending, id)
				slots--
			}
			frame, frameErr := b.frame(protocol.MsgHandoffFocus, id, protocol.EmptyPayload{})
			if frameErr != nil {
				return nil, frameErr
			}
			out = append(out, frame)
			delete(b.focusPending, id)
			focused++
			if focused >= maxFocusFramesPerPoll {
				break
			}
		}
	}
	if len(automaticAdmitted) > 0 {
		// Slice 4: service claim-paced automatic candidates in a
		// deterministic order, sharing serviceMaterializationCandidate with
		// the explicit-focus loop above. No MsgHandoffFocus/legacy URL
		// fallback applies here: a capable holder never falls back to a
		// URL-bearing offer, and nothing here was an operator gesture.
		autoIDs := make([]string, 0, len(automaticAdmitted))
		for id := range automaticAdmitted {
			autoIDs = append(autoIDs, id)
		}
		sort.Strings(autoIDs)
		for _, id := range autoIDs {
			row := rows[id]
			frame, err := b.serviceMaterializationCandidate(ctx, id, &row, handoff[id], automaticModes[id], scheduledByJob, scheduledRawByJob)
			if err != nil {
				return nil, err
			}
			if frame != nil {
				out = append(out, frame)
			}
		}
	}
	if held == 0 {
	} else if held != b.lastPacedHeld {
		if err := b.jobs.S.AppendEvent(ctx, "", "browser.offers_paced", map[string]any{"held": held}); err != nil {

			log.Printf("papio: recording offer pacing: %v", err)
		} else {
			b.lastPacedHeld = held
		}
	}
	if b.arbitration.holderSession() != nil {
		if pending := b.pendingCaptures[b.arbitration.holderSession().ID]; pending != nil && !pending.delivered {
			frame, err := b.frame(protocol.MsgPageCaptureRequest, "", pending.payload)
			if err != nil {
				return nil, err
			}
			out = append(out, frame)
			pending.delivered = true
		}
	}
	var stagedGrabIDs []string
	if b.grabs != nil {
		pending, err := b.grabs.PendingNotifications(ctx, 10)
		if err != nil {
			log.Printf("papio: reading pending PDF grab notifications: %v", err)
			return out, nil
		}
		for _, g := range pending {
			frame, err := b.frame(protocol.MsgPdfGrabResult, "", protocol.PdfGrabResultPayload{
				GrabID: g.ID, Outcome: g.Outcome, Detail: g.Detail,
			})
			if err != nil {
				return nil, err
			}
			out = append(out, frame)
			stagedGrabIDs = append(stagedGrabIDs, g.ID)
		}
		// The durable notified_at mark is applied after the whole poll reply is
		// built (see below), never while staging it: a later frame-construction
		// failure discards this reply in Sync, and marking here would consume a
		// notification the extension never observed. A crash after the mark but
		// before delivery is recovered through the extension's terminal-status
		// reconciliation, and a repeated push is duplicate-safe because the
		// extension clears its correlation on first delivery.
	}
	if b.effectPermitAvailable() && b.jobs != nil {
		if permit, _ := b.jobs.LiveEffectPermit(ctx); permit != nil && !b.effectPermitWorkerLive(permit) {
			payload := protocol.EffectPermitReconcileRequestPayload{
				RequestID:  newMsgID(),
				PermitID:   permit.ID,
				EffectKind: string(permit.Kind),
			}
			switch permit.Kind {
			case job.EffectKindGenericDrive, job.EffectKindDirectGet:
				if permit.Ordinal != nil {
					payload.DriveAttemptID = permit.DriveAttemptID
					payload.Ordinal = permit.Ordinal
					payload.Strategy = permit.Strategy
					payload.Revision = permit.Revision
				}
			case job.EffectKindPDFGrab:
				payload.GrabID = permit.GrabID
			case job.EffectKindTerms:
				payload.TermsOccurrenceID = permit.TermsOccurrenceID
			case job.EffectKindInstitutional:
				payload.ClaimID = permit.ClaimID
				payload.BindingID = permit.BindingID
				payload.EffectOrdinal = permit.EffectOrdinal
				payload.InstitutionalRequestID = permit.InstitutionalRequestID
			}
			// Only emit when kind-specific identity is complete; otherwise
			// self-validation would fail and the whole poll would abort.
			complete := false
			switch permit.Kind {
			case job.EffectKindGenericDrive, job.EffectKindDirectGet:
				complete = payload.DriveAttemptID != "" && payload.Ordinal != nil && payload.Strategy != "" && payload.Revision != ""
			case job.EffectKindPDFGrab:
				complete = payload.GrabID != ""
			case job.EffectKindTerms:
				complete = payload.TermsOccurrenceID != ""
			case job.EffectKindInstitutional:
				complete = payload.ClaimID != "" && payload.BindingID != "" && payload.EffectOrdinal != nil && payload.InstitutionalRequestID != ""
			}
			if complete {
				// A poll can overtake the browser's reply. Reuse the pending
				// request until it is answered instead of invalidating that
				// reply on every intervening sync. There is one live permit;
				// holder replacement clears this map before soliciting again.
				for requestID, pending := range b.effectPermitReconciles {
					if pending.permitID == permit.ID && pending.jobID == permit.JobID {
						payload.RequestID = requestID
					} else {
						delete(b.effectPermitReconciles, requestID)
					}
				}
				if frame, err := b.frame(protocol.MsgEffectPermitReconcileRequest, permit.JobID, payload); err == nil {
					b.effectPermitReconciles[payload.RequestID] = pendingEffectPermitReconcile{
						permitID: permit.ID,
						jobID:    permit.JobID,
					}
					out = append(out, frame)
				} else {
					return nil, err
				}
			}
		}
	}
	for _, id := range stagedGrabIDs {
		if err := b.grabs.MarkNotified(ctx, id); err != nil {
			log.Printf("papio: marking PDF grab notification %s: %v", id, err)
		}
	}
	return out, nil
}

// materializationSurfaceBound reports whether jobID's current attempt holds a
// claim, under the current holder generation, whose browser tab an explicit
// Open can raise: a live claim that has navigated, or a parked one, which waits
// for the operator on that tab. An explicit Open raises such a surface with a
// focus frame even in a poll that refreshed no candidate offer. The caller
// holds b.mu.
func (b *Bridge) materializationSurfaceBound(ctx context.Context, jobID string) (bound, parked bool, err error) {
	attempt, err := b.jobs.MaterializationAttemptRevision(ctx, jobID)
	if err != nil {
		return false, false, err
	}
	claim, _, err := b.jobs.LiveMaterializationClaimForJob(ctx, jobID, attempt, b.arbitration.generation())
	if err != nil {
		return false, false, err
	}
	if claim != nil {
		return claim.Phase == "navigated" && claim.TabID > 0, false, nil
	}
	parked, err = b.jobs.ParkedMaterializationSurface(ctx, jobID, attempt, b.arbitration.generation())
	return parked, parked, err
}

// serviceMaterializationCandidate resolves, refreshes, or clears one
// MsgInstitutionalCandidateOffer for id against the current scheduler
// snapshot. It is shared by poll's explicit-focus loop and Slice 4's
// automatic admission loop (dev/adr/0028-surface-lifecycle-ownership.md Slice 4):
// both loops fully own materialization for the ids they hand it, so a nil
// frame with a nil error means id is still pending (or its tracking was
// just cleared) and the caller must never fall back to a legacy URL offer
// for it. The caller holds b.mu.
func (b *Bridge) serviceMaterializationCandidate(
	ctx context.Context, id string, row *job.Row, action job.HumanAction, accessMode string,
	scheduledByJob, scheduledRawByJob map[string]job.BrowserCandidateDescriptor,
) (json.RawMessage, error) {
	candidate, candidateOK := scheduledByJob[id]
	if !candidateOK {
		if _, domainBlocked := scheduledRawByJob[id]; domainBlocked {
			return nil, nil
		}
		attempt, attemptErr := b.jobs.MaterializationAttemptRevision(ctx, id)
		if attemptErr != nil {
			log.Printf("papio: reading materialization attempt for %s: %v", id, attemptErr)
			return nil, nil
		}
		durable, candidateErr := b.jobs.CurrentBrowserCandidateForJob(ctx, id, attempt)
		if candidateErr != nil {
			log.Printf("papio: reading materialization candidate for %s: %v", id, candidateErr)
			return nil, nil
		}
		if durable == nil {
			b.clearMaterializationTracking(id)
			delete(b.focusPending, id)
			return nil, nil
		}
		switch durable.Status {
		case "claimed", "materializing":
			candidate = job.BrowserCandidateDescriptor{
				CandidateID: durable.ID, JobID: durable.JobID,
				JobAttemptRevision:         durable.JobAttemptRevision,
				InstitutionProfileID:       durable.InstitutionProfileID,
				InstitutionProfileRevision: durable.InstitutionProfileRevision,
				RouteRevision:              durable.RouteRevision, RouteClass: durable.RouteClass,
				IdentifierStrategy: durable.IdentifierStrategy,
				PreRouteSafetyKey:  durable.PreRouteSafetyKey,
				SafetyDomainID:     durable.SafetyDomainID,
				AdapterRevision:    durable.AdapterRevision,
				EffectContractID:   durable.EffectContractID,
				Status:             durable.Status, CreatedAt: durable.CreatedAt,
			}
			candidateOK = candidate.CandidateID != ""
		case "eligible":
			// An eligible row the scheduler did not hand us is not ours to offer,
			// and in-memory tracking is the proof it did. This holds for an
			// explicitly focused job too: the scheduler is the authority that
			// admits at most one candidate per safety domain, so offering a
			// durable row behind its back can put two institutional surfaces on
			// one provider - the invariant
			// TestMaterializationSchedulerKeepsOneSafetyDomainScaffold and
			// TestMaterializationSchedulerErrorRetainsFocusUntilRecovery pin.
			// A focused candidate that never reaches a schedule page is starvation
			// upstream, in ScheduleEligibleBrowserCandidates, and is fixed there.
			trackedOffer, tracked := b.materializationOffered[id]
			if !tracked || trackedOffer.CandidateID != durable.ID {
				return nil, nil
			}
			candidate = job.BrowserCandidateDescriptor{
				CandidateID: durable.ID, JobID: durable.JobID,
				JobAttemptRevision:         durable.JobAttemptRevision,
				InstitutionProfileID:       durable.InstitutionProfileID,
				InstitutionProfileRevision: durable.InstitutionProfileRevision,
				RouteRevision:              durable.RouteRevision, RouteClass: durable.RouteClass,
				IdentifierStrategy: durable.IdentifierStrategy,
				PreRouteSafetyKey:  durable.PreRouteSafetyKey,
				SafetyDomainID:     durable.SafetyDomainID,
				AdapterRevision:    durable.AdapterRevision,
				EffectContractID:   durable.EffectContractID,
				Status:             durable.Status, CreatedAt: durable.CreatedAt,
			}
			candidateOK = true
		default:
			b.clearMaterializationTracking(id)
			delete(b.focusPending, id)
			return nil, nil
		}
	}
	if !candidateOK {
		return nil, nil
	}
	attempt, attemptErr := b.jobs.MaterializationAttemptRevision(ctx, id)
	if attemptErr != nil {
		return nil, nil
	}
	current, currentErr := b.jobs.CurrentBrowserCandidateForJob(ctx, id, attempt)
	if currentErr != nil {
		return nil, nil
	}
	if current == nil {
		b.clearMaterializationTracking(id)
		delete(b.focusPending, id)
		return nil, nil
	}
	if current.ID != candidate.CandidateID ||
		current.JobAttemptRevision != candidate.JobAttemptRevision ||
		current.InstitutionProfileID != candidate.InstitutionProfileID ||
		current.InstitutionProfileRevision != candidate.InstitutionProfileRevision ||
		current.RouteRevision != candidate.RouteRevision ||
		current.PreRouteSafetyKey != candidate.PreRouteSafetyKey ||
		current.SafetyDomainID != candidate.SafetyDomainID ||
		current.AdapterRevision != candidate.AdapterRevision ||
		current.EffectContractID != candidate.EffectContractID ||
		(candidate.Status == "eligible" && current.Status != "eligible") ||
		(candidate.Status != "eligible" && current.Status != "claimed" && current.Status != "materializing") {
		return nil, nil
	}
	// A candidate owned by a finished attempt cannot be advanced by any offer:
	// its claim's holder generation is gone, its lease is over, and a claim
	// request against it can only answer busy. Offering it every poll is what
	// produced a sustained claim/busy round trip about once a second per stuck
	// paper, measured live 2026-08-20 on four of them, indefinitely. Checked
	// here rather than in the durable branch above because the scheduler
	// snapshot is cached and can still describe the candidate as eligible.
	// Only an explicit operator ask starts the next attempt
	// (StartNextMaterializationAttemptForSpentCandidate).
	if current.Status != "eligible" {
		if spent, spentErr := b.jobs.SpentMaterializationCandidate(ctx, id); spentErr != nil {
			log.Printf("papio: reading spent materialization attempt for %s: %v", id, spentErr)
		} else if spent {
			b.clearMaterializationTracking(id)
			delete(b.focusPending, id)
			return nil, nil
		}
	}
	// A claimed tab may already be navigating. Only an eligible scaffold
	// needs a new classification; issuance checks it again at navigation.
	if current.Status == "eligible" {
		if _, _, err := b.offerRoute(ctx, *row, &action); err != nil {
			log.Printf("papio: selecting candidate route for %s: %v", id, err)
			return nil, nil
		}
	}
	// One sign-in per institution. While another job holds this institution's
	// entry slot, offering this candidate can only produce a scaffold tab that
	// is refused at bind ("another sign-in for this institution is in
	// progress") and torn down again — and the refusal clears the daemon's
	// tracking, so the very next poll re-offers it. The extension polls several
	// times a second, so that is not a retry, it is a spin: measured live
	// 2026-08-21, 18 offers per second across three papers at one institution
	// and 2.7 browser tabs built and destroyed per second, for as long as the
	// holder's 30-minute lease lasted. The refusal's own comment claimed "the
	// scheduler re-offers this candidate once the institution is free"; that is
	// only true if the offer waits for it, which is what this does.
	if handoffNeedsSignIn(action) && b.institutionSignInHeldElsewhere(ctx, candidate) {
		return nil, nil
	}
	now := b.now()
	offerState, tracked := b.materializationOffered[id]
	newCandidate := !tracked
	if tracked && offerState.CandidateID != candidate.CandidateID {
		delete(b.materializationOffered, id)
		tracked = false
		newCandidate = true
	}
	if newCandidate {
		delete(b.cancelSent, id)
		delete(b.cancelAnnounced, id)
	}
	if tracked && !offerState.ExpiresAt.IsZero() && !offerState.ExpiresAt.After(now) {
		delete(b.materializationOffered, id)
		delete(b.materializationTracked, id)
		tracked = false
		delete(b.cancelSent, id)
		delete(b.cancelAnnounced, id)
	}
	expiresAt := now.Add(b.actionExpiry())
	if tracked && !offerState.ExpiresAt.IsZero() {
		expiresAt = offerState.ExpiresAt
	}
	events, eventsErr := b.jobs.Events(ctx, id)
	if eventsErr != nil {
		log.Printf("papio: reading candidate offer context for %s: %v", id, eventsErr)
		return nil, nil
	}
	hosts := b.browserOfferHosts(*row, action, events)
	if len(hosts) == 0 {
		return nil, nil
	}
	expected := &protocol.JobOfferExpected{DOI: row.Work.DOI, Title: truncateRunes(row.Work.Title, 500)}
	if expected.DOI == "" && expected.Title == "" {
		expected = nil
	}
	inst, _ := b.cfg.InstitutionFor(row.Policy.Resolver)
	hosts = withPublisherRouteInstitutionHost(hosts, action, inst)
	offerPayload := protocol.InstitutionalCandidateOfferPayload{
		CandidateID: candidate.CandidateID, MaterializationKind: "browser_tab",
		ExpiresAt:     expiresAt.UTC().Format(time.RFC3339),
		ProviderHosts: hosts, Expected: expected, AccessMode: accessMode,
		LoginEntityID: inst.ShibbolethEntityID, ProquestAccountID: inst.ProquestAccountID,
		InstitutionName: b.offerInstitutionName(inst),
		RequiresAuth:    handoffNeedsSignIn(action),
	}
	attemptID, ordinal, epochErr := b.providerDriveEpochForOffer(*row, action, events, false)
	if epochErr != nil {
		return nil, epochErr
	}
	if ordinal != nil {
		offerPayload.DriveAttemptID = attemptID
		offerPayload.DriveOrdinal = ordinal
		offerPayload.DriveStrategy = "generic"
		offerPayload.DriveRevision = "1"
	}
	offerFrame, frameErr := b.frame(protocol.MsgInstitutionalCandidateOffer, id, offerPayload)
	if frameErr != nil {
		return nil, frameErr
	}
	if !tracked || offerState.ExpiresAt.IsZero() {
		b.noteBrowserOffer(action, protocol.MsgInstitutionalCandidateOffer)
	}
	b.materializationOffered[id] = materializationOffer{CandidateID: candidate.CandidateID, ExpiresAt: expiresAt}
	b.materializationTracked[id] = true
	return offerFrame, nil
}

// claimBoundAutomaticMaterializationEnabled is Slice 4's enablement gate
// (dev/adr/0028-surface-lifecycle-ownership.md Slice 4, "Rollout order"): a session
// that negotiated institutional_materialization_v1 (and effect_permit_v1,
// via institutionalMaterializationAvailable) gets automatic (non-focus)
// materialization candidate offers by default — no operator toggle. A
// session missing that negotiation keeps today's behavior exactly (legacy
// URL re-offers, explicit-focus-only candidates); mixed-version safety
// comes from that hello_ack feature negotiation, not from leaving the
// automatic path dark.
//
// institutional_authentication_claim_v1 is checked against b.Features (the
// daemon's own advertised list), not the session's: per
// institutionalAuthenticationClaimMessage's dispatch gate above,
// authentication_claim_request/claim_observation are brand-new message
// types with no legacy shape to disambiguate, so the extension never
// advertises this one in its hello at all — it self-attests capability by
// sending the message, after seeing the daemon advertise it in hello_ack.
// Gating this on the session's list would therefore always be false and
// would silently leave the automatic path dark for every current pair.
//
// This is deliberately independent of ADR-0022 Decision 10's Phase 4/5
// readiness gate (job.InstitutionCutoverDecision.CanaryReadyRouteExists,
// computed in internal/app and unread here): that gate governs whether an
// automatic SIGNED-OUT/unknown-evidence FIRST route may be canaried after
// ordinary OA exhaustion, which stays off until Phase 5 qualifies exact
// route tuples. This gate only lets already-scaffolded, claim-admitted
// BROWSER-TAB materialization — warm or human-paced-in-progress work that
// Phase 1-3 already shipped behind explicit focus — ride automatically
// instead of waiting for an operator click; it never bypasses OA, a source
// gate, or provider-readiness qualification.
func (b *Bridge) claimBoundAutomaticMaterializationEnabled() bool {
	return b.institutionalMaterializationAvailable() &&
		slices.Contains(b.Features, institutionalAuthenticationClaimFeature)
}

// admitAutomaticMaterializationCandidates is Slice 4's claim-paced admission
// on top of the scheduler's fair, per-domain batch: scheduled work that does
// not currently require authentication is admitted immediately (no
// authentication-claim contention). Work that does require authentication
// reuses the Slice 3 authentication-entry lease
// (dev/active/claim-observation-protocol.md §4) rather than re-deriving
// claim ownership:
//
//   - no lease yet for the claim, or a lease whose last occupancy has ended
//     (`expired`): the daemon reserves one for exactly this job right here —
//     the architecture ruling's "consult → open_new means the lease is
//     reserved for the job" — so the single-admission fence is durable across
//     polls instead of a per-call in-memory map (the scheduler can return
//     several same-claim, different-domain descriptors in one pass, and a
//     fresh reservation each poll would let each of them win a separate poll
//     in turn). This is the fresh arbitration that follows an owner's
//     unsuccessful exit: one waiter becomes the new owner on the next pass,
//     the rest park behind it (spec agent-actions-v2 §7 item 3). A
//     reservation refusal parks this descriptor for a later poll: either
//     another descriptor won the race, or the retired owner's surface still
//     holds an institutional effect and Reserve vetoes every replacement until
//     it settles;
//   - the lease is reserved to this exact job: stays admitted, so its offer
//     keeps refreshing until bound or resolved. At most one descriptor for
//     that job is admitted per poll even here — a job with several eligible
//     candidates across revisions/safety domains must not scaffold more
//     than one at a time while its claim is still unresolved;
//   - the sign-in is shared (job.SharedSignInPredicate): an entitled_landing,
//     or the institution's own page confirming the session after a paper's
//     sign-in returned. Every eligible dependent is admitted, whatever the
//     lease, since each proceeds on its own materialization binding without a
//     fresh login wall (ADR-0022 Decision 6: "successful resolution resumes
//     eligible siblings through normal daemon scheduling"). A merely human
//     lease is not enough: auth_returned only proves an IdP round trip;
//   - any other state (reserved by a different job, human but neither entitled
//     nor confirmed, or a lookup failure): parked — this job is a dependent of
//     an unresolved claim and stays tabless until one of those observations
//     arrives or the owner's occupancy ends.
//
// A descriptor already carrying a live legacy handoff offer (b.offered) is
// skipped outright: a job migrates from the legacy URL-bearing offer to the
// claim-paced candidate path only after that offer is retired (cancelled or
// timed out), never both at once — otherwise the extension would receive two
// drives for the same job and could retain the old tab while also creating
// the institutional scaffold.
//
// limit bounds NEW admissions to the remaining maxOutstandingOffers budget
// shared with legacy/direct-route offers. A descriptor whose job is already in
// inFlight holds its slot from an earlier poll, so admitting it again spends
// nothing and is never refused for want of budget. That re-admission is the
// only route to serviceMaterializationCandidate, which refreshes and expires
// the offer: refusing it once the budget filled left four expired-claim offers
// counted forever with nothing able to retire them, blocking every automatic
// and legacy admission behind them. The caller holds b.mu.
// It returns both the candidates it admitted and the ones it deliberately
// PARKED because their institution's sign-in slot is held by another job. The
// parked set is load-bearing: without it the legacy loop below picks the
// candidate up and offers it anyway, discarding this gate's decision, and the
// paper then claims, builds a scaffold tab, is refused at bind with
// "another sign-in for this institution is in progress", tears the tab down,
// and repeats. Measured live 2026-08-21: two siblings at one institution cycled
// that way 2.7 times a second for as long as a third job held the slot —
// creating and destroying a browser tab each time. The bind refusal's own
// comment claimed "the scheduler re-offers this candidate once the institution
// is free"; it did not, because the park never reached the scheduler.
func (b *Bridge) admitAutomaticMaterializationCandidates(
	ctx context.Context, scheduled []job.BrowserCandidateDescriptor,
	handoff map[string]job.HumanAction, inFlight map[string]bool, limit int,
) (map[string]bool, map[string]bool) {
	admitted := map[string]bool{}
	parked := map[string]bool{}
	// Arbitration is NOT gated on the offer budget, and that distinction was a
	// live deadlock. maxOutstandingOffers is 4; four legacy offers on papers
	// parked at an authentication wall saturate it indefinitely, so `limit`
	// arrived here as 0 on 32 of 34 consecutive polls (measured on the
	// operator's machine 2026-08-21 with one temporary log line). The loop
	// returned immediately - and this loop is the ONLY path that retires an
	// institution slot held by a job which can never bind. So: a phantom
	// holder kept the library's single sign-in entry, the papers behind it
	// could never complete, their offers kept the budget full, and the budget
	// kept the cleanup from running. 129 papers waited a week at 1-2 a day.
	//
	// Reading a lease, retiring a dead one and parking a dependent are
	// maintenance, not transport: they send no frame and cost no slot. Only
	// RESERVING and ADMITTING spend the budget, so only those are capped.
	// Never reserve a slot this poll cannot also offer - that would mint the
	// very phantom this function exists to retire.
	claimSlotUsed := map[string]bool{}
	fresh := 0
	admit := func(jobID string) {
		if !admitted[jobID] && !inFlight[jobID] {
			fresh++
		}
		admitted[jobID] = true
	}
	// A paper the operator opened by name is served by the explicit-focus loop,
	// not here, and its offer arbitrates through authentication_claim_request.
	// It must not lose an ended occupancy to an automatic waiter in the same
	// poll, so its institution's fresh arbitration is left to it - but only
	// for a bounded window. The deferral applies only while the entry is free
	// (the focused paper has not reserved it), and a focus that has not turned
	// into a reservation within job.AuthenticationEntryBindDeadline (its
	// handoff_focus frame was lost, or the operator closed the surface it
	// built) stops parking the institution's other papers.
	focusedClaims := b.focusedAuthenticationClaims(ctx, scheduled, handoff)
	for _, descriptor := range scheduled {
		canAdmit := inFlight[descriptor.JobID] || fresh < limit
		if descriptor.JobID == "" || b.focusPending[descriptor.JobID] || b.offered[descriptor.JobID] {
			continue
		}
		action, hasAction := handoff[descriptor.JobID]
		if !hasAction {
			continue
		}
		if !handoffNeedsSignIn(action) {
			// Admission spends a transport slot exactly like the reserving
			// branch below, so it obeys the same budget. Only the lease
			// maintenance above is deliberately uncapped.
			if !canAdmit {
				continue
			}
			admit(descriptor.JobID)
			continue
		}
		profile, err := b.jobs.GetInstitutionProfile(ctx, descriptor.InstitutionProfileID)
		if err != nil || profile == nil || profile.TombstonedAt != "" ||
			profile.AuthenticationClaimID == "" || profile.Revision != descriptor.InstitutionProfileRevision {
			continue
		}
		claimID := profile.AuthenticationClaimID
		lease, found, leaseErr := b.jobs.GetAuthenticationEntryLease(ctx, claimID)
		if leaseErr != nil {
			continue
		}
		switch {
		case b.sharedSignInEvidence(ctx, profile) != "":
			// Shared (job.SharedSignInPredicate): every eligible dependent
			// proceeds on its own binding and takes no slot.
		case !found || lease.State == job.AuthenticationEntryLeaseExpired:
			if found && lease.OwnerYielding && lease.OwnerID == descriptor.JobID {
				// This is a refusal of the previous owner, not a busy
				// institution. The next descriptor may take it in this poll.
				parked[descriptor.JobID] = true
				delete(b.materializationOffered, descriptor.JobID)
				continue
			}
			// No occupancy, or the last one has ended: fresh arbitration.
			// Nothing offered an `expired` row to Reserve once, so an
			// institution froze the moment one appeared - 129 papers behind a
			// single retired row, measured 2026-08-21. A two-minute "cold"
			// wait replaced that freeze and still held every waiter after an
			// owner's refusal, close or cancel. It is gone: the release that
			// wrote this row recorded why, and the one thing that must still
			// defer the next owner - an institutional effect in flight on the
			// retired surface - is Reserve's own veto (the release keeps that
			// binding on the row), answered below by parking.
			if claimSlotUsed[claimID] || focusedClaims[claimID] {
				// Another waiter won this poll's arbitration, or an explicit
				// open is about to; this one waits on it.
				parked[descriptor.JobID] = true
				continue
			}
			if !canAdmit {
				continue
			}
			leaseID := evidenceObservationID("authentication_claim_lease", claimID, descriptor.JobID, strconv.FormatInt(b.arbitration.generation(), 10))
			if _, reserveErr := b.jobs.ReserveAuthenticationEntryLease(ctx, job.AuthenticationEntryLeaseInput{
				AuthenticationClaimID: claimID, LeaseID: leaseID, OwnerID: descriptor.JobID,
				BrowserHolderGeneration: b.arbitration.generation(), LeaseUntil: b.now().Add(b.actionExpiry()),
			}); reserveErr != nil {
				// Refused: a retired surface's effect is still in flight, or
				// the slot changed hands. Either way the claim is spoken for
				// this poll, and the legacy loop must not offer around it.
				claimSlotUsed[claimID] = true
				parked[descriptor.JobID] = true
				continue
			}
			claimSlotUsed[claimID] = true
		case lease.State == job.AuthenticationEntryLeaseReserved && lease.OwnerID == descriptor.JobID:
			if claimSlotUsed[claimID] {
				continue
			}
			claimSlotUsed[claimID] = true
		default:
			// Reserved by a different job, or human-but-not-entitled: parked.
			// Record it so the legacy loop cannot undo this decision by
			// offering the candidate anyway.
			//
			// Consulting the shared gate here is not cosmetic: it is what
			// RETIRES a slot whose holder can never convert it. A reviewer
			// found this branch parking unconditionally, so a dependent behind
			// a candidate-less owner never reached the gate that frees it and
			// the starvation survived its own fix. Park anyway on this poll —
			// a released slot must be re-arbitrated through the ordinary
			// reserve path, never admitted straight off a stale entitlement,
			// which is what
			// TestAutomaticCandidateOfferGatesOnEntitledLandingAndOwnerCloseRetiresClaim
			// pins.
			//
			// Claiming the slot for the rest of this poll is what makes that
			// deferral true rather than merely intended. The gate may RETIRE
			// the row it just read, and without this marker the next
			// descriptor in the same loop sees an absent-or-expired lease and
			// reserves it immediately - a plan reviewer named this exact
			// same-poll race, which no outer transaction prevents because each
			// descriptor reads the lease on its own.
			// Whichever answer it gives - still held, or retired underneath us
			// - this claim is spoken for until the next poll.
			b.institutionSignInHeldElsewhere(ctx, descriptor)
			claimSlotUsed[claimID] = true
			parked[descriptor.JobID] = true
			continue
		}
		if !canAdmit {
			continue
		}
		admit(descriptor.JobID)
	}
	return admitted, parked
}

// institutionSignInHeldElsewhere reports whether this candidate's institution
// has a live entry slot held by a DIFFERENT job, so a sign-in surface for this
// candidate would be refused at bind. It is the read-only half of the switch in
// admitAutomaticMaterializationCandidates above and must keep the same three
// answers: an entitled or confirmed sign-in is shared (every dependent proceeds
// on its own binding), the slot's own owner always proceeds, and an unheld or
// lapsed slot is free. A read error is never a reason to withhold work — this
// gate exists to stop a spin, not to become a new way for papers to stall.
func (b *Bridge) institutionSignInHeldElsewhere(ctx context.Context, candidate job.BrowserCandidateDescriptor) bool {
	if b.jobs == nil || candidate.JobID == "" {
		return false
	}
	profile, err := b.jobs.GetInstitutionProfile(ctx, candidate.InstitutionProfileID)
	if err != nil || profile == nil || profile.AuthenticationClaimID == "" ||
		b.sharedSignInEvidence(ctx, profile) != "" {
		return false
	}
	lease, found, leaseErr := b.jobs.GetAuthenticationEntryLease(ctx, profile.AuthenticationClaimID)
	if leaseErr != nil || !found {
		return false
	}
	if lease.State != job.AuthenticationEntryLeaseExpired &&
		(lease.OwnerID == candidate.JobID || lease.HumanOwnerID == candidate.JobID) {
		return false
	}
	if lease.OwnerYielding && lease.OwnerID == candidate.JobID {
		// A focused or recovered offer also waits out its failed turn.
		// Keep the request owed, but do not hold a transport slot for it.
		if candidate.Status == "eligible" {
			delete(b.materializationOffered, candidate.JobID)
		}
		return true
	}
	// Deliberately NO lapse check here. getAuthenticationEntryLeaseTx already
	// expires a past-deadline reserved lease in place and re-reads authority,
	// so a lapsed slot arrives here as state 'expired' and falls through as
	// free. The one case where it hands back a past-deadline lease still
	// marked 'reserved' is when an institutional effect permit for that
	// binding is 'held'/'unknown_completion' — an irreversible provider action
	// may be in flight. Reading that as a free slot inverted the invariant
	// this whole subsystem exists to protect, and a deadline comparison here
	// did exactly that until it was removed.
	switch lease.State {
	case job.AuthenticationEntryLeaseExpired:
		// An ended occupancy is free, except while the retired surface still
		// holds an institutional effect, or while a holder fence waits for the
		// current holder to reconcile a sign-in tab the fenced session never
		// reported gone: the release kept that binding on the row so Reserve
		// refuses every replacement, and offering a sibling now would only
		// build a scaffold the bind then refuses. A read error withholds
		// nothing.
		return b.expiredEntryOccupied(ctx, lease)
	case job.AuthenticationEntryLeaseHuman:
		// The holder's sign-in is over. A paper the operator opened by name
		// takes the entry at its bind (AuthenticationEntryLeaseInput.Supersede).
		return !b.explicitlyOpened(ctx, candidate.JobID)
	case job.AuthenticationEntryLeaseReserved:
		// An owner with no usable candidate cannot bind. Do not make
		// siblings wait even the remainder of its initial bind window.
		if b.leaseHolderCanConvert(ctx, lease.OwnerID) {
			return true
		}
		// A binding means a real surface existed, and permits are keyed by
		// binding — so this may be protecting a provider effect in flight even
		// though the candidate row is gone. Keep blocking; never trade the
		// cardinal rule for throughput.
		if lease.OwnerBindingID != "" {
			return true
		}
		// The holder can never bind and has no surface to protect. RETIRE the
		// reservation rather than merely ignoring it: a reviewer pointed out
		// that answering "free" while the row survives sends the dependent to
		// a claim that ReserveAuthenticationEntryLease still refuses as busy,
		// which is this morning's offer/teardown churn rebuilt from the other
		// side. The expiry is fenced on holder and lease id, so it cannot
		// disturb a slot that changed hands under us.
		if expireErr := b.jobs.ExpireAuthenticationEntryLease(
			ctx, profile.AuthenticationClaimID, lease.BrowserHolderGeneration, lease.LeaseID, job.ClaimReleaseHolderCannotBind,
		); expireErr != nil {
			// A stale error means the slot changed hands between our read and
			// this expiry — so it is HELD by someone new, not free. Answering
			// free here would admit a dependent whose claim the new holder's
			// reservation then refuses as busy, rebuilding the offer/teardown
			// churn from the other side.
			if !errors.Is(expireErr, job.ErrAuthenticationEntryLeaseStale) {
				log.Printf("papio: retiring an unconvertible institution slot held by %s: %v", lease.OwnerID, expireErr)
			}
			return true
		}
		return false
	}
	return false
}

// leaseHolderCanConvert reports whether the job holding an institution's entry
// slot could still turn that slot into a bound sign-in. Read failures answer
// true: an unreadable holder must keep its slot, because wrongly declaring one
// free is how two sign-in surfaces end up on one institution.
//
// "Has a candidate row" is NOT the same as "can convert", and a reviewer named
// the provable gap: CurrentBrowserCandidateForJob returns claimed/materializing
// rows even after the attempt is SPENT, and the offer loop itself treats a spent
// candidate as unofferable. A spent holder can never bind, so counting it as
// capable parks every dependent forever.
func (b *Bridge) leaseHolderCanConvert(ctx context.Context, ownerJobID string) bool {
	if ownerJobID == "" {
		return false
	}
	if spent, spentErr := b.jobs.SpentMaterializationCandidate(ctx, ownerJobID); spentErr != nil {
		return true
	} else if spent {
		return false
	}
	attempt, attemptErr := b.jobs.MaterializationAttemptRevision(ctx, ownerJobID)
	if attemptErr != nil {
		return true
	}
	candidate, candidateErr := b.jobs.CurrentBrowserCandidateForJob(ctx, ownerJobID, attempt)
	if candidateErr != nil {
		return true
	}
	return candidate != nil
}
func (b *Bridge) providerDirectGetAvailable() bool {
	if b == nil || b.arbitration.holderSession() == nil {
		return false
	}
	return compareVersion(b.arbitration.holderSession().ExtensionVersion, ProviderDirectGetMinExtensionVersion) >= 0
}
func (b *Bridge) effectPermitAvailable() bool {
	if b == nil || b.arbitration.holderSession() == nil {
		return false
	}
	return slices.Contains(b.arbitration.holderSession().Features, effectPermitFeature)
}

// Recovery observations cannot distinguish a lost effect from a live worker
// that has not dispatched yet. Do not solicit them while the authorizing
// holder still owns its lease. Hello after daemon/worker loss allocates a new
// durable generation; zero or a failed allocation never proves continuity.
// This only defers recovery: it neither grants authority nor settles a permit.
func (b *Bridge) effectPermitWorkerLive(permit *job.EffectPermit) bool {
	holder := b.arbitration.holderSession()
	generation := b.arbitration.generation()
	now := b.now()
	return holder != nil && holder.ID != legacySessionID && !holder.Outdated &&
		!b.materializationGenerationUnavailable.Load() && !b.materializationAuthorityUncertain &&
		generation > 0 && permit.BrowserHolderGeneration == generation &&
		permit.Status == job.EffectPermitHeld &&
		permit.LeaseUntil != nil && permit.LeaseUntil.After(now) &&
		now.Sub(holder.LastSyncAt) <= sessionStaleAfter
}

func (b *Bridge) providerDriveEpochAvailable() bool {
	if b == nil || b.arbitration.holderSession() == nil || !b.effectPermitAvailable() {
		return false
	}
	return compareVersion(b.arbitration.holderSession().ExtensionVersion, ProviderDirectGetMinExtensionVersion) >= 0
}

// handoffNeedsSignIn is the one answer to "does this handoff's route need the
// institution's sign-in". Automatic admission, the sign-in gate, the bind and
// the requires_auth every offer carries all read it, so the wire never says
// "no sign-in" for a route the bind would arbitrate, or the reverse. A
// document-delivery retrieval opens the institution's request-management
// portal, which needs an authenticated patron session, although the action
// is stored with RequiresAuth=false.
func handoffNeedsSignIn(action job.HumanAction) bool {
	if action.RequiresAuth {
		return true
	}
	_, retrieval := app.DocumentDeliveryRetrievalHandoffURL(action.Detail)
	return retrieval
}

// offerableAccessMode resolves the access mode to advertise for one handoff.
func (b *Bridge) offerableAccessMode(row job.Row) (string, bool) {
	mode := b.cfg.EffectiveAccessMode(row.Policy.AccessMode)
	// ISBN catalogue/ebook routes are deliberately human-assisted even when
	// the global policy is delegated: papio cannot automatically fetch or
	// validate a book PDF.
	actions, err := b.jobs.ListOpenHumanActionsForJobs(context.Background(), []string{row.ID})
	if err == nil {
		for _, action := range actions {
			if action.Kind == handoffActionKind &&
				strings.HasPrefix(action.Detail, app.InstitutionalBookOpenURLHandoffDetail) {
				mode = config.ModeAssisted
				break
			}
		}
	}
	switch mode {
	case config.ModeAssisted, config.ModeDelegated:
		return mode, true
	default:
		return "", false
	}
}

// directRouteCandidates loads the public identifiers that the compiled route
// table can consume. Direct routes are provider-scoped: a missing provider
// hint is deliberately not treated as "all providers", because that would
// turn an arbitrary DOI into an unrelated provider navigation. The library
// attempt that follows a publisher-first refusal has none: it goes through
// the institution's resolver, and the refused publisher's own evidence must
// not turn it into a publisher direct GET.
func (b *Bridge) directRouteCandidates(ctx context.Context, row job.Row) ([]routes.Candidate, error) {
	if libraryFallback, err := b.jobs.CurrentAttemptIsLibraryFallback(ctx, row.ID); err != nil || libraryFallback {
		return nil, err
	}
	identifiers := make(map[string]string, 2)
	if row.Work.DOI != "" {
		identifiers["doi"] = row.Work.DOI
	}
	if row.WorkRequestID != "" {
		var pii string
		err := b.jobs.S.DB().QueryRowContext(ctx,
			`SELECT value FROM identifiers WHERE work_request_id = ? AND kind = 'pii'`,
			row.WorkRequestID).Scan(&pii)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if pii != "" {
			identifiers["pii"] = pii
		}
	}
	all := routes.CandidatesForIdentifiers(identifiers, "")

	// A resolver policy may itself name a packaged provider family or route
	// revision. Ordinary institution profile names simply produce no match and
	// fall through to the institution URL / durable provider evidence below.
	if hint := strings.TrimSpace(row.Policy.Resolver); hint != "" {
		if candidates := routes.CandidatesForIdentifiers(identifiers, hint); len(candidates) != 0 {
			return candidates, nil
		}
	}
	if inst, ok := b.cfg.InstitutionFor(row.Policy.Resolver); ok {
		if family := directRouteFamilyForHost(all, resolverHost(RouteURL(inst, row.Work))); family != "" {
			if candidates := routes.CandidatesForIdentifiers(identifiers, family); len(candidates) != 0 {
				return candidates, nil
			}
		}
	}

	events, err := b.jobs.Events(ctx, row.ID)
	if err != nil {
		return nil, err
	}
	// Only use the all-routes expansion as an internal lookup against durable
	// evidence. No candidate from it is emitted; the matching route family is
	// pinned and expanded again below.
	for i := len(events) - 1; i >= 0; i-- {
		kind, _ := events[i]["kind"].(string)
		detail, _ := events[i]["detail"].(map[string]any)
		if revision := stringDetail(detail, "route_revision"); kind == "browser.direct_route" && revision != "" {
			family := revision
			if slash := strings.LastIndexByte(family, '/'); slash > 0 {
				family = family[:slash]
			}
			if candidates := routes.CandidatesForIdentifiers(identifiers, family); len(candidates) != 0 {
				return candidates, nil
			}
		}
		if kind == "browser.provider_outcome" {
			if adapter := strings.TrimSpace(stringDetail(detail, "adapter_id")); adapter != "" {
				for _, candidate := range all {
					family := candidate.RouteRevision
					if slash := strings.LastIndexByte(family, '/'); slash > 0 {
						family = family[:slash]
					}
					if adapter == family || strings.HasPrefix(family, adapter+"-") {
						if candidates := routes.CandidatesForIdentifiers(identifiers, family); len(candidates) != 0 {
							return candidates, nil
						}
					}
				}
			}
		}
		host := strings.TrimSpace(stringDetail(detail, "host"))
		if host == "" || (kind != "browser.page_capture" && kind != "browser.provider_outcome") {
			continue
		}
		for _, candidate := range all {
			if !directRouteHostMatches(host, candidate.AllowedOrigin) {
				continue
			}
			family := candidate.RouteRevision
			if slash := strings.LastIndexByte(family, '/'); slash > 0 {
				family = family[:slash]
			}
			if candidates := routes.CandidatesForIdentifiers(identifiers, family); len(candidates) != 0 {
				return candidates, nil
			}
		}
	}
	return nil, nil
}

func directRouteFamilyForHost(candidates []routes.Candidate, host string) string {
	for _, candidate := range candidates {
		if directRouteHostMatches(host, candidate.AllowedOrigin) {
			family := candidate.RouteRevision
			if slash := strings.LastIndexByte(family, '/'); slash > 0 {
				family = family[:slash]
			}
			return family
		}
	}
	return ""
}

func directRouteHostMatches(host, origin string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	originHost := strings.TrimSuffix(strings.ToLower(resolverHost(origin)), ".")
	return host != "" && originHost != "" &&
		(host == originHost || strings.HasSuffix(host, "."+originHost) || strings.HasSuffix(originHost, "."+host))
}

func directRouteOrdinal(detail map[string]any) (int, bool) {
	switch value := detail["ordinal"].(type) {
	case int:
		return value, value >= 0
	case int64:
		return int(value), value >= 0
	case float64:
		return int(value), value >= 0 && value == float64(int(value))
	default:
		return 0, false
	}
}

func directRouteAttemptKey(jobID string, ordinal int, revision string) string {
	return jobID + "\x00" + strconv.Itoa(ordinal) + "\x00" + revision
}

func directRouteProgress(events []map[string]any, candidates []routes.Candidate) (next int, inFlight bool, pendingAttempt string) {
	attempt := ""
	revision := ""
	ordinal := -1
	answered := false
	for _, event := range events {
		if event["kind"] != "browser.direct_route" {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		if cleanup, _ := detail["cleanup_only"].(bool); cleanup {
			continue
		}
		eventOrdinal, ok := directRouteOrdinal(detail)
		if !ok || eventOrdinal < 0 || eventOrdinal >= len(candidates) {
			continue
		}
		eventRevision := stringDetail(detail, "route_revision")
		eventAttempt := stringDetail(detail, "drive_attempt_id")
		if eventAttempt == "" || eventRevision == "" || eventRevision != candidates[eventOrdinal].RouteRevision {
			continue
		}
		switch stringDetail(detail, "phase") {
		case "offered":
			if eventOrdinal == next {
				attempt, revision, ordinal, inFlight, answered = eventAttempt, eventRevision, eventOrdinal, true, false
			}
		case "result":
			if eventOrdinal != ordinal || eventAttempt != attempt || eventRevision != revision || !inFlight {
				continue
			}
			answered = true
			switch stringDetail(detail, "outcome") {
			case "success", "not_pdf":
				next++
				inFlight = false
				attempt, revision, ordinal = "", "", -1
			default:
				// foreign/login/terms/challenge and every unknown result are
				// terminal observations for this tuple but never advance.
				inFlight = true
			}
		}
	}
	if inFlight && !answered {
		// Elapsed time never authorizes a repeat; the exact permit remains
		// the at-most-once authority.
		return next, true, attempt
	}
	return next, inFlight, ""
}
func directRouteSucceeded(events []map[string]any) bool {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i]["kind"] != "browser.direct_route" {
			continue
		}
		detail, _ := events[i]["detail"].(map[string]any)
		if stringDetail(detail, "phase") == "result" && stringDetail(detail, "outcome") == "success" {
			return true
		}
	}
	return false
}

// validateDirectRouteEnvelope checks the candidate at the emission boundary.
// The canonical path/escaping rules live in internal/routes so this bridge
// cannot drift into a second URL envelope implementation.
func validateDirectRouteEnvelope(candidate routes.Candidate) bool {
	return routes.ValidateCandidate(candidate) == nil
}

func (b *Bridge) directRouteEligible(row job.Row, accessMode string) bool {
	return accessMode == config.ModeDelegated &&
		b.cfg.Browser.DirectRoutesEnabled &&
		b.arbitration.holderSession() != nil &&
		b.arbitration.holderSession().ID != legacySessionID &&
		compareVersion(b.arbitration.holderSession().ExtensionVersion, DirectRouteMinExtensionVersion) >= 0
}

// browserOfferLatched projects durable job.latch events into the browser-only
// offer gate. It intentionally does not participate in resolver/API candidate
// selection. Focus is view-only: it cannot bypass this latch or mint a new
// drive epoch; only an explicit retry may reset that authority.
func (b *Bridge) browserOfferLatched(
	ctx context.Context,
	row job.Row,
	action job.HumanAction,
	override ...string,
) (bool, error) {
	return b.offerLatched(ctx, row, action, true, override...)
}

// offerLatched is browserOfferLatched with signed adapter control optional.
// The explicit-open path passes withControl=false: control only withholds
// AUTOMATIC authority, so an operator's own `papio actions open` must still
// reach the human, as an assisted offer (see offerAtURL).
func (b *Bridge) offerLatched(
	ctx context.Context,
	row job.Row,
	action job.HumanAction,
	withControl bool,
	override ...string,
) (bool, error) {
	events, err := b.jobs.Events(ctx, row.ID)
	if err != nil {
		return true, err
	}
	domain := actionSafetyDomain(b.cfg, row, action)
	offerHosts := b.browserOfferHosts(row, action, events)
	landingHost := ""
	offerURL := b.handoffURL(row, action)
	landingHost = strings.ToLower(strings.TrimSpace(resolverHost(offerURL)))
	if len(override) > 0 && override[0] != "" {
		domain = override[0]
	}
	if len(override) > 1 && override[1] != "" {
		landingHost = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(override[1]), "."))
		offerHosts = append(offerHosts, landingHost)
	}
	// Signed adapter control sits above every per-job latch: a suspended
	// revision or safety domain, or a session that has not applied the current
	// control, is offered nothing automatic. The job stays open for the human.
	// This is the one gate behind all four automatic offer sites.
	if withControl {
		if reason := b.controlSuppression(domain, "", append(offerHosts[:len(offerHosts):len(offerHosts)], landingHost)); reason != "" {
			return true, nil
		}
	}
	if domain == "" {
		return false, nil
	}
	// Preserve old latches in history, but apply only observations from this
	// attempt when deciding whether the restored route may be offered. A
	// retry that restores the institutional route starts a new attempt: an
	// adapter-upgrade retry or an operator redrive. A publisher retry does
	// not — it offers the DOI route and leaves the old route's latch in force
	// (TestPublisherRetryDoesNotClearResolverLatch). Measured 2026-09-23: a
	// JMIR and an ACS paper redriven by `papio jobs redrive` kept the drift
	// latch from their first attempt, so no drive epoch was offered and the
	// article agent reported its authority as stale before any decision.
	start := 0
	for i, event := range events {
		if event["kind"] == "job.retry_requested" {
			detail, _ := event["detail"].(map[string]any)
			switch stringDetail(detail, "reason") {
			case "adapter_upgraded", "operator_redrive", "resolver_fallback", job.LibKeyFallbackReason, job.OAAlternativeReason:
				start = i + 1
			}
		}
	}
	events = events[start:]
	for _, event := range events {
		if event["kind"] != providerLatchEventKind {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		if stringDetail(detail, "safety_domain") != domain {
			continue
		}
		switch stringDetail(detail, "kind") {
		case "no_positive_effects":
			return true, nil
		case "drift":
			adapterID := stringDetail(detail, "adapter_id")
			adapterVersion := stringDetail(detail, "adapter_version")
			if adapterID == "" || adapterVersion == "" {
				continue
			}
			liveVersion := ""
			if b.arbitration.holderSession() != nil {
				liveVersion = b.arbitration.holderSession().AdapterVersions[adapterID]
			}
			if extensionVersionNewer(adapterVersion, liveVersion) {
				continue
			}
			host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(stringDetail(detail, "host")), "."))
			if host == "" {
				// A drift observation may arrive without a page capture (for
				// example after a bridge restart). The durable safety domain is
				// still authoritative; missing host evidence must not turn a
				// latched route into an automatic re-offer.
				return true, nil
			}
			if (landingHost != "" && host == landingHost) || browserOfferHostMatches(offerHosts, host) {
				return true, nil
			}
		}
	}
	return false, nil
}

// actionControlSuppression reports why signed adapter control forbids
// automatic authority for this handoff, or "" when it permits it. Callers hold
// b.mu. An explicit human open uses it to degrade to an assisted offer rather
// than to drop the open.
func (b *Bridge) actionControlSuppression(ctx context.Context, row job.Row, action job.HumanAction) (string, error) {
	if b.adapterControl == nil {
		return "", nil
	}
	events, err := b.jobs.Events(ctx, row.ID)
	if err != nil {
		return "", err
	}
	hosts := b.browserOfferHosts(row, action, events)
	hosts = append(hosts[:len(hosts):len(hosts)], strings.ToLower(strings.TrimSpace(resolverHost(b.handoffURL(row, action)))))
	return b.controlSuppression(actionSafetyDomain(b.cfg, row, action), "", hosts), nil
}

func (b *Bridge) browserOfferHosts(row job.Row, action job.HumanAction, events []map[string]any, directURL ...string) []string {
	inst, _ := b.cfg.InstitutionFor(row.Policy.Resolver)
	offerURL := ""
	if len(directURL) > 0 {
		offerURL = strings.TrimSpace(directURL[0])
	}
	if offerURL == "" {
		offerURL = b.handoffURL(row, action)
	}
	hosts := make([]string, 0, 4)
	offerHost := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(resolverHost(offerURL))), ".")
	offerHostIsProvider := browserOfferHostMatches(verifiedProviderHosts, offerHost)
	appendHost := func(raw string) {
		host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), ".")
		if host == "" || slices.Contains(hosts, host) {
			return
		}
		hosts = append(hosts, host)
	}
	appendHost(offerHost)
	if libkey.IsHost(offerHost) {
		if host := resolverHost(inst.OpenURLBase); offerHostGrammar.MatchString(strings.ToLower(strings.TrimSuffix(host, "."))) && host != libKeyHost {
			appendHost(host)
		}
	}
	// A resolver may redirect to a provider host that is not the resolver
	// landing host. Only durable page-capture evidence that belongs to the
	// declarative provider set is action-specific; do not attach the entire
	// global provider list to every institution route.
	for _, event := range events {
		if event["kind"] != "browser.page_capture" {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(stringDetail(detail, "host"))), ".")
		if host == "" || !browserOfferHostMatches(verifiedProviderHosts, host) {
			continue
		}
		// When the actual route is already a known provider, evidence from
		// another provider cannot justify this offer. Resolver/institution
		// routes remain open to their reviewed provider landing evidence.
		if offerHostIsProvider && !browserOfferHostMatches([]string{offerHost}, host) {
			continue
		}
		appendHost(host)
	}
	return hosts
}

// withPublisherRouteInstitutionHost keeps the job's resolver host beside a
// publisher-route offer. The DOI link and its OpenAthens redirector sit on a
// publisher or redirector host and name no institution, so the extension could
// not tell which institution's session evidence may release the offer: it
// parked a fresh publisher-first offer queued with no tab although the
// session was live (papio-d5e6cb6750e74b8f). The extension binds an offer to
// the one configured resolver origin its provider hosts match, which is how
// the LibKey route already stays bound (browserOfferHosts). The host goes
// last: the first host names the route, and the extension attributes an
// unattributed challenge to it. The frame must stay valid (protocol
// validateJobContext: 1..20 hosts, lowercase [a-z0-9.-]{3,253}); an offer that
// has no room or a host outside that grammar goes out without the binding, as
// it did before, rather than failing validation.
func withPublisherRouteInstitutionHost(hosts []string, action job.HumanAction, inst config.Institution) []string {
	if !job.IsPublisherHandoff(action) || len(hosts) >= maxOfferProviderHosts {
		return hosts
	}
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(resolverHost(inst.OpenURLBase))), ".")
	if host == "" || !offerHostGrammar.MatchString(host) || slices.Contains(hosts, host) {
		return hosts
	}
	return append(hosts[:len(hosts):len(hosts)], host)
}

// maxOfferProviderHosts, maxOfferURLChars and offerHostGrammar mirror the
// protocol's provider_hosts and openurl validation, which rejects a frame
// outside them.
const (
	maxOfferProviderHosts = 20
	maxOfferURLChars      = 4000
)

var offerHostGrammar = regexp.MustCompile(`^[a-z0-9.-]{3,253}$`)

// offerRouteProblem names why no offer frame can carry this route, or "". The
// route is data (a metadata source's URL, a configured base), so an unusable
// one is an ordinary condition of its job, not a daemon contract failure.
func offerRouteProblem(offerURL string) string {
	host := strings.TrimSuffix(strings.ToLower(resolverHost(offerURL)), ".")
	switch {
	case !strings.HasPrefix(offerURL, "https://"):
		return "not an https URL"
	case utf8.RuneCountInString(offerURL) > maxOfferURLChars:
		return "URL too long"
	case !offerHostGrammar.MatchString(host):
		return "unsupported host name"
	}
	return ""
}

// withholdUnframeableOffer reports whether this job's route cannot be offered.
// Framing it anyway fails self-validation, which ends the browser session, and
// would do so again on every hello while the job waits. An open-access or
// publisher-first route that would have been offered now moves on to the
// library, as after any other failure of that route. A route with no fallback,
// a library that already reported no access, or a work the library cannot look
// up leaves the action open for the operator.
func (b *Bridge) withholdUnframeableOffer(ctx context.Context, row job.Row, action job.HumanAction) bool {
	problem := offerRouteProblem(b.handoffURL(row, action))
	if problem == "" {
		return false
	}
	fellBack := false
	if b.focusPending[row.ID] || !action.Quiesced(b.now()) {
		permitted, err := b.unframeableFallbackPermitted(ctx, row, action)
		if _, offerable := b.offerableAccessMode(row); err == nil && permitted && offerable {
			fellBack, err = b.fallbackOAHandoff(ctx, row.ID, "route_unframeable")
		}
		if err != nil {
			log.Printf("papio: moving %s off a route the browser cannot be offered (%s): %v", row.ID, problem, err)
			return true
		}
	}
	if fellBack {
		// An explicit open still waits for the route that replaces this one.
		log.Printf("papio: %s left a route the browser cannot be offered (%s)", row.ID, problem)
		if err := b.refenceMaterializationCandidate(ctx, row); err != nil {
			log.Printf("papio: moving the browser candidate of %s to its new route: %v", row.ID, err)
		}
		return true
	}
	delete(b.focusPending, row.ID)
	if b.unframeableLogged[row.ID] != problem {
		b.unframeableLogged[row.ID] = problem
		log.Printf("papio: withholding the browser offer for %s: %s", row.ID, problem)
	}
	return true
}

// unframeableFallbackPermitted reports whether this route has a library route
// to move on to. A library that already reported no access is never opened
// again for a rediscovered route.
func (b *Bridge) unframeableFallbackPermitted(ctx context.Context, row job.Row, action job.HumanAction) (bool, error) {
	if action.Kind != handoffActionKind || !row.Work.HasFetchableIdentifier() {
		return false, nil
	}
	if base, ok := b.cfg.OpenURLBaseFor(row.Policy.Resolver); !ok || base == "" {
		return false, nil
	}
	if _, oa := app.OABrowserHandoffURL(action.Detail); !oa && action.Detail != job.PublisherFirstHandoffDetail {
		return false, nil
	}
	requeued, err := b.institutionalRouteRequeued(ctx, row.ID)
	return err == nil && !requeued, err
}

// refenceMaterializationCandidate puts a job's candidate under the safety
// domain of the route that replaced the one it was minted for, so it
// serializes with its siblings on that route.
func (b *Bridge) refenceMaterializationCandidate(ctx context.Context, row job.Row) error {
	if !b.institutionalMaterializationAvailable() {
		return nil
	}
	attempt, err := b.jobs.MaterializationAttemptRevision(ctx, row.ID)
	if err != nil {
		return err
	}
	current, err := b.jobs.CurrentBrowserCandidateForJob(ctx, row.ID, attempt)
	if err != nil || current == nil {
		return err
	}
	_, err = b.prepareMaterializationCandidate(ctx, row)
	return err
}

func browserOfferHostMatches(offerHosts []string, latchHost string) bool {
	if latchHost == "" {
		return false
	}
	for _, offerHost := range offerHosts {
		offerHost = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(offerHost)), ".")
		if offerHost == "" {
			continue
		}
		if offerHost == latchHost || strings.HasSuffix(offerHost, "."+latchHost) ||
			strings.HasSuffix(latchHost, "."+offerHost) {
			return true
		}
	}
	return false
}

// providerDriveEpochSuppressed reports whether a generic epoch is already
// started or terminal. A merely offered tuple still needs its job_offer frame
// after a daemon/extension hello; suppressing that frame would strand legacy
// ordinary handoffs. An open-access alternative or another institution is a
// new attempt: an epoch of an earlier route on the same host says nothing
// about it.
func providerDriveEpochSuppressed(events []map[string]any, domain string) bool {
	domain = strings.TrimSpace(domain)
	if domain == "" {
		return true
	}
	current := ""
	started, result, successor := false, false, false
	for _, event := range events {
		detail, _ := event["detail"].(map[string]any)
		tuple := providerDriveEpochKey(
			stringDetail(detail, "drive_attempt_id"),
			int64(intDetail(detail, "ordinal")),
			stringDetail(detail, "strategy"),
			stringDetail(detail, "revision"),
		)
		switch event["kind"] {
		case "job.retry_requested":
			switch stringDetail(detail, "reason") {
			case "resolver_fallback", job.OAAlternativeReason:
				current, started, result, successor = "", false, false, false
			}
		case "browser.provider_drive_epoch_offered":
			if stringDetail(detail, "safety_domain") != domain ||
				!validProviderDriveEpochTuple(stringDetail(detail, "drive_attempt_id"), int64(intDetail(detail, "ordinal")), stringDetail(detail, "strategy"), stringDetail(detail, "revision")) {
				continue
			}
			if result {
				successor = true
			}
			current, started, result = tuple, false, false
		case "browser.provider_drive_epoch_started":
			if tuple == current {
				started = true
			}
		case "browser.provider_drive_epoch_result":
			if tuple == current {
				result = true
			}
		}
	}
	return current != "" && (started || result || successor)
}

// latestProviderDriveEpoch derives the generic tuple from durable events.
func (b *Bridge) latestProviderDriveEpoch(jobID string) (string, int64, bool) {
	if b == nil || b.jobs == nil {
		return "", 0, false
	}
	events, err := b.jobs.Events(context.Background(), jobID)
	if err != nil {
		return "", 0, false
	}
	attempt, ordinal := "", int64(0)
	for _, event := range events {
		d, _ := event["detail"].(map[string]any)
		if event["kind"] == "browser.provider_drive_epoch_offered" {
			attempt, ordinal = stringDetail(d, "drive_attempt_id"), int64(intDetail(d, "ordinal"))
		}
	}
	return attempt, ordinal, attempt != ""
}

func (b *Bridge) latestHandoffSafetyDomain(jobID string) string {
	if b == nil || b.jobs == nil {
		return ""
	}
	events, err := b.jobs.Events(context.Background(), jobID)
	if err != nil {
		return ""
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i]["kind"] != "browser.handoff_offered" {
			continue
		}
		detail, _ := events[i]["detail"].(map[string]any)
		if domain := strings.TrimSpace(stringDetail(detail, "safety_domain")); domain != "" {
			return domain
		}
	}
	return ""
}

func (b *Bridge) offer(row job.Row, action job.HumanAction, accessMode string) (json.RawMessage, error) {
	return b.offerHandoff(context.Background(), row, &action, accessMode, false)
}

func (b *Bridge) offerHandoff(ctx context.Context, row job.Row, action *job.HumanAction, accessMode string, forceNewEpoch bool) (json.RawMessage, error) {
	target := ""
	if _, retrieval := app.DocumentDeliveryRetrievalHandoffURL(action.Detail); !retrieval {
		var err error
		target, _, err = b.offerRoute(ctx, row, action)
		if err != nil {
			return nil, err
		}
	}
	return b.offerAtURL(row, *action, accessMode, target, forceNewEpoch)
}

func (b *Bridge) offerAtURL(row job.Row, action job.HumanAction, accessMode, directURL string, forceNewEpoch bool) (json.RawMessage, error) {
	inst, _ := b.cfg.InstitutionFor(row.Policy.Resolver)
	offerURL := directURL
	if offerURL == "" {
		offerURL = b.handoffURL(row, action)
	}
	var events []map[string]any
	if b.jobs != nil && row.ID != "" {
		var err error
		events, err = b.jobs.Events(context.Background(), row.ID)
		if err != nil {
			return nil, fmt.Errorf("read browser offer evidence: %w", err)
		}
	}
	hosts := b.browserOfferHosts(row, action, events, offerURL)
	expected := &protocol.JobOfferExpected{DOI: row.Work.DOI, Title: truncateRunes(row.Work.Title, 500)}
	if expected.DOI == "" && expected.Title == "" {
		expected = nil
	}
	payload := protocol.JobOfferPayload{
		OpenURL:       offerURL,
		ProviderHosts: hosts,
		Expected:      expected,
		AccessMode:    accessMode,
		RequiresAuth:  handoffNeedsSignIn(action),
		ExpiresAt:     b.now().Add(b.actionExpiry()).UTC().Format(time.RFC3339),
	}
	if action.Kind == manualDownloadActionKind {
		// Withholding a generic epoch alone does not prevent a known
		// adapter's delegated click path from racing the human.
		payload.AccessMode = config.ModeAssisted
	}
	// Signed control withholds every automatic authority: the offer degrades
	// to assisted (the extension parks it for the human) and grants no
	// generic drive epoch. This is the last gate behind offerLatched.
	controlHeld := false
	if b.adapterControl != nil {
		hosts := append(hosts[:len(hosts):len(hosts)], strings.ToLower(strings.TrimSpace(resolverHost(offerURL))))
		controlHeld = b.controlSuppression(actionSafetyDomain(b.cfg, row, action), "", hosts) != ""
	}
	if controlHeld {
		payload.AccessMode = config.ModeAssisted
	}
	attempt, ordinal, err := "", (*int64)(nil), error(nil)
	if !controlHeld {
		attempt, ordinal, err = b.providerDriveEpochForOffer(row, action, events, forceNewEpoch)
	}
	if err != nil {
		return nil, err
	}
	if ordinal != nil {
		payload.DriveAttemptID = attempt
		payload.DriveOrdinal = ordinal
		payload.DriveStrategy = "generic"
		payload.DriveRevision = "1"
	}

	// Federated login-routing: hand this job's institution Shibboleth entityID
	// and ProQuest account id to the extension so it can auto-select the
	// institution on a provider login wall and unlock ProQuest's link-resolver.
	payload.LoginEntityID = inst.ShibbolethEntityID
	payload.InstitutionName = b.offerInstitutionName(inst)
	payload.ProquestAccountID = inst.ProquestAccountID
	payload.ProviderHosts = withPublisherRouteInstitutionHost(payload.ProviderHosts, action, inst)
	return b.frame(protocol.MsgJobOffer, row.ID, payload)
}

// providerDriveEpochForOffer gives both candidate and legacy offers the same
// authority. A publisher retry may supersede a consumed tuple; ordinary
// refreshes retain it. A nil ordinal means this offer grants no generic drive.
//
// An offered tuple is not authority: provider_drive_epoch_start is the only
// grant, and job.AcquireEffectPermit refuses it as busy while any permit is
// held or of unknown completion and while any legacy effect blocker is
// unresolved (an exact legacy tuple stays fenced by its own blocker). The
// offer therefore carries the tuple whatever the lane holds now. Withholding
// it left every paper offered during another paper's drive without a tuple
// for good, because a job_offer is not re-sent: measured 2026-12-10, nine
// delegated jobs, only the first reached the agent.
func (b *Bridge) providerDriveEpochForOffer(row job.Row, action job.HumanAction, events []map[string]any, forceNewEpoch bool) (string, *int64, error) {
	// Manual downloads belong to the operator.
	if action.Kind == manualDownloadActionKind || !b.providerDriveEpochAvailable() {
		return "", nil, nil
	}
	b.providerDriveEpochMu.Lock()
	defer b.providerDriveEpochMu.Unlock()
	attempt, ordinal, ok := b.latestProviderDriveEpoch(row.ID)
	domain := actionSafetyDomain(b.cfg, row, action)
	if job.IsPublisherHandoff(action) {
		// A publisher retry, or the publisher-first offer, must not inherit
		// an earlier resolver epoch or safety domain. A newly offered epoch
		// remains reusable.
		retryAfterEpoch := false
		for _, event := range events {
			if event["kind"] == "browser.publisher_retry_requested" || event["kind"] == job.PublisherFirstEventKind {
				retryAfterEpoch = true
			}
			if event["kind"] == "browser.provider_drive_epoch_offered" {
				retryAfterEpoch = false
			}
		}
		forceNewEpoch = forceNewEpoch || retryAfterEpoch
	} else if b.jobs != nil {
		// The last handoff may be the DOI route, or the same institutional
		// route whose epoch ended terminally. A fresh institutional attempt
		// (adapter upgrade, operator redrive, another institution, or the
		// fallback after a failed publisher-first DOI offer) must not inherit either its
		// provider safety domain or a terminal epoch: the extension keeps
		// `generic_terminal` per epoch, so reusing one reports "this browser
		// attempt is already terminal" (measured 2026-09-23 on ai.jmir.org).
		institutionalRetryPending := false
		for _, event := range events {
			if event["kind"] == "job.retry_requested" {
				detail, _ := event["detail"].(map[string]any)
				switch stringDetail(detail, "reason") {
				case "adapter_upgraded", "operator_redrive", "resolver_fallback", job.PublisherFirstFallbackReason, job.LibKeyFallbackReason, job.OAFallbackReason, job.OAAlternativeReason:
					institutionalRetryPending = true
				}
			}
			if event["kind"] == "browser.provider_drive_epoch_offered" {
				institutionalRetryPending = false
			}
		}
		forceNewEpoch = forceNewEpoch || institutionalRetryPending
		if !institutionalRetryPending {
			if durableDomain := b.latestHandoffSafetyDomain(row.ID); durableDomain != "" {
				domain = durableDomain
			}
		}
	}
	if forceNewEpoch && ok && b.jobs != nil {
		_, _, _, _, previousDomain := providerDriveEpochState(events, providerDriveEpochKey(attempt, ordinal, "generic", "1"))
		if err := b.jobs.S.AppendEvent(context.Background(), row.ID, "browser.provider_drive_epoch_superseded", map[string]any{
			"drive_attempt_id": attempt, "ordinal": ordinal, "strategy": "generic", "revision": "1", "safety_domain": previousDomain,
		}); err != nil {
			return "", nil, fmt.Errorf("record provider drive epoch supersession: %w", err)
		}
		delete(b.downloadDue, row.ID)
	}
	if forceNewEpoch || !ok {
		attempt, ordinal = newMsgID(), 0
		if b.jobs != nil {
			if err := b.jobs.S.AppendEvent(context.Background(), row.ID, "browser.provider_drive_epoch_offered", map[string]any{
				"drive_attempt_id": attempt, "ordinal": ordinal, "strategy": "generic", "revision": "1", "safety_domain": domain,
			}); err != nil {
				return "", nil, fmt.Errorf("record provider drive epoch offer: %w", err)
			}
		}
	}
	return attempt, &ordinal, nil
}

// providerDirectGetResult applies one strict direct observation only when its
// complete daemon-minted tuple still names the current in-flight route.
// providerDirectGetResult settles the exact durable direct_get permit first.
// Projection fences only decide whether the visible browser.direct_route result
// and safety latch are current; they never prevent cleanup of a held permit.
func (b *Bridge) providerDirectGetResult(ctx context.Context, jobID string, p *protocol.ProviderDirectGetResultPayload) error {
	return b.providerDirectGetResultForSession(ctx, jobID, p, true)
}

func (b *Bridge) providerDirectGetResultForSession(ctx context.Context, jobID string, p *protocol.ProviderDirectGetResultPayload, currentHolder bool) error {
	if p == nil || !validDirectResultTuple(p) {
		return nil
	}
	identity := job.EffectPermitIdentity{
		JobID: jobID, Kind: job.EffectKindDirectGet,
		DriveAttemptID: p.DriveAttemptID, Ordinal: p.Ordinal,
		Strategy: "direct_get", Revision: p.RouteRevision,
	}
	permit, err := b.jobs.GetEffectPermitByIdentity(ctx, identity)
	if err != nil {
		return err
	}
	if permit == nil {
		// A pre-permit result can arrive after the legacy epoch was imported
		// and the current permit generation disappeared.  Settle only the
		// exact blocker tuple; never append a result, latch, or successor.
		if legacyErr := b.jobs.SettleLegacyEffectBlocker(ctx, job.LegacyEffectBlockerInput{
			Kind:           job.EffectKindDirectGet,
			JobID:          jobID,
			DriveAttemptID: p.DriveAttemptID,
			Ordinal:        p.Ordinal,
			Strategy:       "direct_get",
			Revision:       p.RouteRevision,
		}); legacyErr != nil && !errors.Is(legacyErr, job.ErrEffectPermitStale) {
			return legacyErr
		}
		return nil
	}
	if permit.Status == job.EffectPermitSettled {
		// A duplicate result must preserve the existing visible projection and
		// must not append another cleanup audit.
		return nil
	}

	current := false
	envelopeInvalid := false
	var candidate routes.Candidate
	var events []map[string]any
	row, rowErr := b.jobs.Get(ctx, jobID)
	if rowErr == nil {
		candidates, candidateErr := b.directRouteCandidates(ctx, *row)
		if candidateErr == nil && p.Ordinal >= 0 && p.Ordinal < int64(len(candidates)) &&
			candidates[p.Ordinal].RouteRevision == p.RouteRevision {
			candidate = candidates[p.Ordinal]
			events, rowErr = b.jobs.Events(ctx, jobID)
			if rowErr == nil {
				attempt, attemptErr := b.jobs.MaterializationAttemptRevision(ctx, jobID)
				if attemptErr == nil && currentHolder && permit.JobAttemptRevision == attempt &&
					permit.BrowserHolderGeneration == int64(b.arbitration.generation()) {
					ordinal, inFlight, _ := directRouteProgress(events, candidates)
					current = inFlight && int64(ordinal) == p.Ordinal &&
						candidate.RouteRevision == p.RouteRevision
					if current {
						// directRouteProgress has already established that this
						// tuple is the current unanswered projection. Keep the
						// exact offered event check here to reject malformed or
						// foreign history.
						offered := false
						for i := len(events) - 1; i >= 0; i-- {
							if events[i]["kind"] != "browser.direct_route" {
								continue
							}
							detail, _ := events[i]["detail"].(map[string]any)
							if intDetail(detail, "ordinal") != int(p.Ordinal) ||
								stringDetail(detail, "route_revision") != p.RouteRevision ||
								stringDetail(detail, "drive_attempt_id") != p.DriveAttemptID {
								continue
							}
							if stringDetail(detail, "phase") == "offered" {
								offered = true
							}
							break
						}
						current = offered
					}
				}
			}
		}
	}

	outcome := p.Outcome
	landing := p.LandingClass
	finalHost := ""
	finalPath := ""
	if current {
		finalHost = strings.ToLower(strings.TrimSpace(p.FinalHost))
		finalPath = p.FinalPath
		if outcome == "success" {
			expectedOrigin, originErr := url.Parse(candidate.AllowedOrigin)
			expectedURL, urlErr := url.Parse(candidate.URL)
			if originErr != nil || urlErr != nil || finalHost == "" ||
				finalHost != strings.ToLower(expectedOrigin.Hostname()) ||
				landing != "pdf" || finalPath == "" || strings.ContainsAny(finalPath, "?#") ||
				finalPath != expectedURL.EscapedPath() {
				outcome = "unknown"
				landing = "unknown"
				finalHost, finalPath = "", ""
				envelopeInvalid = true
			}
		}
	}
	// This event is always URL-free and is the atomic settlement audit. Mark
	// historical cleanup-only observations so the direct-route projection does
	// not mistake them for current visible results.
	resultDetail := map[string]any{
		"route_revision": p.RouteRevision, "ordinal": p.Ordinal,
		"drive_attempt_id": p.DriveAttemptID, "safety_domain": permit.SafetyDomainID,
		"outcome": outcome, "landing_class": landing,
	}
	if redacted := redactProviderDetail(p.Detail); redacted != "" {
		resultDetail["detail"] = redacted
	}
	required := []job.EffectPermitEvent{{Kind: "browser.provider_direct_get_result", Detail: resultDetail}}
	currentEvents := make([]job.EffectPermitEvent, 0, 2)
	if current {
		visible := map[string]any{
			"route_revision": p.RouteRevision, "ordinal": p.Ordinal,
			"drive_attempt_id": p.DriveAttemptID, "safety_domain": permit.SafetyDomainID,
			"phase": "result", "outcome": outcome, "landing_class": landing,
		}
		if finalHost != "" {
			visible["final_host"] = finalHost
		}
		if finalPath != "" {
			visible["final_path"] = finalPath
		}
		if redacted := redactProviderDetail(p.Detail); redacted != "" {
			visible["detail"] = redacted
		}
		if permit.Status != job.EffectPermitSettled {
			currentEvents = append(currentEvents, job.EffectPermitEvent{Kind: "browser.direct_route", Detail: visible})
		}
		if envelopeInvalid && permit.Status != job.EffectPermitSettled {
			currentEvents = append(currentEvents, job.EffectPermitEvent{Kind: providerLatchEventKind, Detail: map[string]any{
				"kind": "no_positive_effects", "safety_domain": permit.SafetyDomainID,
			}})
		}
	} else {
		cleanup := map[string]any{
			"route_revision": p.RouteRevision, "ordinal": p.Ordinal,
			"drive_attempt_id": p.DriveAttemptID, "safety_domain": permit.SafetyDomainID,
			"phase": "result", "outcome": outcome, "landing_class": landing,
			"cleanup_only": true,
		}
		if redacted := redactProviderDetail(p.Detail); redacted != "" {
			cleanup["detail"] = redacted
		}
		required = append(required, job.EffectPermitEvent{Kind: "browser.direct_route", Detail: cleanup})
	}
	settleGeneration := int64(b.arbitration.generation())
	if !currentHolder {
		settleGeneration = -1
	}
	_, _, err = b.jobs.SettleEffectPermit(ctx, job.EffectPermitSettleInput{
		Identity:                       identity,
		RequiredEvents:                 required,
		CurrentAttemptRevision:         permit.JobAttemptRevision,
		CurrentBrowserHolderGeneration: settleGeneration,
		CurrentEvents:                  currentEvents,
	})
	return err
}

func validDirectResultTuple(p *protocol.ProviderDirectGetResultPayload) bool {
	return p.DriveAttemptID != "" && p.Ordinal >= 0 && p.RouteRevision != ""
}

// handoffOutcome records an extension-reported IdP failure on a parked
// handoff. The job stays awaiting_human and the action stays open: the human
// is mid-recovery, and the extension re-drives the handoff tab through the
// resolver itself (re-offering here would duplicate the frame — the offer URL
// is deterministic, and the extension never renavigates an already-tracked
// tab on a repeat job_offer). Unknown jobs or jobs without an open handoff
// are dropped fail-closed.
func (b *Bridge) handoffOutcome(ctx context.Context, jobID string, p *protocol.HandoffOutcomePayload) error {
	actions, err := b.jobs.ListHumanActions(ctx, true)
	if err != nil {
		return err
	}
	open := false
	for _, action := range actions {
		if action.JobID == jobID && action.Kind == handoffActionKind {
			open = true
			break
		}
	}
	if !open {
		return nil
	}
	if p.Outcome == job.HandoffRouteEnded {
		// handle has refused every session but the current holder.
		if err := b.jobs.EndSignInRoute(ctx, jobID, b.arbitration.generation(), p.FinalHost, b.now()); err != nil {
			return err
		}
		b.noteRouteEnded(map[string]bool{jobID: true})
		// The offer this route used no longer spends a transport slot.
		delete(b.materializationOffered, jobID)
		b.materializationScheduleVersion++
		// A holder change marks every paper with a candidate as focused
		// (recoverMaterializationFocus), and focus overrides the hold. Only
		// an open somebody still waits for may keep it.
		events, err := b.jobs.Events(ctx, jobID)
		if err != nil {
			return err
		}
		if pending, _ := explicitOpenPending(events); !pending {
			delete(b.focusPending, jobID)
			delete(b.focusSent, jobID)
		}
		return nil
	}
	if err := b.jobs.S.AppendEvent(ctx, jobID, job.HandoffFailedEvent,
		map[string]any{"outcome": p.Outcome, "final_host": p.FinalHost}); err != nil {
		return err
	}
	return nil
}

// routeEndingOutcome reports whether a provider outcome ends the current
// route attempt and can therefore move the job to its next route.
func routeEndingOutcome(outcome string) bool {
	switch outcome {
	case "no_entitlement", "document_delivery_available", "wrong_work", "ui_changed", "native_viewer_download_required":
		return true
	default:
		return false
	}
}

// fallbackLibraryFirstHandoff hands a library-first job whose library route
// ended without a PDF to its publisher route, once (spec agent-actions-v2
// section 8.2). The publisher route is a new attempt in a fresh action: the
// publisher-first event it records makes providerDriveEpochForOffer
// supersede the library epoch and offer a fresh generic one.
func (b *Bridge) fallbackLibraryFirstHandoff(ctx context.Context, jobID, failure string) (bool, error) {
	detail := app.InstitutionalOpenURLHandoffDetail
	action, err := b.openHandoffForJob(ctx, jobID)
	if err != nil {
		return false, err
	}
	if action != nil {
		if job.IsLibKeyHandoff(action.Detail) {
			row, err := b.jobs.Get(ctx, jobID)
			if err != nil {
				return false, err
			}
			return b.advanceLibKey(ctx, *row, *action, failure)
		}
		if action.Detail == job.OpenURLFallbackDetail {
			detail = action.Detail
		}
	}
	fellBack, err := b.jobs.FallBackToPublisherAfterLibraryFirst(ctx, jobID, detail, failure)
	if err != nil || !fellBack {
		return false, err
	}
	delete(b.offered, jobID)
	delete(b.queuedOffers, jobID)
	delete(b.materializationTracked, jobID)
	return true, nil
}

// fallbackOAHandoff advances a failed OA browser offer to institutional access
// or a failed publisher-first DOI offer to the resolver. The action detail
// identifies the current route, and the publisher-first event prevents a
// second DOI offer.
func (b *Bridge) fallbackOAHandoff(ctx context.Context, jobID, failure string) (bool, error) {
	row, err := b.jobs.Get(ctx, jobID)
	if err != nil {
		return false, err
	}
	if base, ok := b.cfg.OpenURLBaseFor(row.Policy.Resolver); !ok || base == "" {
		return false, nil
	}
	actions, err := b.jobs.ListHumanActions(ctx, true)
	if err != nil {
		return false, err
	}
	for _, action := range actions {
		if action.JobID != jobID || action.Kind != handoffActionKind {
			continue
		}
		if action.Detail == job.PublisherFirstHandoffDetail {
			// The DOI drive has ended. Release its binding before the new
			// attempt: the resolver route gets its own candidate, safety
			// domain and drive epoch rather than the finished DOI attempt's.
			b.retireFinishedProviderBinding(ctx, jobID, failure)
			fellBack, err := b.jobs.FallBackFromPublisherFirstHandoff(ctx, jobID, b.libraryDetail(*row), failure)
			if err != nil || !fellBack {
				return false, err
			}
			delete(b.offered, jobID)
			delete(b.queuedOffers, jobID)
			delete(b.materializationTracked, jobID)
			return true, nil
		}
		target, ok := app.OABrowserHandoffURL(action.Detail)
		if !ok {
			return false, nil
		}
		if !row.Work.HasInstitutionalIdentifier() {
			// The OA URL can still be offered directly, but a failed OA fetch
			// cannot become an institutional request without identity the
			// resolver can consume.
			if err := b.resolveHandoff(ctx, jobID, "resolved"); err != nil {
				return false, err
			}
			if err := b.leaveHandoff(ctx, jobID, job.StateUnavailable, string(job.TerminalReasonNoIdentifier)); err != nil {
				return false, err
			}
			return true, nil
		}
		detail := app.InstitutionalOpenURLHandoffDetail
		if mode := b.cfg.EffectiveAccessMode(row.Policy.AccessMode); mode == config.ModeDelegated {
			detail, err = app.SelectInstitutionalHandoffDetail(ctx, &b.cfg, b.jobs, row, mode)
			if err != nil {
				return false, err
			}
		}
		if detail == app.InstitutionalOpenURLHandoffDetail {
			detail = b.libraryDetail(*row)
		}
		if _, err := b.jobs.OpenHumanAction(ctx, jobID, handoffActionKind, detail, job.HandoffAccess(detail)); err != nil {
			return false, err
		}
		if err := b.jobs.RecordEvent(ctx, jobID, job.OAHandoffFallbackEvent,
			map[string]any{"reason": failure, "route_key": job.OARouteKey(target)}); err != nil {
			return false, err
		}
		if detail != job.PublisherFirstHandoffDetail && routeEndingOutcome(failure) {
			// The library gets its own attempt, as after a diagnosed page
			// failure. Otherwise a second report of the open-access page's
			// refusal spends a library no browser has opened, and the library
			// offer carries the drive epoch that page already finished.
			if err := b.jobs.RecordEvent(ctx, jobID, "job.retry_requested",
				map[string]any{"reason": job.OAFallbackReason, "failure": failure}); err != nil {
				return false, err
			}
			delete(b.materializationTracked, jobID)
		}
		delete(b.offered, jobID)
		delete(b.queuedOffers, jobID)
		return true, nil
	}
	return false, nil
}

// resolveHandoff closes the open openurl_handoff action for a job with the given
// terminal status ("resolved" or "cancelled").
func (b *Bridge) resolveHandoff(ctx context.Context, jobID, status string) error {
	_, err := b.jobs.S.DB().ExecContext(ctx,
		`UPDATE human_actions SET status = ?, resolved_at = ?
		 WHERE job_id = ? AND kind = ? AND status = 'open'`,
		status, store.Now(), jobID, handoffActionKind)
	return err
}

// frame encodes one outbound envelope with a fresh msg_id and a monotonic seq,
// then self-validates it through the strict decoder so a malformed command can
// never leave the daemon.
func (b *Bridge) frame(msgType, jobID string, payload any) (json.RawMessage, error) {
	b.seq++
	env := map[string]any{
		"protocol": protocol.BrowserProtocolVersion,
		"type":     msgType,
		"msg_id":   newMsgID(),
		"seq":      b.seq,
		"payload":  payload,
	}
	if jobID != "" {
		env["job_id"] = jobID
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	msg, err := protocol.DecodeBrowserMessage(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: outbound %s failed self-validation: %w", ErrOutboundFrame, msgType, err)
	}
	if msgType == protocol.MsgJobOffer && b.permissionOffers != nil {
		b.permissionOffers[jobID] = permissionOffer{id: msg.MsgID}
	}
	return raw, nil
}

func (b *Bridge) actionExpiry() time.Duration {
	secs := b.cfg.Browser.ActionExpirySeconds
	if secs <= 0 {
		secs = 1800
	}
	return time.Duration(secs) * time.Second
}

// newMsgID returns a random identifier matching ^[A-Za-z0-9_-]{8,64}$.
func newMsgID() string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	return base64.RawURLEncoding.EncodeToString(buf[:])
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// candidateSafetyDomain names the provider fence a job's browser route will
// actually cross. Every candidate used to be minted with the institution's
// domain, including the ones whose handoff reaches doi.org, and the scheduler's
// sibling anti-join (institutional_scheduler.go) compares exactly this value
// against claims parked in bound/route_issued/navigated. So an open-access
// paper that reached a browser tab suppressed every institutional sibling at
// that library for its claim's lease - measured live 2026-08-23: one
// open-access ChemRxiv preprint held a navigated claim while 22 eligible
// candidates shared its domain, and each fresh claim re-armed that hold.
//
// The open-access domain is the plaintext `oa:<host>` the effect side already
// uses (actionSafetyDomain), so a candidate and its effect permits agree on one
// fence per route instead of disagreeing across two value spaces.
func (b *Bridge) candidateSafetyDomain(ctx context.Context, key []byte, profileID, jobID string) (string, error) {
	institutional := materializationMAC(key, "safety_domain", profileID)
	if b.jobs == nil {
		return institutional, nil
	}
	actions, err := b.jobs.ListOpenHumanActionsForJobs(ctx, []string{jobID})
	if err != nil {
		return "", err
	}
	for _, action := range actions {
		if action.Kind != handoffActionKind {
			continue
		}
		if job.IsPublisherHandoff(action) {
			return publisherSafetyDomain, nil
		}
		url, ok := app.OABrowserHandoffURL(action.Detail)
		if !ok {
			continue
		}
		if domain := hostSafetyDomain("oa", url); domain != "" {
			return domain, nil
		}
	}
	return institutional, nil
}

// truncateRunes cuts to the wire's limit, which counts characters. Adapters
// compare the expected title exactly, so a byte cut would refuse the right page.
func truncateRunes(s string, n int) string {
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}
