// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Package app implements command-independent acquisition use cases. It is the
// only layer that coordinates resolvers, durable jobs, bounded fetching, PDF
// validation, and immutable artifact promotion.
package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"papio/internal/artifact"
	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/delivery"
	"papio/internal/discovery"
	"papio/internal/fetch"
	"papio/internal/hook"
	"papio/internal/hostsuppress"
	"papio/internal/illiad"
	"papio/internal/job"
	"papio/internal/notify"
	"papio/internal/pdf"
	"papio/internal/protocol"
	"papio/internal/redact"
	"papio/internal/resolver"
	"papio/internal/routes"
	"papio/internal/store"
	"papio/internal/syspause"
	"papio/internal/work"
	"papio/internal/zotio"
)

// FetchFunc downloads one live in-memory candidate into the exact, nonexistent
// quarantine path supplied by the app.
type FetchFunc func(context.Context, resolver.Candidate, string) (fetch.Result, error)

// ValidateFunc validates one quarantined file against the requested work.
type ValidateFunc func(context.Context, string, string, work.Work) (pdf.ValidationReport, error)

// SanitizeFunc rewrites a quarantined PDF without its embedded files into dest
// and reports on the rewrite. A nil seam disables sanitizing, which keeps every
// embedded-file PDF parked for review exactly as before.
type SanitizeFunc func(ctx context.Context, path, dest string) (pdf.StructuralReport, error)

// AutoImporter plans and applies one ready job through the Zotio service.
// Implementations must make replays idempotent.
type AutoImporter interface {
	PlanAndApply(context.Context, string) (status, parentKey, attachmentKey string, err error)
}

// MetadataEnricher adds corroborated identifiers to title-only work before
// resolvers use those identifiers to find acquisition candidates.
type MetadataEnricher interface {
	Enrich(context.Context, work.Work) (work.Work, bool, error)
}

// MetadataEnricherEntry binds one metadata source to its policy name. Entries
// are attempted in order, allowing Crossref to remain first while OpenAlex
// rescues title-only works that Crossref does not index.
type MetadataEnricherEntry struct {
	Name     string
	Enricher MetadataEnricher
}

// WorkLookup retrieves discovery metadata for a requested DOI.
type WorkLookup interface {
	LookupWork(context.Context, string) (discovery.DiscoveredWork, error)
}

// PMIDLookup reads the bibliographic record indexed under one PubMed ID. A
// resolver adapter that implements it (Europe PMC) is also the metadata source
// for PMID-only works: matched means the record echoed the requested PMID, so
// its DOI is that PMID's own identifier rather than a search guess.
type PMIDLookup interface {
	LookupPMID(ctx context.Context, pmid string) (work.Work, bool, error)
}

// DOIRegistry reports whether a DOI is registered with the global Handle
// System. The bool is only meaningful when the error is nil: an unreachable
// registry means "unknown", never "unregistered".
type DOIRegistry interface {
	Registered(context.Context, string) (bool, error)
}

// LandingReader fetches a publisher landing page and returns the
// citation_pdf_url it advertises, without the app layer doing any I/O of its
// own. It exists so a permanently failed open-access candidate can fall back
// to the very landing page its own candidate row already carries in
// LandingRedacted (see expandLandingSeeds) instead of an institutional
// handoff the paper never needed.
type LandingReader interface {
	PDFURLFor(ctx context.Context, landingURL string) (string, error)
}

// classifiedAutoImportError is implemented by the bootstrap decorator. It
// keeps Zotio-specific taxonomy out of the application service while allowing
// durable events to retain safe, actionable failure detail.
type classifiedAutoImportError interface {
	ErrorClass() string
	ErrorHint() string
	ErrorHTTPStatus() int
}

// Notification delivery is best effort and never changes domain state.

// ResolverEntry binds an adapter to its policy and estimated metadata-call cost.
type ResolverEntry struct {
	Adapter       resolver.Resolver
	Policy        config.Source
	EstimatedCost float64
}

// Service is the command-independent acquisition service.
type Service struct {
	Config               config.Config
	ResolverAvailability func(context.Context, []string) map[string]int
	// Live, when set, carries the settings a running daemon can adopt without
	// a restart. Config keeps the values the process started with.
	Live *config.Live
	// Credentials supplies resolved runtime policy without modifying Config.
	Credentials interface {
		SourcePolicy(string) config.Source
		InstitutionFor(string) (config.Institution, bool)
	}
	Jobs              *job.Store
	Artifacts         *artifact.Store
	Budgets           *budget.Manager
	Resolvers         []ResolverEntry
	resolverReads     resolverReadGate
	Enricher          MetadataEnricher
	MetadataEnrichers []MetadataEnricherEntry
	Discovery         WorkLookup
	DOIRegistry       DOIRegistry
	LandingReader     LandingReader
	// LibKey answers for profiles in LibKey api mode (ADR-0016). Nil keeps
	// every profile on its OpenURL or keyless LibKey.io route.
	LibKey InstitutionRouter
	// IntegrityNotices receives the notices LibKey reports. Nil keeps them in
	// the job's history only.
	IntegrityNotices IntegrityNotices
	Fetch            FetchFunc
	Validate         ValidateFunc
	Sanitize         SanitizeFunc
	AutoImporter     AutoImporter
	// ZoteroDesktop, when set, lets an import that needs Zotero desktop wait
	// for it instead of failing while it is closed (see zotero_desktop.go).
	ZoteroDesktop ZoteroDesktop
	Notifier      notify.Sink
	// Pause is the daemon-wide acquisition pause. A pass checks it between
	// steps and stops with syspause.ErrPaused, leaving the job where it is.
	// Nil is never paused.
	Pause *syspause.Gate
	// Delivery is ADR-0017's document-delivery/ILL service (Decisions 1,
	// 3A-3C, 4). Nil disables the feature entirely: exhaustedCandidates
	// falls back to its pre-ADR-0017 OpenURL/no_entitlement behavior
	// exactly, byte for byte — the same "unconfigured" contract an
	// institution profile with no document_delivery block gets even when
	// Delivery is set. Bootstrap wiring (constructing this from the daemon's
	// store/config) lives outside this package.
	Delivery *delivery.Service
	// IlliadHTTPClient is the transport internal/illiad uses for every
	// per-request Client this package constructs (one per institution
	// profile, from that profile's document_delivery.base_url/api_key).
	// Defaults to http.DefaultClient in New; tests inject an httptest
	// server's client instead. The transport's own Timeout may be zero:
	// internal/illiad bounds each create/list/read call with its own
	// deadline, so a stalled provider still releases the worker/handler
	// and the submission path reconciles the ambiguous outcome.
	IlliadHTTPClient illiad.HTTPClient
	// ReadyHook, when non-nil with a command, runs the user's on_ready hook
	// once per ready transition. Nil disables it.
	ReadyHook *hook.Runner
	// ManagedFilingFolder enables the replay-safe folder destination.
	ManagedFilingFolder string
	// hookWG tracks automatic and manual on_ready runs so shutdown can drain
	// them before the store closes (DrainHooks). Only beginReadyHook registers
	// (under hookMu) and only endReadyHook releases, so admission and
	// registration are one atomic step.
	hookWG sync.WaitGroup
	// hookMu protects hookInFlight, which admits at most one automatic or
	// manual filing run per job.
	hookMu       sync.Mutex
	hookInFlight map[string]struct{}
	hookCtx      context.Context
	hookCancel   context.CancelFunc
	hooksClosing bool

	// desktop is the in-memory Zotero desktop presence (zotero_desktop.go).
	desktop zoteroDesktopState
	// importPassMu keeps the maintenance tick's import-retry pass and the
	// one the Zotero watcher starts from overlapping.
	importPassMu    sync.Mutex
	importScanAfter string // last job inspected, protected by importPassMu
	// importMu protects importInFlight, which admits one import of a job at
	// a time: the inline import after `ready` does not take importPassMu.
	importMu       sync.Mutex
	importInFlight map[string]struct{}
	// afterClaimImport, when non-nil, runs after autoImportReady claims the
	// job's import and before it re-reads the disposition. Tests use it to
	// land an archive deterministically inside the claim window; production
	// leaves it nil.
	afterClaimImport func(jobID string)

	RetryDelay time.Duration
	Now        func() time.Time
	// deferredMu guards deferredCauses and deferredDelay, the per-process
	// memory that keeps unknown-presence deferrals quiet and escalating:
	// deferredCauses records why each deferred publication row waits
	// so maintenance does not log one line per row per pass forever, and
	// deferredDelay tracks the current backoff per job so a permanently
	// broken filesystem parks longer instead of cycling at a fixed delay.
	// Both reset when the row settles.
	deferredMu     sync.Mutex
	deferredCauses map[string]string
	deferredDelay  map[string]time.Duration
	// suppression is the host-aware daemon fetch suppression rule
	// (ADR-0031). Nil disables it: fetchCandidates fetches everything.
	// EnableHostSuppression wires it; suppressionMu guards the one-time
	// startup rebuild (suppressionLoaded) and the SET of finished attempt
	// ids it counted (suppressionCounted). A live fold for an id in that set
	// is the same committed row and is skipped, so each row counts once even
	// when attempts finish out of order.
	suppression        *hostsuppress.Tracker
	suppressionMu      sync.Mutex
	suppressionLoaded  bool
	suppressionCounted map[int64]struct{}
}

func (s *Service) sourcePolicy(name string) config.Source {
	if s.Credentials != nil {
		return s.Credentials.SourcePolicy(name)
	}
	return s.Config.SourcePolicy(name)
}

func (s *Service) institutionFor(name string) (config.Institution, bool) {
	if s.Credentials != nil {
		return s.Credentials.InstitutionFor(name)
	}
	return s.Config.InstitutionFor(name)
}

// SubmitOptions keeps explicit retry intent at the application boundary so
// callers cannot accidentally create parallel live acquisition attempts.
type SubmitOptions struct {
	once       bool
	AutoImport *bool
	Force      bool
	// RecheckOf marks daemon maintenance that replaces one unavailable job.
	// The job store records its event atomically with the new queued job.
	RecheckOf         string
	RecheckWindowDays int
	recheckTags       []string // Already merged and validated on the original submission.
	// Consumer names the caller for its own accounting. Empty records no
	// attribution rather than a placeholder one, and a submission that matches
	// an in-flight job does not overwrite the attribution that job was queued
	// with.
	//
	// It is a label the caller supplies for itself. papio does not authenticate
	// it, cannot verify it, and it is NOT a rights input: it must never be read
	// as the entitlement holder or as an acquiring principal, the same refusal
	// ADR-0009 Decision 3 places on the transport principal. papio authenticates
	// nobody and holds no institutional credential.
	Consumer string
	// QueueClass is the scheduling class the calling surface maps to. Empty means
	// background for once-only and recheck submissions, and normal otherwise. It
	// is set by daemon code only: no request field or RPC param reaches it.
	QueueClass job.QueueClass
}

// queueClass resolves the class a submission is queued under.
func (o SubmitOptions) queueClass() job.QueueClass {
	switch {
	case o.QueueClass != "":
		return o.QueueClass
	case o.once || o.RecheckOf != "":
		return job.QueueBackground
	default:
		return job.QueueNormal
	}
}

// SubmitResult lets callers distinguish a newly queued job from an in-flight
// job that already owns the requested work.
type SubmitResult struct {
	JobID    string
	Existing bool
}

// ErrReadyHookNotConfigured means manual filing has no configured command.
var ErrReadyHookNotConfigured = errors.New("[hooks] on_ready is not configured")

// UnfiledFilter selects which incomplete filing outcomes to return.
type UnfiledFilter string

const (
	UnfiledFailed  UnfiledFilter = "failed"
	UnfiledMissing UnfiledFilter = "missing"
	UnfiledAll     UnfiledFilter = "all"
)

// RefileResult is one synchronous manual on_ready hook outcome.
type RefileResult struct {
	JobID      string `json:"job_id"`
	Status     string `json:"status"`
	ExitCode   int    `json:"exit_code"`
	DurationMS int64  `json:"duration_ms"`
}

// UnfiledJob projects the newest on_ready event for one ready or imported job.
type UnfiledJob struct {
	JobID         string `json:"job_id"`
	State         string `json:"state"`
	Title         string `json:"title"`
	DOI           string `json:"doi,omitempty"`
	Filing        string `json:"filing"`
	LastStatus    string `json:"last_status,omitempty"`
	LastExitCode  int    `json:"last_exit_code"`
	LastAttemptAt string `json:"last_attempt_at,omitempty"`
	Attempts      int    `json:"attempts"`
}

// New constructs a service and applies safe timing defaults.
func New(cfg config.Config, jobs *job.Store, artifacts *artifact.Store, budgets *budget.Manager) *Service {
	hookCtx, hookCancel := context.WithCancel(context.Background())
	return &Service{
		Config: cfg, Jobs: jobs, Artifacts: artifacts, Budgets: budgets,
		RetryDelay: 30 * time.Second, Now: time.Now,
		IlliadHTTPClient: http.DefaultClient,
		hookCtx:          hookCtx, hookCancel: hookCancel,
	}
}

// Submit strictly validates and canonicalizes a WorkRequest before creating or
// reusing its durable job. Config access_mode is always required; an optional
// request override is then snapshotted explicitly.
func (s *Service) Submit(ctx context.Context, wr protocol.WorkRequest) (string, error) {
	return s.SubmitAs(ctx, job.PrincipalUnknown, wr)
}

// SubmitAs creates or reuses a durable job while recording the principal whose
// entitlement initiated the acquisition.
func (s *Service) SubmitAs(ctx context.Context, principal job.Principal, wr protocol.WorkRequest) (string, error) {
	result, err := s.SubmitWithOptionsAs(ctx, principal, wr, SubmitOptions{})
	if err != nil {
		return "", err
	}
	return result.JobID, nil
}

// SubmitWithAutoImport behaves like Submit while applying an optional per-job
// auto-import override. A nil override preserves the config default.
func (s *Service) SubmitWithAutoImport(ctx context.Context, wr protocol.WorkRequest, autoImport *bool) (string, error) {
	result, err := s.SubmitWithOptionsAs(ctx, job.PrincipalUnknown, wr, SubmitOptions{AutoImport: autoImport})
	if err != nil {
		return "", err
	}
	return result.JobID, nil
}

// SubmitOnceWithAutoImport retains the chosen job across terminal states and
// lost replies. It is for durable watches and campaigns, not ordinary retries.
func (s *Service) SubmitOnceWithAutoImport(ctx context.Context, wr protocol.WorkRequest, autoImport *bool) (string, error) {
	result, err := s.SubmitWithOptionsAs(ctx, job.PrincipalUnknown, wr, SubmitOptions{AutoImport: autoImport, once: true})
	return result.JobID, err
}

// SubmitOnceInteractive is SubmitOnceWithAutoImport for one work a person chose
// by itself, such as the published version a notice offers.
func (s *Service) SubmitOnceInteractive(ctx context.Context, wr protocol.WorkRequest, autoImport *bool) (string, error) {
	result, err := s.SubmitWithOptionsAs(ctx, job.PrincipalUnknown, wr, SubmitOptions{AutoImport: autoImport, once: true, QueueClass: job.QueueInteractive})
	return result.JobID, err
}

// SubmitWithOptions returns Existing when an in-flight job already owns the
// canonical work. Force deliberately creates a fresh request instead.
func (s *Service) SubmitWithOptions(ctx context.Context, wr protocol.WorkRequest, options SubmitOptions) (SubmitResult, error) {
	return s.SubmitWithOptionsAs(ctx, job.PrincipalUnknown, wr, options)
}

// InvalidRequestError marks a submit refusal caused by the request itself: a
// failed validation, an unknown resolver profile, a bad consumer label or a bad
// recheck window. Its text names the problem and holds no secrets, so the API
// reports it as invalid_argument with the message. Every other submit failure
// (a store error, for instance) stays a plain error.
type InvalidRequestError struct{ Err error }

func (e *InvalidRequestError) Error() string { return e.Err.Error() }
func (e *InvalidRequestError) Unwrap() error { return e.Err }

// SubmitWithOptionsAs is SubmitWithOptions with explicit durable provenance.
func (s *Service) SubmitWithOptionsAs(ctx context.Context, principal job.Principal, wr protocol.WorkRequest, options SubmitOptions) (SubmitResult, error) {
	if err := wr.Validate(); err != nil {
		return SubmitResult{}, &InvalidRequestError{Err: err}
	}
	mode, err := s.Config.RequireAccessMode()
	if err != nil {
		return SubmitResult{}, err
	}
	// Narrow-only: see config.NarrowAccessMode. The snapshot below therefore
	// records the mode that will actually govern, so diagnose does not report an
	// override that the daemon declined to honour.
	mode = s.Config.NarrowAccessMode(mode, wr.AccessModeOverride)
	w, raw, err := canonicalWork(wr)
	if err != nil {
		return SubmitResult{}, &InvalidRequestError{Err: err}
	}
	resolverName := strings.TrimSpace(wr.Resolver)
	automatic := resolverName == "" && mode == config.ModeDelegated
	if resolverName == "" {
		resolverName = strings.TrimSpace(s.Config.Browser.DefaultResolver)
	}
	if resolverName != "" {
		if _, ok := s.Config.OpenURLBaseFor(resolverName); !ok {
			names := s.Config.ResolverNames()
			if len(names) == 0 {
				return SubmitResult{}, &InvalidRequestError{Err: fmt.Errorf("unknown resolver %q (configured profiles: none)", resolverName)}
			}
			return SubmitResult{}, &InvalidRequestError{Err: fmt.Errorf("unknown resolver %q (configured profiles: %s)", resolverName, strings.Join(names, ", "))}
		}
	}
	var choices []string
	if automatic {
		names := s.Config.ResolverNames()
		if len(names) > 1 || len(names) == 1 && names[0] != "default" {
			choices = names
			resolverName = s.PreferredResolver(ctx, w, names)
		}
	}
	desired := wr.DesiredVersion
	if desired == "" {
		desired = "any"
	}
	auto := s.Config.Zotio.AutoImport
	if options.AutoImport != nil {
		auto = *options.AutoImport
	}
	tags := options.recheckTags
	if options.RecheckOf == "" {
		// The config and request limits apply independently, before the union.
		tags = protocol.NormalizeTags(s.Config.Zotio.ImportTags, wr.Tags)
	}
	pol := job.Policy{
		AccessMode: mode, DesiredVersion: desired, Resolver: resolverName, MaxCostUSD: wr.MaxCostUSD,
		ResolverChoices: choices,
		SourcesAllow:    append([]string(nil), wr.SourcesAllow...),
		SourcesDeny:     append([]string(nil), wr.SourcesDeny...),
		FetchMaxBytes:   s.Config.Fetch.MaxBytes,
		AutoImport:      auto,
		Collection:      strings.TrimSpace(wr.Collection),
		ImportTags:      tags,
	}
	consumer, err := validConsumer(options.Consumer)
	if err != nil {
		return SubmitResult{}, &InvalidRequestError{Err: err}
	}
	who := job.Attribution{Principal: principal, Consumer: consumer, QueueClass: options.queueClass()}
	var created job.CreateResult
	if options.RecheckOf != "" {
		if options.RecheckWindowDays <= 0 {
			return SubmitResult{}, &InvalidRequestError{Err: errors.New("unavailable recheck window must be positive")}
		}
		created, err = s.Jobs.CreateRecheckRequestForWork(ctx, wr.RequestID, w, wr.ZotioItemKey, wr.Collection, pol, raw,
			who, options.RecheckOf, options.RecheckWindowDays)
	} else if options.once {
		created, err = s.Jobs.CreateOnceRequestForWork(ctx, wr.RequestID, w, wr.ZotioItemKey, wr.Collection, pol, raw,
			who)
	} else {
		created, err = s.Jobs.CreateRequestForWork(ctx, wr.RequestID, w, wr.ZotioItemKey, wr.Collection, pol, raw,
			who, options.Force)
	}
	if err != nil {
		return SubmitResult{}, err
	}
	return SubmitResult{JobID: created.JobID, Existing: created.Existing}, nil
}

func canonicalWork(wr protocol.WorkRequest) (work.Work, map[string]string, error) {
	w := work.Work{Title: wr.Title, Authors: append([]string(nil), wr.Authors...), Year: wr.Year}
	raw := make(map[string]string)
	if wr.Identifiers == nil {
		return w, raw, nil
	}
	var err error
	for _, item := range []struct {
		kind string
		raw  string
		dst  *string
		norm func(string) (string, error)
	}{
		{"doi", wr.Identifiers.DOI, &w.DOI, work.NormalizeDOI},
		{"pmid", wr.Identifiers.PMID, &w.PMID, work.NormalizePMID},
		{"pmcid", wr.Identifiers.PMCID, &w.PMCID, work.NormalizePMCID},
		{"arxiv", wr.Identifiers.ArXiv, &w.ArXiv, work.NormalizeArXiv},
		{"isbn", wr.Identifiers.ISBN, &w.ISBN, work.NormalizeISBN},
		{"openalex", wr.Identifiers.OpenAlex, &w.OpenAlex, work.NormalizeOpenAlex},
	} {
		if item.raw == "" {
			continue
		}
		*item.dst, err = item.norm(item.raw)
		if err != nil {
			return work.Work{}, nil, fmt.Errorf("normalizing %s: %w", item.kind, err)
		}
		raw[item.kind] = item.raw
	}
	return w, raw, nil
}

// Process executes one already-leased runnable job until it reaches ready,
// unavailable, a retry wait, or a human-review state. Live URLs and headers
// never escape this call; unprepared fetching/validating work rewinds to
// resolving after a crash because bearer URLs are never reused, while a
// prepared publication retains its validating intent and is reconciled and
// finalized directly (and may reach ready) without re-resolving.
func (s *Service) Process(ctx context.Context, row *job.Row) (err error) {
	if row == nil {
		return errors.New("nil job")
	}
	if s.Fetch == nil || s.Validate == nil {
		return errors.New("acquisition service is missing fetch/validation dependencies")
	}
	if s.Now == nil {
		s.Now = time.Now
	}
	if s.RetryDelay <= 0 {
		s.RetryDelay = 30 * time.Second
	}
	claimant := row.LeaseOwner
	if err := s.reconcilePreparedPublicationsForOwner(ctx, row.ID, claimant); err != nil {
		return err
	}
	if prepared, err := s.Jobs.PreparedPublications(ctx, row.ID); err != nil {
		return err
	} else if len(prepared) != 0 {
		return nil
	}
	row, err = s.Jobs.Get(ctx, row.ID)
	if err != nil {
		return err
	}
	if row.State == job.StateReady {
		return s.recoverMissingReadyHook(ctx, row)
	}
	// A lease revoked since the claim (a transition cleared it, or another
	// worker took the job) leaves nothing for this caller to run: whoever now
	// owns the job runs it, and acting here would run it twice.
	if row.LeaseOwner != claimant {
		return nil
	}

	jobID := row.ID
	defer func() {
		err = s.settleCancelledPass(ctx, jobID, s.settleUnpromotedPublication(ctx, claimant, err))
	}()

	// Attribute every credit this pass spends to this job. Set once here, at
	// the top of the pass, so resolve, enrichment, discovery and the sibling
	// hop all charge the same fair-share row without any of them carrying a
	// job id in its signature.
	ctx = budget.WithJobID(ctx, row.ID)

	if err := s.Pause.Check(ctx); err != nil {
		return err
	}
	switch row.State {
	case job.StateQueued, job.StateRetryWait:
		err = s.Jobs.Transition(ctx, row.ID, row.State, job.StateResolving,
			map[string]any{"reason": "scheduler_dispatch"})
		if err != nil {
			return err
		}
		row, err = s.Jobs.Get(ctx, row.ID)
		if err != nil {
			return err
		}
	case job.StateResolving:
		// Normal after startup recovery.
	case job.StateFetching:
		reused, err := s.reuseAcceptedReview(ctx, row)
		if err != nil {
			return err
		}
		if reused {
			return nil
		}
		fallthrough
	case job.StateValidating:
		// A caller that skipped startup recovery cannot safely reuse a bearer URL.
		if err := s.Jobs.Transition(ctx, row.ID, row.State, job.StateResolving,
			map[string]any{"reason": "missing_live_candidate_after_recovery"}); err != nil {
			return err
		}
		row, err = s.Jobs.Get(ctx, row.ID)
		if err != nil {
			return err
		}
	default:
		return nil // terminal and parked human states are not runnable
	}
	// Recovery may have rewound a job whose review was just accepted. The
	// reviewed file is still the answer, so promote it before the cleanup below
	// would delete it.
	if reused, err := s.resumeAcceptedReview(ctx, row); err != nil || reused {
		return err
	}
	// Runnable jobs cannot retain a user-review file unless an accepted identity
	// review still binds a verified quarantined PDF for promotion. All other
	// contents belong to a crashed attempt rewound before fresh resolver URLs.
	if err := s.Artifacts.CleanQuarantine(row.ID); err != nil {
		return err
	}

	anchor, err := s.Jobs.SubmittedIdentity(ctx, row.ID)
	if err != nil {
		return err
	}
	// An incorrect submitted DOI can hit a perfectly valid cache entry for
	// another paper. Check the supplied citation before any DOI fast path.
	if settled, err := s.checkCitation(ctx, row, anchor, nil); err != nil || settled {
		return err
	}
	// Resolver order step 1: verified local content-addressed cache.
	// Requires a submitted/verified DOI on the immutable anchor — not merely a
	// DOI row.Work may have picked up from a later resolver pass.
	if row.Work.DOI != "" && !correctedDOI(anchor) && anchor.AnchorAllowsDOICache(row.Work.DOI) {
		cached, source, err := s.Jobs.FindArtifactByDOI(ctx, row.Work.DOI)
		if err != nil {
			return err
		}
		if cached != nil {
			needsByline, err := s.requiresByline(ctx, row.ID, anchor)
			if err != nil {
				return err
			}
			if needsByline {
				cached = nil
			}
		}
		if cached != nil && s.Artifacts.Verify(cached.SHA256) == nil {
			// A cache hit skips resolve(), which is where enrichDOIWork normally
			// runs, so a DOI-only work would reach `ready` carrying no citation
			// record and could never be exported to the library. Enrich here
			// rather than before the lookup: on a miss, resolve() performs it
			// with proper retry-budget accounting, and this branch cannot
			// re-charge the lookup on a later pass because the job goes `ready`.
			if _, err := s.enrichDOIWork(ctx, row); err != nil {
				return err
			}
			// Carry the source acquisition's candidate: these bytes are its
			// bytes, so its licence and access basis are the honest provenance
			// of this job's artifact. Recording it also replaces any stale
			// selection this job carried in from a rejected earlier attempt,
			// which a bare WithArtifact transition would preserve (ADR-0007).
			detail := map[string]any{"source": "cache", "sha256": cached.SHA256}
			opts := []job.TransitionOpt{job.WithArtifact(cached.SHA256)}
			if source != nil {
				detail["provenance_candidate_id"] = source.ID
				opts = append(opts, job.WithCandidate(source.ID))
			}
			if err := s.Jobs.Transition(ctx, row.ID, job.StateResolving, job.StateReady, detail, opts...); err != nil {
				return err
			}
			s.autoImportReady(ctx, row)
			s.runReadyHook(ctx, row, cached.SHA256)
			return nil
		}
	}

	live, plan, err := s.resolve(ctx, row)
	if err != nil {
		return err
	}
	row, err = s.Jobs.Get(ctx, row.ID)
	if err != nil {
		return err
	}
	if row.State != job.StateResolving {
		return nil
	}
	if len(live) == 0 {
		if plan.hasClosedSourceGate() {
			// A resolver can be gated before it recreates the candidate map.
			// Preserve an existing OA row as evidence that this is a gated OA
			// route, not an exhausted work.
			oa, err := s.hasOpenAccessCandidate(ctx, row.ID)
			if err != nil {
				return err
			}
			if oa {
				plan.observeOpenAccessCandidate()
			}
		}
		if !plan.empty() {
			return s.parkForRetry(ctx, row, job.StateResolving, plan,
				map[string]any{"reason": "resolver_temporarily_unavailable"},
				job.TerminalReasonTemporarySourceFailuresDidNotClear, "")
		}
		return s.exhaustedCandidates(ctx, row, job.StateResolving, "no_legal_candidates", job.TerminalReasonNoLegalCandidates, "")
	}

	if err := s.Jobs.Transition(ctx, row.ID, job.StateResolving, job.StateFetching,
		map[string]any{"candidates": len(live)}); err != nil {
		return err
	}
	row, err = s.Jobs.Get(ctx, row.ID)
	if err != nil {
		return err
	}
	return s.fetchCandidates(ctx, row, live, plan)
}

// hasOpenAccessCandidate reports whether this job already has a runnable OA
// candidate row. Invalid and skipped rows are exhausted evidence, not a gate.
func (s *Service) hasOpenAccessCandidate(ctx context.Context, jobID string) (bool, error) {
	var found int
	err := s.Jobs.S.DB().QueryRowContext(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM candidates
			WHERE job_id = ? AND access_basis = ?
			  AND status IN ('pending', 'retryable', 'fetching')
		)`, jobID, resolver.AccessOpen).Scan(&found)
	return found != 0, err
}

// reuseAcceptedReview promotes the exact bytes a human accepted, rather than
// issuing a fresh resolver URL that may no longer identify the same candidate.
func (s *Service) reuseAcceptedReview(ctx context.Context, row *job.Row) (bool, error) {
	binding, err := s.Jobs.AcceptedReviewBinding(ctx, row.ID)
	if err != nil {
		return false, err
	}
	if binding == nil {
		return false, nil
	}
	result, ok := reviewedFetchResult(binding)
	if !ok {
		return false, nil
	}
	stored, err := s.Jobs.GetCandidate(ctx, binding.CandidateID)
	if err != nil {
		return false, err
	}
	// A browser-adopted candidate accepted before papio stopped synthesizing
	// versions still carries that claim: the human confirmed the bytes are the
	// right work, never which version they are (ADR-0007). Resolver candidates
	// keep their version — theirs came from the source, not from a guess.
	if stored.Source == "browser" && stored.Version != resolver.VersionUnknown {
		if err := s.Jobs.MarkCandidateVersionUnobserved(ctx, stored.ID); err != nil {
			return false, err
		}
		stored.Version = resolver.VersionUnknown
	}
	if err := s.Jobs.Transition(ctx, row.ID, job.StateFetching, job.StateValidating,
		map[string]any{"reason": "review_accepted_reuse", "candidate_id": stored.ID, "source": stored.Source},
		job.WithCandidate(stored.ID)); err != nil {
		err = s.settleFetchConflict(ctx, row.ID, 0, err)
		return err == nil, err
	}
	accepted, parked, err := s.validateCandidate(ctx, row, stored, result)
	if err != nil {
		return false, err
	}
	return accepted || parked, nil
}

// resumeAcceptedReview promotes the file of an accepted review for a job that
// crash or restart recovery rewound to resolving. It leaves the job alone
// unless the reviewed bytes are still in quarantine, unchanged. When they are
// not promoted after all, the job is back in resolving for a normal pass.
func (s *Service) resumeAcceptedReview(ctx context.Context, row *job.Row) (bool, error) {
	binding, err := s.Jobs.AcceptedReviewBinding(ctx, row.ID)
	if err != nil || binding == nil {
		return false, err
	}
	if _, ok := reviewedFetchResult(binding); !ok {
		return false, nil
	}
	if err := s.Jobs.Transition(ctx, row.ID, job.StateResolving, job.StateFetching,
		map[string]any{"reason": "review_accepted_resume"}); err != nil {
		err = s.settleFetchConflict(ctx, row.ID, 0, err)
		return err == nil, err
	}
	reused, err := s.reuseAcceptedReview(ctx, row)
	if err != nil || reused {
		return reused, err
	}
	if err := s.Jobs.Transition(ctx, row.ID, job.StateFetching, job.StateResolving,
		map[string]any{"reason": "missing_live_candidate_after_recovery"}); err != nil {
		err = s.settleFetchConflict(ctx, row.ID, 0, err)
		return err == nil, err
	}
	return false, nil
}

// reviewedFetchResult verifies the review binding without loading a PDF into
// memory before it is passed to the normal validation and promotion path.
func reviewedFetchResult(binding *job.HumanActionBinding) (fetch.Result, bool) {
	info, err := os.Stat(binding.QuarantinePath)
	if err != nil || !info.Mode().IsRegular() {
		return fetch.Result{}, false
	}
	file, err := os.Open(binding.QuarantinePath)
	if err != nil {
		return fetch.Result{}, false
	}
	defer func() { _ = file.Close() }()

	sum := sha256.New()
	if _, err := io.Copy(sum, file); err != nil {
		return fetch.Result{}, false
	}
	if !strings.EqualFold(hex.EncodeToString(sum.Sum(nil)), binding.QuarantineSHA256) {
		return fetch.Result{}, false
	}
	return fetch.Result{
		TempPath: binding.QuarantinePath, SHA256: binding.QuarantineSHA256, SizeBytes: info.Size(),
		SniffedMIME: "application/pdf", ContentType: "application/pdf",
	}, true
}

// acquirePolicies lists the quota identities a source may call under, in
// preference order. Only OpenAlex has a keyless fallback tier worth using
// (help.openalex.org/api/authentication: casual use works with no key, free);
// other keyed sources have no comparable anonymous tier, so the fallback is
// deliberately not generic.
func acquirePolicies(name string, policy config.Source) []config.Source {
	if name == config.SourceOpenAlex && strings.TrimSpace(policy.APIKey) != "" {
		anon := policy
		anon.APIKey = ""
		return []config.Source{policy, anon}
	}
	return []config.Source{policy}
}

// anonymousIfFallback marks the adapter call when admission fell back from the
// configured keyed identity to the keyless one, so the adapter omits its API
// key and the request is metered against the identity that admitted it.
func anonymousIfFallback(ctx context.Context, configured, chosen config.Source) context.Context {
	if chosen.APIKey == "" && configured.APIKey != "" {
		return resolver.WithAnonymousCredentials(ctx)
	}
	return ctx
}

// A budget wait can outlast a pause request. The pause check itself can
// block on the store and return a cached answer after cancellation.
func (s *Service) checkResolverCall(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	paused := s.Pause.Check(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	return paused
}

// Check again at the adapter boundary, not just before admission.
func (s *Service) checkResolverAttempt(ctx context.Context, attempt int64) error {
	err := s.checkResolverCall(ctx)
	if err == nil {
		return nil
	}
	if !errors.Is(err, syspause.ErrPaused) {
		s.settleCancelledAttempt(ctx, attempt, "cancelled", "context_cancelled")
		return err
	}
	if finishErr := s.Jobs.FinishAttempt(context.WithoutCancel(ctx), attempt, "cancelled", 0, "paused"); finishErr != nil {
		return finishErr
	}
	return err
}

func (s *Service) resolve(ctx context.Context, row *job.Row) (map[string]resolver.Candidate, retryPlan, error) {
	var plan retryPlan
	// One read for the whole pass: the anchor is immutable, and both the
	// enrichment write below and the promotion gate at the end of this
	// function must judge against the same attested identity.
	anchor, err := s.Jobs.SubmittedIdentity(ctx, row.ID)
	if err != nil {
		return nil, plan, err
	}
	// PMID or PMCID first: a DOI it adopts is what enrichDOIWork, the resolvers, and a
	// later institutional OpenURL (rft_id=info:doi/...) all key on.
	enrichPMIDPlan, err := s.enrichPMIDWork(ctx, row, anchor)
	if err != nil {
		return nil, plan, err
	}
	plan.merge(enrichPMIDPlan)
	if err := s.Pause.Check(ctx); err != nil {
		return nil, plan, err
	}
	enrichDOIPlan, err := s.enrichDOIWork(ctx, row)
	if err != nil {
		return nil, plan, err
	}
	plan.merge(enrichDOIPlan)
	if err := s.Jobs.ResetCandidates(ctx, row.ID); err != nil {
		return nil, plan, err
	}
	enrichPlan, err := s.enrich(ctx, row, anchor)
	if err != nil {
		return nil, plan, err
	}
	plan.merge(enrichPlan)
	all, err := s.resolveSources(ctx, row, &plan)
	if err != nil {
		return nil, plan, err
	}

	var searchedBasis string
	if len(all) == 0 && strings.TrimSpace(row.Work.DOI) != "" {
		// A pending ordinary TEMPORARY retry means the primary sources get
		// their next attempt before the ten-credit fuzzy search is worth
		// asking. Note what this does and does not check: a pass held back
		// only by a durable source gate has no temporary failure, so it
		// satisfies the first arm and the search may run even though that
		// gated source will get another opportunity later. That is
		// deliberate for now — it matches siblingHop's caller exactly, and
		// the per-basis marker bounds it to one search per question — but
		// "necessary" here means "no ordinary retry is pending", not "nothing
		// else could possibly succeed". The typed relations run either way.
		// Only PROVEN exhaustion is a permit: an unreadable history must not
		// authorize the expensive search, even though the same unknown does
		// settle the job elsewhere. The error is deliberately consumed here
		// rather than propagated — a permit that cannot be established is
		// simply absent, and the pass continues without the search.
		exhausted, exhaustionErr := s.retryBudgetExhaustedProven(ctx, row.ID)
		if exhaustionErr != nil {
			exhausted = false
		}
		atBoundary := plan.atSiblingSearchBoundary(exhausted)
		siblings, siblingPlan, basis, err := s.resolveSiblings(ctx, row, atBoundary)
		if err != nil {
			return nil, plan, err
		}
		all = append(all, siblings...)
		plan.merge(siblingPlan)
		searchedBasis = basis
	}
	all, err = s.appendLibKeyCandidate(ctx, row, plan, all)
	if err != nil {
		return nil, plan, err
	}

	ranked, evidence := resolver.Rank(row.Policy.DesiredVersion, all)

	// Promotion gate (after enrich/resolver loops above): typed budget-refusal
	// observations park the pass but never bypass this gate. A mixed pass may
	// carry a closed source gate while still ranking candidates, and only
	// AuthorityExactEcho may durably adopt identity fields from them.
	// Sparse-anchor disposition (below) runs after promotion:
	// title-only attested anchors may list candidates, but candidate-derived
	// facts cannot verify canonical identity without independent authority.
	resolved := accumulatePromotedIdentity(row.Work, ranked)
	if !sameWorkIdentity(resolved, row.Work) {
		updated, err := s.Jobs.FillWorkMetadata(ctx, row.ID, resolved)
		if err != nil {
			return nil, plan, err
		}
		row.Work = updated.Work
	}
	if confirmsPMCID(row.Work, all) {
		if err := s.Jobs.VerifyPMCID(ctx, row.ID, row.Work.PMCID); err != nil {
			return nil, plan, err
		}
	}
	// After promotion, so a DOI this pass adopted is covered too.
	if err := s.enrichWorkType(ctx, row); err != nil {
		return nil, plan, err
	}

	if anchor.InsufficientIdentityAuthority() && len(ranked) > 0 {
		if err := s.settleInsufficientIdentity(ctx, row, job.StateResolving); err != nil {
			return nil, plan, err
		}
		return map[string]resolver.Candidate{}, plan, nil
	}

	// After promotion: location memory orders fetches, never identity evidence.
	s.preferVerifiedLocations(ctx, row.ID, ranked, evidence)
	persisted, live := candidateRows(row, ranked, evidence)
	if _, err := s.Jobs.InsertCandidates(ctx, row.ID, persisted); err != nil {
		return nil, plan, err
	}
	if searchedBasis != "" {
		s.recordSiblingSearch(ctx, row.ID, searchedBasis)
	}
	return live, plan, nil
}

// candidateRows converts ranked candidates into their persisted (redacted)
// rows and the in-memory live map keyed for fetch-time lookup.
//
// This is the single ingestion point for resolver-produced candidates: the
// resolve loop, the sibling hop and landing-seed expansion all persist
// through here, so the http -> https upgrade lives here and nowhere else. A
// resolver that produces an http:// candidate (or landing) URL has it tried
// as its https:// form instead: the daemon refuses http before any request,
// so the http form would only ever end blocked. The url_key, dedupe and
// redaction are all computed from the upgraded URL below, and the upgrade is
// recorded in the persisted rank evidence where candidate provenance already
// lives (following the derived=citation_pdf_url precedent).
func candidateRows(row *job.Row, ranked []resolver.Candidate, evidence []string) ([]job.Candidate, map[string]resolver.Candidate) {
	persisted := make([]job.Candidate, 0, len(ranked))
	live := make(map[string]resolver.Candidate, len(ranked))
	for i, c := range ranked {
		c, _ = resolver.UpgradeHTTP(c)
		key := c.Key()
		live[key] = c
		persisted = append(persisted, job.Candidate{
			JobID: row.ID, Source: c.Source, URLRedacted: redact.URL(c.URL), URLKey: key,
			LandingRedacted: redact.URL(c.Landing), Version: c.Version, AccessBasis: c.AccessBasis,
			ReuseLicense: c.ReuseLicense, ExpectedMIME: c.ExpectedMIME, CostUSD: c.CostUSD,
			Direct: c.Direct, IdentityConfidence: c.IdentityConfidence, RankEvidence: rankEvidenceWithUpgrades(evidence[i], c), Rank: i,
		})
	}
	return persisted, live
}

// rankEvidenceWithUpgrades carries the http -> https upgrade markers from a
// candidate's in-memory evidence into its persisted rank evidence string.
func rankEvidenceWithUpgrades(rankEvidence string, c resolver.Candidate) string {
	for _, e := range c.Evidence {
		if e == resolver.UpgradeEvidenceURL || e == resolver.UpgradeEvidenceLanding {
			rankEvidence += " " + e
		}
	}
	return rankEvidence
}

// landingSeed is a landing page worth checking for citation_pdf_url,
// captured in fetchCandidates after a failure, suppression or deferred
// identity review. Each source keeps its own budget and provenance.
type landingSeed struct {
	parent          resolver.Candidate
	parentKey       string
	candidateID     int64 // nonzero while a failed parent still needs settlement
	reviewAlternate bool  // the parent's file-specific claims do not apply
}

// A landing read belongs to the pass, not to the first source that asked for
// it. Cache misses and failures too. Never persist the advertised URL.
type landingRead struct {
	pdfURL    string
	retryable bool
	// refused names the HTTP answer behind a retryable read, if there was one.
	refused *resolver.StatusError
}

// landingDerivedEventKind durably records that a landing page produced a
// derived PDF candidate. Like oaBrowserHintEventKind, the detail carries
// only url_keys — never the landing URL or the derived PDF URL.
const landingDerivedEventKind = "job.landing_derived"

// landingReadEventKind keeps an unfinished landing read retryable even before
// a derived candidate exists. The latest event settles or retries its parent.
const landingReadEventKind = "job.landing_read"

// expandLandingSeeds is the acquisition side of the 10.3389/feduc.2018.00095
// incident: Unpaywall and OpenAlex both returned the identical expired
// Azure SAS link, both candidates 403'd and were correctly marked invalid,
// yet their own Landing URL (doi.org, redirecting to the publisher) was
// advertising a working, unauthenticated PDF via citation_pdf_url the whole
// time. One GET per unique landing URL per pass; fetchCandidates calls this
// first to re-derive pending candidates (see rederivableLandingSeeds), then
// whenever the queue drains with new permanent failures, including failures
// from the sibling and LibKey hops. A failed link may have another route
// to the same copy. After an identity review, however, the page offers an
// alternative copy, not evidence of its version or reuse license.
func (s *Service) expandLandingSeeds(ctx context.Context, row *job.Row, live map[string]resolver.Candidate, seeds []landingSeed, reads map[string]landingRead, plan *retryPlan) (bool, error) {
	if len(seeds) == 0 {
		return false, nil
	}
	inserted := false
	for _, seed := range seeds {
		if err := s.Pause.Check(ctx); err != nil {
			return inserted, err
		}
		read, cached := reads[seed.parent.Landing]
		if !cached {
			pdfURL, err := s.LandingReader.PDFURLFor(ctx, seed.parent.Landing)
			if ctx.Err() != nil {
				return inserted, ctx.Err()
			}
			if delay, temporary := resolver.Temporary(err); temporary {
				read.retryable = true
				errors.As(err, &read.refused)
				plan.observeCandidateTemporary(s.Now(), delay, s.RetryDelay)
			} else if err == nil {
				// Cache the page, not route eligibility. The live candidate
				// key below deduplicates the upgraded URL per source.
				read.pdfURL = pdfURL
			}
			reads[seed.parent.Landing] = read
		}
		event := map[string]any{
			"parent_url_key": seed.parentKey, "retryable": read.retryable, "review_alternate": seed.reviewAlternate,
		}
		if read.refused != nil {
			event["http_status"], event["host"] = read.refused.Status, read.refused.Host
		}
		if err := s.Jobs.RecordEvent(ctx, row.ID, landingReadEventKind, event); err != nil {
			return inserted, err
		}
		if read.pdfURL == "" {
			continue
		}
		derived := seed.parent
		derived.URL = read.pdfURL
		if seed.reviewAlternate {
			derived.Version, derived.ReuseLicense = resolver.VersionUnknown, "unknown"
		}
		// The binding is about the parent's file. This is a different one.
		derived.ISBNBinding = nil
		derived.Landing = ""
		derived.Direct = true
		derived.ExpectedMIME = "application/pdf"
		derived.RequestHeaders = nil
		persisted, derivedLive := candidateRows(row, []resolver.Candidate{derived},
			[]string{"derived=citation_pdf_url url_key=" + seed.parentKey})
		if _, exists := live[persisted[0].URLKey]; exists {
			continue // another parent from this source already supplied this route
		}
		n, err := s.Jobs.InsertCandidatesWithEvent(ctx, row.ID, persisted, landingDerivedEventKind, map[string]any{
			"derived": "citation_pdf_url", "parent_url_key": seed.parentKey, "url_key": persisted[0].URLKey,
			"review_alternate": seed.reviewAlternate,
		})
		if err != nil {
			return inserted, err
		}
		// Merge into live even when the row already existed (n == 0): a
		// re-derivation on a later pass reproduces the identical url_key —
		// same parent source, same rediscovered pdfURL — and that row's
		// whole point in being re-derived is to be found here. Skipping the
		// merge on n == 0 is exactly the bug rederivableLandingSeeds exists
		// to fix: the pending-queue loop below would look this url_key up,
		// find nothing, and mark a perfectly revivable candidate skipped.
		for key, c := range derivedLive {
			live[key] = c
		}
		if n == 0 {
			continue
		}
		inserted = true
	}
	// A newly failed parent stays fetching until its landing recovery commits
	// or finishes without a derivation. Recovery resets interrupted fetching
	// rows to pending, so cancellation or a failed transaction can try again.
	for _, seed := range seeds {
		if seed.candidateID != 0 {
			if err := s.Jobs.MarkCandidate(ctx, seed.candidateID, "invalid"); err != nil {
				return inserted, err
			}
		}
	}
	return inserted, nil
}

// rederivableLandingSeeds rebuilds unfinished landing reads and every
// landing_derived candidate that is still pending or retryable — never
// acquired or permanently failed. Without this,
// such a row is a ticking bomb: candidateRows only ever populates live from
// resolver output, and no resolver produces a landing-derived URL, so on the
// very next pass live has no entry for its url_key. A single retryable fetch
// failure flips it back to pending (ResetCandidates), the pending-queue loop
// in fetchCandidates finds no live match, and marks it skipped — which
// ResetCandidates never revives. One 503, and the recovery is gone for good.
//
// The fix is to make the candidate re-derivable rather than try to carry it
// in live across passes — a bearer URL is never persisted and never
// reconstructed from storage, and that invariant has to hold here too. The
// landing_derived event durably records the parent's url_key; resolvers are
// deterministic, so the parent — despite being invalid in the store — still
// reappears in this pass's live under that same key, carrying its real
// Landing URL. That is enough to re-read the landing page and reproduce the
// identical derived URL without ever storing it.
//
// The second return value is the set of derived url_keys recognized here as
// landing-derived and currently pending/retryable, whether or not revival
// below actually lands them back in live. The pending-queue loop needs it to
// tell "a bearer URL that legitimately died" from "a derivation this very
// pass failed to re-read" (a flaky landing-page GET), and must retry the
// latter rather than discard it — the same mistake this function exists to
// fix, just one step earlier.
func (s *Service) rederivableLandingSeeds(ctx context.Context, row *job.Row, live map[string]resolver.Candidate) ([]landingSeed, map[string]bool, error) {
	events, err := s.Jobs.Events(ctx, row.ID)
	if err != nil {
		return nil, nil, err
	}
	pendingDerived := make(map[string]bool)
	pendingReads := make(map[string]bool) // parent key -> whether this is a review alternate
	seeded := make(map[string]bool)
	var seeds []landingSeed
	addSeed := func(parentKey string, alternate bool) {
		parent, ok := live[parentKey]
		if !ok || seeded[parentKey] {
			return
		}
		seeded[parentKey] = true
		seeds = append(seeds, landingSeed{parent: parent, parentKey: parentKey, reviewAlternate: alternate})
	}
	for _, event := range events {
		kind, _ := event["kind"].(string)
		if kind != landingDerivedEventKind && kind != landingReadEventKind {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		parentKey, _ := detail["parent_url_key"].(string)
		alternate, _ := detail["review_alternate"].(bool)
		if kind == landingReadEventKind {
			if retryable, _ := detail["retryable"].(bool); retryable {
				pendingReads[parentKey] = alternate
			} else {
				delete(pendingReads, parentKey)
			}
			continue
		}
		derivedKey, _ := detail["url_key"].(string)
		if parentKey == "" || derivedKey == "" {
			continue
		}
		id, err := s.Jobs.CandidateIDByKey(ctx, row.ID, derivedKey)
		if errors.Is(err, sql.ErrNoRows) {
			continue // row is gone; nothing to revive
		}
		if err != nil {
			return nil, nil, err
		}
		derived, err := s.Jobs.GetCandidate(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if derived.Status != "pending" && derived.Status != "retryable" {
			continue // already acquired, invalid, or skipped: settled, not our concern
		}
		pendingDerived[derivedKey] = true
		addSeed(parentKey, alternate)
	}
	for parentKey, alternate := range pendingReads {
		addSeed(parentKey, alternate)
	}
	return seeds, pendingDerived, nil
}

// siblingHop is the C3 version hop at the fetch-exhaustion boundary: the
// canonical identifier produced candidates, every one failed, and the job is
// about to park or go unavailable. One OpenAlex sibling lookup runs and its
// candidates enter the normal pending queue. InsertCandidates deduplicates by
// url_key, so a repeated hop (later Process re-entry, or hop candidates
// themselves failing) inserts zero and the exhaustion verdict stands — no
// loop is possible.
func (s *Service) siblingHop(ctx context.Context, row *job.Row, live map[string]resolver.Candidate, plan *retryPlan) (bool, error) {
	if strings.TrimSpace(row.Work.DOI) == "" {
		return false, nil
	}
	// This hop only ever runs at the fetch-exhaustion boundary — its caller
	// resolves endsHere before calling — so necessity is already established.
	cands, siblingPlan, searchedBasis, err := s.resolveSiblings(ctx, row, true)
	if err != nil {
		return false, err
	}
	plan.merge(siblingPlan)
	if len(cands) == 0 {
		return false, nil
	}
	ranked, evidence := resolver.Rank(row.Policy.DesiredVersion, cands)
	s.preferVerifiedLocations(ctx, row.ID, ranked, evidence)
	persisted, hopLive := candidateRows(row, ranked, evidence)
	inserted, err := s.Jobs.InsertCandidates(ctx, row.ID, persisted)
	if err != nil {
		return false, err
	}
	if searchedBasis != "" {
		s.recordSiblingSearch(ctx, row.ID, searchedBasis)
	}
	if inserted == 0 {
		return false, nil
	}
	for key, c := range hopLive {
		live[key] = c
	}
	return true, nil
}

// SiblingResolver is the optional adapter capability behind the C3 version
// hop: when the canonical identifier yields zero legal candidates — or every
// candidate it yielded has failed (see siblingHop) — an adapter may look up
// open-access sibling versions (preprints, repository copies under a
// different DOI) of the same work.
type SiblingResolver interface {
	ResolveSiblings(ctx context.Context, requested work.Work) ([]resolver.Candidate, error)
}

// VersionRelations is the optional enricher capability behind the typed
// version hop: Crossref's registrant-asserted preprint/version edges name
// sibling DOIs of the same work, depth one, before any fuzzy search runs.
type VersionRelations interface {
	VersionSiblings(ctx context.Context, doi string) ([]string, work.Work, error)
}

// resolveSiblings runs the one-shot version hop, typed edges first: a
// registrant-asserted Crossref relation names a sibling DOI outright, so it
// outranks any fuzzy match — the fuzzy adapters run only when no typed edge
// produced a candidate. Sibling candidates carry deliberately different
// identifiers, so the identifier-conflict filter against row.Work is
// skipped: typed edges were asserted by the registrant, strict title/author
// matching happened in the fuzzy adapter, and PDF semantic-identity
// validation against row.Work remains the acceptance gate either way.
// Provider failures remain optional; persistence failures abort the pass.
// A nonempty search basis must be recorded only after its candidates persist.
func (s *Service) resolveSiblings(ctx context.Context, row *job.Row, atBoundary bool) ([]resolver.Candidate, retryPlan, string, error) {
	if err := s.Pause.Check(ctx); err != nil {
		return nil, retryPlan{}, "", err
	}
	typed, plan, err := s.typedSiblings(ctx, row)
	if err != nil {
		return nil, plan, "", err
	}
	if len(typed) > 0 {
		return typed, plan, "", nil
	}
	// Everything below is the fuzzy title search, and it is the most expensive
	// request papio makes: OpenAlex prices a singleton entity GET at one credit
	// and a search at ten. Measured over one day of real traffic, 304 of these
	// ran, 280 returned nothing, and they accounted for ~90% of the daily
	// spend. So it runs only when it is both NECESSARY and NOVEL.
	//
	// Necessary: the primary candidates have no ordinary retry left to take.
	// This mirrors siblingHop's caller, whose rule is that a pending temporary
	// retry deserves the next attempt before a sibling hop pre-empts it; the
	// resolve() path never applied it and paid ten credits per pass while an
	// unrelated source's 503 was still clearing.
	//
	// Novel: this job has not already completed one successful search for the
	// same bibliographic basis. A search that returned zero candidates is a
	// fact about the provider's index, not a transient failure, and re-asking
	// the identical question cannot produce a different answer until the
	// question changes. A transport failure records nothing, so it stays
	// retryable.
	if !atBoundary {
		return nil, plan, "", nil
	}
	basis := siblingSearchBasis(row.Work)
	recorded, recordedErr := s.siblingSearchRecorded(ctx, row.ID, basis)
	if recordedErr != nil {
		// An unreadable event store is not proof that the search already ran:
		// returning "nothing found" would let the caller settle the job as
		// exhausted on a storage fault. Abort the pass so it is retried.
		return nil, plan, "", recordedErr
	}
	if recorded {
		return nil, plan, "", nil
	}
	searched := false
	for _, entry := range s.Resolvers {
		sibling, ok := entry.Adapter.(SiblingResolver)
		if !ok {
			continue
		}
		name := entry.Adapter.Name()
		if !row.Policy.SourceAllowed(name) || !entry.Policy.Enabled {
			continue
		}
		if err := s.Pause.Check(ctx); err != nil {
			return nil, plan, "", err
		}
		// The attempts.stage CHECK allows only resolve/fetch/validate; the
		// sibling pass is a resolve-stage attempt distinguished by its detail.
		attempt, err := s.Jobs.StartAttempt(ctx, row.ID, 0, "resolve", name)
		if err != nil {
			return nil, plan, "", err
		}
		chosen := entry.Policy
		if s.Budgets != nil {
			var acquireErr error
			chosen, acquireErr = s.Budgets.AcquireAny(ctx, name, acquirePolicies(name, entry.Policy), entry.EstimatedCost)
			if acquireErr != nil {
				if err := s.Jobs.FinishAttempt(ctx, attempt, "budget_blocked", 0, safeType(acquireErr)); err != nil {
					return nil, plan, "", err
				}
				if plan.observeBudgetRefusal(acquireErr) {
					continue
				}
				return nil, plan, "", acquireErr
			}
		}
		if err := s.checkResolverAttempt(ctx, attempt); err != nil {
			return nil, plan, "", err
		}
		cands, err := sibling.ResolveSiblings(anonymousIfFallback(ctx, entry.Policy, chosen), row.Work)
		// A sibling lookup can legitimately make no request at all: with no
		// cached canonical record and no caller-supplied title there is
		// nothing to search on. Charging that would spend a retry attempt on
		// a pass where this source cost nothing.
		if errors.Is(err, resolver.ErrNoSearchBasis) {
			if err := s.Jobs.FinishAttempt(ctx, attempt, "success", 0, "no_search_basis"); err != nil {
				return nil, plan, "", err
			}
			continue
		}
		plan.observeSourceCalled()
		if err != nil {
			// A cancelled lookup must settle its attempt on a live context:
			// FinishAttempt's UPDATE is refused outright for a dead one, which
			// would leave this row open forever and misreport shutdown as
			// unfinished work. Abort the hop rather than trying the next source.
			if ctx.Err() != nil {
				s.settleCancelledAttempt(ctx, attempt, "cancelled", "context_cancelled")
				return nil, plan, "", ctx.Err()
			}
			// A rate-limited sibling lookup is not a verdict. Recording it as
			// a plain failure let a 429 here settle the whole job unavailable,
			// because the hop runs at the exhaustion boundary where a missing
			// retry time is the difference between parking and giving up.
			if plan.observeWireRefusal(err) {
				if finishErr := s.Jobs.FinishAttempt(ctx, attempt, "budget_blocked", 0, safeType(err)); finishErr != nil {
					return nil, plan, "", finishErr
				}
				continue
			}
			if delay, temporary := resolver.Temporary(err); temporary {
				sourceRetry := plan.observeResolverTemporary(s.Now(), delay, s.RetryDelay)
				if finishErr := s.Jobs.FinishAttempt(ctx, attempt, "retryable", 0, safeType(err)); finishErr != nil {
					return nil, plan, "", finishErr
				}
				if s.Budgets != nil {
					if err := s.Budgets.Defer(ctx, name, chosen, sourceRetry); err != nil {
						return nil, plan, "", err
					}
				}
				continue
			}
			if finishErr := s.Jobs.FinishAttempt(ctx, attempt, "failed", 0, safeType(err)); finishErr != nil {
				return nil, plan, "", finishErr
			}
			continue
		}
		valid := make([]resolver.Candidate, 0, len(cands))
		for _, c := range cands {
			if c.Source != name || resolver.ValidateCandidate(c) != nil {
				continue
			}
			valid = append(valid, c)
		}
		if err := s.Jobs.FinishAttempt(ctx, attempt, "success", 0, fmt.Sprintf("sibling_candidates=%d", len(valid))); err != nil {
			return nil, plan, "", err
		}
		if len(valid) > 0 {
			// A failed candidate insert must leave this search repeatable.
			// The caller records the basis after that insert succeeds.
			return valid, plan, basis, nil
		}
		searched = true
	}
	if searched {
		// No source produced candidates, so there is no dependent insert.
		// Defer this marker until all sources finish: an earlier empty source
		// must not suppress a later source whose candidate insert fails.
		s.recordSiblingSearch(ctx, row.ID, basis)
	}
	return nil, plan, "", nil
}

// siblingSearchEventKind durably records that one fuzzy sibling search already
// completed for a given bibliographic basis, so a later pass does not pay for
// the identical question. Like oaBrowserHintEventKind, it carries no URL and
// is read back through the job's own event stream.
const siblingSearchEventKind = "job.sibling_search"

// siblingSearchBasis names the question a fuzzy search asks: the identifiers
// and bibliography it searches on. It uses the acquisition-side,
// version-preserving DOI normalization — v2 is a different work to acquire
// than v1, so it is also a different question to ask — and never the
// ownership-side collapsing form. Enrichment that materially changes the
// title, year, or authors changes the basis, which correctly buys one new
// search.
func siblingSearchBasis(w work.Work) string {
	doi := strings.TrimSpace(w.DOI)
	if normalized, err := work.NormalizeDOI(doi); err == nil {
		doi = normalized
	}
	authors := make([]string, 0, len(w.Authors))
	for _, author := range w.Authors {
		if trimmed := strings.ToLower(strings.TrimSpace(author)); trimmed != "" {
			authors = append(authors, trimmed)
		}
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{
		doi,
		strings.ToLower(strings.Join(strings.Fields(w.Title), " ")),
		strconv.Itoa(w.Year),
		strings.Join(authors, "|"),
	}, "\x00")))
	return hex.EncodeToString(sum[:8])
}

// siblingSearchRecorded reports whether this job already completed a fuzzy
// search for this basis. An unreadable event stream is returned as an error,
// never as "recorded": that would suppress the sibling search and let the job
// settle as exhausted on a storage fault.
//
// An unreadable detail fails CLOSED, which is not hypothetical: a truncated or
// corrupt row decoded to a nil map would leave basis "" — matching nothing,
// buying the search again, and doing it precisely when storage is already
// misbehaving. Jobs.Events therefore refuses such a row outright, and the
// error above aborts the pass. A marker whose detail decodes to nothing is
// still proof a search happened; only a marker whose basis is legible and
// different is evidence that this particular question is new.
func (s *Service) siblingSearchRecorded(ctx context.Context, jobID, basis string) (bool, error) {
	events, err := s.Jobs.Events(ctx, jobID)
	if err != nil {
		return false, fmt.Errorf("reading sibling-search events: %w", err)
	}
	for _, event := range events {
		if kind, _ := event["kind"].(string); kind != siblingSearchEventKind {
			continue
		}
		detail, ok := event["detail"].(map[string]any)
		if !ok {
			return true, nil
		}
		recorded, ok := detail["basis"].(string)
		if !ok || recorded == "" || recorded == basis {
			return true, nil
		}
	}
	return false, nil
}

// recordSiblingSearch persists the basis just searched. A failure to record is
// logged and tolerated: the search already happened, and the only consequence
// is that a later pass may pay for it again.
func (s *Service) recordSiblingSearch(ctx context.Context, jobID, basis string) {
	if err := s.Jobs.RecordEvent(context.WithoutCancel(ctx), jobID, siblingSearchEventKind,
		map[string]any{"basis": basis}); err != nil {
		log.Printf("papio: record sibling search basis for job %s: %v", jobID, err)
	}
}

// typedSiblings follows Crossref's typed version relations (has-preprint,
// is-preprint-of, has-version, is-version-of) from the job's DOI, then runs
// each sibling DOI through the enabled resolvers, keeping open-access
// candidates only: routing a *different* DOI to an institutional resolver
// would hand the operator the wrong work's sign-in. Budget, retry, and
// attempt bookkeeping mirror the fuzzy loop exactly — a 429 here is a park,
// never an unavailable verdict.
func (s *Service) typedSiblings(ctx context.Context, row *job.Row) ([]resolver.Candidate, retryPlan, error) {
	var plan retryPlan
	relations, ok := s.Enricher.(VersionRelations)
	if !ok || strings.TrimSpace(row.Work.DOI) == "" {
		return nil, plan, nil
	}
	name := config.SourceCrossrefMetadata
	policy := s.sourcePolicy(name)
	if !policy.Enabled || !row.Policy.SourceAllowed(name) {
		return nil, plan, nil
	}
	attempt, err := s.Jobs.StartAttempt(ctx, row.ID, 0, "resolve", name)
	if err != nil {
		return nil, plan, err
	}
	chosen := policy
	if s.Budgets != nil {
		var acquireErr error
		chosen, acquireErr = s.Budgets.AcquireAny(ctx, name, acquirePolicies(name, policy), 0)
		if acquireErr != nil {
			if err := s.Jobs.FinishAttempt(ctx, attempt, "budget_blocked", 0, safeType(acquireErr)); err != nil {
				return nil, plan, err
			}
			if plan.observeBudgetRefusal(acquireErr) {
				return nil, plan, nil
			}
			return nil, plan, acquireErr
		}
	}
	if err := s.checkResolverAttempt(ctx, attempt); err != nil {
		return nil, plan, err
	}
	plan.observeSourceCalled()
	sibs, metadata, err := relations.VersionSiblings(ctx, row.Work.DOI)
	if err != nil {
		// A dead context refuses FinishAttempt, so settle on a live context.
		if ctx.Err() != nil {
			s.settleCancelledAttempt(ctx, attempt, "cancelled", "context_cancelled")
			return nil, plan, ctx.Err()
		}
		if plan.observeWireRefusal(err) {
			if finishErr := s.Jobs.FinishAttempt(ctx, attempt, "budget_blocked", 0, safeType(err)); finishErr != nil {
				return nil, plan, finishErr
			}
			return nil, plan, nil
		}
		if delay, temporary := resolver.Temporary(err); temporary {
			sourceRetry := plan.observeResolverTemporary(s.Now(), delay, s.RetryDelay)
			if finishErr := s.Jobs.FinishAttempt(ctx, attempt, "retryable", 0, safeType(err)); finishErr != nil {
				return nil, plan, finishErr
			}
			if s.Budgets != nil {
				if err := s.Budgets.Defer(ctx, name, chosen, sourceRetry); err != nil {
					return nil, plan, err
				}
			}
			return nil, plan, nil
		}
		if finishErr := s.Jobs.FinishAttempt(ctx, attempt, "failed", 0, safeType(err)); finishErr != nil {
			return nil, plan, finishErr
		}
		return nil, plan, nil
	}
	if err := s.Jobs.FinishAttempt(ctx, attempt, "success", 0, fmt.Sprintf("version_siblings=%d", len(sibs))); err != nil {
		return nil, plan, err
	}
	// Licensed works often reach this lookup before the handoff. Reuse
	// the exact record even when its DOI has no recognizable book pattern.
	if metadata.Book.IsChapter() || metadata.Book.IsBook() || row.Work.MayNameBook() {
		if err := s.recordWorkType(ctx, row, metadata); err != nil {
			return nil, plan, err
		}
	}
	if len(sibs) == 0 {
		return nil, plan, nil
	}

	var all []resolver.Candidate
	for _, entry := range s.Resolvers {
		if entry.Adapter == nil {
			continue
		}
		rname := entry.Adapter.Name()
		if !row.Policy.SourceAllowed(rname) || !entry.Policy.Enabled {
			continue
		}
		if err := s.checkResolverCall(ctx); err != nil {
			return nil, plan, err
		}
		attempt, err := s.Jobs.StartAttempt(ctx, row.ID, 0, "resolve", rname)
		if err != nil {
			return nil, plan, err
		}
		outcome, detail, valid := "success", "", 0
		var persistenceErr error
		for _, sib := range sibs {
			// One Acquire per Resolve: the budget manager reserves one
			// request and one estimated-cost unit atomically, so acquiring
			// once for up to three sibling lookups would under-throttle the
			// provider and under-charge a paid source's monthly cap.
			sibChosen := entry.Policy
			admissionErr := s.checkResolverCall(ctx)
			if admissionErr == nil && s.Budgets != nil {
				sibChosen, admissionErr = s.Budgets.AcquireAny(ctx, rname, acquirePolicies(rname, entry.Policy), entry.EstimatedCost)
				if admissionErr == nil {
					admissionErr = s.checkResolverCall(ctx)
				}
			}
			if admissionErr != nil {
				outcome, detail = "budget_blocked", safeType(admissionErr)
				if !plan.observeBudgetRefusal(admissionErr) {
					persistenceErr = admissionErr
					if ctx.Err() != nil {
						outcome, detail = "cancelled", "context_cancelled"
					} else if errors.Is(admissionErr, syspause.ErrPaused) {
						outcome, detail = "cancelled", "paused"
					}
				}
				break
			}
			plan.observeSourceCalled()
			cands, err := entry.Adapter.Resolve(anonymousIfFallback(ctx, entry.Policy, sibChosen), work.Work{DOI: sib})
			if err != nil {
				if ctx.Err() != nil {
					if valid > 0 {
						s.settleCancelledAttempt(ctx, attempt, "success", fmt.Sprintf("typed_sibling_candidates=%d", valid))
					} else {
						s.settleCancelledAttempt(ctx, attempt, "failed", safeType(ctx.Err()))
					}
					return nil, plan, ctx.Err()
				}
				if plan.observeWireRefusal(err) {
					outcome, detail = "budget_blocked", safeType(err)
					break
				}
				if delay, temporary := resolver.Temporary(err); temporary {
					sourceRetry := plan.observeResolverTemporary(s.Now(), delay, s.RetryDelay)
					if s.Budgets != nil {
						persistenceErr = s.Budgets.Defer(ctx, rname, sibChosen, sourceRetry)
					}
					outcome, detail = "retryable", safeType(err)
				} else {
					outcome, detail = "failed", safeType(err)
				}
				break
			}
			for _, c := range cands {
				if c.Source == "" {
					c.Source = rname
				}
				// Open access only: a typed sibling is a different DOI, and
				// routing it institutionally would sign the operator into
				// the wrong work's paywall. Conflicts are checked against
				// the sibling identity, never row.Work — differing from the
				// requested DOI is the entire point of the hop.
				if c.Source != rname || c.AccessBasis != resolver.AccessOpen ||
					resolver.ValidateCandidate(c) != nil || conflicts(work.Work{DOI: sib}, c.ResolvedWork) {
					continue
				}
				// Both DOIs already passed work.NormalizeDOI, but evidence
				// writers strip line breaks by convention regardless.
				edge := strings.NewReplacer("\n", " ", "\r", " ").Replace(row.Work.DOI + " -> " + sib)
				c.Evidence = append(c.Evidence, "version_relation crossref "+edge)
				all = append(all, c)
				valid++
			}
		}
		// A source that produced usable candidates helped, whatever a later
		// sibling's lookup did — the audit row must not report it failed
		// while its candidates drive the job toward ready. The plan already
		// carries any temporary failure for retry pacing.
		if valid > 0 || outcome == "success" {
			outcome, detail = "success", fmt.Sprintf("typed_sibling_candidates=%d", valid)
		}
		if err := s.Jobs.FinishAttempt(context.WithoutCancel(ctx), attempt, outcome, 0, detail); err != nil {
			return nil, plan, errors.Join(err, persistenceErr)
		}
		if persistenceErr != nil {
			return nil, plan, persistenceErr
		}
	}
	// The last outcome write outlives cancellation. Do not hand the
	// resulting candidates to the next step if this pass has stopped.
	if err := s.checkResolverCall(ctx); err != nil {
		return nil, plan, err
	}
	return all, plan, nil
}

// enrichDOIWork fills a DOI-only work's bibliography from the discovery
// backend. It returns a retryPlan because that lookup is a real, budgeted
// provider request: a pass whose only outbound call was this one must still be
// charged against the bounded retry budget, or a job that keeps failing later
// re-runs it every cycle for free. Enrichment never fails the job.
func (s *Service) enrichDOIWork(ctx context.Context, row *job.Row) (retryPlan, error) {
	plan, err := s.enrichDOICitation(ctx, row)
	var unavailable *zotio.CitationMetadataUnavailableError
	if errors.As(err, &unavailable) {
		return plan, nil // Acquisition can still succeed without citation metadata.
	}
	return plan, err
}

func (s *Service) enrichDOICitation(ctx context.Context, row *job.Row) (retryPlan, error) {
	var plan retryPlan
	if s.Discovery == nil || strings.TrimSpace(row.Work.Title) != "" || strings.TrimSpace(row.Work.DOI) == "" {
		return plan, nil
	}
	if _, normErr := work.NormalizeDOI(row.Work.DOI); normErr != nil {
		return plan, nil // invalid DOI: LookupWork would reject it pre-wire; skip the call entirely
	}
	discovered, err := s.Discovery.LookupWork(ctx, row.Work.DOI)
	if plan.observeBudgetRefusal(err) {
		return plan, &zotio.CitationMetadataUnavailableError{Err: err, RetryAt: laterTime(plan.at(), plan.advisory)}
	}
	plan.observeSourceCalled() // admission passed: the request reached the wire (the rare
	// pre-wire seedURL-construction failure is charged too — bounded over-charge,
	// vs. a post-wire 404/decode failure going uncharged, which is unbounded)
	if errors.Is(err, discovery.ErrWorkNotFound) {
		return plan, nil
	}
	if err != nil {
		delay, _ := resolver.Temporary(err)
		at := plan.observeResolverTemporary(s.Now(), delay, s.RetryDelay)
		return plan, &zotio.CitationMetadataUnavailableError{Err: err, RetryAt: at}
	}
	changed, err := s.Jobs.EnrichWorkRequestMetadata(
		ctx, row.WorkRequestID, discovered.Work.Title, discovered.Work.Authors, discovered.Work.Year,
	)
	if err != nil {
		return plan, err
	}
	if !changed {
		return plan, nil
	}
	if strings.TrimSpace(row.Work.Title) == "" {
		row.Work.Title = discovered.Work.Title
	}
	if len(row.Work.Authors) == 0 {
		row.Work.Authors = append([]string(nil), discovered.Work.Authors...)
	}
	if row.Work.Year == 0 {
		row.Work.Year = discovered.Work.Year
	}
	return plan, nil
}

// enrichPMIDWork gives a PMID-anchored work without a DOI the DOI, title,
// authors, and year of the PMID's own record. Nothing else ever did: enrich
// runs title searches only, enrichDOIWork needs a DOI, and the Europe PMC
// resolver reads this same record on every pass but discards it unless it is
// open access. 27 PMID-only jobs cycled resolving -> retry_wait for six weeks
// and then parked on an institutional handoff whose OpenURL carried only
// info:pmid, which the browser route could not verify. The lookup is keyed on
// the identifier, so the record is exact-echo evidence and may fill strong
// identifiers the anchor left open (enrichmentPersistWork); the PMID stays the
// submitted anchor. Provider failures are optional; persistence failures abort.
// A PMCID-only work gets the same treatment from its own record
// (recordLookupFor). A record without a DOI fills bibliography only, and the
// lookup then repeats on later passes alongside the same source's resolver query.
func (s *Service) enrichPMIDWork(ctx context.Context, row *job.Row, anchor job.SubmittedIdentity) (retryPlan, error) {
	var plan retryPlan
	if strings.TrimSpace(row.Work.DOI) != "" {
		return plan, nil
	}
	record, ok := recordLookupFor(row.Work)
	if !ok {
		return plan, nil
	}
	for _, entry := range s.Resolvers {
		lookup := record.source(entry.Adapter)
		if lookup == nil {
			continue
		}
		name := entry.Adapter.Name()
		if !row.Policy.SourceAllowed(name) || !entry.Policy.Enabled {
			continue
		}
		attempt, err := s.Jobs.StartAttempt(ctx, row.ID, 0, "resolve", name)
		if err != nil {
			return plan, err
		}
		chosen := entry.Policy
		if s.Budgets != nil {
			var acquireErr error
			chosen, acquireErr = s.Budgets.AcquireAny(ctx, name, acquirePolicies(name, entry.Policy), 0)
			if acquireErr != nil {
				if err := s.Jobs.FinishAttempt(ctx, attempt, "budget_blocked", 0, safeType(acquireErr)); err != nil {
					return plan, err
				}
				if plan.observeBudgetRefusal(acquireErr) {
					continue
				}
				return plan, acquireErr
			}
		}
		if err := s.checkResolverAttempt(ctx, attempt); err != nil {
			return plan, err
		}
		enriched, matched, err := lookup(anonymousIfFallback(ctx, entry.Policy, chosen))
		if errors.Is(err, resolver.ErrNotApplicable) {
			if err := s.Jobs.FinishAttempt(ctx, attempt, "success", 0, "not_applicable"); err != nil {
				return plan, err
			}
			continue
		}
		plan.observeSourceCalled()
		if err != nil {
			if ctx.Err() != nil {
				s.settleCancelledAttempt(ctx, attempt, "cancelled", "context_cancelled")
				return plan, ctx.Err()
			}
			if plan.observeWireRefusal(err) {
				if finishErr := s.Jobs.FinishAttempt(ctx, attempt, "budget_blocked", 0, safeType(err)); finishErr != nil {
					return plan, finishErr
				}
				continue
			}
			if delay, temporary := resolver.Temporary(err); temporary {
				sourceRetry := plan.observeResolverTemporary(s.Now(), delay, s.RetryDelay)
				if finishErr := s.Jobs.FinishAttempt(ctx, attempt, "retryable", 0, safeType(err)); finishErr != nil {
					return plan, finishErr
				}
				if s.Budgets != nil {
					if err := s.Budgets.Defer(ctx, name, chosen, sourceRetry); err != nil {
						return plan, err
					}
				}
			} else {
				if finishErr := s.Jobs.FinishAttempt(ctx, attempt, "failed", 0, safeType(err)); finishErr != nil {
					return plan, finishErr
				}
			}
			continue
		}
		// The adapter's echo is re-checked here: only the queried identifier's
		// own record may lend this work a DOI.
		if !matched || !record.echoes(enriched) {
			if err := s.Jobs.FinishAttempt(ctx, attempt, "success", 0, "no_confident_match"); err != nil {
				return plan, err
			}
			continue
		}
		persistable, hasWrite, accepted := enrichmentPersistWork(anchor, enriched, resolver.AuthorityExactEcho)
		if !accepted {
			if err := s.Jobs.FinishAttempt(ctx, attempt, "success", 0, "metadata_conflict_rejected"); err != nil {
				return plan, err
			}
			continue
		}
		if err := s.Jobs.FinishAttempt(ctx, attempt, "success", 0, "metadata_enriched"); err != nil {
			return plan, err
		}
		if hasWrite {
			updated, err := s.Jobs.FillWorkMetadata(ctx, row.ID, persistable)
			if err != nil {
				return plan, err
			}
			row.Work = updated.Work
		}
		if row.Work.DOI != "" {
			// First moment this job has a canonical DOI to dedup on.
			_, _ = s.Jobs.RecordDuplicateWork(ctx, row.ID, row.Work)
		}
		return plan, nil
	}
	return plan, nil
}

func (s *Service) metadataEnricherEntries() []MetadataEnricherEntry {
	if len(s.MetadataEnrichers) > 0 {
		return s.MetadataEnrichers
	}
	if s.Enricher == nil {
		return nil
	}
	// Keep the legacy single-enricher field as the Crossref seam used by
	// callers and by typed version-relation traversal.
	return []MetadataEnricherEntry{{
		Name: config.SourceCrossrefMetadata, Enricher: s.Enricher,
	}}
}

// enrich runs the metadata enrichers over a title-only work. It returns a
// retryPlan because each enricher call is a real, budgeted provider request —
// an OpenAlex title search is the most expensive request shape papio makes —
// and a pass that spent one must be charged against the bounded retry budget
// even when it found nothing. Only an identified PRE-WIRE decline
// (resolver.ErrNotApplicable, or admission refused before the adapter ran) is
// exempt: undercharging a request that actually went out lets a mixed pass
// classify source_gate and loop forever, spending real credits every cycle.
func (s *Service) enrich(ctx context.Context, row *job.Row, anchor job.SubmittedIdentity) (retryPlan, error) {
	var plan retryPlan
	if strings.TrimSpace(row.Work.Title) == "" {
		return plan, nil
	}
	for _, entry := range s.metadataEnricherEntries() {
		if entry.Enricher == nil || row.Work.HasFetchableIdentifier() {
			break
		}
		if err := s.Pause.Check(ctx); err != nil {
			return plan, err
		}
		name := entry.Name
		if name == "" {
			name = config.SourceCrossrefMetadata
		}
		policy := s.sourcePolicy(name)
		if !policy.Enabled || !row.Policy.SourceAllowed(name) {
			continue
		}
		attempt, err := s.Jobs.StartAttempt(ctx, row.ID, 0, "resolve", name)
		if err != nil {
			return plan, err
		}
		chosen := policy
		if s.Budgets != nil {
			var acquireErr error
			chosen, acquireErr = s.Budgets.AcquireAny(ctx, name, acquirePolicies(name, policy), 0)
			if acquireErr != nil {
				if err := s.Jobs.FinishAttempt(ctx, attempt, "budget_blocked", 0, safeType(acquireErr)); err != nil {
					return plan, err
				}
				// An optional source that is spent or gated must not prevent a
				// later metadata source from attempting this same pass.
				if plan.observeBudgetRefusal(acquireErr) {
					continue
				}
				return plan, acquireErr
			}
		}
		if err := s.checkResolverAttempt(ctx, attempt); err != nil {
			return plan, err
		}
		enriched, matched, err := entry.Enricher.Enrich(anonymousIfFallback(ctx, policy, chosen), row.Work)
		if errors.Is(err, resolver.ErrNotApplicable) {
			// The enricher declined before making any request: nothing was
			// spent, so nothing is charged. Same silent skip as a no-op.
			if err := s.Jobs.FinishAttempt(ctx, attempt, "success", 0, "not_applicable"); err != nil {
				return plan, err
			}
			continue
		}
		plan.observeSourceCalled()
		if err != nil {
			if ctx.Err() != nil {
				s.settleCancelledAttempt(ctx, attempt, "cancelled", "context_cancelled")
				return plan, ctx.Err()
			}
			if plan.observeWireRefusal(err) {
				if finishErr := s.Jobs.FinishAttempt(ctx, attempt, "budget_blocked", 0, safeType(err)); finishErr != nil {
					return plan, finishErr
				}
				continue
			}
			if delay, temporary := resolver.Temporary(err); temporary {
				sourceRetry := plan.observeResolverTemporary(s.Now(), delay, s.RetryDelay)
				if finishErr := s.Jobs.FinishAttempt(ctx, attempt, "retryable", 0, safeType(err)); finishErr != nil {
					return plan, finishErr
				}
				if s.Budgets != nil {
					if err := s.Budgets.Defer(ctx, name, chosen, sourceRetry); err != nil {
						return plan, err
					}
				}
			} else {
				if finishErr := s.Jobs.FinishAttempt(ctx, attempt, "failed", 0, safeType(err)); finishErr != nil {
					return plan, finishErr
				}
				// Without an identifier, an unsuccessful lookup is not proof
				// that no identifier exists. Keep the bounded retry path open.
				if !row.Work.HasFetchableIdentifier() {
					plan.observeResolverTemporary(s.Now(), 0, s.RetryDelay)
				}
			}
			// Metadata enrichment is optional: one source's failure degrades
			// to the next source instead of failing or short-circuiting resolve.
			continue
		}
		if !matched {
			if err := s.Jobs.FinishAttempt(ctx, attempt, "success", 0, "no_confident_match"); err != nil {
				return plan, err
			}
			continue
		}
		// Item 5: an enricher match is SEARCH evidence. It may create
		// candidates, but only evidence verified as describing the submitted
		// canonical work may mutate canonical identity durably before
		// validation. `matchesTitleSearch` accepts a title-only submission on
		// the normalized title alone, so persisting the matched record's own
		// DOI here would let a wrong title match adopt a wrong identifier —
		// and validation then compares the PDF against that adopted identity
		// and agrees with itself. enrichmentPersistWork keeps the durable
		// write to gaps the anchor left open.
		persistable, hasWrite, accepted := enrichmentPersistWork(anchor, enriched, resolver.AuthoritySearch)
		if !accepted {
			if err := s.Jobs.FinishAttempt(ctx, attempt, "success", 0, "metadata_conflict_rejected"); err != nil {
				return plan, err
			}
			continue
		}
		if err := s.Jobs.FinishAttempt(ctx, attempt, "success", 0, "metadata_enriched"); err != nil {
			return plan, err
		}
		if hasWrite {
			updated, err := s.Jobs.FillWorkMetadata(ctx, row.ID, persistable)
			if err != nil {
				return plan, err
			}
			row.Work = updated.Work
		}
		// The unpersisted remainder still serves THIS pass: resolvers may use a
		// search-derived identifier to look for candidates, which is what
		// search evidence is licensed to do. It is deliberately not written.
		row.Work = mergeObservedInMemory(row.Work, enriched)
		// Enrichment has just given this job a strong identifier, which is the
		// first moment papio can know it duplicates a job it is already running:
		// submit-time dedup correctly matched nothing, because a title-only
		// request has no canonical key.
		_, _ = s.Jobs.RecordDuplicateWork(ctx, row.ID, row.Work)
	}
	return plan, nil
}

// oaBrowserHintEventKind durably records — without the bearer URL — that some
// earlier pass identified a browser-eligible OA candidate. Candidate rows and
// events retain only redacted URLs (see the oaBrowserURL comment in
// fetchCandidates), so the event carries only the candidate's url_key and the
// route_key of the address the browser would open (job.OARouteKey); the live
// URL is re-derived from a later pass's own live map, never stored.
const oaBrowserHintEventKind = "job.oa_browser_hint"

// oaRouteWithheldEventKind records an untried open-access route that got no
// browser offer because the search had closed (oaBrowserRoutes.closed), so the
// cost of that rule can be counted. It carries the same keys and no URL.
const oaRouteWithheldEventKind = "job.oa_route_withheld"

// oaBrowserHint is one recorded browser-eligible open-access route.
type oaBrowserHint struct {
	urlKey, routeKey string
	// spent serves records older than route_key only: a fallback without a
	// key ended every route hinted before it.
	spent bool
}

// oaBrowserRoutes is a job's record of its open-access browser routes: each
// distinct one a pass found, best rank first, and those the browser already
// tried without a PDF. A tried route is not offered again until the operator
// retries or redrives the job or an adapter upgrade restores it.
//
// closed ends the search for more routes until the same reset. It is set once
// rediscovery has offered an alternative to a failed route: each later failure
// then uses up one of the recorded routes. Without it, a source that signs its
// links lists an untried address on every pass and the job never settles. The
// cost is an address that a source first lists after that pass.
type oaBrowserRoutes struct {
	hints  []oaBrowserHint
	spent  map[string]bool
	closed bool
}

func (r *oaBrowserRoutes) hinted(routeKey string) bool {
	return slices.ContainsFunc(r.hints, func(h oaBrowserHint) bool { return h.routeKey == routeKey })
}

// offerable reports whether the browser may still be sent to a route.
func (r *oaBrowserRoutes) offerable(routeKey string) bool {
	return !r.spent[routeKey] && (!r.closed || r.hinted(routeKey))
}

// remains reports whether a recorded route is still untried.
func (r *oaBrowserRoutes) remains() bool {
	return slices.ContainsFunc(r.hints, func(h oaBrowserHint) bool { return !h.spent && !r.spent[h.routeKey] })
}

func (s *Service) oaBrowserRoutes(ctx context.Context, jobID string) (oaBrowserRoutes, error) {
	routes := oaBrowserRoutes{spent: map[string]bool{}}
	// A withheld route's candidate row is already settled, so no later pass
	// notes it again: the reset that reopens the search must restore it.
	var withheld []oaBrowserHint
	events, err := s.Jobs.Events(ctx, jobID)
	if err != nil {
		return routes, err
	}
	for _, event := range events {
		detail, _ := event["detail"].(map[string]any)
		routeKey, _ := detail["route_key"].(string)
		switch kind, _ := event["kind"].(string); kind {
		case oaBrowserHintEventKind:
			urlKey, _ := detail["url_key"].(string)
			routes.hints = append(routes.hints, oaBrowserHint{urlKey: urlKey, routeKey: routeKey})
		case oaRouteWithheldEventKind:
			urlKey, _ := detail["url_key"].(string)
			withheld = append(withheld, oaBrowserHint{urlKey: urlKey, routeKey: routeKey})
		case oaHandoffFallbackEventKind, job.OARouteSpentEvent:
			if routeKey != "" {
				routes.spent[routeKey] = true
				continue
			}
			for i := range routes.hints {
				routes.hints[i].spent = true
			}
		case "job.retry_requested":
			reason, _ := detail["reason"].(string)
			if reason == job.OAAlternativeReason {
				routes.closed = true
				continue
			}
			if !resetsRetryBudget(event) && reason != "operator_redrive" && reason != "adapter_upgraded" {
				continue
			}
			routes.closed = false
			clear(routes.spent)
			for i := range routes.hints {
				routes.hints[i].spent = false
			}
			for _, hint := range withheld {
				if !routes.hinted(hint.routeKey) {
					routes.hints = append(routes.hints, hint)
				}
			}
			withheld = nil
		}
	}
	return routes, nil
}

// oaBrowserTarget is the address an open-access browser handoff for this
// candidate would open, or empty when it has none.
func oaBrowserTarget(candidate resolver.Candidate) string {
	if candidate.AccessBasis != resolver.AccessOpen {
		return ""
	}
	return browserURLFor(candidate)
}

// liveURL re-derives the OA URL a previous pass discovered from the keys a
// job.oa_browser_hint event recorded, resolved against THIS pass's live map.
// Any source that lists the address now can supply it.
//
// Candidates only ever fetch on a pass where
// NextPendingCandidate hands one back; once the one OA candidate is marked
// invalid it never will again, so isOABrowserBlocked is never reconsulted and
// a purely in-memory oaBrowserURL forgot it on every later pass. That sent
// 10.3389/feduc.2018.00095 (open access, expired Azure SAS link) to an
// institutional sign-in it never needed: 38 handoff offers over 3 days, both
// extension drive slots pinned, zero terminal outcomes. A hint whose url_key
// this pass's resolve() no longer produced is unusable and must fall through
// to the ordinary institutional path, not reuse a stale URL.
func (r *oaBrowserRoutes) liveURL(live map[string]resolver.Candidate) string {
	if len(r.hints) == 0 {
		return ""
	}
	targets := make(map[string]string, len(live))
	for _, candidate := range live {
		if target := oaBrowserTarget(candidate); target != "" {
			targets[job.OARouteKey(target)] = target
		}
	}
	for _, hint := range r.hints {
		routeKey := hint.routeKey
		if routeKey == "" {
			routeKey = job.OARouteKey(oaBrowserTarget(live[hint.urlKey]))
		}
		if target := targets[routeKey]; target != "" && !hint.spent && !r.spent[routeKey] {
			return target
		}
	}
	return ""
}

// settleCancelledAttempt closes a durable attempt row whose work was
// interrupted by context cancellation. FinishAttempt performs its UPDATE
// through ExecContext, which database/sql refuses outright for a cancelled
// context, so the write MUST run on a context derived with
// context.WithoutCancel. Passing the cancelled context instead is silently
// lossy: the attempt keeps ended_at/outcome NULL forever, an orderly daemon
// shutdown therefore looks like unfinished work, and openalexyield's
// FreeReport counts every such row as LostToFinishAttempt
// (internal/openalexyield/measure.go:216-225).
func (s *Service) settleCancelledAttempt(ctx context.Context, attempt int64, outcome, detail string) {
	if attempt == 0 {
		return
	}
	if err := s.Jobs.FinishAttempt(context.WithoutCancel(ctx), attempt, outcome, 0, detail); err != nil {
		log.Printf("papio: settling cancelled attempt %d: %v", attempt, err)
	}
}

// settleRejectedValidationAttempt closes a validate attempt for an outcome
// (park, rejection) that the job's state already carries. The outcome is
// committed independently of the attempt row, so a failed settlement is never
// returned: an error here would make callers skip the rejection handling for
// an outcome that already happened and strand the job. The settlement runs on
// a non-cancellable context; if it still fails, an attempt.settlement_failed
// job event records the attempt id and intended outcome so the open row is
// auditable (no sweep closes stale open attempts, so the event is the record).
func (s *Service) settleRejectedValidationAttempt(ctx context.Context, jobID string, attempt int64, outcome, detail string) {
	live := context.WithoutCancel(ctx)
	err := s.Jobs.FinishAttempt(live, attempt, outcome, 0, detail)
	if err == nil {
		return
	}
	log.Printf("papio: settling validate attempt %d for job %s as %s: %v", attempt, jobID, outcome, err)
	if eventErr := s.Jobs.RecordEvent(live, jobID, "attempt.settlement_failed", map[string]any{
		"attempt_id": attempt, "intended_outcome": outcome, "detail": detail, "error": safeType(err),
	}); eventErr != nil {
		log.Printf("papio: recording attempt.settlement_failed for job %s attempt %d: %v", jobID, attempt, eventErr)
	}
}

// settleAcceptedAttempt closes the validate attempt whose publication already
// committed. It cannot fail the acquisition: the ready transition and the
// promoted artifact are final by this point, so returning an error here would
// report a paper papio already has as a failure and send the job back around
// the retry loop. But a dropped error is not free either — the attempt keeps
// ended_at/outcome NULL forever, so attempt history, the yield measurements
// that read it (internal/openalexyield's LostToFinishAttempt), and any
// recovery pass that looks for open attempts all read a successful
// acquisition as unfinished work, with nothing on the job naming why. So the
// settlement runs on a context.WithoutCancel context (FinishAttempt's UPDATE
// is refused outright for a cancelled one, exactly as settleCancelledAttempt
// records) and a failure leaves a durable marker on the job instead of
// nothing at all.
func (s *Service) settleAcceptedAttempt(ctx context.Context, jobID string, attempt int64, detail string) {
	if attempt == 0 {
		return
	}
	settleCtx := context.WithoutCancel(ctx)
	err := s.Jobs.FinishAttempt(settleCtx, attempt, "accepted", 0, detail)
	if err == nil {
		return
	}
	log.Printf("papio: settling accepted attempt %d for job %s: %v", attempt, jobID, err)
	if eventErr := s.Jobs.RecordEvent(settleCtx, jobID, "attempt.settlement_failed", map[string]any{
		"attempt_id": attempt,
		"stage":      "validate",
		"outcome":    "accepted",
		"error_type": safeType(err),
	}); eventErr != nil {
		log.Printf("papio: recording attempt settlement failure for job %s: %v", jobID, eventErr)
	}
}

// A concurrent cancellation wins over a fetch-phase transition, including
// exhaustion and parking. Other conflicts and store failures remain errors.
func (s *Service) settleFetchConflict(ctx context.Context, jobID string, attempt int64, err error) error {
	if !errors.Is(err, job.ErrConflict) {
		return err
	}
	current, readErr := s.Jobs.Get(ctx, jobID)
	if readErr != nil {
		return readErr
	}
	if !job.Terminal(current.State) {
		return err
	}
	if attempt != 0 {
		return s.Jobs.FinishAttempt(context.WithoutCancel(ctx), attempt, "cancelled", 0, "job_cancelled")
	}
	return nil
}

// settleCancelledPass accepts a cancellation that won against the pass's last
// transition. A cancel committed by another process (`papio mcp` serves its
// own store) reaches this worker only through the store or its next
// heartbeat, so the pass can lose a transition to it first. That is the
// cancel working, not a processor failure, which would stop the daemon. A
// conflict on a job in any other state is still an error.
func (s *Service) settleCancelledPass(ctx context.Context, jobID string, err error) error {
	if !errors.Is(err, job.ErrConflict) {
		return err
	}
	current, readErr := s.Jobs.Get(ctx, jobID)
	if readErr != nil {
		return errors.Join(err, readErr)
	}
	if current.State != job.StateCancelled {
		return err
	}
	log.Printf("papio: job %s was cancelled while it ran: %v", jobID, err)
	return nil
}

func (s *Service) fetchCandidates(ctx context.Context, row *job.Row, live map[string]resolver.Candidate, plan retryPlan) (err error) {
	var lastAttempt int64
	var deferredReview *candidateIdentityReview
	defer func() {
		conflict := errors.Is(err, job.ErrConflict)
		err = s.settleFetchConflict(ctx, row.ID, lastAttempt, err)
		if deferredReview == nil {
			return
		}
		if errors.Is(context.Cause(ctx), job.ErrLeaseLost) {
			// Our lease moved on while we fetched; another worker owns the
			// job now. Neither materialize (it would park the winner's job)
			// nor discard (it would touch shared candidate rows): abandon.
			return
		}
		if errors.Is(err, syspause.ErrPaused) {
			// Untried candidates remain, so this pass has no verdict yet. The
			// row stays fetching and the pass after resume tries it again.
			return
		}
		var unpromoted *unpromotedError
		if conflict && err == nil || errors.As(err, &unpromoted) {
			// An unpromoted file is a validated answer: parking the job on
			// the earlier mismatch would strand its journal.
			if discardErr := s.discardDeferredIdentityReview(context.WithoutCancel(ctx), deferredReview); discardErr != nil {
				err = errors.Join(err, discardErr)
			}
			return
		}
		materializeErr := s.materializeDeferredIdentityReview(context.WithoutCancel(ctx), row.ID, deferredReview)
		err = errors.Join(err, materializeErr)
	}()
	// Keep this fact separate from the retry counters. A live OA candidate
	// beside a source gate is a retryable OA route, not an exhausted work.
	for _, candidate := range live {
		if candidate.AccessBasis == resolver.AccessOpen {
			plan.observeOpenAccessCandidate()
		}
	}
	manual := false
	manualRequiresAuth := false
	// Candidate rows and events retain only redacted URLs. oaBrowserURL is
	// seeded from any durable hint a prior pass left (oaBrowserRoutes.liveURL)
	// so a pass whose pending queue is already empty still knows about a
	// browser-eligible OA candidate found earlier, then kept live only
	// through this pass and recorded in the local handoff action if the job
	// exhausts.
	oaRoutes, err := s.oaBrowserRoutes(ctx, row.ID)
	if err != nil {
		return err
	}
	oaBrowserURL := oaRoutes.liveURL(live)
	// noteOARoute records each distinct browser-eligible OA route once, so a
	// route that fails later still leaves the others to try, and keeps the
	// first untried one for this pass. A route found after the search closed
	// is recorded as withheld instead. Only keys are stored — never the URL
	// itself, which is a bearer URL.
	noteOARoute := func(stored *job.Candidate, candidate resolver.Candidate) error {
		target := oaBrowserTarget(candidate)
		if target == "" {
			return nil
		}
		routeKey := job.OARouteKey(target)
		if !oaRoutes.hinted(routeKey) {
			if oaRoutes.closed && oaRoutes.spent[routeKey] {
				return nil
			}
			kind := oaBrowserHintEventKind
			if oaRoutes.closed {
				kind = oaRouteWithheldEventKind
			}
			if err := s.Jobs.RecordEvent(ctx, row.ID, kind,
				map[string]any{"url_key": stored.URLKey, "route_key": routeKey}); err != nil {
				return err
			}
			if oaRoutes.closed {
				return nil
			}
			oaRoutes.hints = append(oaRoutes.hints, oaBrowserHint{urlKey: stored.URLKey, routeKey: routeKey})
		}
		if oaBrowserURL == "" && oaRoutes.offerable(routeKey) {
			oaBrowserURL = target
		}
		return nil
	}
	libKeyTried := false
	hopTried := false
	landingSeeds := make([]landingSeed, 0, 1)
	landingReads := make(map[string]landingRead)
	// Ordinary failed or suppressed links share one recovery route. A
	// review must neither claim that route nor lose its own source's chance
	// to fetch the alternative if the other source's gate closes.
	ordinaryLanding := make(map[string]bool)
	seedLanding := func(stored *job.Candidate, candidate resolver.Candidate, settleID int64, alternate bool) bool {
		if s.LandingReader == nil || candidate.AccessBasis != resolver.AccessOpen || candidate.Landing == "" {
			return false
		}
		if !alternate {
			if ordinaryLanding[candidate.Landing] {
				return false
			}
			ordinaryLanding[candidate.Landing] = true
		}
		landingSeeds = append(landingSeeds, landingSeed{
			parent: candidate, parentKey: stored.URLKey, candidateID: settleID, reviewAlternate: alternate,
		})
		return true
	}
	reviewed := make(map[reviewRequest]reviewObservation)
	skips := suppressionSummary{}
	// Every park or exhaustion this pass reaches reads the summary from ctx
	// (s.park, parkForRetry, the delivery and review parks); the map is
	// filled as the pass skips.
	ctx = withSuppressionSummary(ctx, skips)
	passProbes := map[string]bool{}
	// recordSuppressedSkip settles one suppressed fetch (ADR-0031 R7, R8):
	// outcome suppressed, http_status 0, candidate skipped, and — for an
	// open-access candidate — the same durable browser hint and landing seed
	// a permanent failure would have left, so the OA recovery routes survive
	// the skip. It makes no retryPlan observation.
	recordSuppressedSkip := func(attempt int64, stored *job.Candidate, candidate resolver.Candidate, host string) error {
		if err := s.Jobs.FinishAttempt(ctx, attempt, "suppressed", 0, suppressedDetail(candidate.URL, host)); err != nil {
			return err
		}
		skips.add(host)
		if err := s.Jobs.MarkCandidate(ctx, stored.ID, "skipped"); err != nil {
			return err
		}
		if candidate.AccessBasis != resolver.AccessOpen {
			return nil
		}
		if err := noteOARoute(stored, candidate); err != nil {
			return err
		}
		seedLanding(stored, candidate, 0, false)
		return nil
	}
	// R9 probe revival: a due probe resets exactly one suppressed candidate
	// row to pending before the pending-queue loop runs, because
	// ResetCandidates never revives skipped rows and re-resolved same-URL
	// rows collide with them under candidates_dedupe.
	if err := s.reviveSuppressionProbe(ctx, row.ID, live); err != nil {
		return err
	}
	// Re-derive, before the pending queue is ever consulted, any
	// landing-derived candidate an earlier pass inserted that is still
	// pending or retryable (see rederivableLandingSeeds for why this can't
	// wait for the exhaustion boundary below: that row is next out of
	// NextPendingCandidate, not last). Later batches reuse these reads.
	pendingDerived := map[string]bool{}
	if s.LandingReader != nil {
		reseeds, derived, err := s.rederivableLandingSeeds(ctx, row, live)
		if err != nil {
			return err
		}
		pendingDerived = derived
		for _, seed := range reseeds {
			if !seed.reviewAlternate {
				ordinaryLanding[seed.parent.Landing] = true
			}
		}
		if _, err := s.expandLandingSeeds(ctx, row, live, reseeds, landingReads, &plan); err != nil {
			return err
		}
	}
	for {
		if err := s.Pause.Check(ctx); err != nil {
			return err
		}
		stored, err := s.Jobs.NextPendingCandidate(ctx, row.ID)
		if err != nil {
			return err
		}
		if stored == nil {
			// A permanently failed open-access candidate's own landing page may
			// still advertise a working PDF via citation_pdf_url (see
			// expandLandingSeeds); 10.3389/feduc.2018.00095 had that route in
			// hand on both dead candidate rows (landing_redacted = the doi.org
			// resolver link) and still parked 38 times over 3 days because an
			// unrelated resolver gate kept declaring the pass "not exhausted
			// yet". Drain each batch before the next hop or retry decision.
			if s.LandingReader != nil && len(landingSeeds) > 0 {
				ok, err := s.expandLandingSeeds(ctx, row, live, landingSeeds, landingReads, &plan)
				if err != nil {
					return err
				}
				landingSeeds = landingSeeds[:0]
				if ok {
					continue
				}
			}
			// The pending queue drained. Before any terminal or parking
			// verdict, try the OA sibling hop once — but never pre-empt an
			// ordinary retry wait, where the primary candidates deserve
			// their next attempt first. A pure source gate is not an ordinary
			// retry — no request was made — so it must not suppress a hop onto
			// a sibling source that may not be gated at all.
			// A retained review takes precedence over retry below, so this
			// pass is the last chance to try a sibling or LibKey copy.
			if deferredReview != nil || manual || plan.temporary().IsZero() || s.retryBudgetExhausted(ctx, row.ID) {
				if !hopTried {
					hopTried = true
					ok, err := s.siblingHop(ctx, row, live, &plan)
					if err != nil {
						return err
					}
					if ok {
						continue
					}
				}
				if !libKeyTried && s.LibKey != nil {
					libKeyTried = true
					ok, err := s.libKeyHop(ctx, row, live)
					if err != nil {
						return err
					}
					if ok {
						continue
					}
				}
			}
			break
		}
		candidate, ok := live[stored.URLKey]
		if !ok {
			if pendingDerived[stored.URLKey] {
				// This pending row is a landing-derived candidate the reseed
				// step above recognized but could not revive this pass (the
				// landing-page GET itself failed, or its parent no longer
				// resolves) — a flaky read, not a dead bearer URL. Marking it
				// skipped here would be exactly the bug this whole mechanism
				// exists to fix, one step earlier: retryable lets
				// ResetCandidates hand it back to a later pass instead.
				if err := s.Jobs.MarkCandidate(ctx, stored.ID, "retryable"); err != nil {
					return err
				}
				plan.observeCandidateTemporary(s.Now(), 0, s.RetryDelay)
				continue
			}
			// A prior bearer URL survived only in redacted form; never reconstruct it.
			if err := s.Jobs.MarkCandidate(ctx, stored.ID, "skipped"); err != nil {
				return err
			}
			continue
		}
		if !candidate.Direct {
			// A landing page the browser already tried, or one found after the
			// search closed, is not a manual route: another source listing it
			// must not park the job on it.
			if target := oaBrowserTarget(candidate); target == "" || oaRoutes.offerable(job.OARouteKey(target)) {
				manual = true
			}
			// Whether that manual route needs a sign-in is decided here, where
			// the candidate's access basis is still in hand; the park below has
			// only the flag. An open-access landing page can be fetched by a
			// human with no institution behind them, anything else cannot.
			if candidate.AccessBasis != resolver.AccessOpen {
				manualRequiresAuth = true
			}
			// A non-direct candidate is a landing page the daemon cannot fetch
			// as a file. When it is open access (no institutional login), the
			// extension's provider adapters can still resolve the PDF from the
			// page — so keep the first such URL as the browser-eligible OA URL
			// and route it to the OA browser handoff below instead of a
			// dead-end manual_download. Paywalled landing pages keep the manual
			// route (or the institutional handoff exhaustedCandidates builds).
			//
			// Non-direct rows become skipped below and never re-enter the
			// pending queue. Preserve the route across an unrelated retry,
			// with the same fresh-URL requirement as a blocked direct PDF.
			if err := noteOARoute(stored, candidate); err != nil {
				return err
			}
			if err := s.Jobs.MarkCandidate(ctx, stored.ID, "skipped"); err != nil {
				return err
			}
			continue
		}
		// Host suppression (ADR-0031) sits before ReserveCost and
		// Budgets.Acquire: a skipped fetch spends neither quota nor a
		// provider request. A skip records a fetch-stage attempt (outcome
		// suppressed, http_status 0) and marks the row skipped — never
		// retryable, never a retryPlan observation — so a pass of only skips
		// still exhausts into the sibling hop, landing expansion, and the
		// institutional route (R8). The candidate is not dropped: an OA skip
		// replicates the browser hint and landing seed a permanent failure
		// would have produced (R7). A 429 backoff only defers (O3).
		verdict := s.candidateSuppression(ctx, candidate, passProbes)
		if !verdict.backoffUntil.IsZero() {
			if err := s.Jobs.MarkCandidate(ctx, stored.ID, "retryable"); err != nil {
				return err
			}
			plan.observeCandidateTemporary(s.Now(), verdict.backoffUntil.Sub(s.Now().UTC()), s.RetryDelay)
			continue
		}
		if verdict.skip {
			attempt, err := s.Jobs.StartAttempt(ctx, row.ID, stored.ID, "fetch", stored.Source)
			if err != nil {
				return err
			}
			lastAttempt = attempt
			if err := recordSuppressedSkip(attempt, stored, candidate, verdict.host); err != nil {
				return err
			}
			continue
		}
		request, interchangeable := publicReviewRequest(stored, candidate)
		if interchangeable && reviewed[request].repeated {
			// No request, cost or probe. ResetCandidates can still try this
			// source on a fresh pass; its landing belongs to this source.
			s.releaseUnspentProbe(verdict, passProbes)
			if err := s.Jobs.MarkCandidate(ctx, stored.ID, "retryable"); err != nil {
				return err
			}
			seedLanding(stored, candidate, 0, true)
			continue
		}
		if err := s.Jobs.ReserveCost(ctx, row.ID, stored.Source, stored.CostUSD, row.Policy.MaxCostUSD); err != nil {
			var exceeded *job.ErrCostExceeded
			// A refusal before any request spends no probe: hand it back.
			s.releaseUnspentProbe(verdict, passProbes)
			if errors.As(err, &exceeded) {
				if err := s.Jobs.MarkCandidate(ctx, stored.ID, "skipped"); err != nil {
					return err
				}
				continue
			}
			return err
		}
		// Candidate costs retain their source policy, but a file host's
		// retry delay must never close that source's metadata API gate.
		policy := s.sourcePolicy(stored.Source)
		if s.Budgets != nil {
			if err := s.Budgets.Acquire(ctx, stored.Source, policy, stored.CostUSD); err != nil {
				s.releaseUnspentProbe(verdict, passProbes)
				if releaseErr := s.Jobs.ReleaseReservedCost(context.WithoutCancel(ctx), row.ID, stored.Source, stored.CostUSD); releaseErr != nil {
					return releaseErr
				}
				var exceeded *budget.ErrExceeded
				if errors.As(err, &exceeded) {
					if err := s.Jobs.MarkCandidate(ctx, stored.ID, "retryable"); err != nil {
						return err
					}
					plan.observeBudgetRefusal(err)
					continue
				}
				// A gated source (daily quota reset) is temporary, so the
				// candidate stays retryable and the job parks until the gate
				// lifts — never holding this worker's claim for the window.
				var deferred *budget.ErrDeferred
				if errors.As(err, &deferred) {
					// Unlike the branches around it this one reaches `continue`
					// without a network call in between, so a swallowed failure
					// here leaves the row pending and NextPendingCandidate hands
					// back the same candidate on a tight loop — a hot spin
					// holding the lease instead of parking.
					if err := s.Jobs.MarkCandidate(ctx, stored.ID, "retryable"); err != nil {
						return err
					}
					plan.observeBudgetRefusal(err)
					continue
				}
				return err
			}
		}

		if err := s.Jobs.MarkCandidate(ctx, stored.ID, "fetching"); err != nil {
			s.releaseUnspentProbe(verdict, passProbes)
			return err
		}
		attempt, err := s.Jobs.StartAttempt(ctx, row.ID, stored.ID, "fetch", stored.Source)
		if err != nil {
			s.releaseUnspentProbe(verdict, passProbes)
			return err
		}
		lastAttempt = attempt
		qdir, err := s.Artifacts.QuarantineDir(row.ID)
		if err != nil {
			s.releaseUnspentProbe(verdict, passProbes)
			return err
		}
		temp := filepath.Join(qdir, job.NewID("dl")+".tmp")
		pass := &probePass{hosts: passProbes}
		result, err := s.Fetch(context.WithValue(ctx, probePassKey{}, pass), candidate, temp)
		probed := verdict.probe || pass.probed
		if err != nil {
			if ctx.Err() != nil {
				s.settleCancelledAttempt(ctx, attempt, "cancelled", "context_cancelled")
				return ctx.Err()
			}
			_ = os.Remove(temp)
			// A per-hop gate refusal (R3) records exactly like a candidate-level
			// skip (R8): outcome suppressed, http_status 0, no retryPlan
			// observation, row skipped. The refused host was never contacted.
			if refused, isSuppressed := fetch.IsSuppressed(err); isSuppressed {
				// No request was made, so the cost reserved for it is released.
				if err := s.Jobs.ReleaseReservedCost(context.WithoutCancel(ctx), row.ID, stored.Source, stored.CostUSD); err != nil {
					return err
				}
				if err := recordSuppressedSkip(attempt, stored, candidate, refused); err != nil {
					return err
				}
				continue
			}
			// A per-hop 429 backoff deferral (O3) records like the
			// candidate-level one: the row stays retryable and the job waits
			// out the host's cooldown. It paces a host (usually a redirect
			// target), not the source, so the source budget is never
			// deferred, and the deferred host was never contacted.
			if _, wait, deferred := fetch.IsBackedOff(err); deferred {
				if err := s.Jobs.ReleaseReservedCost(context.WithoutCancel(ctx), row.ID, stored.Source, stored.CostUSD); err != nil {
					return err
				}
				// A 429 that landed after candidateSuppression claimed this
				// host's probe can defer the very first hop. When the gate
				// admitted no hop, nothing was sent, so the probe is unspent:
				// hand it back, or the host would wait a whole probe interval
				// with nothing probed. A deferral later in a redirect chain
				// keeps the claim, because an earlier hop may have reached
				// the probed host already.
				if !pass.admitted {
					s.releaseUnspentProbe(verdict, passProbes)
					probed = pass.probed
				}
				detail := withProbeMarker(fetchAttemptDetail(err, candidate.URL), probed)
				if err := s.Jobs.FinishAttempt(ctx, attempt, fetch.ClassRetryable, 0, detail); err != nil {
					return err
				}
				if err := s.Jobs.MarkCandidate(ctx, stored.ID, "retryable"); err != nil {
					return err
				}
				plan.observeCandidateTemporary(s.Now(), wait, s.RetryDelay)
				continue
			}
			class, status, delay := fetchFailure(err)
			detail := withProbeMarker(fetchAttemptDetail(err, candidate.URL), probed)
			if err := s.Jobs.FinishAttempt(ctx, attempt, class, status, detail); err != nil {
				return err
			}
			s.observeFetchAttempt(ctx, attempt, class, detail)
			s.observeRateLimit(ctx, err)
			if isOABrowserBlocked(candidate, err) {
				// Durable so a later pass whose pending queue is already
				// empty still knows this candidate is browser-recoverable OA
				// (see oaBrowserRoutes.liveURL).
				if err := noteOARoute(stored, candidate); err != nil {
					return err
				}
			}
			switch class {
			case fetch.ClassRetryable:
				if err := s.Jobs.MarkCandidate(ctx, stored.ID, "retryable"); err != nil {
					return err
				}
				plan.observeCandidateTemporary(s.Now(), delay, s.RetryDelay)
			case fetch.ClassBlocked:
				if err := s.Jobs.MarkCandidate(ctx, stored.ID, "skipped"); err != nil {
					return err
				}
			default:
				// The candidate is dead, but its own landing page (Landing on
				// this live candidate, LandingRedacted on the persisted row) may
				// still advertise a working PDF via citation_pdf_url — worth a
				// GET only for open access, where a login-less recovery route
				// actually helps; anything else already has the institutional
				// path this pass tracks separately. Deduplicated by landing URL
				// since Unpaywall and OpenAlex, per the verified incident, can
				// both return the SAME dead link and therefore the same landing
				// page.
				if !seedLanding(stored, candidate, stored.ID, false) {
					if err := s.Jobs.MarkCandidate(ctx, stored.ID, "invalid"); err != nil {
						return err
					}
				}
			}
			continue
		}
		if result.TempPath == "" {
			result.TempPath = temp
		}
		successDetail := withProbeMarker(fmt.Sprintf("bytes=%d mime=%s host=%s", result.SizeBytes, result.SniffedMIME, result.FinalHost), probed)
		if err := s.Jobs.FinishAttempt(ctx, attempt, "success", result.HTTPStatus, successDetail); err != nil {
			_ = os.Remove(result.TempPath)
			return err
		}
		s.observeFetchAttempt(ctx, attempt, "success", successDetail)
		if err := s.Jobs.Transition(ctx, row.ID, job.StateFetching, job.StateValidating,
			map[string]any{"candidate_id": stored.ID, "source": stored.Source}, job.WithCandidate(stored.ID)); err != nil {
			_ = os.Remove(result.TempPath)
			return err
		}

		accepted, parked, candidateReview, err := s.validateFetchCandidate(ctx, row, stored, result, candidate.BoundISBN(), deferredReview != nil)
		if interchangeable {
			reviewed[request] = reviewed[request].observe(result.SHA256, candidateReview)
		}
		if candidateReview != nil {
			seedLanding(stored, candidate, 0, true)
			if deferredReview == nil {
				deferredReview = candidateReview
			} else if candidateReview.binding.QuarantinePath != deferredReview.binding.QuarantinePath {
				// Prefer an uncertain match to a contradictory DOI. Within each
				// class, keep the first file in rank and durable ID order.
				discard := candidateReview
				if candidateReview.uncertain && !deferredReview.uncertain {
					discard, deferredReview = deferredReview, candidateReview
				}
				if err := s.discardDeferredIdentityReview(ctx, discard); err != nil {
					return err
				}
			}
		}
		if err != nil {
			return err
		}
		if accepted || parked {
			// A later candidate supplied the final outcome. The deferred wrong
			// bytes are no longer review evidence and must not remain in the
			// quarantine directory after a ready or parked result.
			review := deferredReview
			deferredReview = nil
			if errors.Is(context.Cause(ctx), job.ErrLeaseLost) {
				return nil
			}
			if err := s.discardDeferredIdentityReview(context.WithoutCancel(ctx), review); err != nil {
				return err
			}
			return nil
		}
		// Rejection returned the job to fetching to try the next candidate.
	}
	// A retained identity review outranks manual, retry, browser-handoff and
	// exhaustion outcomes only after every immediate queue expansion has run.
	// Materialize it before this pass can release its lease or clean quarantine
	// on a later Process call.
	if deferredReview != nil {
		// Only the review that opens is worth the lookups, not every candidate.
		s.explainDOISpellings(ctx, row, deferredReview)
		if errors.Is(context.Cause(ctx), job.ErrLeaseLost) {
			// Abandoned mid-queue: the job may belong to another worker now,
			// so do not materialize against it.
			return ctx.Err()
		}
		review := deferredReview
		deferredReview = nil
		return s.materializeDeferredIdentityReview(context.WithoutCancel(ctx), row.ID, review)
	}

	// Classification, not gating. Conservative is documented to "emit
	// institutional or document-delivery actions, but not open them"
	// (docs/concepts/access-modes.md), and emitting this park is exactly that —
	// papio tells the operator what it found and drives no browser. So the park
	// stays in every mode; what was wrong was the hardcoded false, which
	// labelled a paywalled landing page as needing no sign-in and so lied to
	// the one field the access-mode safety check reads.
	if manual && oaBrowserURL == "" {
		if _, err := s.Jobs.OpenHumanAction(ctx, row.ID, "manual_download",
			"a resolver returned a landing page but no verified direct PDF",
			job.Access(manualRequiresAuth, "landing_page"),
			job.WithHumanActionDiagnosis(job.DiagnosisReasonLandingPageOnly)); err != nil {
			return err
		}
		return s.park(ctx, row.ID, job.StateFetching, job.StateAwaitingHuman,
			job.WithCutoverDecision(
				map[string]any{"reason": "landing_page_only"},
				job.InstitutionCutoverDecision{
					Blocker:                job.InstitutionCutoverBlockerLiveSourceRemaining,
					CanaryReadyRouteExists: false,
				},
			))
	}
	if !plan.empty() {
		return s.parkForRetry(ctx, row, job.StateFetching, plan,
			plan.fetchRetryDetail(),
			job.TerminalReasonTemporaryCandidateFailuresDidNotClear, oaBrowserURL)
	}
	return s.exhaustedCandidates(ctx, row, job.StateFetching, "candidates_exhausted", job.TerminalReasonCandidatesExhausted, oaBrowserURL)
}

// parkForRetry schedules the next attempt, or gives up. A source gate alone
// is not an exhaustion verdict: if the pass still has a live open-access
// candidate, the existing retry path remains the destination even after older
// temporary retries spent the bounded budget.
//
// This distinction records the measured JMIR AI incident on 2026-08-23:
// DOI 10.2196/83927 held the institutional fence after 17 materialization
// claims, 16 abandoned, while 58 healthy sibling papers waited. Its OA route
// was gated, not exhausted.
func (s *Service) parkForRetry(ctx context.Context, row *job.Row, from string, plan retryPlan, detail map[string]any, exhaustedReason job.TerminalReason, oaBrowserURL string) error {
	now := s.Now().UTC()
	schedule := plan.schedule(now, s.RetryDelay, s.retryBudgetExhausted(ctx, row.ID), s.alreadyWaitedPastExhaustion(ctx, row.ID))
	if schedule.exhausted {
		return s.exhaustedCandidates(ctx, row, from, "retry_budget_exhausted", exhaustedReason, oaBrowserURL)
	}
	// A local throttle on one discovery source need not stall a delegated
	// browser route after other sources answered. Keep the retry if there
	// is no usable route, or if a provider or candidate needs another try.
	if plan.advisoryBackoffs > 0 && plan.sourcesCalled > 0 && plan.temporary().IsZero() &&
		!plan.hasClosedSourceGate() && s.Config.EffectiveAccessMode(row.Policy.AccessMode) == config.ModeDelegated {
		if oaBrowserURL != "" {
			return s.exhaustedCandidates(ctx, row, from, "candidates_exhausted", exhaustedReason, oaBrowserURL)
		}
		if base, ok := s.Config.OpenURLBaseFor(row.Policy.Resolver); ok && base != "" &&
			row.Work.HasInstitutionalIdentifier() && !s.institutionalRouteExhausted(ctx, row.ID) {
			if err := s.Pause.Check(ctx); err != nil {
				return err
			}
			if routeable, _, _ := s.handoffGate(ctx, row.Work, row.Policy.Resolver); routeable {
				return s.parkInstitutional(ctx, row, from, config.ModeDelegated)
			}
		}
	}
	detail["retry_kind"] = schedule.kind
	detail = withSuppressionDetail(ctx, job.WithCutoverDecision(detail, schedule.cutover))
	return s.Jobs.Transition(ctx, row.ID, from, job.StateRetryWait, detail, job.WithRetryAt(schedule.at))
}

// resetsRetryBudget recognizes the marker written only by job.Store.Retry.
// Browser retry reasons do not identify operator intent: the pacer uses them too.
func resetsRetryBudget(event map[string]any) bool {
	if event["kind"] != "job.retry_requested" {
		return false
	}
	detail, _ := event["detail"].(map[string]any)
	reset, _ := detail["retry_budget_reset"].(bool)
	return reset
}

// alreadyWaitedPastExhaustion reports whether this job has already spent its
// one post-exhaustion wait on a pending gate since its latest explicit retry.
func (s *Service) alreadyWaitedPastExhaustion(ctx context.Context, jobID string) bool {
	events, err := s.Jobs.Events(ctx, jobID)
	if err != nil {
		return true // fail closed: prefer settling to looping
	}
	for i := len(events) - 1; i >= 0; i-- {
		event := events[i]
		kind, _ := event["kind"].(string)
		if resetsRetryBudget(event) {
			break
		}
		if kind != "job.transition" {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		if kind, _ := detail["retry_kind"].(string); kind == retryKindExhaustedGate {
			return true
		}
	}
	return false
}

func (s *Service) park(ctx context.Context, jobID, from, to string, detail map[string]any, opts ...job.TransitionOpt) error {
	// A pass that suppressed daemon fetches names them on whatever park it
	// reaches (ADR-0031 R10); outside such a pass this is a no-op.
	detail = withSuppressionDetail(ctx, detail)
	if err := s.Jobs.Transition(ctx, jobID, from, to, detail, opts...); err != nil {
		return err
	}
	s.notifyParked(ctx, jobID, to)
	return nil
}

// parkWithAction opens a human action and parks the job in one store
// transaction, then routes the notice. A failed transition leaves no open
// action behind.
func (s *Service) parkWithAction(ctx context.Context, jobID, from, actionKind, actionDetail string, detail map[string]any, access job.AccessClassification) error {
	if err := s.Jobs.ParkWithHumanAction(ctx, jobID, from, job.StateAwaitingHuman, actionKind, actionDetail, detail, access); err != nil {
		return err
	}
	s.notifyParked(ctx, jobID, job.StateAwaitingHuman)
	return nil
}

// notifyParked routes the "work waiting for you" notice for a job that has
// just landed in a human-attention state. It is separate from park because a
// caller that parks and opens its action in one store transaction still owes
// the same notice, and routing is deliberately not part of that transaction.
func (s *Service) notifyParked(ctx context.Context, jobID, to string) {
	if s.Notifier == nil || (to != job.StateAwaitingHuman && to != job.StateNeedsReview) {
		return
	}
	// The transition and action row are durable before routing. A routing
	// failure is deliberately swallowed so acquisition remains authoritative.
	actions, err := s.Jobs.ListOpenHumanActionsForJobs(context.WithoutCancel(ctx), []string{jobID})
	if err != nil {
		log.Printf("papio: notification action lookup for job %s: %v", jobID, err)
		return
	}
	action := job.HumanAction{JobID: jobID}
	if len(actions) > 0 {
		action = actions[len(actions)-1]
	}
	happened := s.Now().UTC()
	if created, parseErr := time.Parse(time.RFC3339Nano, action.CreatedAt); parseErr == nil {
		happened = created.UTC()
	}
	window := 5 * time.Minute
	if policy, policyErr := notify.ResolvePolicy(s.notifyConfig()); policyErr == nil {
		if configured := policy.For(notify.CategoryDecisionOpened).Window; configured > 0 {
			window = configured
		}
	}
	windowStart := happened.Truncate(window)
	aggregate := fmt.Sprintf("decision:%s", windowStart.Format(time.RFC3339Nano))
	if action.BlockedBy != "" {
		// One typed gate/claim is one effective turn, regardless of dependent
		// siblings. Its durable identity remains stable across the coalescing
		// window so it cannot create duplicate notices.
		aggregate = "gate:" + action.BlockedBy
	}
	event := notify.Event{
		Message: "papio has work waiting for you — open the papio inbox",
		Count:   1,
	}
	if err := s.Jobs.RecordEvent(context.WithoutCancel(ctx), jobID, "notification.intent", map[string]any{
		"event_kind": "action.opened", "category": string(notify.CategoryDecisionOpened),
		"phase": string(notify.PhaseOpened), "aggregate_key": aggregate,
		"window_start": windowStart.Format(time.RFC3339Nano),
	}); err != nil {
		log.Printf("papio: recording action notification for job %s: %v", jobID, err)
		return
	}
	intent := notify.Intent{
		EventKind: "action.opened", Category: notify.CategoryDecisionOpened,
		AggregateKey: aggregate, Phase: notify.PhaseOpened,
		WindowStart: windowStart, JobID: jobID,
		HappenedAt: happened, Message: event.Message, Detail: event,
	}
	if err := s.Notifier.Route(context.WithoutCancel(ctx), intent); err != nil {
		log.Printf("papio: routing action notification for job %s: %v", jobID, err)
	}
}

// exhaustion boundary (institutional handoff, or unavailable) instead of
// re-scheduling another attempt.
const maxRetryAttempts = 8

// retryBudgetExhausted reports whether a job has already spent its bounded
// attempts since its latest explicit retry. It counts durable transition events
// into retry_wait but skips parks that made no request at all — retryKindSourceGate
// (a durable gate held the source back) and retryKindAdvisory (this process's own token
// bucket did). Charging either would settle a job "temporary source failures
// did not clear" about sources papio never called. Events written before
// those discriminators existed carry no retry_kind and are counted, which
// preserves the original bound for existing jobs.
//
// An unreadable history fails CLOSED. This function is the only bound on
// provider spend for a job whose candidates are all dead, so treating "I
// cannot prove any budget remains" as "budget remains" makes the bound
// unenforceable by construction: a persistently failing Events read authorizes
// unlimited paid passes. Its sibling alreadyWaitedPastExhaustion has always
// failed closed for the same reason, and the cost of being wrong here is one
// job settling early — recoverable with `papio jobs retry` — against a
// provider quota that is not recoverable until the next reset.
func (s *Service) retryBudgetExhausted(ctx context.Context, jobID string) bool {
	exhausted, err := s.retryBudgetExhaustedProven(ctx, jobID)
	if err != nil {
		return true
	}
	return exhausted
}

// retryBudgetExhaustedProven reports exhaustion only from history it actually
// read, and hands the read error back instead of folding it into the verdict.
//
// The distinction is load-bearing because exhaustion is consumed in two
// opposite senses. For liveness (parkForRetry, siblingHop) "unknown" must mean
// "stop", so retryBudgetExhausted above fails closed. But resolve() also reads
// exhaustion as a positive PERMIT — it is one arm of atBoundary, which is what
// authorizes the ten-credit fuzzy search — and there "unknown" must not mean
// "go". A single transient Events failure would otherwise buy a search that no
// proven fact justified: the read fails once, exhaustion reads true, the
// separate marker read then succeeds and finds no marker, and the expensive
// query runs while an ordinary temporary retry was still pending.
func (s *Service) retryBudgetExhaustedProven(ctx context.Context, jobID string) (bool, error) {
	events, err := s.Jobs.Events(ctx, jobID)
	if err != nil {
		return false, err
	}
	n := 0
	for i := len(events) - 1; i >= 0; i-- {
		event := events[i]
		kind, _ := event["kind"].(string)
		if resetsRetryBudget(event) {
			break
		}
		if kind != "job.transition" {
			continue
		}
		detail, ok := event["detail"].(map[string]any)
		if !ok {
			// Jobs.Events decodes each detail with `_ = json.Unmarshal(...)`, so
			// an illegible row arrives as a nil map rather than an error.
			// Skipping it would silently shrink the retry budget's evidence and
			// let a job keep spending; a transition to some unknown state is
			// still a transition this job made, so surface the doubt to the
			// caller and let each read decide what unknown means.
			return false, fmt.Errorf("job %s: unreadable transition detail", jobID)
		}
		if to, _ := detail["to"].(string); to != job.StateRetryWait {
			continue
		}
		switch kind, _ := detail["retry_kind"].(string); kind {
		case retryKindSourceGate, retryKindAdvisory:
			continue
		}
		n++
	}
	return n >= maxRetryAttempts, nil
}

// institutionalRouteExhausted reports whether an institutional OpenURL route
// has already conclusively reported no entitlement for this job. The event is
// durable so a rediscovery pass after a daemon restart cannot offer that route
// again. A read error is deliberately non-escalating, like retryBudgetExhausted:
// another institutional offer is safer than falsely hiding available access.
func (s *Service) institutionalRouteExhausted(ctx context.Context, jobID string) bool {
	events, err := s.Jobs.Events(ctx, jobID)
	if err != nil {
		return false
	}
	for _, event := range events {
		if kind, _ := event["kind"].(string); kind == "browser.no_entitlement_requeue" {
			return true
		}
	}
	return false
}

// oaHandoffFallbackEventKind is the bridge's record that an open-access
// browser route reported no entitlement and fell back to the institution.
const oaHandoffFallbackEventKind = job.OAHandoffFallbackEvent

// OpenAccessRouteRemains reports whether a job still holds an open-access
// route that has not itself failed: an open-access candidate a fresh pass
// would fetch, or a browser-eligible one an earlier pass recorded
// (job.oa_browser_hint) that no browser attempt has spent. It names no URL.
// Rediscovery re-derives a live one, and exhaustion settles the job
// no_entitlement when the route is gone, so the bridge's library
// no_entitlement need not end a job that still has one.
func (s *Service) OpenAccessRouteRemains(ctx context.Context, jobID string) (bool, error) {
	routes, err := s.oaBrowserRoutes(ctx, jobID)
	if err != nil {
		return false, err
	}
	if routes.remains() {
		return true, nil
	}
	return s.Jobs.HasOpenAccessCandidateToTry(ctx, jobID)
}

// SpendOpenAccessRoute records that the open-access browser route to target
// failed with no library route to follow it, and reports whether the job holds
// another open-access route (OpenAccessRouteRemains). Repeating it for one
// route records nothing.
func (s *Service) SpendOpenAccessRoute(ctx context.Context, jobID, target, failure string) (bool, error) {
	routes, err := s.oaBrowserRoutes(ctx, jobID)
	if err != nil {
		return false, err
	}
	routeKey := job.OARouteKey(target)
	if !routes.spent[routeKey] {
		if err := s.Jobs.RecordEvent(ctx, jobID, job.OARouteSpentEvent,
			map[string]any{"route_key": routeKey, "reason": failure}); err != nil {
			return false, err
		}
		routes.spent[routeKey] = true
	}
	if routes.remains() {
		return true, nil
	}
	return s.Jobs.HasOpenAccessCandidateToTry(ctx, jobID)
}

// SelectInstitutionalHandoffDetail chooses the first institutional access
// route for a job with a resolver. It records the publisher-first or
// library-first choice before the caller opens the action, so a failed open
// cannot repeat the DOI.
//
// Route memory (spec agent-actions-v2 section 8.2) applies only where the
// publisher-first offer for every DOI applies: delegated access with a valid
// OpenAthens domain or EZproxy prefix. There, when the institution profile and the DOI's
// registrant prefix remember that the publisher refused and the library then
// produced a validated PDF, the library route goes first and the publisher
// route stays its fallback (job.FallBackToPublisherAfterLibraryFirst).
func SelectInstitutionalHandoffDetail(ctx context.Context, cfg *config.Config, jobs *job.Store, row *job.Row, mode string) (string, error) {
	inst, _ := cfg.InstitutionFor(row.Policy.Resolver)
	institutionalLogin := inst.HasInstitutionalLoginRoute()
	delegated := mode == config.ModeDelegated
	adapterID, ok := routes.PublisherFirstAdapter(row.Work, institutionalLogin, delegated)
	if !ok {
		return InstitutionalOpenURLHandoffDetail, nil
	}
	var memory job.RouteMemoryKey
	if prefix, ok := routes.DOIRegistrantPrefix(row.Work.DOI); ok && institutionalLogin && delegated {
		if key, ok := job.NewRouteMemoryKey(row.Policy.Resolver, prefix); ok {
			memory = key
			// A memory read failure keeps the publisher-first order this
			// job would have had without memory.
			if libraryFirst, err := jobs.LibraryFirst(ctx, key, row.Work); err == nil && libraryFirst {
				if _, err := jobs.RecordLibraryFirstOffer(ctx, row.ID, adapterID, key); err != nil {
					return "", err
				}
				return InstitutionalOpenURLHandoffDetail, nil
			}
		}
	}
	recorded, err := jobs.RecordPublisherFirstOffer(ctx, row.ID, adapterID, memory)
	if err != nil {
		return "", err
	}
	if !recorded {
		return InstitutionalOpenURLHandoffDetail, nil
	}
	return job.PublisherFirstHandoffDetail, nil
}

// handoffGate reports whether this work carries an identifier a human handoff
// could actually act on, and — when it does not — the durable classification
// that says why.
//
// The syntactic half is HasInstitutionalIdentifier: no DOI/PMID/arXiv/OpenAlex id
// means no automatic fetch route a login can open; ISBN is a deliberate
// human-assisted catalogue/ebook exception handled by exhaustedCandidates.
// The second half exists because a DOI that merely *parses* is not a DOI that
// exists. A mistyped one survives every upstream check — Crossref, OpenAlex,
// EuropePMC and Unpaywall all report "no record" and "no open copy" as the
// same empty result — and then reaches the link resolver, which has nothing to
// match and bounces the user to doi.org's "DOI NOT FOUND" page. The handoff
// can never be completed, so it re-offers on every session-live tick and
// re-notifies on the reminder schedule forever.
//
// The registry is consulted only when a DOI is the sole fetchable identifier
// (a PMID, arXiv id or OpenAlex id is its own route) and only where a handoff
// is actually about to be created or repaired. A probe failure fails open,
// like institutionalRouteExhausted: during a registry outage another handoff
// is far cheaper than terminating a job that was perfectly fetchable. The
// registry client memoizes answers, so the once-a-minute repair sweep over
// every parked job does not become a request per job per tick. A repair
// sweep additionally stops probing after the first probe failure in a pass
// (see handoffGateWithProbe): a black-holed registry must not cost one
// timeout per DOI-only park.
func (s *Service) handoffGate(ctx context.Context, w work.Work, resolverName string) (ok bool, reason string, terminal job.TerminalReason) {
	ok, _, reason, terminal = s.handoffGateWithProbe(ctx, w, resolverName, true)
	return ok, reason, terminal
}

// handoffGateWithProbe is handoffGate with a probe budget: when allowProbe is
// false a DOI-only work is treated as unknown (fail open) without touching
// the registry. It reports whether the registry probe failed so a caller
// sweeping many parks can stop probing after the first transport error.
func (s *Service) handoffGateWithProbe(ctx context.Context, w work.Work, resolverName string, allowProbe bool) (ok bool, probeFailed bool, reason string, terminal job.TerminalReason) {
	if !w.HasInstitutionalIdentifier() {
		// ISBN is deliberately not a fetchable identifier: the institutional
		// resolver can locate a catalogue or ebook record, but papio cannot
		// automatically fetch and validate a book PDF from it. The one
		// exception, an open-access copy found by the open_books source, never
		// reaches this gate: it is a candidate, fetched and validated before
		// the pass is exhausted. An ISBN is nevertheless actionable in the
		// human-assisted institutional flow when that profile has a usable
		// OpenURL destination.
		if w.ISBN != "" {
			if base, configured := s.Config.OpenURLBaseFor(resolverName); configured && base != "" {
				return true, false, "", ""
			}
		}
		return false, false, "no_identifier", job.TerminalReasonNoIdentifier
	}
	if s.DOIRegistry == nil || w.DOI == "" || w.PMID != "" || w.ArXiv != "" || w.OpenAlex != "" {
		return true, false, "", ""
	}
	if !allowProbe {
		return true, false, "", ""
	}
	registered, err := s.DOIRegistry.Registered(ctx, w.DOI)
	if err != nil {
		return true, true, "", ""
	}
	if registered {
		return true, false, "", ""
	}
	return false, false, "doi_not_registered", job.TerminalReasonDOINotRegistered
}

func (s *Service) parkInstitutional(ctx context.Context, row *job.Row, from, mode string) error {
	var detail string
	if !row.Work.HasInstitutionalIdentifier() && row.Work.ISBN != "" {
		// Persist the assisted-only ceiling before a restarted bridge can
		// advertise delegated automation for a catalogue handoff.
		if err := s.Jobs.NarrowPolicyAccessMode(ctx, row.ID, config.ModeAssisted); err != nil {
			return err
		}
		row.Policy.AccessMode = config.ModeAssisted
		detail = InstitutionalBookOpenURLHandoffDetail
	} else {
		var err error
		detail, err = SelectInstitutionalHandoffDetail(ctx, &s.Config, s.Jobs, row, mode)
		if err != nil {
			return err
		}
	}
	if detail == InstitutionalOpenURLHandoffDetail {
		s.lookUpLibKey(ctx, row)
		detail = s.LibraryHandoffDetail(*row)
	}
	return s.parkWithAction(ctx, row.ID, from, "openurl_handoff", detail,
		job.WithCutoverDecision(
			map[string]any{"reason": "institutional_handoff"},
			job.InstitutionCutoverDecision{Blocker: job.InstitutionCutoverBlockerNone},
		), job.HandoffAccess(detail))
}

// exhaustedCandidates handles the terminal "no direct candidate" boundary —
// either resolving produced zero legal candidates or fetching exhausted them
// all without an artifact. A bot-blocked open-access candidate gets one
// browser-native attempt before the identifier gate because its PDF can still
// be fetched without a DOI; an authentication wall on that offer is settled by
// the bridge as no_identifier rather than becoming an institutional handoff.
// The action detail carries the live OA URL solely for the browser bridge; it
// is never copied into job events or protocol metadata.
func (s *Service) exhaustedCandidates(ctx context.Context, row *job.Row, from, reason string, terminal job.TerminalReason, oaBrowserURL string) error {
	// The routes below can send a registry probe or a delivery request.
	if err := s.Pause.Check(ctx); err != nil {
		return err
	}
	mode := s.Config.EffectiveAccessMode(row.Policy.AccessMode)
	decision := job.InstitutionCutoverDecision{
		Blocker:                job.InstitutionCutoverBlockerNone,
		CanaryReadyRouteExists: false,
	}
	switch mode {
	case config.ModeAssisted, config.ModeDelegated:
		if oaBrowserURL != "" {
			if err := s.Jobs.ParkOpenAccessHandoff(ctx, row.ID, from, OABrowserHandoffActionDetail(oaBrowserURL),
				job.WithCutoverDecision(
					map[string]any{"reason": "open_access_browser_handoff"},
					job.InstitutionCutoverDecision{
						Blocker:                job.InstitutionCutoverBlockerLiveSourceRemaining,
						CanaryReadyRouteExists: false,
					},
				)); err != nil {
				return err
			}
			s.notifyParked(ctx, row.ID, job.StateAwaitingHuman)
			return nil
		}
		institutionalExhausted := s.institutionalRouteExhausted(ctx, row.ID)
		base, hasBase := s.Config.OpenURLBaseFor(row.Policy.Resolver)
		routeable, gateReason, gateTerminal := s.handoffGate(ctx, row.Work, row.Policy.Resolver)
		switch {
		// A work with no identifier a login could act on must never be routed
		// to an institutional sign-in. An ISBN is the one assisted exception:
		// the resolver can locate a catalogue or ebook record from its book
		// metadata, while papio leaves the human to obtain any readable file.
		// A bare title or an unregistered DOI still lands on a catalogue/error
		// page — no login produces a PDF, so those handoffs spend the user's SSO
		// round trip and park forever.
		case !routeable:
			reason, terminal = gateReason, gateTerminal
			if gateReason == "no_identifier" || gateReason == "doi_not_registered" {
				decision.Blocker = job.InstitutionCutoverBlockerIdentifierGate
			} else {
				decision.Blocker = job.InstitutionCutoverBlockerNoLegalRoute
			}
		case hasBase && base != "" && !institutionalExhausted:
			return s.parkInstitutional(ctx, row, from, mode)
		default:
			// institutionalExhausted, or no institutional OpenURL route was
			// ever configured for this profile: the plain-OpenURL handoff has
			// nothing further to offer this pass. ADR-0017 Decision 4
			// supersedes the no_entitlement collapse that follows for the
			// case where a document-delivery route was actually configured
			// and pursued (Consequences: "superseded ... for the case where
			// a delivery route was actually configured and pursued; the
			// terminal reason remains correct for the case where no route
			// exists at all"). deliveryRoute is itself a no-op — Configured
			// stays false — whenever s.Delivery is nil or this profile has no
			// document_delivery block, which keeps both terminal/reason
			// assignments below byte-for-bit identical to pre-ADR-0017
			// behavior.
			if institutionalExhausted {
				terminal = job.TerminalReasonNoEntitlement
			}
			_, _, configured := s.deliveryConfigured(row)
			if configured {
				decision.Blocker = job.InstitutionCutoverBlockerNone
			} else {
				decision.Blocker = job.InstitutionCutoverBlockerNoLegalRoute
			}
			result, err := s.deliveryRoute(withCutoverDecision(ctx, decision), row, from)
			if err != nil {
				return err
			}
			if result.Configured {
				return nil
			}
		}
	case config.ModeConservative:
		// Same gate: an OpenURL built from a bare title or an unregistered DOI
		// is not worth surfacing.
		routeable, gateReason, gateTerminal := s.handoffGate(ctx, row.Work, row.Policy.Resolver)
		base, hasBase := s.Config.OpenURLBaseFor(row.Policy.Resolver)
		if hasBase && base != "" && routeable {
			decision.Blocker = job.InstitutionCutoverBlockerPolicyGate
			if _, err := s.Jobs.OpenHumanAction(ctx, row.ID, "openurl_available",
				"no direct candidates; institutional OpenURL available but not opened in conservative mode",
				// An advisory, not a sign-in prompt: it exists precisely to say
				// that institutional access was NOT opened.
				job.Access(false, "")); err != nil {
				return err
			}
		}
		// ADR-0017 Decision 3B condition 1: conservative mode discovers a
		// configured delivery route but never opens or submits it. Preserve
		// that observation independently of the cutover blocker payload.
		if _, dd, ok := s.deliveryConfigured(row); ok && routeable {
			if err := s.Jobs.RecordEvent(ctx, row.ID, "delivery.route_discovered", map[string]any{
				"provider": dd.Kind,
				"reason":   "not opened in conservative mode",
			}); err != nil {
				return err
			}
		}
		// A syntactically handoff-capable work is not itself a legal route:
		// without an OpenURL destination, and without a configured delivery
		// service, conservative mode has nothing institutional to discover or
		// hold back. Keep the identifier gate above distinct, but classify this
		// exhausted boundary as no_legal_route rather than the initial none.
		if !routeable {
			reason, terminal = gateReason, gateTerminal
			if gateReason == "no_identifier" || gateReason == "doi_not_registered" {
				decision.Blocker = job.InstitutionCutoverBlockerIdentifierGate
			} else {
				decision.Blocker = job.InstitutionCutoverBlockerNoLegalRoute
			}
		} else if hasBase && base != "" {
			decision.Blocker = job.InstitutionCutoverBlockerPolicyGate
		} else if _, _, configured := s.deliveryConfigured(row); configured {
			decision.Blocker = job.InstitutionCutoverBlockerPolicyGate
		} else {
			decision.Blocker = job.InstitutionCutoverBlockerNoLegalRoute
		}
	}
	err := s.Jobs.Transition(ctx, row.ID, from, job.StateUnavailable,
		job.WithCutoverDecision(
			withSuppressionDetail(ctx, map[string]any{"reason": reason}),
			decision,
		), job.WithTerminalReason(terminal))
	if err == nil {
		s.recordStandaloneOutcome(ctx, row)
	}
	return err
}

// DeliveryRouteResult reports what one document-delivery route evaluation
// did for a job (ADR-0017 Decision 3B/4). exhaustedCandidates's automatic
// call only consults Configured; SubmitDelivery returns the rest to its RPC
// caller.
type DeliveryRouteResult struct {
	// Configured is false when the job's institution profile has no
	// document_delivery configured or s.Delivery is nil — the ADR-0017
	// route is off for this job, nothing was evaluated, and the job was
	// left untouched. It is the only field callers need to decide whether
	// to fall back to their own pre-ADR-0017 handling.
	Configured bool
	Branch     delivery.BranchDecision
	Decision   delivery.Decision
	Request    *delivery.Request
}
type cutoverDecisionContextKey struct{}

func withCutoverDecision(ctx context.Context, decision job.InstitutionCutoverDecision) context.Context {
	return context.WithValue(ctx, cutoverDecisionContextKey{}, decision)
}
func deliveryRetryCutoverDetail(ctx context.Context, detail map[string]any) map[string]any {
	detail = withSuppressionDetail(ctx, detail)
	decision, ok := ctx.Value(cutoverDecisionContextKey{}).(job.InstitutionCutoverDecision)
	if !ok {
		return detail
	}
	decision.Blocker = job.InstitutionCutoverBlockerTransientRetryRemaining
	decision.CanaryReadyRouteExists = false
	return job.WithCutoverDecision(detail, decision)
}

func deliveryCutoverDetail(ctx context.Context, detail map[string]any) map[string]any {
	detail = withSuppressionDetail(ctx, detail)
	decision, ok := ctx.Value(cutoverDecisionContextKey{}).(job.InstitutionCutoverDecision)
	if !ok {
		return detail
	}
	return job.WithCutoverDecision(detail, decision)
}

// SubmitDelivery runs the same Decision 3B/4 idempotency-branch-then-gate
// path exhaustedCandidates takes automatically when ordinary candidates are
// exhausted, for an explicit operator/RPC-triggered call (`papio delivery
// submit <job-id>`). It transitions the job exactly as the automatic call
// does: submit -> retry_wait pending on success, or retry_wait/
// resolver_temporarily_unavailable on a transport failure (never
// awaiting_human for an ordinary outage — see submitToProvider),
// prefill/enrich_then_prefill -> awaiting_human with the document_delivery
// action, join_poll -> retry_wait pending on the existing row,
// adopt_fulfilled/reconcile/resubmission_policy -> awaiting_human with the
// document_delivery action. Like any other Transition call, it fails with
// job.ErrConflict if jobID's current state cannot reach the resulting state
// (e.g. a job already mid-poll for the same live request) — callers should
// check delivery.get's row state first.
//
// It places a real provider request, so it first checks that the job can own
// one. A resolving job is already caller-owned (the reconciliation path
// repairs a parked job into resolving before it calls this). A queued or
// retry_wait job is claimed under a lease and moved to resolving the way
// Process does, so no worker can drive it at the same time. Every other state
// (terminal, awaiting_human, mid-fetch) is refused with job.ErrConflict before
// any request row exists or any POST is sent: the post-POST record would not
// match such a job, leaving a provider request papio cannot track.
func (s *Service) SubmitDelivery(ctx context.Context, jobID string) (result DeliveryRouteResult, retErr error) {
	row, err := s.Jobs.Get(ctx, jobID)
	if err != nil {
		return DeliveryRouteResult{}, err
	}
	if _, _, configured := s.deliveryConfigured(row); !configured {
		// Nothing would be placed: answer "not configured" without claiming
		// or moving the job, whatever state it is in.
		return DeliveryRouteResult{}, nil
	}
	switch row.State {
	case job.StateResolving:
		// Caller-owned: see the doc comment above.
	case job.StateQueued, job.StateRetryWait:
		owner := deliverySubmitOwnerPrefix + "-" + jobID
		claimed, err := s.Jobs.Claim(ctx, jobID, owner, deliverySubmitLease)
		if err != nil {
			return DeliveryRouteResult{}, err
		}
		if claimed == nil {
			return DeliveryRouteResult{}, fmt.Errorf("%w: job %s is %s but cannot be claimed now (leased by a worker, or its retry is not due yet); retry the submit later",
				job.ErrConflict, jobID, row.State)
		}
		// Release on every exit: a route failure leaves the job resolving, and
		// the scheduler must be able to recover it rather than wait out the lease.
		// A failed release is reported: the job then stays leased until expiry,
		// and the caller must not read the route result as a clean outcome.
		defer func() {
			if releaseErr := s.Jobs.Release(context.WithoutCancel(ctx), jobID, owner); releaseErr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("releasing manual delivery lease for job %s: %w", jobID, releaseErr))
			}
		}()
		if err := s.Jobs.Transition(ctx, jobID, claimed.State, job.StateResolving,
			map[string]any{"reason": "manual_delivery_submit"}); err != nil {
			return DeliveryRouteResult{}, err
		}
		row, err = s.Jobs.Get(ctx, jobID)
		if err != nil {
			return DeliveryRouteResult{}, err
		}
	default:
		return DeliveryRouteResult{}, fmt.Errorf("%w: job %s is %s; a document-delivery request can only be submitted for a queued, retry_wait or resolving job",
			job.ErrConflict, jobID, row.State)
	}
	return s.deliveryRoute(ctx, row, row.State)
}

// DeliveryPreview is what SubmitDelivery would do for a job, computed without
// doing it. Decision and GateClass are set only when Branch is
// BranchEvaluateGate: every other branch acts on an existing Request and
// never reaches the gate.
type DeliveryPreview struct {
	// Configured is false when s.Delivery is nil or the job's institution
	// profile has no document_delivery block: SubmitDelivery would do nothing.
	Configured bool
	Provider   string
	Branch     delivery.BranchDecision
	Decision   delivery.Decision
	GateClass  string
	// Request is the existing delivery request that would govern the job, if
	// any. It may belong to another job that shares the idempotency key.
	Request *delivery.Request
}

// PreviewDelivery runs the read-only half of deliveryRoute: the idempotency
// branch and, for a fresh key, the gate verdict. It must stay free of every
// write deliveryRoute makes — binding the job to a shared request, appending
// the gate event, creating the row, calling the provider, and moving the job —
// so that an operator can see whether `delivery submit --confirm` would lodge
// a real provider request before confirming.
func (s *Service) PreviewDelivery(ctx context.Context, jobID string) (DeliveryPreview, error) {
	row, err := s.Jobs.Get(ctx, jobID)
	if err != nil {
		return DeliveryPreview{}, err
	}
	inst, dd, ok := s.deliveryConfigured(row)
	if !ok {
		return DeliveryPreview{}, nil
	}
	profileName := deliveryProfileName(row.Policy.Resolver)
	preview := DeliveryPreview{Configured: true, Provider: dd.Kind}
	branch, existing, err := s.Delivery.BranchForJob(ctx, row.ID)
	if err != nil {
		return preview, err
	}
	requestClass := deliveryRequestClass(row.Work)
	if existing != nil {
		profileName = existing.InstitutionProfile
		preview.Provider = existing.Provider
		requestClass = existing.RequestClass
	} else {
		key := delivery.IdempotencyKey(profileName, row.Work.Describe(), dd.Kind, requestClass)
		branch, existing, err = s.Delivery.Branch(ctx, key)
		if err != nil {
			return preview, err
		}
	}
	preview.Branch, preview.Request = branch, existing
	if branch != delivery.BranchEvaluateGate {
		return preview, nil
	}
	profile, err := s.Delivery.ResolveGateProfile(ctx, profileName, inst)
	if err != nil {
		return preview, err
	}
	submittedThisMonth, err := s.Delivery.SubmittedThisMonth(ctx, profileName, dd.Kind)
	if err != nil {
		return preview, err
	}
	preview.GateClass = string(profile.Class)
	preview.Decision = delivery.EvaluateGate(profile, delivery.GateRequest{
		EffectiveAccessMode: s.Config.EffectiveAccessMode(row.Policy.AccessMode),
		RequestClass:        requestClass,
		HasRequiredFields:   deliveryHasRequiredFields(row.Work),
		SubmittedThisMonth:  submittedThisMonth,
	})
	if existing != nil && preview.Decision.Action == delivery.ActionSubmit {
		// submitDeliveryRequest re-submits against an existing offered row
		// only when its guards pass; otherwise it opens reconciliation and
		// places no request. Report that instead of a submit verdict.
		blocked, err := s.existingRequestBlocksSubmit(ctx, row.ID, existing, profile.Digest())
		if err != nil {
			return preview, err
		}
		if blocked {
			preview.Branch = delivery.BranchReconcile
			preview.GateClass = ""
			preview.Decision = delivery.Decision{}
		}
	}
	return preview, nil
}

// offeredSubmissionOutcome reports whether a provider POST may already have
// reached the institution for an offered row that holds no provider reference.
// unknown is true when the row carries the attempt marker or its owning job's
// latest failure classification is anything but proven pre-send. ambiguous is
// true only for the classification that token reconciliation can resolve.
// Rows that are not offered-without-reference are never unknown here: their
// state already routes them.
func (s *Service) offeredSubmissionOutcome(ctx context.Context, req *delivery.Request) (unknown, ambiguous bool, err error) {
	if !offeredRequestUsable(req) {
		return false, false, nil
	}
	class, classified, err := s.submissionFailureClass(ctx, req.JobID, req.ID)
	if err != nil {
		return false, false, err
	}
	ambiguous = classified && class == illiad.FailureAmbiguous
	unknown = req.SubmittedAt != "" || (classified && class != illiad.FailurePreSend)
	return unknown, ambiguous, nil
}

// DeliverySubmissionOutcomeUnknown reports whether a provider POST may already
// have reached the institution for req even though papio holds no provider
// reference. It is the question every local cancellation of an offered row has
// to answer: a "yes" means the request may be live, so cancelling it locally
// would stop papio reconciling a request the institution may fulfil.
func (s *Service) DeliverySubmissionOutcomeUnknown(ctx context.Context, req *delivery.Request) (bool, error) {
	unknown, _, err := s.offeredSubmissionOutcome(ctx, req)
	return unknown, err
}

// offeredRequestUsable reports whether an existing request is still an
// offered row that never reached the provider, the only shape a submit may
// retry against.
func offeredRequestUsable(existing *delivery.Request) bool {
	return existing != nil && existing.State == delivery.StateOffered && existing.ProviderReference == ""
}

// existingRequestBlocksSubmit is the read-only form of the guards
// submitDeliveryRequest applies to a duplicate idempotency key: profile
// binding, then the prior submission outcome (the current owner's for the
// same job, the old owner's for a row another job offered). It reports true
// when submit would open reconciliation instead of placing a request.
func (s *Service) existingRequestBlocksSubmit(ctx context.Context, jobID string, existing *delivery.Request, digest string) (bool, error) {
	if !offeredRequestUsable(existing) || existing.GateProfileDigest != digest {
		return true, nil
	}
	class, classified, err := s.submissionFailureClass(ctx, existing.JobID, existing.ID)
	if err != nil {
		return false, err
	}
	if existing.JobID != jobID {
		// Re-owned rows may POST unless the old owner classified an outcome
		// other than pre-send.
		return classified && class != illiad.FailurePreSend, nil
	}
	return !classified || class != illiad.FailurePreSend, nil
}

// DeliveryReconciliationOperation is the operator verdict applied to an open
// document_delivery human action.
type DeliveryReconciliationOperation string

const (
	DeliveryConfirmRequestExists DeliveryReconciliationOperation = "confirm_request_exists"
	DeliveryConfirmRequestAbsent DeliveryReconciliationOperation = "confirm_request_absent"
)

const deliveryCompensationTimeout = 2 * time.Second

const (
	// deliverySubmitOwnerPrefix and deliverySubmitLease name the lease
	// SubmitDelivery takes on a queued or retry_wait job it moves to resolving.
	deliverySubmitOwnerPrefix = "delivery-submit"
	deliverySubmitLease       = 2 * time.Minute
)

var (
	ErrDeliveryNotConfigured            = errors.New("delivery: document delivery is not configured")
	ErrDeliveryRequestNotFound          = errors.New("delivery: no request for this job")
	ErrDeliveryReconciliationNotFound   = errors.New("delivery: no open document_delivery action for this job")
	ErrDeliveryInvalidProviderReference = errors.New("delivery: provider reference must be a positive transaction number")

	// ErrCompensationIncomplete marks the one failure shape where the operator's
	// verb COMMITTED and only its follow-up write failed. Every seam must tell
	// the operator that much, because the obvious response to a bare failure —
	// retry the verb — is wrong here: the cancel or dismissal already happened,
	// and the work left undone is releasing a document-delivery request. Without
	// this classification internal/api's failure() flattens the error to
	// "operation failed", which is indistinguishable from the verb itself
	// failing.
	ErrCompensationIncomplete = errors.New("app: the operation committed but its compensation did not")
)

// DeliveryReconciliationInput supplies one operator verdict.
type DeliveryReconciliationInput struct {
	JobID             string
	Operation         DeliveryReconciliationOperation
	ProviderReference string
}

// DeliveryReconciliationResult reports the durable request and job state left
// by one operator verdict.
type DeliveryReconciliationResult struct {
	JobState string
	Request  *delivery.Request
}

// ReconcileDelivery owns Decision 4's cross-store reconciliation operation.
// It applies confirm-exists atomically. For confirm-absent it preserves the
// required cancel -> repair -> submit sequence and restores a visible action
// when the post-repair submit step fails.
func (s *Service) ReconcileDelivery(ctx context.Context, input DeliveryReconciliationInput) (DeliveryReconciliationResult, error) {
	if s.Delivery == nil {
		return DeliveryReconciliationResult{}, ErrDeliveryNotConfigured
	}
	request, err := s.Delivery.GetByJobID(ctx, input.JobID)
	if err != nil {
		return DeliveryReconciliationResult{}, err
	}
	if request == nil {
		return DeliveryReconciliationResult{}, ErrDeliveryRequestNotFound
	}
	actions, err := s.Jobs.ListHumanActionsForJob(ctx, input.JobID)
	if err != nil {
		return DeliveryReconciliationResult{}, err
	}
	var action *job.HumanAction
	for _, candidate := range actions {
		if candidate.Action.Kind == job.ActionKindDocumentDelivery && candidate.Action.Status == "open" {
			value := candidate.Action
			action = &value
			break
		}
	}
	if action == nil {
		return DeliveryReconciliationResult{}, ErrDeliveryReconciliationNotFound
	}

	switch input.Operation {
	case DeliveryConfirmRequestExists:
		if number, err := strconv.Atoi(input.ProviderReference); err != nil || number <= 0 {
			return DeliveryReconciliationResult{}, ErrDeliveryInvalidProviderReference
		}
		profile, err := s.Delivery.ResolveGateProfileFor(ctx, request.InstitutionProfile)
		if err != nil {
			return DeliveryReconciliationResult{}, err
		}
		next := delivery.NextCheck(s.Now(), 0, profile.StatusPollMinutes)
		tx, err := s.Delivery.DB().BeginTx(ctx, nil)
		if err != nil {
			return DeliveryReconciliationResult{}, err
		}
		defer func() { _ = tx.Rollback() }()
		if err := s.Delivery.UpdateStateTx(ctx, tx, request.ID, delivery.StatePending); err != nil {
			return DeliveryReconciliationResult{}, err
		}
		if err := s.Delivery.RecordPollTx(ctx, tx, request.ID, input.ProviderReference, next); err != nil {
			return DeliveryReconciliationResult{}, err
		}
		repairDetail, err := json.Marshal(map[string]any{
			"reason": "document_delivery_confirmed_exists",
			"from":   job.StateAwaitingHuman,
			"to":     job.StateResolving,
		})
		if err != nil {
			return DeliveryReconciliationResult{}, err
		}
		now := store.FormatTime(s.Now())
		if err := s.Jobs.RepairAwaitingHumanTx(ctx, tx, input.JobID, []int64{action.ID}, string(repairDetail), now); err != nil {
			return DeliveryReconciliationResult{}, err
		}
		retryDetail, err := json.Marshal(map[string]any{
			"reason":             job.RetryReasonDocumentDeliveryPending,
			"provider_reference": input.ProviderReference,
			"from":               job.StateResolving,
			"to":                 job.StateRetryWait,
		})
		if err != nil {
			return DeliveryReconciliationResult{}, err
		}
		if err := s.Jobs.TransitionTx(ctx, tx, input.JobID, job.StateResolving, job.StateRetryWait, string(retryDetail), job.TransitionTxConfig{RetryAt: store.FormatTime(next)}, now); err != nil {
			return DeliveryReconciliationResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return DeliveryReconciliationResult{}, err
		}
		request, err = s.Delivery.Get(ctx, request.ID)
		if err != nil {
			return DeliveryReconciliationResult{}, err
		}
		return DeliveryReconciliationResult{JobState: job.StateRetryWait, Request: request}, nil

	case DeliveryConfirmRequestAbsent:
		tx, err := s.Delivery.DB().BeginTx(ctx, nil)
		if err != nil {
			return DeliveryReconciliationResult{}, err
		}
		defer func() { _ = tx.Rollback() }()
		if err := s.Delivery.UpdateStateTx(ctx, tx, request.ID, delivery.StateCancelled); err != nil {
			return DeliveryReconciliationResult{}, err
		}
		repairDetail, err := json.Marshal(map[string]any{"reason": "document_delivery_confirmed_absent"})
		if err != nil {
			return DeliveryReconciliationResult{}, err
		}
		if err := s.Jobs.RepairAwaitingHumanTx(ctx, tx, input.JobID, []int64{action.ID}, string(repairDetail), store.FormatTime(s.Now())); err != nil {
			return DeliveryReconciliationResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return DeliveryReconciliationResult{}, err
		}
		result, submitErr := s.SubmitDelivery(ctx, input.JobID)
		if submitErr != nil {
			restoreErr := s.restoreDeliveryReconciliationAction(ctx, input.JobID, request)
			if restoreErr != nil {
				// The repair committed, so the operator's prompt is gone and the
				// restore that should have brought it back also failed: classify
				// it, or every seam reports this as a plain submit failure and an
				// operator retries a confirmation whose affordance no longer
				// exists.
				return DeliveryReconciliationResult{}, fmt.Errorf("%w: %w",
					ErrCompensationIncomplete, errors.Join(submitErr, restoreErr))
			}
			return DeliveryReconciliationResult{}, submitErr
		}
		after, err := s.Jobs.Get(ctx, input.JobID)
		if err != nil {
			return DeliveryReconciliationResult{}, err
		}
		return DeliveryReconciliationResult{JobState: after.State, Request: result.Request}, nil
	default:
		return DeliveryReconciliationResult{}, fmt.Errorf("delivery: unknown reconciliation operation %q", input.Operation)
	}
}

// restoreDeliveryReconciliationAction puts back the affordance
// confirm_request_absent consumed: the repair transaction closed the operator's
// document_delivery action and moved the job to resolving, so a SubmitDelivery
// failure after that commit leaves a runnable job with nothing for a human to
// act on. Both writes are therefore compensation for a committed step, not
// best-effort — the caller joins any failure here with the submit error.
//
// It deliberately does NOT call job.Store.ParkWithHumanAction, despite being
// that method's shape: ParkWithHumanAction opens the prompt BEFORE the
// transition (job.go), so within one transaction the prompt insert still reads
// the job as resolving. Anything keyed on the job's state during that insert —
// a trigger, a constraint, a future guard refusing a document_delivery prompt
// on a resolving job — then aborts the whole restore. Park first, prompt
// second, one transaction: atomic like ParkWithHumanAction, and in the
// park-before-prompt order internal/api's delivery path and internal/browser's
// bridge both document. TestDeliveryConfirmRequestAbsentCompensatesWhenSubmitFailsAfterRepair
// (internal/api) injects exactly that trigger and fails if this is
// "simplified" back to ParkWithHumanAction.
func (s *Service) restoreDeliveryReconciliationAction(ctx context.Context, jobID string, request *delivery.Request) error {
	restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deliveryCompensationTimeout)
	defer cancel()
	tx, err := s.Jobs.S.DB().BeginTx(restoreCtx, nil)
	if err != nil {
		return fmt.Errorf("starting delivery reconciliation restore: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	detail, err := json.Marshal(map[string]any{
		"reason": "document_delivery_reconciliation",
		"from":   job.StateResolving,
		"to":     job.StateAwaitingHuman,
	})
	if err != nil {
		return fmt.Errorf("encoding delivery reconciliation restore: %w", err)
	}
	now := store.FormatTime(s.Now())
	if err := s.Jobs.TransitionTx(restoreCtx, tx, jobID, job.StateResolving, job.StateAwaitingHuman,
		string(detail), job.TransitionTxConfig{}, now); err != nil {
		return fmt.Errorf("restoring delivery reconciliation job state: %w", err)
	}
	cancelled := *request
	cancelled.State = delivery.StateCancelled
	if _, err := s.Jobs.OpenHumanActionTx(restoreCtx, tx, jobID, job.ActionKindDocumentDelivery,
		DeliveryReconciliationActionDetail(&cancelled), now, job.Access(false, "")); err != nil {
		return fmt.Errorf("restoring delivery reconciliation action: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing delivery reconciliation restore: %w", err)
	}
	return nil
}

// CancelJob cancels a job exactly as job.Store.Cancel does, additionally
// reconciling any live (submitted/pending) delivery_requests row it was
// driving (ADR-0017 Decision 4). The cancellation commits first. Its orphan
// compensation then runs on a bounded context detached from the caller, since
// the caller can cancel after the job commit but before this second durable
// write. A compensation failure is returned instead of leaving the live
// delivery row silently stranded.
func (s *Service) CancelJob(ctx context.Context, jobID string, reason job.TerminalReason) error {
	if err := s.Jobs.Cancel(ctx, jobID, reason); err != nil {
		return err
	}
	return s.orphanCancelledDelivery(ctx, jobID)
}

// CancelReviewedJob is CancelJob for a job a person approved as they saw it: it
// cancels only while the job is in state from, last updated at revision.
func (s *Service) CancelReviewedJob(ctx context.Context, jobID, from, revision string, reason job.TerminalReason) error {
	if err := s.Jobs.CancelReviewed(ctx, jobID, from, revision, reason); err != nil {
		return err
	}
	return s.orphanCancelledDelivery(ctx, jobID)
}

func (s *Service) orphanCancelledDelivery(ctx context.Context, jobID string) error {
	if s.Delivery == nil {
		return nil
	}
	orphanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deliveryCompensationTimeout)
	defer cancel()
	if err := s.orphanDeliveryIfLive(orphanCtx, jobID, "job_cancelled"); err != nil {
		return fmt.Errorf("%w: job %s is cancelled, but its live delivery request was not orphaned; re-run the cancel or resolve the request by hand: %w", ErrCompensationIncomplete, jobID, err)
	}
	return nil
}

// orphanDeliveryIfLive is delivery.Service.OrphanIfLive plus the one fact
// that service cannot see: an offered row whose owning job recorded an
// ambiguous (or any not-proven-pre-send) submission outcome, left by a daemon
// that predates the row's attempt marker. The marker is backfilled first so
// the single orphan CAS covers it; such a row is possibly live at the
// institution and must not be dropped as "never submitted".
func (s *Service) orphanDeliveryIfLive(ctx context.Context, jobID, cause string) error {
	req, err := s.Delivery.GetByJobID(ctx, jobID)
	if err != nil {
		return err
	}
	if offeredRequestUsable(req) && req.SubmittedAt == "" {
		unknown, _, err := s.offeredSubmissionOutcome(ctx, req)
		if err != nil {
			return err
		}
		if unknown {
			if err := s.Delivery.MarkSubmissionAttempted(ctx, req.ID); err != nil {
				return err
			}
		}
	}
	return s.Delivery.OrphanIfLive(ctx, jobID, cause)
}

// DismissAction dismisses a human action exactly as
// job.Store.DismissHumanAction does, additionally reconciling any live
// delivery_requests row a resulting job cancellation was driving. The orphan
// compensation uses the same detached, bounded context as CancelJob and
// reports its failure after the action mutation has committed.
func (s *Service) DismissAction(ctx context.Context, actionID, expectedRevision int64) (string, error) {
	jobID, err := s.Jobs.DismissHumanAction(ctx, actionID, expectedRevision)
	if err != nil {
		return "", err
	}
	if s.Delivery == nil {
		return jobID, nil
	}
	orphanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deliveryCompensationTimeout)
	defer cancel()
	if err := s.orphanDeliveryIfLive(orphanCtx, jobID, "action_dismissed"); err != nil {
		return jobID, fmt.Errorf("%w: action %d is dismissed, but the live delivery request it was driving was not orphaned; resolve the request by hand: %w", ErrCompensationIncomplete, actionID, err)
	}
	return jobID, nil
}

// deliveryConfigured reports whether row's institution profile has a
// document_delivery route configured and s.Delivery is wired — the single
// nil-safe gate every ADR-0017 code path in this file checks first.
//
// It deliberately ignores InstitutionFor's own boolean result: for the
// default profile that result tracks OpenURLBase presence alone (see
// InstitutionFor), which would wrongly report "not configured" for a
// default profile that sets document_delivery without ever setting
// openurl_base — a document-delivery-only institution profile is exactly
// what ADR-0017 Decision 2 makes possible. inst.DocumentDelivery == nil is
// already the correct, self-sufficient signal: InstitutionFor never
// populates it on a resolver name it does not recognize either.
func (s *Service) deliveryConfigured(row *job.Row) (config.Institution, *config.DocumentDelivery, bool) {
	if s.Delivery == nil {
		return config.Institution{}, nil, false
	}
	inst, _ := s.institutionFor(row.Policy.Resolver)
	if inst.DocumentDelivery == nil {
		return config.Institution{}, nil, false
	}
	return inst, inst.DocumentDelivery, true
}

// deliveryProfileName normalizes row.Policy.Resolver the same way
// config.Config.InstitutionFor does, so the idempotency key and gate profile
// this file computes always key on the same profile name InstitutionFor
// actually resolved.
func deliveryProfileName(resolver string) string {
	if resolver == "" {
		return "default"
	}
	return resolver
}

// deliveryRequestClass returns v1's only supported request class,
// digital_journal_article, when the work carries a strong article
// identifier — DOI or PMID. work.Work.Book now types some DOIs as books or
// chapters, but this test does not read it yet, so DOI-or-PMID is still the
// entire "article-shaped" test v1 can make — the same signal
// HasFetchableIdentifier and the ISBN-exclusion precedent already treat as
// papio's article-vs-monograph distinction (see work.Work.HasFetchableIdentifier:
// an ISBN routes to a catalogue record, never a PDF). PMID names only
// journal articles; a DOI with neither is everything else (books, chapters,
// datasets, theses) and correctly returns "", which EvaluateGate's condition
// 3 (SupportedRequestClasses) always fails closed to prefill on.
func deliveryRequestClass(w work.Work) string {
	if w.DOI != "" || w.PMID != "" {
		return "digital_journal_article"
	}
	return ""
}

// deliveryHasRequiredFields reports whether row's Work meets the illiad
// citation minimum for a Borrowing/Article transaction: a DOI or PMID plus
// a title (Decision 3B condition 4).
func deliveryHasRequiredFields(w work.Work) bool {
	return (w.DOI != "" || w.PMID != "") && w.Title != ""
}

// deliveryRoute implements ADR-0017 Decisions 3B and 4: the idempotency
// branch, then — for a fresh or merely-offered key — the seven-point gate,
// then acts on the verdict. Configured stays false, with row left entirely
// untouched, whenever s.Delivery is nil or row's institution profile has no
// document_delivery block; every other code path in this file relies on
// that to stay a no-op.
func (s *Service) deliveryRoute(ctx context.Context, row *job.Row, from string) (DeliveryRouteResult, error) {
	inst, dd, ok := s.deliveryConfigured(row)
	if !ok {
		return DeliveryRouteResult{}, nil
	}
	profileName := deliveryProfileName(row.Policy.Resolver)
	branch, existing, err := s.Delivery.BranchForJob(ctx, row.ID)
	if err != nil {
		return DeliveryRouteResult{}, err
	}
	var requestClass, workIdentity, key string
	if existing != nil {
		profileName = existing.InstitutionProfile
		requestClass = existing.RequestClass
		workIdentity = existing.WorkIdentity
		key = existing.IdempotencyKey
	} else {
		requestClass = deliveryRequestClass(row.Work)
		workIdentity = row.Work.Describe()
		key = delivery.IdempotencyKey(profileName, workIdentity, dd.Kind, requestClass)
		branch, existing, err = s.Delivery.Branch(ctx, key)
		if err != nil {
			return DeliveryRouteResult{}, err
		}
		if existing != nil {
			if err := s.Delivery.BindJobToRequest(ctx, row.ID, existing.ID); err != nil {
				return DeliveryRouteResult{}, err
			}
		}
	}
	switch branch {
	case delivery.BranchJoinPoll:
		return DeliveryRouteResult{Configured: true, Branch: branch, Request: existing},
			s.joinDeliveryPoll(ctx, row, from, dd, existing)
	case delivery.BranchAdoptFulfilled:
		// 2026-08-07 amendment: routeFulfilledDelivery is the sole
		// consumer of a row that landed StateFulfilled — whether Branch
		// observes it here (a later re-evaluation) or a poller settles it
		// directly and calls routeFulfilledDelivery itself. It falls back
		// to the same reconciliation action as BranchReconcile/
		// BranchResubmissionPolicy below whenever no automatic retrieval
		// channel is configured.
		return DeliveryRouteResult{Configured: true, Branch: branch, Request: existing},
			s.routeFulfilledDelivery(ctx, row, from, existing)
	case delivery.BranchReconcile, delivery.BranchResubmissionPolicy:
		// v1: route every non-live-pending outcome to the document_delivery
		// reconciliation action rather than building fetch/adopt/resubmission
		// policy here — Decision 4: "the CLI (papio actions list/papio jobs
		// get) is the only faithful surface" until reconciliation ships.
		return DeliveryRouteResult{Configured: true, Branch: branch, Request: existing},
			s.openDeliveryReconciliationAction(ctx, row, from, existing)
	case delivery.BranchEvaluateGate:
		profile, err := s.Delivery.ResolveGateProfile(ctx, profileName, inst)
		if err != nil {
			return DeliveryRouteResult{Configured: true, Branch: branch}, err
		}
		submittedThisMonth, err := s.Delivery.SubmittedThisMonth(ctx, profileName, dd.Kind)
		if err != nil {
			return DeliveryRouteResult{Configured: true, Branch: branch}, err
		}
		decision := delivery.EvaluateGate(profile, delivery.GateRequest{
			EffectiveAccessMode: s.Config.EffectiveAccessMode(row.Policy.AccessMode),
			RequestClass:        requestClass,
			HasRequiredFields:   deliveryHasRequiredFields(row.Work),
			SubmittedThisMonth:  submittedThisMonth,
		})
		if existing != nil && decision.Action != delivery.ActionSubmit {
			// An offered row a POST may already have reached is not "never
			// placed", whatever the gate now says (the monthly cap filled up, an
			// operator moved submit_policy to prefill_only). A prefill action
			// would tell the human to place the same request by hand and
			// duplicate it at the institution, so it goes to token reconciliation
			// or the reconciliation action instead. A submit verdict needs no
			// check here: submitDeliveryRequest applies the same guard. Checked
			// before the gate event is appended, because the recovery loop reads
			// the last gate decision and a prefill decision would end it.
			unknown, ambiguous, err := s.offeredSubmissionOutcome(ctx, existing)
			if err != nil {
				return DeliveryRouteResult{Configured: true, Branch: branch, Decision: decision}, err
			}
			if unknown {
				result := DeliveryRouteResult{Configured: true, Branch: delivery.BranchReconcile, Decision: decision, Request: existing}
				if ambiguous && existing.JobID == row.ID {
					return result, s.reconcileAmbiguousSubmission(ctx, row, from, dd, profile, existing)
				}
				return result, s.openDeliveryReconciliationAction(ctx, row, from, existing)
			}
		}
		if err := s.Delivery.AppendGateEvent(ctx, row.ID, delivery.GateEvaluated{
			ProfileClass:       profile.Class,
			ProfileDigest:      profile.Digest(),
			Decision:           decision,
			FulfillmentChannel: profile.FulfillmentChannel,
		}); err != nil {
			return DeliveryRouteResult{Configured: true, Branch: branch, Decision: decision}, err
		}
		var (
			request *delivery.Request
			actErr  error
		)
		if decision.Action == delivery.ActionSubmit {
			request, actErr = s.submitDeliveryRequest(ctx, row, from, profileName, dd, requestClass, workIdentity, key, profile)
		} else {
			// ActionPrefill and ActionEnrichThenPrefill both open the same
			// prefill action: v1 has no separate enrichment step here — the
			// job already ran normal metadata enrichment before ever
			// reaching candidate exhaustion — so "enrich, then prefill if
			// still incomplete" (Decision 3B) resolves to prefill directly.
			request, actErr = s.openDeliveryPrefillAction(ctx, row, from, profileName, dd, requestClass, workIdentity, profile)
		}
		return DeliveryRouteResult{Configured: true, Branch: branch, Decision: decision, Request: request}, actErr
	default:
		return DeliveryRouteResult{Configured: true, Branch: branch, Request: existing},
			fmt.Errorf("delivery: unrecognized branch decision %q", branch)
	}
}

// illiadIdempotencyReferenceField is the ILLiad transaction field papio's
// idempotency key is written to (illiad.TransactionRequest.ReferenceField).
// v1 config has no per-institution mapping for this; ItemInfo4 is one of
// ILLiad's five general-purpose fields and carries no meaning ILLiad itself
// assigns, so every institution can read papio's token back from it via
// illiad.Transaction.ReferenceValue.
const illiadIdempotencyReferenceField = "ItemInfo4"

// illiadHTTPClient returns the transport used to construct every institution
// profile's illiad.Client, defaulting to http.DefaultClient the same way
// New's zero-value Service would if a caller built one by hand.
func (s *Service) illiadHTTPClient() illiad.HTTPClient {
	if s.IlliadHTTPClient != nil {
		return s.IlliadHTTPClient
	}
	return http.DefaultClient
}

// illiadTransactionRequest builds the citation and routing payload for a new
// ILLiad Borrowing/Article transaction, carrying papio's idempotency key in
// the fixed reference field (Decision 1/3A).
func illiadTransactionRequest(w work.Work, patronRef, idempotencyKey string) illiad.TransactionRequest {
	req := illiad.TransactionRequest{
		ExternalUserID:     patronRef,
		ProcessType:        "Borrowing",
		RequestType:        "Article",
		PhotoJournalTitle:  w.Container,
		PhotoArticleTitle:  w.Title,
		PhotoArticleAuthor: strings.Join(w.Authors, "; "),
		DOI:                w.DOI,
		PMID:               w.PMID,
		ReferenceField:     illiadIdempotencyReferenceField,
		ReferenceValue:     idempotencyKey,
	}
	if w.Year > 0 {
		req.PhotoJournalYear = strconv.Itoa(w.Year)
	}
	return req
}

// submitDeliveryRequest is Decision 3B's `submit` verdict: it durably
// occupies the idempotency key first (Create, state offered), then calls
// internal/illiad only for a profile compiled auto_capable. Creating the row
// before the transport call means a crash or transport failure between the
// two never leaves a live ILLiad transaction with no local record.
//
// Create's ErrDuplicateRequest means an idempotency key already has a row —
// but "already has a row" is not "already resubmitted". An existing row
// still in state offered with no provider_reference never reached the
// provider (Branch already treats offered exactly like a fresh key for the
// same reason, see its default case): retrying the illiad call against THAT
// row is the retry a prior transport failure earned, not a second live
// request. Only a row that actually reached the provider (any other state)
// makes this a genuine duplicate — Decision 1 forbids a second attempt
// there, so it routes to reconciliation instead.
func (s *Service) submitDeliveryRequest(ctx context.Context, row *job.Row, from, profileName string, dd *config.DocumentDelivery, requestClass, workIdentity, key string, profile delivery.GateProfile) (*delivery.Request, error) {
	// Exhausted downloads arrive in fetching. Return to the submission owner
	// state before creating a row, so both submission CAS guards still apply.
	if from == job.StateFetching {
		if err := s.Jobs.Transition(ctx, row.ID, from, job.StateResolving, deliveryCutoverDetail(ctx, map[string]any{
			"reason": "document_delivery_submission",
		})); err != nil {
			if errors.Is(err, job.ErrConflict) {
				return nil, nil
			}
			return nil, err
		}
		from = job.StateResolving
	}
	duplicate := false
	created, err := s.Delivery.Create(ctx, delivery.CreateRequest{
		JobID:              row.ID,
		InstitutionProfile: profileName,
		Provider:           dd.Kind,
		RequestClass:       requestClass,
		WorkIdentity:       workIdentity,
		GateProfileDigest:  profile.Digest(),
	})
	if err != nil {
		if !errors.Is(err, delivery.ErrDuplicateRequest) {
			return nil, err
		}
		duplicate = true
		if !offeredRequestUsable(created) {
			// A live or otherwise-resolved request already occupies this
			// idempotency key. Never open a second live request.
			return created, s.openDeliveryReconciliationAction(ctx, row, from, created)
		}
		// Fall through: nothing was ever lodged for this row: retry
		// submission against it instead of reconciling a request that was
		// never actually created.
	}
	if created == nil {
		return created, fmt.Errorf("delivery: missing offered request before submission")
	}
	if created.GateProfileDigest != profile.Digest() {
		return created, s.openDeliveryReconciliationAction(ctx, row, from, created)
	}
	if duplicate {
		// Transfer ownership when the existing offered row is owned by a
		// different (potentially cancelled) job. Without this RecordSubmission
		// would check the original owner's job state and leave a provider
		// transaction orphaned with no durable local reference.
		if created.JobID != row.ID {
			oldJobID := created.JobID
			ok, err := s.Delivery.ReassignOfferedRequest(ctx, created.ID, row.ID, oldJobID)
			if err != nil {
				return created, err
			}
			if !ok {
				return created, s.openDeliveryReconciliationAction(ctx, row, from, created)
			}
			refreshed, err := s.Delivery.Get(ctx, created.ID)
			if err != nil {
				return created, err
			}
			if refreshed != nil {
				created = refreshed
			}
			// The re-owned row is still offered with no provider reference,
			// but that alone does not prove no POST reached the provider:
			// the old owner may have sent one whose response never arrived
			// (cancelled job, crash between the accepted POST and
			// RecordSubmission). Its outcome lives in the old job's durable
			// failure classification, not in this new job's event stream, so
			// consult it before any new POST. Only a row no owner ever
			// attempted (unclassified) or one proven pre-send may POST;
			// anything else reconciles the shared token first. This is the
			// ea626f43 fix narrowed by the ambiguous-reassignment guard: the
			// bypass below stays valid only while the old owner agrees no
			// live request exists.
			class, classified, err := s.submissionFailureClass(ctx, oldJobID, created.ID)
			if err != nil {
				return created, err
			}
			if classified {
				// The ambiguous outcome lives on the old owner's event stream.
				// Mirror it onto the new owner so a later retry, which only
				// consults the current owner, stays in the bounded
				// reconciliation loop instead of opening a human action after
				// a single not_found_yet.
				if _, newClassified, cerr := s.submissionFailureClass(ctx, row.ID, created.ID); cerr != nil {
					return created, cerr
				} else if !newClassified {
					if rerr := s.Jobs.RecordEvent(ctx, row.ID, "delivery.submission_failure_classified", map[string]any{
						"delivery_request_id": created.ID,
						"class":               string(class),
						"inherited_from":      oldJobID,
					}); rerr != nil {
						return created, rerr
					}
				}
				if inherited := reconciliationAttemptCount(ctx, s.Jobs, oldJobID, created.ID); inherited > 0 {
					if rerr := s.Jobs.RecordEvent(ctx, row.ID, "delivery.reconciliation_attempt", map[string]any{
						"delivery_request_id": created.ID,
						"attempt":             inherited,
						"inherited_from":      oldJobID,
					}); rerr != nil {
						return created, rerr
					}
				}
			}
			if classified && class != illiad.FailurePreSend {
				if class == illiad.FailureAmbiguous {
					return created, s.reconcileAmbiguousSubmission(ctx, row, from, dd, profile, created)
				}
				return created, s.openDeliveryReconciliationAction(ctx, row, from, created)
			}
			return s.submitToProvider(ctx, row, from, dd, key, profile, created)
		}
		class, classified, err := s.submissionFailureClass(ctx, row.ID, created.ID)
		if err != nil {
			return created, err
		}
		if !classified || class != illiad.FailurePreSend {
			if classified && class == illiad.FailureAmbiguous {
				return created, s.reconcileAmbiguousSubmission(ctx, row, from, dd, profile, created)
			}
			return created, s.openDeliveryReconciliationAction(ctx, row, from, created)
		}
	}
	return s.submitToProvider(ctx, row, from, dd, key, profile, created)
}

// submitToProvider calls internal/illiad for a durably-offered row that has
// never reached the provider — a fresh Create, or one submitDeliveryRequest
// recovered after an earlier pass's transport failure. On success it
// advances the row to submitted and parks the job
// retry_wait/document_delivery_pending on the live-poll cadence.
//
// On transport failure it parks retry_wait/resolver_temporarily_unavailable
// on the ordinary short retry cadence instead of
// parkDeliveryPrefill's document_delivery human action: the row already
// durably occupies the idempotency key (Decision 1), so nothing was lost,
func (s *Service) submitToProvider(ctx context.Context, row *job.Row, from string, dd *config.DocumentDelivery, key string, profile delivery.GateProfile, created *delivery.Request) (*delivery.Request, error) {
	traced := newTracedSubmissionClient(s.illiadHTTPClient())
	client := illiad.New(traced, dd.BaseURL, dd.APIKey)
	// Reserve the attempt before the irreversible provider request: one
	// compare-and-swap that needs the row still offered and its owning job
	// still resolving — the condition RecordSubmission applies afterwards — and
	// that leaves the durable "a POST may have been sent" marker cancel and the
	// monthly cap read. Without a winning reservation nothing is sent: a POST
	// here would create a provider request papio could not record or track.
	reserved, err := s.Delivery.ReserveSubmissionAttempt(ctx, created.ID)
	if err != nil {
		return created, err
	}
	if !reserved {
		currentRequest, err := s.Delivery.Get(ctx, created.ID)
		if err != nil {
			return created, err
		}
		if currentRequest != nil && currentRequest.SubmissionMayBeLive() {
			// The winning caller still needs its resolving owner to record
			// the POST response. A loser must not park that job underneath it.
			return currentRequest, nil
		}
		current, err := s.Jobs.Get(ctx, row.ID)
		if err != nil {
			return created, err
		}
		if current.State != from {
			return created, nil
		}
		// Another writer changed the request. Re-read its outcome on the next
		// pass, rather than ending the worker or sending an unreserved POST.
		err = s.Jobs.Transition(ctx, row.ID, from, job.StateRetryWait, deliveryCutoverDetail(ctx, map[string]any{
			"reason":              string(job.RetryReasonDocumentDeliveryPending),
			"delivery_request_id": created.ID,
		}), job.WithRetryAt(s.Now().Add(time.Minute)))
		if errors.Is(err, job.ErrConflict) {
			err = nil
		}
		return created, err
	}
	// Commit an ambiguous classification before the irreversible provider
	// request. Only a proven pre-send failure below can narrow it.
	if err := s.Jobs.RecordEvent(ctx, row.ID, "delivery.submission_failure_classified", map[string]any{
		"delivery_request_id": created.ID,
		"class":               string(illiad.FailureAmbiguous),
	}); err != nil {
		// Nothing was sent: take the reservation back so the marker does not
		// claim a possibly-live request that never existed.
		if releaseErr := s.Delivery.ReleaseSubmissionAttempt(context.WithoutCancel(ctx), created.ID); releaseErr != nil {
			err = errors.Join(err, releaseErr)
		}
		return created, err
	}
	txn, err := client.CreateTransaction(ctx, illiadTransactionRequest(row.Work, dd.PatronRef, key))
	if err != nil {
		class := traced.class
		if trusted, ok := illiad.FailureClassOf(err); ok {
			class = trusted
		}
		if recordErr := s.Jobs.RecordEvent(ctx, row.ID, "delivery.submission_failure_classified", map[string]any{
			"delivery_request_id": created.ID,
			"class":               string(class),
		}); recordErr != nil {
			return created, recordErr
		}
		if class != illiad.FailurePreSend {
			return created, s.reconcileAmbiguousSubmission(ctx, row, from, dd, profile, created)
		}
		// Proven pre-send: no provider request exists, so the attempt no longer
		// counts toward the cap or marks the row possibly live.
		if err := s.Delivery.ReleaseSubmissionAttempt(ctx, created.ID); err != nil {
			return created, err
		}
		return created, s.Jobs.Transition(ctx, row.ID, from, job.StateRetryWait, deliveryRetryCutoverDetail(ctx, map[string]any{
			"reason":              "resolver_temporarily_unavailable",
			"delivery_request_id": created.ID,
		}), job.WithRetryAt(s.Now().Add(s.RetryDelay)))
	}
	if txn.TransactionNumber <= 0 {
		// A 2xx without a usable TransactionNumber (an empty or null body from a
		// proxy or a changed API) proves nothing about the request: the provider
		// may well have created it. Recording reference "0" would track a
		// transaction that does not exist and hide the real one, so treat it
		// exactly like any other ambiguous outcome — the classification recorded
		// above stands — and find the request by papio's idempotency token.
		return created, s.reconcileAmbiguousSubmission(ctx, row, from, dd, profile, created)
	}
	providerRef := strconv.Itoa(txn.TransactionNumber)
	nextCheck := delivery.NextCheck(s.Now(), 0, profile.StatusPollMinutes)
	won, err := s.Delivery.RecordSubmission(ctx, created.ID, providerRef, nextCheck)
	if err != nil {
		return created, s.reconcileAmbiguousSubmission(ctx, row, from, dd, profile, created)
	}
	// RecordSubmission atomically made the provider reference durable before
	// this separate job transition can fail. Re-fetch so callers — the
	// SubmitDelivery RPC/CLI caller in particular — see the row's real,
	// post-submission state rather than a stale Create snapshot.
	submitted, err := s.Delivery.Get(ctx, created.ID)
	if err != nil {
		return created, err
	}
	if submitted == nil {
		return created, fmt.Errorf("delivery: submission row %d disappeared after provider success", created.ID)
	}
	if !won && submitted.ProviderReference != providerRef {
		if err := s.openProviderSubmissionConflict(ctx, row.ID, created.ID, providerRef, submitted.ProviderReference); err != nil {
			return submitted, err
		}
		return submitted, nil
	}
	// Use the durable reference, not our provider response, when a concurrent
	// submitter won the CAS. A differing reference took the reconciliation
	// path above; this is the benign same-reference loser case.
	durableProviderRef := submitted.ProviderReference
	// Plain job.Store.Transition, not s.park: a delivery poll is not a human
	// action, exactly like parkForRetry's ordinary retry_wait never notifies
	// through s.park either.
	return submitted, s.Jobs.Transition(ctx, row.ID, from, job.StateRetryWait, deliveryCutoverDetail(ctx, map[string]any{
		"reason":              string(job.RetryReasonDocumentDeliveryPending),
		"delivery_request_id": created.ID,
		"provider_reference":  durableProviderRef,
	}), job.WithRetryAt(nextCheck))
}

// reconcileAmbiguousSubmission is the only application call site for the
// shared read-only reconciliation unit. A missing token match is persisted as
// a bounded recheck event and parks the job; it never reaches submission.
func (s *Service) reconcileAmbiguousSubmission(ctx context.Context, row *job.Row, from string, dd *config.DocumentDelivery, profile delivery.GateProfile, req *delivery.Request) error {
	if req == nil || dd == nil {
		return fmt.Errorf("delivery: reconciliation requires request and configuration")
	}
	identity := delivery.ReconciliationIdentity{
		DOI:          row.Work.DOI,
		PMID:         row.Work.PMID,
		RequestClass: req.RequestClass,
		Title:        row.Work.Title,
		Author:       strings.Join(row.Work.Authors, "; "),
	}
	result, err := s.Delivery.Reconcile(ctx, req, delivery.ReconciliationDeps{
		Client:         illiad.New(s.illiadHTTPClient(), dd.BaseURL, dd.APIKey),
		PatronRef:      dd.PatronRef,
		ReferenceField: illiadIdempotencyReferenceField,
		Identity:       identity,
		GateAction:     delivery.ActionSubmit,
		CurrentBinding: profile.Digest(),
	})
	if err != nil {
		// A provider call already happened. Never turn a local persistence
		// failure into a second POST; route to the same reconciliation action.
		return s.openDeliveryReconciliationAction(ctx, row, from, req)
	}
	if err := s.Jobs.RecordEvent(ctx, row.ID, "delivery.reconciliation_outcome", map[string]any{
		"delivery_request_id": req.ID,
		"disposition":         string(result.Disposition),
		"reason":              result.Reason,
		"provider_reference":  result.ProviderReference,
	}); err != nil {
		return err
	}
	switch result.Disposition {
	case delivery.ReconciliationAdopted:
		adopted, err := s.Delivery.Get(ctx, req.ID)
		if err != nil {
			return err
		}
		if adopted == nil {
			return fmt.Errorf("delivery: adopted request %d disappeared", req.ID)
		}
		next := delivery.NextCheck(s.Now(), 0, profile.StatusPollMinutes)
		return s.Jobs.Transition(ctx, row.ID, from, job.StateRetryWait, deliveryCutoverDetail(ctx, map[string]any{
			"reason":              string(job.RetryReasonDocumentDeliveryPending),
			"delivery_request_id": req.ID,
			"provider_reference":  adopted.ProviderReference,
		}), job.WithRetryAt(next))
	case delivery.ReconciliationNotFoundYet:
		attempt := reconciliationAttemptCount(ctx, s.Jobs, row.ID, req.ID) + 1
		if err := s.Jobs.RecordEvent(ctx, row.ID, "delivery.reconciliation_attempt", map[string]any{
			"delivery_request_id": req.ID,
			"attempt":             attempt,
			"attempted_at":        s.Now().UTC().Format(time.RFC3339Nano),
		}); err != nil {
			return err
		}
		if attempt >= offeredRecoveryMaxAttempts {
			return s.openDeliveryReconciliationAction(ctx, row, from, req)
		}
		delay := offeredRecoveryInitialBackoff << (attempt - 1)
		return s.Jobs.Transition(ctx, row.ID, from, job.StateRetryWait, deliveryRetryCutoverDetail(ctx, map[string]any{
			"reason":                 string(job.RetryReasonDocumentDeliveryPending),
			"delivery_request_id":    req.ID,
			"reconciliation_attempt": attempt,
		}), job.WithRetryAt(s.Now().Add(delay)))
	default:
		if result.Reason == delivery.ReconciliationReasonCommitConflict && result.ProviderReference != "" {
			current, getErr := s.Delivery.Get(ctx, req.ID)
			if getErr != nil {
				return getErr
			}
			durable := ""
			if current != nil {
				durable = current.ProviderReference
			}
			return s.openProviderSubmissionConflict(ctx, row.ID, req.ID, result.ProviderReference, durable)
		}
		return s.openDeliveryReconciliationAction(ctx, row, from, req)
	}
}

func reconciliationAttemptCount(ctx context.Context, jobs *job.Store, jobID string, requestID int64) int {
	events, err := jobs.Events(ctx, jobID)
	if err != nil {
		return 0
	}
	count := 0
	for _, event := range events {
		if event["kind"] != "delivery.reconciliation_attempt" {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		id, _ := detail["delivery_request_id"].(float64)
		if int64(id) != requestID {
			continue
		}
		if attempt, ok := detail["attempt"].(float64); ok && int(attempt) > count {
			count = int(attempt)
		} else if !ok {
			count++
		}
	}
	return count
}

// openProviderSubmissionConflict records the provider reference received by a
// CAS loser and parks the owning job for human reconciliation. The received
// reference is intentionally kept in the event even when another writer's
// reference already occupies the delivery row: both provider-side mutations
// must remain visible to an operator.
func (s *Service) openProviderSubmissionConflict(ctx context.Context, jobID string, requestID int64, receivedReference, durableReference string) error {
	if err := s.Jobs.RecordEvent(ctx, jobID, "delivery.submission_provider_conflict", map[string]any{
		"delivery_request_id":         requestID,
		"received_provider_reference": receivedReference,
		"durable_provider_reference":  durableReference,
	}); err != nil {
		return err
	}
	request, err := s.Delivery.Get(ctx, requestID)
	if err != nil {
		return err
	}
	if request == nil {
		return fmt.Errorf("delivery: submission conflict row %d disappeared", requestID)
	}
	actions, err := s.Jobs.ListOpenHumanActionsForJobs(ctx, []string{jobID})
	if err != nil {
		return err
	}
	hasDeliveryAction := false
	for _, action := range actions {
		if action.Kind == job.ActionKindDocumentDelivery {
			hasDeliveryAction = true
			break
		}
	}
	if !hasDeliveryAction {
		if _, err := s.Jobs.OpenHumanAction(ctx, jobID, job.ActionKindDocumentDelivery,
			DeliveryReconciliationActionDetail(request), job.Access(false, "")); err != nil {
			return err
		}
	}
	current, err := s.Jobs.Get(ctx, jobID)
	if err != nil || current == nil {
		return err
	}
	switch current.State {
	case job.StateAwaitingHuman, job.StateReady, job.StateImported, job.StateUnavailable, job.StateFailed, job.StateCancelled:
		return nil
	case job.StateQueued, job.StateResolving, job.StateFetching, job.StateValidating, job.StateRetryWait, job.StateNeedsReview:
		return s.park(ctx, jobID, current.State, job.StateAwaitingHuman,
			deliveryCutoverDetail(ctx, map[string]any{"reason": "document_delivery_submission_conflict"}))
	default:
		return nil
	}
}

// openDeliveryPrefillAction is Decision 3B's `prefill`/`enrich_then_prefill`
// verdict: it ensures a durable offered row occupies this idempotency key
// (Decision 1: "the row a compiled-prefill route occupies before any live
// submission exists"), then opens the document_delivery action and parks
// awaiting_human.
func (s *Service) openDeliveryPrefillAction(ctx context.Context, row *job.Row, from, profileName string, dd *config.DocumentDelivery, requestClass, workIdentity string, profile delivery.GateProfile) (*delivery.Request, error) {
	created, err := s.Delivery.Create(ctx, delivery.CreateRequest{
		JobID:              row.ID,
		InstitutionProfile: profileName,
		Provider:           dd.Kind,
		RequestClass:       requestClass,
		WorkIdentity:       workIdentity,
		GateProfileDigest:  profile.Digest(),
	})
	if err != nil && !errors.Is(err, delivery.ErrDuplicateRequest) {
		return nil, err
	}
	return created, s.parkDeliveryPrefill(ctx, row, from, dd)
}

// parkDeliveryPrefill opens the document_delivery prefill action and parks
// the job awaiting_human. Split out of openDeliveryPrefillAction so
// submitDeliveryRequest can fall back to it after an already-created row's
// illiad transport call fails, without a second Create attempt.
func (s *Service) parkDeliveryPrefill(ctx context.Context, row *job.Row, from string, dd *config.DocumentDelivery) error {
	if _, err := s.Jobs.OpenHumanAction(ctx, row.ID, job.ActionKindDocumentDelivery,
		DeliveryPrefillActionDetail(s.deliveryFormURL(ctx, row, dd)), job.Access(false, "")); err != nil {
		return err
	}
	return s.park(ctx, row.ID, from, job.StateAwaitingHuman, deliveryCutoverDetail(ctx, map[string]any{"reason": "document_delivery_prefill"}))
}

// joinDeliveryPoll is Decision 3B's `join_poll` branch: this job attaches to
// an already-submitted/pending request rather than evaluating the gate
// again. It is also ADR-0017 Decision 4's poll executor's wake hook: a
// retry_wait job re-entering StateResolving (Process's
// StateQueued/StateRetryWait case) and exhausting candidates again is
// exactly "wake" for a parked delivery request, so this is where the
// actual provider status check happens — internal/delivery.Service.Poll
// itself no-ops when existing's next_check_at is not yet due, so a wake
// forced early (e.g. `papio jobs retry`) still just re-parks on the
// existing schedule without hitting the provider. The existing row's own
// job_id (whichever job first created it) is untouched — this only
// records the join on THIS job's event stream and retry schedule.
func (s *Service) joinDeliveryPoll(ctx context.Context, row *job.Row, from string, dd *config.DocumentDelivery, existing *delivery.Request) error {
	result, err := s.Delivery.Poll(ctx, existing, delivery.PollDeps{
		Client:            illiad.New(s.illiadHTTPClient(), dd.BaseURL, dd.APIKey),
		PatronRef:         dd.PatronRef,
		ReferenceField:    illiadIdempotencyReferenceField,
		StatusPollMinutes: dd.StatusPollMinutes,
	})
	if err != nil {
		return err
	}
	if existing.LastPollErrorClass == delivery.PollErrorClassInvalidReference {
		return s.openDeliveryReconciliationAction(ctx, row, from, existing)
	}
	if result.Settled {
		if result.State == delivery.StateFulfilled {
			return s.routeFulfilledDelivery(ctx, row, from, existing)
		}
		return s.openDeliveryReconciliationAction(ctx, row, from, existing)
	}
	next := result.NextCheckAt
	if next.IsZero() {
		next = deliveryJoinPollAt(s.Now(), existing)
	}
	return s.Jobs.Transition(ctx, row.ID, from, job.StateRetryWait, deliveryCutoverDetail(ctx, map[string]any{
		"reason":              string(job.RetryReasonDocumentDeliveryPending),
		"delivery_request_id": existing.ID,
	}), job.WithRetryAt(next))
}

// deliveryJoinPollAt reuses an already-scheduled next_check_at when it is
// still in the future, and only falls back to a fresh default-cadence
// NextCheck when the existing row carries none (or an already-past one).
func deliveryJoinPollAt(now time.Time, existing *delivery.Request) time.Time {
	if existing != nil && existing.NextCheckAt != "" {
		if t, err := time.Parse(time.RFC3339Nano, existing.NextCheckAt); err == nil && t.After(now) {
			return t
		}
	}
	return delivery.NextCheck(now, 0, 0)
}

// openDeliveryReconciliationAction is Decision 4's exhausted-reconciliation
// path: fulfilled, unknown_outcome, declined, and cancelled rows all open
// the same document_delivery action and park awaiting_human. It never
// offers retry_submission — Decision 4: "papio must not submit a second
// request while an earlier one's outcome is unknown."
//
// The action and the park share one store transaction: this runs from
// joinDeliveryPoll's settled non-fulfilled branch, where a half-applied park
// either strands an open prompt on a resolving job or parks a job with no
// prompt for the human it is waiting on.
func (s *Service) openDeliveryReconciliationAction(ctx context.Context, row *job.Row, from string, existing *delivery.Request) error {
	if err := s.Jobs.ParkWithHumanAction(ctx, row.ID, from, job.StateAwaitingHuman,
		job.ActionKindDocumentDelivery, DeliveryReconciliationActionDetail(existing),
		deliveryCutoverDetail(ctx, map[string]any{"reason": "document_delivery_reconciliation"}),
		job.Access(false, "")); err != nil {
		return err
	}
	s.notifyParked(ctx, row.ID, job.StateAwaitingHuman)
	return nil
}

// routeFulfilledDelivery is the 2026-08-07 ADR-0017 amendment's sole
// consumer of a delivery_requests row that reached StateFulfilled — the
// existing delivery.BranchAdoptFulfilled branch above, or a poller settling
// a request directly, both call this with the same (row, from, existing)
// shape openDeliveryReconciliationAction already used. Fulfilled means the
// provider supplied the document, never that papio holds trusted bytes: the
// file still has to be retrieved and pass the ordinary quarantine/
// structural/identity pipeline before a job can go ready.
//
// With patron_web_base_url configured (kind=illiad only —
// deliveryConfigured/CompileGateProfile's FulfillmentChannel gates that),
// this builds the ILLiad "View PDF" form-75 URL and routes it through the
// EXISTING openurl_handoff browser-handoff machinery — reusing its access-
// mode dispatch rather than inventing a parallel one:
//   - conservative never opens or submits (Decision 3B condition 1); no
//     action is opened, only an advisory event is recorded, exactly like
//     exhaustedCandidates's conservative branch records delivery.route_discovered
//     instead of an actionable action.
//   - assisted/delegated open the action; internal/browser's
//     offerableAccessMode/offer() — not this function — decide whether the
//     extension opens the tab passively or drives it immediately, exactly
//     as they already do for the institutional OpenURL and OA-candidate
//     handoffs.
//
// Whatever the browser drives to next is out of scope here: a direct PDF
// download lands through the ordinary browser-managed adoption/quarantine
// path (the same path any other openurl_handoff capture uses) with zero
// new code. A custom, non-inline-PDF landing page is deliberately NOT
// scanned for "PDF-looking" links — that heuristic is exactly what a
// provider-aware ILLiad adapter would replace with a real parser, and
// building a fixture-backed one is future work; today it is a human
// action, same as the Firefox no-download-steering limitation already is
// by design.
//
// Without patron_web_base_url, papio cannot construct a retrieval URL at
// all: this falls back to the pre-existing reconciliation action rather
// than dropping a fulfilled request on the floor.
func (s *Service) routeFulfilledDelivery(ctx context.Context, row *job.Row, from string, existing *delivery.Request) error {
	_, dd, ok := s.deliveryConfigured(row)
	if !ok || dd.PatronWebBaseURL == "" {
		return s.openDeliveryReconciliationAction(ctx, row, from, existing)
	}
	retrievalURL := delivery.FulfillmentRetrievalURL(dd.PatronWebBaseURL, existing.ProviderReference)
	if retrievalURL == "" {
		// No provider reference recorded (should not happen for a row that
		// reached fulfilled through the ordinary submit/poll path, but a
		// human-confirmed confirm_request_exists row could) — the same
		// "cannot build a route" fallback as an absent base URL.
		return s.openDeliveryReconciliationAction(ctx, row, from, existing)
	}
	eventDetail := map[string]any{
		"route_class":         "document_delivery",
		"provider_reference":  existing.ProviderReference,
		"delivery_request_id": existing.ID,
	}
	if s.Config.EffectiveAccessMode(row.Policy.AccessMode) == config.ModeConservative {
		return s.Jobs.RecordEvent(ctx, row.ID, "delivery.retrieval_discovered", eventDetail)
	}
	if err := s.Jobs.RecordEvent(ctx, row.ID, "delivery.retrieval_enqueued", eventDetail); err != nil {
		return err
	}
	return s.parkWithAction(ctx, row.ID, from, "openurl_handoff",
		DocumentDeliveryRetrievalHandoffDetail+"\n"+retrievalURL,
		deliveryCutoverDetail(ctx, map[string]any{"reason": "document_delivery_retrieval"}), job.Access(false, ""))
}

// DocumentDeliveryRetrievalHandoffDetail identifies an openurl_handoff
// action that must retrieve a fulfilled document-delivery request's
// patron-web page rather than following the institution's ordinary
// resolver or a one-time OA candidate. The browser bridge reads this
// exactly as it reads OABrowserHandoffDetail: a fixed marker line, then
// the retrieval URL on the line that follows.
const DocumentDeliveryRetrievalHandoffDetail = "document delivery: retrieve the fulfilled request from your institution's request-management portal"

// DocumentDeliveryRetrievalHandoffURL returns the retrieval URL stored in a
// document-delivery retrieval handoff detail. The strict two-line shape
// mirrors OABrowserHandoffURL and avoids accepting an arbitrary human-action
// message as a browser URL.
func DocumentDeliveryRetrievalHandoffURL(detail string) (string, bool) {
	const prefix = DocumentDeliveryRetrievalHandoffDetail + "\n"
	url, ok := strings.CutPrefix(detail, prefix)
	if !ok || url == "" || strings.ContainsAny(url, "\r\n") || !strings.HasPrefix(url, "https://") {
		return "", false
	}
	return url, true
}

// DeliveryPrefillActionDetail describes the document-delivery/ILL request
// form opened for a configured, but not auto-submitted, delivery route
// (ADR-0017 Decision 3B: prefill_only or enrich_then_prefill).
func DeliveryPrefillActionDetail(baseURL string) string {
	if baseURL == "" {
		return "document delivery / ILL request available; the institution's request form has no configured base_url — run 'papio delivery get' for the compiled gate profile that explains why"
	}
	return "document delivery / ILL request available; open the institution's request form and submit it yourself:\n" + baseURL
}

// DeliveryReconciliationActionDetail describes the human action Decision 4
// opens only once deterministic reconciliation is exhausted, or a request
// landed declined/cancelled — never an offer to resubmit. It names only the
// one CLI surface this package's own contract guarantees (`papio delivery
// get <job-id>`, ADR-0017 Decision 1); the specific reconciliation
// operations (open_request_history/confirm_request_exists/confirm_request_absent,
// Decision 4) are the CLI's own naming, not restated here.
func DeliveryReconciliationActionDetail(existing *delivery.Request) string {
	ref := existing.ProviderReference
	if ref == "" {
		ref = "(no provider reference recorded)"
	}
	return fmt.Sprintf("a document-delivery request (provider %s, reference %s, state %s) needs reconciliation; run 'papio delivery get %s' for its history and resolve it by hand — papio never resubmits automatically",
		existing.Provider, ref, existing.State, existing.JobID)
}

// sanitizeEmbeddedFiles strips a PDF's embedded files and re-validates the
// rewrite, returning the replacement fetch result and report only when the
// rewrite is clean. It reports false for every other case, so the caller's
// unsafe_pdf review stays the answer whenever this cannot make the file safe.
// A failure to record the job.pdf_sanitized provenance event is returned as an
// error: adopting rewritten bytes without that record would break the ledger.
//
// Only an embedded-file-ONLY marker qualifies. Encryption and JavaScript are
// left alone deliberately: removing them would be a different rewrite with a
// different risk, and neither is the common publisher case this exists for.
//
// The rewrite is re-validated end to end rather than patched into the old
// report: text, metadata and identity must all be read from the bytes that
// will actually be adopted, or papio would file a document it never checked.
func (s *Service) sanitizeEmbeddedFiles(
	ctx context.Context, row *job.Row, stored *job.Candidate, result fetch.Result, report pdf.ValidationReport,
) (fetch.Result, pdf.ValidationReport, bool, error) {
	if s.Sanitize == nil || !report.Structural.HasEmbeddedFiles ||
		report.Structural.Encrypted || report.Structural.HasJavaScript {
		return result, report, false, nil
	}
	dest := result.TempPath + ".sanitized"
	structural, err := s.Sanitize(ctx, result.TempPath, dest)
	if err != nil || !structural.Valid || structural.Encrypted ||
		structural.HasJavaScript || structural.HasEmbeddedFiles {
		_ = os.Remove(dest)
		return result, report, false, nil
	}
	info, err := os.Stat(dest)
	if err != nil {
		_ = os.Remove(dest)
		return result, report, false, nil
	}
	sum, err := fileSHA256(dest)
	if err != nil {
		_ = os.Remove(dest)
		return result, report, false, nil
	}
	anchor, err := s.Jobs.SubmittedIdentity(ctx, row.ID)
	if err != nil {
		_ = os.Remove(dest)
		return result, report, false, nil
	}
	rewritten, err := s.Validate(ctx, dest, result.ContentType, validationTarget(anchor, row))
	if err != nil || rewritten.Structural.HasEmbeddedFiles || rewritten.Structural.HasJavaScript ||
		rewritten.Structural.Encrypted || !rewritten.Structural.Valid {
		_ = os.Remove(dest)
		return result, report, false, nil
	}
	// The original digest is the durable record of what the publisher served;
	// the sanitized one names the bytes papio adopts. Both are recorded because
	// neither alone describes the artifact honestly.
	if err := s.Jobs.RecordEvent(ctx, row.ID, "job.pdf_sanitized", map[string]any{
		"candidate_id":   stored.ID,
		"removed":        "embedded_files",
		"source_sha256":  result.SHA256,
		"adopted_sha256": sum,
	}); err != nil {
		_ = os.Remove(dest)
		return result, report, false, fmt.Errorf("recording pdf sanitization provenance: %w", err)
	}
	_ = os.Remove(result.TempPath)
	result.TempPath, result.SHA256, result.SizeBytes = dest, sum, info.Size()
	return result, rewritten, true, nil
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	sum := sha256.New()
	if _, err := io.Copy(sum, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

type candidateIdentityReview struct {
	uncertain bool // Text or identity needs review without a conclusive DOI veto.
	reason    string
	detail    string
	binding   job.HumanActionBinding
	spellings *doiSpellings // Set when only a slash run separates the DOIs.
}

func (r *candidateIdentityReview) classification() string {
	if r.uncertain {
		return "semantic_or_identity_review"
	}
	return "conclusive_doi_mismatch"
}

type identityReviewHandler func(context.Context, *job.Row, *candidateIdentityReview) (parked bool, err error)

func (s *Service) openIdentityReview(ctx context.Context, jobID, from string, review *candidateIdentityReview) error {
	if err := s.Jobs.ParkWithHumanAction(ctx, jobID, from, job.StateNeedsReview,
		"verify_identity", review.detail, withSuppressionDetail(ctx, map[string]any{"reason": cmp.Or(review.reason, review.classification())}),
		job.Access(false, ""), job.WithHumanActionBinding(review.binding)); err != nil {
		return err
	}
	s.notifyParked(ctx, jobID, job.StateNeedsReview)
	return nil
}

func (s *Service) discardDeferredIdentityReview(ctx context.Context, review *candidateIdentityReview) error {
	if review == nil {
		return nil
	}
	markErr := s.Jobs.MarkCandidate(ctx, review.binding.CandidateID, "skipped")
	removeErr := os.Remove(review.binding.QuarantinePath)
	if errors.Is(removeErr, os.ErrNotExist) {
		removeErr = nil
	} else if removeErr != nil {
		removeErr = fmt.Errorf("removing deferred identity-review file: %w", removeErr)
	}
	return errors.Join(markErr, removeErr)
}

// materializeDeferredIdentityReview converts the fetch pass's retained
// candidate into durable review ownership before Process can return.
// The digest check prevents missing or altered quarantine bytes from acquiring
// a review override for content the operator never saw.
func (s *Service) materializeDeferredIdentityReview(ctx context.Context, jobID string, review *candidateIdentityReview) error {
	row, err := s.Jobs.Get(ctx, jobID)
	if err != nil {
		return err
	}
	if row.State != job.StateFetching && row.State != job.StateValidating {
		// The job moved on under this pass, for example a cancel from another
		// process: a conflict, which Process accepts for a cancelled job.
		return fmt.Errorf("%w: cannot materialize deferred identity review for job %s in state %s", job.ErrConflict, jobID, row.State)
	}

	actualSHA, hashErr := fileSHA256(review.binding.QuarantinePath)
	if hashErr == nil && strings.EqualFold(actualSHA, review.binding.QuarantineSHA256) {
		reviewErr := s.openIdentityReview(ctx, row.ID, row.State, review)
		if reviewErr != nil {
			return reviewErr
		}
		return s.Jobs.MarkCandidate(ctx, review.binding.CandidateID, "skipped")
	}

	var integrityErr error
	if hashErr != nil {
		integrityErr = fmt.Errorf("reading deferred identity-review file: %w", hashErr)
	} else {
		integrityErr = fmt.Errorf("deferred identity-review digest changed: got %s, want %s",
			actualSHA, review.binding.QuarantineSHA256)
	}
	detail := fmt.Sprintf("%s; deferred review evidence for candidate %d is unavailable or changed at %s (expected SHA-256 %s)",
		review.detail, review.binding.CandidateID, review.binding.QuarantinePath, review.binding.QuarantineSHA256)
	if err := s.Jobs.ParkWithHumanAction(ctx, jobID, row.State, job.StateNeedsReview,
		"validation_error", detail, withSuppressionDetail(ctx, map[string]any{"reason": review.classification() + "_evidence_invalid"}),
		job.Access(false, "")); err != nil {
		return errors.Join(integrityErr, err)
	}
	log.Printf("papio: deferred identity review for job %s: %v", jobID, integrityErr)
	s.notifyParked(ctx, jobID, job.StateNeedsReview)
	return s.Jobs.MarkCandidate(ctx, review.binding.CandidateID, "skipped")
}

func (s *Service) validateCandidate(ctx context.Context, row *job.Row, stored *job.Candidate, result fetch.Result, leaseOwners ...*string) (accepted, parked bool, err error) {
	return s.validateCandidateWithReview(ctx, row, stored, result, nil, false,
		func(ctx context.Context, row *job.Row, review *candidateIdentityReview) (bool, error) {
			if review.spellings != nil {
				s.explainDOISpellings(ctx, row, review)
				// The verdict stands before the lookups. A shutdown or a lost
				// browser connection during them must not lose the review.
				if ctx.Err() != nil && !errors.Is(context.Cause(ctx), job.ErrLeaseLost) {
					ctx = context.WithoutCancel(ctx)
				}
			}
			markErr := s.Jobs.MarkCandidate(ctx, review.binding.CandidateID, "skipped")
			reviewErr := s.openIdentityReview(ctx, row.ID, job.StateValidating, review)
			return true, errors.Join(markErr, reviewErr)
		}, leaseOwners...)
}

// validateFetchCandidate is the only validator entry point allowed to defer an
// identity review. Its caller owns the remaining candidate queue and must
// materialize the returned review before any non-success exit. binding is the
// live candidate's repository ISBN binding, nil for any source that has none.
func (s *Service) validateFetchCandidate(
	ctx context.Context, row *job.Row, stored *job.Candidate, result fetch.Result, binding *resolver.ISBNBinding, hasReview bool,
) (accepted, parked bool, deferred *candidateIdentityReview, err error) {
	accepted, parked, err = s.validateCandidateWithReview(ctx, row, stored, result, binding, hasReview,
		func(ctx context.Context, row *job.Row, review *candidateIdentityReview) (bool, error) {
			// Keep the candidate in its durable fetching status until this pass
			// either binds the review or discards it for a later outcome.
			// Crash recovery resets fetching candidates to pending, so a lost
			// pass re-fetches this file instead of losing its only fallback.
			deferred = review
			return false, s.Jobs.Transition(ctx, row.ID, job.StateValidating, job.StateFetching,
				map[string]any{"reason": review.classification() + "_deferred"})
		})
	return accepted, parked, deferred, err
}

func (s *Service) validateCandidateWithReview(
	ctx context.Context,
	row *job.Row,
	stored *job.Candidate,
	result fetch.Result,
	binding *resolver.ISBNBinding,
	hasReview bool,
	onIdentityReview identityReviewHandler,
	leaseOwners ...*string,
) (accepted, parked bool, err error) {
	attempt, err := s.Jobs.StartAttempt(ctx, row.ID, stored.ID, "validate", stored.Source)
	if err != nil {
		return false, false, err
	}
	// Validate against what the requester attested, not against row.Work, which
	// earlier passes may have enriched from search evidence. Comparing a PDF to
	// an identity that a resolver or enricher supplied lets a wrong match
	// confirm itself: the adopted DOI is the one the document then "agrees"
	// with. validationTarget keeps legacy rows (no attested anchor) unchanged.
	anchor, err := s.Jobs.SubmittedIdentity(ctx, row.ID)
	if err != nil {
		return false, false, err
	}
	// An operator's identity accept names a digest. It speaks for these bytes
	// only when they hash to it: a re-fetch under the same candidate that
	// served other bytes is judged again in full by the automatic checks.
	var acceptedSHA256 string
	reviewNamesBytes := false
	if stored.ReviewOverride {
		if acceptedSHA256, err = s.Jobs.AcceptedIdentityReviewSHA256(ctx, stored.ID); err == nil {
			reviewNamesBytes, err = s.Jobs.CandidateReviewNamesBytes(ctx, stored.ID)
		}
		if err != nil {
			_ = s.Jobs.FinishAttempt(context.WithoutCancel(ctx), attempt, "error", 0, safeType(err))
			return false, false, err
		}
	}
	operatorAccepted := acceptedSHA256 != "" && strings.EqualFold(acceptedSHA256, result.SHA256)
	target := validationTarget(anchor, row)
	report, validateErr := s.Validate(ctx, result.TempPath, result.ContentType, target)
	// The validator already tried native reading orders. Only a browser
	// delivery can try the image of that same first page. Keep the native
	// review until the chapter and corrected-citation checks also pass.
	var nativeReview *pdf.ValidationReport
	if validateErr == nil && report.Identity.Result == pdf.IdentityReview && !stored.ReviewOverride &&
		stored.Source == "browser" && stored.URLKey == browserAdoptionKeyPrefix+result.SHA256 {
		if recovered := s.recoverBrowserIdentity(ctx, result, target, &report); recovered != nil {
			native := report
			nativeReview, report = &native, *recovered
		}
		validateErr = ctx.Err()
	}
	if validateErr != nil {
		if ctx.Err() != nil {
			s.settleCancelledAttempt(ctx, attempt, "cancelled", "context_cancelled")
			// A reviewed file outlives a shutdown: the accept still names it
			// and the next pass promotes it. Any other bytes are fetched again.
			if !reviewNamesBytes {
				_ = os.Remove(result.TempPath)
			}
			return false, false, ctx.Err()
		}
		// A partial report is the most useful thing anyone will ever have about
		// a validation that could not finish: it names the stage that stopped.
		s.recordValidation(ctx, row.ID, stored.ID, result.SHA256, validationIncomplete, report)
		s.settleRejectedValidationAttempt(ctx, row.ID, attempt, "needs_review", safeType(validateErr))
		if err := s.Jobs.MarkCandidate(ctx, stored.ID, "skipped"); err != nil {
			return false, false, err
		}
		// Both structural checks have the same deadline. Distinguish them in
		// the job timeline without recording the tool path or its stderr.
		detail := map[string]any{"reason": "validation_error", "validation_timed_out": errors.Is(validateErr, context.DeadlineExceeded)}
		var checker *pdf.CheckerInfrastructureError
		switch {
		case errors.As(validateErr, &checker):
			detail["validation_stage"] = "structural_cross_check"
		case report.Payload.OK && !report.Structural.Valid:
			detail["validation_stage"] = "structural_worker"
		}
		if hasReview {
			// An incomplete check cannot replace a review bound to a file.
			// Keep the failure evidence and try any remaining candidates.
			if !reviewNamesBytes {
				_ = os.Remove(result.TempPath)
			}
			return false, false, s.Jobs.Transition(ctx, row.ID, job.StateValidating, job.StateFetching, detail)
		}
		if err := s.Jobs.ParkWithHumanAction(ctx, row.ID, job.StateValidating, job.StateNeedsReview,
			"validation_error", "PDF validation could not complete within configured bounds",
			withSuppressionDetail(ctx, detail), job.Access(false, "")); err != nil {
			return false, false, err
		}
		s.notifyParked(ctx, row.ID, job.StateNeedsReview)
		return false, true, nil
	}
	// A repository-bound candidate (open_books) is judged against its record's
	// title and printed ISBN; the generic report above could only park it.
	report = pdf.ReviewLongChapter(s.applyISBNBinding(report, anchor, row, binding), row.Work)
	// An embedded file is the only active-content marker on most quarantined
	// papers, because publisher PDFs routinely bundle one supplementary
	// attachment. Strip it and re-validate the rewrite: that removes the risk
	// instead of asking a human to accept it, and the review below still fires
	// whenever the rewrite fails or the file carries anything else.
	sourceSHA256 := result.SHA256
	sanitized, sanitizedReport, sanitizedOK, sanitizeErr := s.sanitizeEmbeddedFiles(ctx, row, stored, result, report)
	if sanitizeErr != nil {
		_ = s.Jobs.FinishAttempt(context.WithoutCancel(ctx), attempt, "error", 0, safeType(sanitizeErr))
		return false, false, sanitizeErr
	}
	if sanitizedOK {
		// The rewrite is what will be adopted, so the repository binding is
		// applied to ITS text, not carried over from the original's.
		result, report = sanitized, pdf.ReviewLongChapter(s.applyISBNBinding(sanitizedReport, anchor, row, binding), row.Work)
		// A review bound the sanitized rewrite when the first pass made one.
		operatorAccepted = operatorAccepted || (acceptedSHA256 != "" && strings.EqualFold(acceptedSHA256, result.SHA256))
	}
	// The rewrite carries the time it was made, so the same source file
	// sanitized again has a new digest. The recorded rewrite still connects it
	// to the accept.
	if sanitizedOK && !operatorAccepted && acceptedSHA256 != "" {
		operatorAccepted, err = s.Jobs.SanitizedFrom(ctx, row.ID, stored.ID, sourceSHA256, acceptedSHA256)
		if err != nil {
			_ = s.Jobs.FinishAttempt(context.WithoutCancel(ctx), attempt, "error", 0, safeType(err))
			return false, false, err
		}
	}
	if report.Identity.Result == pdf.IdentityPass {
		needsByline, err := s.requiresByline(ctx, row.ID, anchor)
		if err != nil {
			_ = s.Jobs.FinishAttempt(context.WithoutCancel(ctx), attempt, "error", 0, safeType(err))
			return false, false, err
		}
		if needsByline {
			report = s.checkCorrectedByline(report, anchor)
		}
	}
	if nativeReview != nil && report.Identity.Result != pdf.IdentityPass {
		report = *nativeReview
	}
	// The override answers an identity doubt only for the bytes the operator
	// was shown: other bytes, or an unsafe_pdf accept, leave the question open.
	// The cost is one more review when a source serves a different file after
	// the accept. An override whose review recorded no digest cannot be checked
	// and keeps its original meaning.
	identityOverride := stored.ReviewOverride && (operatorAccepted || !reviewNamesBytes)
	// A doubt that reopens a review the operator already answered says so, so
	// it is not read as the same question twice and its cost can be counted.
	uncoveredReason, uncoveredDetail := "", ""
	if stored.ReviewOverride && !identityOverride {
		uncoveredReason = "review_does_not_cover_file"
		if acceptedSHA256 != "" {
			uncoveredDetail = "The source served a different file than the one you accepted. "
		} else {
			uncoveredDetail = "Your earlier accept did not cover the identity of this file. "
		}
	}
	active := report.Structural.HasJavaScript || report.Structural.HasEmbeddedFiles
	needsIdentityReview := report.Text.NeedsReview || report.Identity.Result == pdf.IdentityReview
	// A foreign front-matter DOI is the objection a conclusive review puts to
	// the operator, so an accept of those bytes answers it. Any other reject
	// (a non-article marker, a missing title) was never shown as the question
	// and still discards the candidate.
	foreignDOIOverride := operatorAccepted && report.Identity.Result == pdf.IdentityReject && report.Identity.ForeignDOI
	// The conclusive-identity veto: MatchIdentityWithThreshold's foreign-DOI
	// rejection is gated on wantDOI != "" (identity.go:148-162), so a job
	// with NO DOI can never be contradicted by the document's own
	// conclusive DOI — an exact printed title plus matching authors returns
	// IdentityPass and the bytes get promoted under the wrong citation.
	// That silent wrong-accept is what this arm closes. Computed once
	// alongside needsIdentityReview so switch and verdict share one value.
	conclusiveVeto := pdf.CheckConclusiveIdentityOf(report.Text.Excerpt, row.Work, job.BoundDOIs(anchor, row.Work))
	// Recorded before the branch, not inside each arm: the verdict is a function
	// of the report alone, so one call site cannot drift from the decision below,
	// and evidence survives even for the candidates papio throws away — which is
	// exactly the set a consumer asks "why not this one?" about.
	s.recordValidation(ctx, row.ID, stored.ID, result.SHA256,
		validationVerdict(report, active, needsIdentityReview, conclusiveVeto.Blocks()), report)
	switch {
	case report.Structural.Encrypted || active:
		s.settleRejectedValidationAttempt(ctx, row.ID, attempt, "needs_review", "encrypted_or_active_content")
		_ = s.Jobs.MarkCandidate(ctx, stored.ID, "skipped")
		if err := s.Jobs.ParkWithHumanAction(ctx, row.ID, job.StateValidating, job.StateNeedsReview,
			"unsafe_pdf", "PDF is encrypted or contains active/embedded content",
			withSuppressionDetail(ctx, map[string]any{"reason": "encrypted_or_active_content"}), job.Access(false, ""),
			job.WithHumanActionBinding(job.HumanActionBinding{
				CandidateID: stored.ID, QuarantinePath: result.TempPath, QuarantineSHA256: result.SHA256,
			}),
		); err != nil {
			return false, false, err
		}
		s.notifyParked(ctx, row.ID, job.StateNeedsReview)
		return false, true, nil
	case !report.Payload.OK || !report.Structural.Valid:
		s.settleRejectedValidationAttempt(ctx, row.ID, attempt, "invalid", "payload_or_structure_rejected")
		_ = s.Jobs.MarkCandidate(ctx, stored.ID, "invalid")
		_ = os.Remove(result.TempPath)
		return false, false, s.Jobs.Transition(ctx, row.ID, job.StateValidating, job.StateFetching,
			map[string]any{"reason": "invalid_pdf"})
	case (conclusiveVeto.Blocks() || needsIdentityReview) && !identityOverride:
		// The operator's accept still wins: it comes only from an explicit
		// human review of the quarantined preview (ADR-0002), and without
		// that escape a legitimately mismatched document (a chapter DOI
		// against a book job) could never be accepted at all. A job selection
		// never sets ReviewOverride, so picks stay gated.
		review := &candidateIdentityReview{
			uncertain: !conclusiveVeto.Blocks(),
			reason:    uncoveredReason,
			binding: job.HumanActionBinding{
				CandidateID: stored.ID, QuarantinePath: result.TempPath, QuarantineSHA256: result.SHA256,
				ReviewEvidence: pdf.ReviewEvidence(target, report, conclusiveVeto),
			},
			spellings: ambiguousSpellings(anchor, report.Text.Excerpt, conclusiveVeto),
		}
		reason := review.classification()
		if review.uncertain {
			reason = cmp.Or(uncoveredReason, reason)
			review.detail = fmt.Sprintf("%sPDF text or identity requires human verification; local quarantine file: %s", uncoveredDetail, result.TempPath)
		} else {
			identityDetail := fmt.Sprintf("Document front matter DOI %s does not match this job", strings.Join(conclusiveVeto.DOIs, ", "))
			if conclusiveVeto.Verdict == pdf.VetoAmbiguous {
				identityDetail = fmt.Sprintf("Document front matter DOI evidence is ambiguous (%s); check which DOI identifies the requested work", strings.Join(conclusiveVeto.DOIs, ", "))
			}
			review.detail = fmt.Sprintf("%s%s; local quarantine file: %s — %s",
				uncoveredDetail, identityDetail, result.TempPath, strings.Join(conclusiveVeto.Evidence, "; "))
		}
		s.settleRejectedValidationAttempt(context.WithoutCancel(ctx), row.ID, attempt, "needs_review", reason)
		parked, reviewErr := onIdentityReview(ctx, row, review)
		return false, parked, reviewErr
	case !foreignDOIOverride && report.Identity.Result != pdf.IdentityPass && report.Identity.Result != pdf.IdentityReview:
		s.settleRejectedValidationAttempt(ctx, row.ID, attempt, "invalid", "identity_rejected")
		_ = s.Jobs.MarkCandidate(ctx, stored.ID, "invalid")
		_ = os.Remove(result.TempPath)
		return false, false, s.Jobs.Transition(ctx, row.ID, job.StateValidating, job.StateFetching,
			map[string]any{"reason": "wrong_work"})
	}

	dest, err := s.Artifacts.ArtifactPath(result.SHA256)
	if err != nil {
		return false, false, err
	}
	identityResult := report.Identity.Result
	if identityOverride && (needsIdentityReview || foreignDOIOverride) {
		identityResult = "user_confirmed"
	}
	art := job.Artifact{
		SHA256: result.SHA256, SizeBytes: result.SizeBytes, MIME: result.SniffedMIME,
		PageCount: report.Structural.Pages, TextChars: report.Text.Chars, OCRUsed: report.Text.OCRUsed,
		Encrypted: report.Structural.Encrypted, HasActiveContent: active,
		IdentityResult: identityResult, Path: dest,
	}
	var leaseOwner *string
	if len(leaseOwners) != 0 {
		leaseOwner = leaseOwners[0]
	}
	if leaseOwner != nil {
		if err := s.Jobs.Heartbeat(ctx, row.ID, *leaseOwner, 5*time.Minute); err != nil {
			return false, false, err
		}
	}
	candidateID := stored.ID
	acceptDetail := map[string]any{"candidate_id": stored.ID, "sha256": result.SHA256}
	if identityOverride && needsIdentityReview {
		acceptDetail["reason"] = "human_identity_override"
	}
	if operatorAccepted && (foreignDOIOverride || conclusiveVeto.Blocks()) {
		// The ledger must show a human, not a rule, let these bytes through.
		acceptDetail["reason"] = "review_accepted"
		acceptDetail["identity_override"] = "operator"
		acceptDetail["overridden"] = validationConclusiveDOI
	}
	publication := job.PublicationInput{
		ID:               job.NewID("publication"),
		JobID:            row.ID,
		CandidateID:      &candidateID,
		Role:             job.PublicationRoleMain,
		SHA256:           result.SHA256,
		QuarantinePath:   result.TempPath,
		LeaseOwner:       leaseOwner,
		Artifact:         art,
		FromState:        job.StateValidating,
		ToState:          job.StateReady,
		TransitionDetail: acceptDetail,
	}
	if err := s.Jobs.PreparePublication(ctx, publication); err != nil {
		return false, false, err
	}
	_, err = s.Jobs.FinalizePublication(ctx, publication.ID, func() (job.PromotionResult, error) {
		path, created, promoteErr := s.Artifacts.Promote(result.TempPath, result.SHA256)
		if promoteErr != nil {
			promoteErr = &unpromotedError{publication: publication, err: promoteErr}
		}
		return job.PromotionResult{Path: path, Created: created}, promoteErr
	})
	if err != nil {
		edge, edgeErr := s.hasPublicationEdgeFresh(ctx, publication)
		if edgeErr != nil {
			return false, false, errors.Join(err, fmt.Errorf("checking ambiguous publication finalization: %w", edgeErr))
		}
		if !edge {
			return false, false, err
		}
	}
	s.settleAcceptedAttempt(ctx, row.ID, attempt, fmt.Sprintf("sha256=%s", result.SHA256))
	s.recordStandaloneOutcome(ctx, row)
	s.autoImportReady(ctx, row)
	s.runReadyHook(ctx, row, result.SHA256)
	return true, false, nil
}

// unpromotedError is a validated file that could not be moved into the
// artifact store (a full disk, a permission error). The journal keeps it.
type unpromotedError struct {
	publication job.PublicationInput
	err         error
}

func (e *unpromotedError) Error() string { return e.err.Error() }
func (e *unpromotedError) Unwrap() error { return e.err }

// settleUnpromotedPublication defers a publication the worker's own promotion
// could not finish, as recovery does: one unmovable file is no reason to stop
// the daemon. Adoption calls do not come through here and keep the error.
func (s *Service) settleUnpromotedPublication(ctx context.Context, owner string, err error) error {
	var unpromoted *unpromotedError
	if !errors.As(err, &unpromoted) {
		return err
	}
	return s.deferUnsettledPublication(context.WithoutCancel(ctx),
		job.PreparedPublication{PublicationInput: unpromoted.publication}, owner, err)
}

// hasPublicationEdgeFresh resolves an ambiguous finalization result through a
// new connection. It proves both the acquisition edge and consumption of this
// exact journal row, so an older identical edge cannot mask a failed commit.
func (s *Service) hasPublicationEdgeFresh(ctx context.Context, publication job.PublicationInput) (bool, error) {
	fresh, err := store.Open(ctx, filepath.Dir(s.Jobs.S.Path()))
	if err != nil {
		return false, err
	}
	defer func() { _ = fresh.Close() }()
	freshJobs := &job.Store{S: fresh}
	edge, err := freshJobs.HasPublicationEdge(ctx, publication.JobID, publication.SHA256, publication.Role)
	if err != nil || !edge {
		return edge, err
	}
	prepared, err := freshJobs.PreparedPublications(ctx, publication.JobID)
	if err != nil {
		return false, err
	}
	for _, current := range prepared {
		if current.ID == publication.ID {
			return false, nil
		}
	}
	return true, nil
}

// RecoverPreparedPublications completes durable publication work before an
// affected job can resume normal processing. A published destination is
// re-verified. A surviving quarantine file takes the idempotent promotion
// path. Only an absent destination and quarantine lets the journal discard its
// owner row. Hook filing reservations are also durable: a kill between the
// reserve and its deferred release leaves an orphan whose writer can never
// run again, so they are released here. No hook can be in flight during
// startup recovery (daemons recover before admitting work), so any
// reservation without its release belongs to a dead instance.
func (s *Service) RecoverPreparedPublications(ctx context.Context) error {
	if err := s.Jobs.SweepOrphanComponentStages(ctx); err != nil {
		return err
	}
	if err := s.reconcilePreparedPublications(ctx, ""); err != nil {
		return err
	}
	if err := s.releaseOrphanHookReservations(ctx); err != nil {
		return err
	}
	// Managed filing is deliberately absent: its destination is optional
	// external I/O that can stall, and the first maintenance pass retries it.
	return s.recoverMissingReadyHookForSettled(ctx)
}

// PreparedPublicationRecovery retries deferred publication rows on the
// daemon's periodic maintenance cadence, so a filesystem error that clears
// after startup still settles without waiting for the next restart. It only
// runs reconcilePreparedPublications: the orphan-stage sweep and the ready
// hook replay stay startup-only. Deferred rows keep their journal and park
// runnable jobs in retry_wait, so errors stay best-effort and never stop
// acquisition workers. It satisfies daemon.MaintenanceRunner without
// importing that package.
type PreparedPublicationRecovery struct {
	svc     *Service
	failure error
}

// PreparedPublicationRecovery returns the maintenance runner that retries
// deferred publication rows.
func (s *Service) PreparedPublicationRecovery() *PreparedPublicationRecovery {
	return &PreparedPublicationRecovery{svc: s}
}

// RunDue performs one bounded retry pass over all prepared publications. A
// paper it files gets the ready notice and on_ready hook that the path which
// journaled it never reached.
func (r *PreparedPublicationRecovery) RunDue(ctx context.Context) error {
	if r == nil || r.svc == nil || r.svc.Jobs == nil {
		return nil
	}
	s := r.svc
	before, err := s.Jobs.PreparedPublications(ctx, "")
	if err != nil {
		return err
	}
	passErr := s.reconcilePreparedPublications(ctx, "")
	after, err := s.Jobs.PreparedPublications(ctx, "")
	if err != nil {
		return errors.Join(passErr, err)
	}
	waiting := make(map[string]bool, len(after))
	var deferred []string
	s.deferredMu.Lock()
	for _, publication := range after {
		waiting[publication.ID] = true
		if why, ok := s.deferredCauses[publication.ID]; ok {
			deferred = append(deferred, fmt.Sprintf("job %s: %s", publication.JobID, shortCause(why)))
		}
	}
	s.deferredMu.Unlock()
	r.failure = nil
	if len(deferred) > 0 {
		r.failure = fmt.Errorf("%d validated PDF(s) wait to be filed; %s", len(deferred), deferred[0])
	}
	for _, publication := range before {
		if waiting[publication.ID] || publication.Role != job.PublicationRoleMain {
			continue
		}
		row, err := s.Jobs.Get(ctx, publication.JobID)
		if err != nil {
			passErr = errors.Join(passErr, err)
			continue
		}
		if row.State != job.StateReady || row.ArtifactSHA256 != publication.SHA256 {
			continue
		}
		s.recordStandaloneOutcome(ctx, row)
		passErr = errors.Join(passErr, s.recoverMissingReadyHook(ctx, row))
	}
	return passErr
}

// MaintenanceFailure keeps deferred publications visible to `papio doctor`
// although the pass itself succeeds. It satisfies daemon's health check.
func (r *PreparedPublicationRecovery) MaintenanceFailure() error {
	if r == nil {
		return nil
	}
	return r.failure
}

// hookOrphanAgeMargin pads the age gate on unattested and possibly-reused
// reservations. A hook run cannot outlive its Timeout plus the pipe wait, so
// a reservation older than that bound plus this margin belongs to no live
// run; the margin absorbs scheduling slop and clock adjustments, not runtime.
const hookOrphanAgeMargin = time.Minute

// releaseOrphanHookReservations closes hook.filing_reserved events whose
// writer died between the reserve and its deferred release. Each orphan gets
// its hook.filing_released under the same reservation_id, so the Archive
// fence clears while the events still record what happened: reason
// stale_after_restart marks the recovery instead of a hook that ran to
// completion. An unmatched reservation alone proves nothing — the daemon
// serves IPC before scheduler recovery runs, so a concurrent refile may
// reserve first, and a `papio mcp` from before mcp.call_v1 files in its own
// process without the daemon lock.
//
// Released (owner provably gone):
//   - another pid with no live process behind it;
//   - this process's pid with another token (pid reuse after the owner died);
//   - an unattested legacy row older than any possible run (an older binary
//     can still hold a fresh one live, so fresh legacy rows are kept);
//   - a reservation whose owner pid is alive but whose age exceeds any
//     possible run (the pid must have been reused by an unrelated process,
//     which would otherwise fence the job forever).
//
// Kept (a live holder may still release it itself):
//   - this process's token (e.g. a refile racing startup recovery);
//   - another live pid with a fresh reservation;
//   - an unattested legacy row newer than the age bound.
func (s *Service) releaseOrphanHookReservations(ctx context.Context) error {
	rows, err := s.Jobs.S.DB().QueryContext(ctx, `
		SELECT job_id,
		       COALESCE(json_extract(detail_json, '$.reservation_id'), ''),
		       CAST(COALESCE(json_extract(detail_json, '$.owner_pid'), 0) AS INTEGER),
		       COALESCE(json_extract(detail_json, '$.owner_token'), ''),
		       at
		FROM events
		WHERE kind = 'hook.filing_reserved'
		  AND COALESCE(json_extract(detail_json, '$.reservation_id'), '') <> ''
		  AND NOT EXISTS (
			SELECT 1 FROM events released
			WHERE released.job_id = events.job_id
			  AND released.kind = 'hook.filing_released'
			  AND COALESCE(json_extract(released.detail_json, '$.reservation_id'), '') =
				COALESCE(json_extract(events.detail_json, '$.reservation_id'), '')
		)`)
	if err != nil {
		return err
	}
	type orphan struct {
		jobID, reservation, token, at string
		pid                           int
	}
	var orphans []orphan
	for rows.Next() {
		var o orphan
		var pid int64
		if err := rows.Scan(&o.jobID, &o.reservation, &pid, &o.token, &o.at); err != nil {
			_ = rows.Close()
			return err
		}
		o.pid = int(pid)
		orphans = append(orphans, o)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// A run ends no later than its Timeout plus the pipe wait WaitDelay
	// imposes after the leader exits. Without a positive Timeout there is no
	// bound, so the age paths stay closed and only provably-dead owners are
	// released.
	var cutoff string
	bounded := false
	if s.ReadyHook != nil && s.ReadyHook.Timeout > 0 {
		cutoff = store.FormatTime(time.Now().Add(-(s.ReadyHook.Timeout + hook.PipeWaitDelay + hookOrphanAgeMargin)))
		bounded = true
	}
	mine := hookProcessToken()
	for _, o := range orphans {
		switch {
		case o.token == mine:
			// A live holder in this process (e.g. a refile racing startup).
			continue
		case o.token == "" || (o.pid != os.Getpid() && hookOwnerAlive(o.pid)):
			// Unattested legacy rows predate owner attestation — an older
			// binary can still hold a fresh one live — and a live pid on an
			// old reservation means pid reuse by an unrelated process.
			// Both release only past the age no live run can exceed.
			if !bounded || o.at >= cutoff {
				continue
			}
		case o.pid == os.Getpid():
			// Same pid, another token: pid reuse after the owner died.
		default:
			// No live process has the owner's pid.
		}
		if err := s.Jobs.RecordEvent(ctx, o.jobID, "hook.filing_released", map[string]any{
			"reservation_id": o.reservation,
			"reason":         "stale_after_restart",
		}); err != nil {
			return err
		}
	}
	return nil
}

// removeQuarantineBytes removes bytes only when no remaining publication owns
// the exact file or its component-stage_ directory. It runs after the caller
// commits the row delete, so a failed commit keeps the quarantine bytes. It
// holds its writer reservation through the filesystem removal, so another
// publication cannot appear between the ownership read and the removal.
func (s *Service) removeQuarantineBytes(ctx context.Context, quarantinePath string) error {
	if quarantinePath == "" {
		return nil
	}
	root, err := filepath.Abs(filepath.Join(filepath.Dir(s.Jobs.S.Path()), "quarantine"))
	if err != nil {
		return nil
	}
	target, err := filepath.Abs(quarantinePath)
	if err != nil {
		return nil
	}
	// Strict containment: the quarantine ROOT itself is never a deletable
	// target. `target != root` let equality through, so a quarantine_path that
	// normalized to the root reached os.RemoveAll(root) and took every other
	// job's quarantined bytes with it. No writer can produce that value today —
	// every stored path is QuarantineDir(jobID) plus a file name, and
	// artifact.validJobDir already rejects "", ".", ".." and separators — but
	// this is the primitive that file guards one layer away for exactly the
	// caller that does not exist yet.
	if target == root || !strings.HasPrefix(target, root+string(filepath.Separator)) {
		log.Printf("papio: leaving published quarantine path outside %s in place: %s", root, target)
		return nil
	}
	stage := false
	if base := filepath.Dir(target); strings.HasPrefix(filepath.Base(base), "component-stage_") {
		target = base
		stage = true
	}
	qtx, err := s.Jobs.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = qtx.Rollback() }()
	// The no-op UPDATE reserves the writer (MaxOpenConns(1) serializes the
	// store) so no PreparePublication can slip in between the ownership
	// read and the removal. The row count is intentionally unchecked: the
	// fence holds whether the table is empty or not.
	if _, err := qtx.ExecContext(ctx, `UPDATE artifact_publications SET prepared_at = prepared_at WHERE id = (SELECT id FROM artifact_publications LIMIT 1)`); err != nil {
		return err
	}
	rows, err := qtx.QueryContext(ctx, `SELECT quarantine_path FROM artifact_publications`)
	if err != nil {
		return err
	}
	owned := false
	for rows.Next() {
		var remainingPath string
		if err := rows.Scan(&remainingPath); err != nil {
			_ = rows.Close()
			return err
		}
		remaining, err := filepath.Abs(remainingPath)
		if err != nil {
			continue
		}
		if (!stage && remaining == target) ||
			(stage && (remaining == target || strings.HasPrefix(remaining, target+string(filepath.Separator)))) {
			owned = true
			break
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !owned {
		// The writer reservation stays open across the removal, so a
		// concurrent PreparePublication cannot adopt this same path between
		// the ownership read and the unlink. Shared paths are legal: the
		// journal scan also runs under this fence, so a pre-existing owner
		// stops the removal before any bytes move.
		if err := os.RemoveAll(target); err != nil {
			log.Printf("papio: removing published quarantine bytes %s: %v", target, err)
		}
	}
	return qtx.Commit()
}

// consumePublishedBeforeCommitForTest interrupts consumption after the row
// delete but before the commit, mirroring publicationBeforeCommitForTest in
// internal/job. It stays package-private by design.
var consumePublishedBeforeCommitForTest func() error

// consumePublishedPublication consumes one redundant journal row, then cleans
// its unowned quarantine bytes after a successful commit. The bytes stay when
// the commit fails: the row is restored by rollback, and only orphan bytes
// remain on a failure after the commit. The newcomer window between the
// commit and the cleanup is safe: every quarantine path is a fresh unique
// name, so no new row can name the just-consumed file before the post-commit
// ownership scan proves no other journal row owns it.
func (s *Service) consumePublishedPublication(ctx context.Context, publicationID string) (bool, error) {
	tx, err := s.Jobs.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx,
		`UPDATE artifact_publications SET prepared_at = prepared_at WHERE id = ?`, publicationID)
	if err != nil {
		return false, err
	}
	changed, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if changed == 0 {
		return false, nil
	}
	var jobID, sha256, role, quarantinePath string
	if err := tx.QueryRowContext(ctx, `
		SELECT job_id, sha256, role, quarantine_path
		  FROM artifact_publications WHERE id = ?`, publicationID).
		Scan(&jobID, &sha256, &role, &quarantinePath); err != nil {
		return false, err
	}
	var edge int
	err = tx.QueryRowContext(ctx, `
		SELECT 1 FROM job_artifacts
		 WHERE job_id = ? AND artifact_sha256 = ? AND role = ? LIMIT 1`,
		jobID, sha256, role).Scan(&edge)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("%w: publication %s has no committed acquisition edge", job.ErrConflict, publicationID)
	}
	if err != nil {
		return false, err
	}
	res, err = tx.ExecContext(ctx, `DELETE FROM artifact_publications WHERE id = ?`, publicationID)
	if err != nil {
		return false, err
	}
	deleted, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if deleted != 1 {
		return false, fmt.Errorf("%w: publication %s changed during consumption", job.ErrConflict, publicationID)
	}
	if consumePublishedBeforeCommitForTest != nil {
		if err := consumePublishedBeforeCommitForTest(); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if err := s.removeQuarantineBytes(ctx, quarantinePath); err != nil {
		// The journal row is already committed away: a post-commit cleanup
		// failure must not abort the whole reconcile pass. Log and continue;
		// the orphan bytes are benign and the next pass converges them.
		log.Printf("papio: published quarantine cleanup for %s: %v", publicationID, err)
	}
	return true, nil
}

// deferPublicationRow parks a runnable job and logs why one prepared
// publication waits out recovery, then frees its reclaimed lease. The journal
// and artifact rows stay: a deferred row settles on a later startup or
// maintenance pass once the filesystem error clears, instead of stopping
// startup or the rows after it.
func (s *Service) deferPublicationRow(ctx context.Context, publication job.PreparedPublication, recoveryOwner, why string) {
	s.parkDeferredPublicationJob(ctx, publication.JobID, job.ReasonPublicationPresenceUnknown, why)
	s.logDeferredPublication(publication, why)
	if recoveryOwner != "" {
		_ = s.Jobs.Release(context.WithoutCancel(ctx), publication.JobID, recoveryOwner)
	}
}

// deferUnsettledPublication keeps the journal of a publication that this pass
// tried and failed to settle, with the backoff deferPublicationRow gives an
// unknown presence. It parks the job only when no other holder leases it: the
// park clears the lease, and a live worker still owns its own outcome. owner
// is the caller's lease on the job, if any.
func (s *Service) deferUnsettledPublication(ctx context.Context, publication job.PreparedPublication, owner string, cause error) error {
	row, err := s.Jobs.Get(ctx, publication.JobID)
	if err != nil {
		return errors.Join(cause, err)
	}
	if row.LeaseOwner == "" || row.LeaseOwner == owner || row.LeaseExpiresAt < store.Now() {
		s.parkDeferredPublicationJob(ctx, publication.JobID, job.ReasonPublicationUnsettled, cause.Error())
	}
	s.logDeferredPublication(publication, cause.Error())
	return nil
}

// logDeferredPublication logs a deferral once per row until the row settles,
// so maintenance does not repeat one line per row per pass.
func (s *Service) logDeferredPublication(publication job.PreparedPublication, why string) {
	if s.markDeferred(publication.ID, why) {
		log.Printf("papio: deferring prepared publication %s: %s", publication.ID, why)
	}
}

// markDeferred records why one publication row is deferred, for the log and
// the maintenance health report, and reports whether this call is the first
// per row per process.
func (s *Service) markDeferred(publicationID, why string) bool {
	s.deferredMu.Lock()
	defer s.deferredMu.Unlock()
	if s.deferredCauses == nil {
		s.deferredCauses = make(map[string]string)
	}
	_, seen := s.deferredCauses[publicationID]
	s.deferredCauses[publicationID] = why
	return !seen
}

// clearDeferredPublicationState forgets the per-process deferral memory for
// one settled row so a later incident logs and backs off from the base again.
func (s *Service) clearDeferredPublicationState(publicationID, jobID string) {
	s.deferredMu.Lock()
	defer s.deferredMu.Unlock()
	delete(s.deferredCauses, publicationID)
	delete(s.deferredDelay, jobID)
}

// parkDeferredPublicationJob moves a runnable job with an unsettled
// publication to retry_wait with a future retry_at, so ClaimNext skips it until
// the backoff lapses instead of reclaiming it on the next tick. Repeated
// deferrals of the same job escalate: the delay doubles per consecutive
// deferral, capped at one hour, so a permanently broken filesystem does not
// cycle at a fixed delay. A job already in retry_wait gets its retry_at
// pushed out the same way. Non-runnable jobs stay where they are; the next
// startup or maintenance pass retries them. The park makes no request, so it
// carries retry_kind source_gate and never spends the retry budget. reason
// and cause name why on the transition. It reports whether it scheduled the
// job.
func (s *Service) parkDeferredPublicationJob(ctx context.Context, jobID, reason, cause string) bool {
	row, err := s.Jobs.Get(ctx, jobID)
	if err != nil {
		return false
	}
	nowFn := time.Now
	if s.Now != nil {
		nowFn = s.Now
	}
	base := s.RetryDelay
	if base <= 0 {
		base = 30 * time.Second
	}
	const maxDelay = time.Hour
	s.deferredMu.Lock()
	if s.deferredDelay == nil {
		s.deferredDelay = make(map[string]time.Duration)
	}
	delay := base
	if prev, ok := s.deferredDelay[jobID]; ok && prev > 0 {
		delay = 2 * prev
		if delay <= 0 || delay > maxDelay {
			delay = maxDelay
		}
	}
	if delay > maxDelay {
		delay = maxDelay
	}
	next := nowFn().Add(delay)
	s.deferredMu.Unlock()
	detail := map[string]any{"reason": reason, "cause": shortCause(cause), "retry_kind": retryKindSourceGate}
	switch row.State {
	case job.StateValidating, job.StateFetching, job.StateResolving:
		if err := s.Jobs.Transition(ctx, jobID, row.State, job.StateRetryWait, detail, job.WithRetryAt(next)); err != nil {
			if errors.Is(err, job.ErrConflict) {
				return false
			}
			log.Printf("papio: parking deferred publication job %s: %v", jobID, err)
			return false
		}
	case job.StateRetryWait:
		res, err := s.Jobs.S.DB().ExecContext(ctx,
			`UPDATE jobs SET retry_at = ?, updated_at = ? WHERE id = ? AND state = ?`,
			store.FormatTime(next), store.Now(), jobID, job.StateRetryWait)
		if err != nil {
			log.Printf("papio: parking deferred publication job %s: %v", jobID, err)
			return false
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return false
		}
	default:
		return false
	}
	s.deferredMu.Lock()
	s.deferredDelay[jobID] = delay
	s.deferredMu.Unlock()
	return true
}

// shortCause bounds an error for a job event.
func shortCause(cause string) string {
	const limit = 200
	if len(cause) <= limit {
		return cause
	}
	return strings.ToValidUTF8(cause[:limit], "") + "…"
}

// probePublishedDestination verifies a stored artifact and reports whether
// recovery may proceed and whether a valid destination waits. Only a Verify
// failure that wraps fs.ErrNotExist means absent; any other failure
// (permissions, I/O, TCC) is unknown and defers the row until a later pass.
func (s *Service) probePublishedDestination(sha string) (proceed, exists bool) {
	if err := s.Artifacts.Verify(sha); err == nil {
		return true, true
	} else if errors.Is(err, fs.ErrNotExist) {
		return true, false
	}
	return false, false
}

// probeQuarantineFile stats one quarantine path and reports whether recovery
// may proceed and whether a regular file waits. Only a present regular file
// or a confirmed absence lets recovery proceed; a stat failure or a
// non-regular path (for example a directory) is unknown and defers the row.
func probeQuarantineFile(path string) (proceed, exists bool) {
	info, statErr := os.Stat(path)
	if statErr != nil {
		return errors.Is(statErr, fs.ErrNotExist), false
	}
	if !info.Mode().IsRegular() {
		return false, false
	}
	return true, true
}

func (s *Service) reconcilePreparedPublications(ctx context.Context, jobID string) error {
	return s.reconcilePreparedPublicationsForOwner(ctx, jobID, "")
}

// reconcilePreparedPublicationsForOwner settles prepared publications: those of
// jobID, or all of them when jobID is empty. owner is the worker lease the
// caller holds on the job. A publication whose files cannot be promoted, or
// whose settlement the store refuses as a conflict, is deferred: it must not
// stop daemon startup, its worker, or the rows after it. Only a job-scoped
// call without a lease, an adoption, gets that failure back, because it must
// report it instead of continuing. A store fault is always returned.
func (s *Service) reconcilePreparedPublicationsForOwner(ctx context.Context, jobID, owner string) error {
	prepared, err := s.Jobs.PreparedPublications(ctx, jobID)
	if err != nil {
		return err
	}
	for _, publication := range prepared {
		edge, err := s.Jobs.HasPublicationEdge(ctx, publication.JobID, publication.SHA256, publication.Role)
		if err != nil {
			return err
		}
		if edge {
			// The acquisition edge already owns this job, digest and role, so
			// this journal row can never publish anything new — but leaving it
			// in place is not inert: processNext treats ANY prepared
			// publication as unfinished work and returns before processing the
			// job, wedging it on every tick. Consume the redundant row instead
			// of skipping it. Finalizing it is not an option: its recorded
			// from_state no longer holds once the edge committed, so
			// transitionPublicationMainTx would refuse the transition.
			if _, err := s.consumePublishedPublication(ctx, publication.ID); err != nil {
				return err
			}
			s.clearDeferredPublicationState(publication.ID, publication.JobID)
			continue
		}
		recoveryOwner := ""
		if publication.LeaseOwner != nil {
			if owner != "" {
				publication, err = s.Jobs.RebindPublicationLease(ctx, publication.ID, owner)
				if err != nil {
					return err
				}
			} else {
				recoveryOwner = job.NewID("publication-recovery")
				publication, err = s.Jobs.ReclaimPublicationLease(ctx, publication.ID, recoveryOwner, 5*time.Minute)
				if errors.Is(err, job.ErrConflict) {
					// The crashed browser may have left an unexpired lease. Its
					// journal remains the durable owner, but recovery must not
					// stop scheduler startup while that owner is still fenced.
					continue
				}
				if err != nil {
					return err
				}
			}
		}
		destProceed, destExists := s.probePublishedDestination(publication.SHA256)
		dest := ""
		if destExists {
			resolved, pathErr := s.Artifacts.ArtifactPath(publication.SHA256)
			if pathErr != nil {
				return pathErr
			}
			dest = resolved
		}
		if !destProceed {
			s.deferPublicationRow(ctx, publication, recoveryOwner,
				"destination presence is unknown, keeping the journal row for a later pass")
			continue
		}
		var promotionErr error
		switch {
		case destExists:
			_, err = s.Jobs.FinalizePublication(ctx, publication.ID, func() (job.PromotionResult, error) {
				// The crashed Promote may have exposed this name before its
				// flushes ran; make it durable before the journal is consumed.
				if syncErr := s.Artifacts.SyncPublished(publication.SHA256); syncErr != nil {
					promotionErr = syncErr
					return job.PromotionResult{}, syncErr
				}
				return job.PromotionResult{Path: dest}, nil
			})
		default:
			quarantineProceed, quarantineExists := probeQuarantineFile(publication.QuarantinePath)
			if !quarantineProceed {
				s.deferPublicationRow(ctx, publication, recoveryOwner,
					"quarantine presence is unknown, keeping the journal row for a later pass")
				continue
			}
			switch {
			case quarantineExists:
				_, err = s.Jobs.FinalizePublication(ctx, publication.ID, func() (job.PromotionResult, error) {
					path, created, promoteErr := s.Artifacts.Promote(publication.QuarantinePath, publication.SHA256)
					promotionErr = promoteErr
					return job.PromotionResult{Path: path, Created: created}, promoteErr
				})
			default:
				_, err = s.Jobs.DiscardPublication(ctx, publication.ID)
			}
		}
		if recoveryOwner != "" {
			_ = s.Jobs.Release(context.WithoutCancel(ctx), publication.JobID, recoveryOwner)
		}
		if err != nil {
			// A failed promotion returns before the commit, so only other
			// errors leave the outcome ambiguous and worth a fresh check.
			edge := false
			if promotionErr == nil {
				var edgeErr error
				edge, edgeErr = s.hasPublicationEdgeFresh(ctx, publication.PublicationInput)
				if edgeErr != nil {
					return errors.Join(err, fmt.Errorf("checking ambiguous publication recovery: %w", edgeErr))
				}
			}
			if !edge {
				adopting := jobID != "" && owner == ""
				if adopting || promotionErr == nil && !errors.Is(err, job.ErrConflict) {
					return err
				}
				if err := s.deferUnsettledPublication(ctx, publication, owner, err); err != nil {
					return err
				}
				continue
			}
		}
		s.clearDeferredPublicationState(publication.ID, publication.JobID)
	}
	return nil
}

// recordStandaloneOutcome emits a terminal request milestone only when durable
// cohort attribution proves the job is not a member of a browser/CLI batch.
func (s *Service) recordStandaloneOutcome(ctx context.Context, row *job.Row) {
	if s.Notifier == nil || row == nil {
		return
	}
	if current, err := s.Jobs.Get(ctx, row.ID); err == nil {
		row = current
	}
	standalone, err := s.Jobs.IsStandaloneJob(ctx, row.ID)
	if err != nil || !standalone {
		return
	}
	recheckOf, err := s.Jobs.RecheckOrigin(ctx, row.ID)
	if err != nil {
		return
	}
	happened := s.Now().UTC()
	event := notify.Event{Kind: "request.outcome", Count: 1}
	switch row.State {
	case job.StateReady:
		if recheckOf != "" {
			event.Message = "A paper that was unavailable is now ready — open the papio inbox"
		} else {
			event.Message = "Request ready — open the papio inbox"
		}
	case job.StateFailed, job.StateUnavailable, job.StateCancelled:
		if recheckOf != "" {
			return
		}
		event.Message = "Request failed — open the papio inbox"
	default:
		return
	}
	intent := notify.Intent{
		EventKind: "request.outcome", Category: notify.CategoryRequestOutcome,
		AggregateKey: "job:" + row.ID, Phase: notify.PhaseTerminal,
		WindowStart: happened, HappenedAt: happened, JobID: row.ID,
		Message: event.Message, Detail: event,
	}
	if err := s.Notifier.Route(context.WithoutCancel(ctx), intent); err != nil {
		log.Printf("papio: routing request outcome for job %s: %v", row.ID, err)
	}
}

// importOutcome tells the retry pass whether an import spent an attempt.
type importOutcome int

const (
	importNotAttempted importOutcome = iota
	importAttempted
	// importWaiting means the import waits for Zotero desktop; no attempt
	// was spent.
	importWaiting
)

// autoImportReady imports a ready job into Zotero. The inline call after
// `ready` and the retry pass both reach it, so it admits one import of a job
// at a time and skips a job whose import another call settled or just tried
// since its caller looked. A skipped job records nothing and spends nothing.
func (s *Service) autoImportReady(ctx context.Context, row *job.Row) importOutcome {
	if s.Config.Zotio.AutoImportPaused || !row.Policy.AutoImport || ctx.Err() != nil || s.Pause.Paused(ctx) {
		// A pause leaves no import outcome: the ready job remains eligible
		// for the retry sweep when automatic imports resume.
		return importNotAttempted
	}
	eventCtx := context.WithoutCancel(ctx)
	detail := map[string]any{"parent_key": "", "attachment_key": ""}
	if s.AutoImporter == nil {
		detail["status"] = "skipped"
		detail["reason"] = "zotio_not_configured"
		_ = s.Jobs.RecordEvent(eventCtx, row.ID, "zotio.auto_import", detail)
		return importNotAttempted
	}
	if !s.claimImport(row.ID) {
		return importNotAttempted // the import that holds the job records its outcome
	}
	defer s.releaseImport(row.ID)
	if hook := s.afterClaimImport; hook != nil {
		hook(row.ID)
	}
	if ok, err := zotio.AutoImportEligible(ctx, s.Jobs.S, row.ID); err != nil || !ok {
		return importNotAttempted
	}
	events, eventsErr := s.Jobs.Events(ctx, row.ID)
	if eventsErr != nil || !importNeedsRetry(events) || !importRetryDue(events, s.Now()) {
		return importNotAttempted
	}
	// A connector save cannot succeed while Zotero desktop is closed, so
	// spending an attempt on it only burns the cap: measured live, a paper
	// that reached ready while Zotero was closed used all five attempts in
	// four minutes and was never filed after Zotero opened.
	needsDesktop := s.importNeedsDesktop(row)
	if needsDesktop && s.desktopClosed(ctx) {
		s.recordImportWaiting(ctx, row)
		return importWaiting
	}
	if ctx.Err() != nil || s.Pause.Paused(ctx) {
		return importNotAttempted
	}
	status, parentKey, attachmentKey, err := s.AutoImporter.PlanAndApply(ctx, row.ID)
	if err == nil && !deliveryConfirmed(status, parentKey, attachmentKey) {
		err = errors.New("zotio did not confirm delivery of the PDF")
	}
	detail["parent_key"] = parentKey
	detail["attachment_key"] = attachmentKey
	if err != nil {
		if ctx.Err() != nil {
			return importAttempted
		}
		var metadataErr *zotio.CitationMetadataUnavailableError
		var storeErr *citationStoreError
		if errors.As(err, &metadataErr) || errors.As(err, &storeErr) {
			reason := "citation_metadata_unavailable"
			sourceRetry := time.Time{}
			if metadataErr != nil {
				detail["status"] = "queued"
				sourceRetry = metadataErr.RetryAt
			} else {
				reason = "citation_store_unavailable"
				detail["status"] = "error"
				detail["error_class"] = reason
			}
			detail["reason"] = reason
			detail["error_message"] = zotio.SanitizeErrorHint(err.Error())
			detail["error_hint"] = detail["error_message"]
			detail["retry_at"] = store.FormatTime(citationRetryAt(events, reason, s.Now(), sourceRetry))
			_ = s.Jobs.RecordEvent(eventCtx, row.ID, "zotio.auto_import", detail)
			// Preparation still spends this pass's work slot, not an import attempt.
			return importAttempted
		}
		class, hint, httpStatus := autoImportErrorInfo(err)
		if needsDesktop {
			// Presence may be stale: Zotero can quit after the last probe.
			// Ask again, and when it is closed the failure is the closure,
			// so the job waits instead of spending an attempt.
			s.desktop.forget()
			presence, probeErr := s.probeDesktop(ctx)
			if presence == desktopUnknown && probeErr != nil &&
				!errors.Is(probeErr, zotio.ErrDesktopPresenceUnsupported) && connectorClosedFailure(err, class) {
				// zotio could not say whether Zotero runs, but the save
				// found the connector closed, which is what a closed Zotero
				// does. Hold the job as closed; the watcher's waiter then
				// learns when Zotero accepts saves, and a failing waiter
				// backs off and forgets this, so nothing is stranded.
				s.desktop.set(zotio.DesktopStatus{})
				presence = desktopClosed
			}
			if presence == desktopClosed {
				s.recordImportWaiting(ctx, row)
				return importWaiting
			}
		}
		detail["status"] = "error"
		detail["error_type"] = safeType(err)
		detail["error_class"] = class
		if hint != "" {
			detail["error_hint"] = hint
		}
		if httpStatus != 0 {
			detail["error_http_status"] = httpStatus
		}
		message := zotio.SanitizeErrorHint(err.Error())
		if message != "" {
			detail["error_message"] = message
			if hint == "" {
				detail["error_hint"] = message
			}
		}
		// The recorded message is bounded, and the bound is a privacy
		// contract. The log is the operator's own, and it keeps the whole
		// chain: a bounded copy cut zotio's cause off as "Error: 1
		// fanout..." on every attempt.
		log.Printf("papio: auto-import for job %s failed [%s]: %v", row.ID, class, err)
		_ = s.Jobs.RecordEvent(eventCtx, row.ID, "zotio.auto_import", detail)
		return importAttempted
	}
	detail["status"] = status
	if status == "duplicate" {
		detail["reason"] = "already_in_library"
	}
	_ = s.Jobs.RecordEvent(eventCtx, row.ID, "zotio.auto_import", detail)
	return importAttempted
}

// runReadyHook fires the user's on_ready hook exactly once per ready
// transition, detached from the caller: hook latency or failure never blocks
// or fails acquisition. Import retries never re-fire it. Raw hook stderr is
// deliberately NEVER persisted: the hook inherits the daemon environment, so
// its output can carry credentials, and durable events must stay
// secret-free. The durable audit trail is status, exit code, duration, and
// whether the ready transition or an operator triggered the run.
func (s *Service) runReadyHook(ctx context.Context, row *job.Row, sha string) {
	disposition, err := s.Jobs.Disposition(ctx, row.ID)
	if err != nil || disposition.Disposition == job.DispositionArchived {
		return
	}
	if err := s.queueManagedFiling(ctx, row.ID); err != nil {
		log.Printf("papio: queueing managed filing for job %s: %v", row.ID, err)
	}
	if s.ReadyHook == nil || strings.TrimSpace(s.ReadyHook.Command) == "" {
		return
	}
	// The ready transition already committed; this marker records that one
	// automatic attempt was queued. It is NOT proof of a launch: recovery treats
	// a marker with no hook.on_ready outcome and no live in-process run as
	// undispatched (see readyHookDispatched), so a crash between the marker and
	// the launch re-dispatches. Admission is claimed BEFORE the marker so a
	// refused admission (shutdown, or a run already in flight) writes nothing.
	// If the marker fails to commit, release the admission and return without
	// launching, leaving the job undispatched for the next recovery.
	if !s.beginReadyHook(row.ID) {
		return
	}
	if err := s.Jobs.RecordEvent(context.WithoutCancel(ctx), row.ID, "hook.on_ready_dispatched", map[string]any{"trigger": "ready"}); err != nil {
		log.Printf("papio: recording on_ready dispatch for job %s: %v", row.ID, err)
		s.endReadyHook(row.ID)
		return
	}
	execCtx := s.readyHookContext()
	go func() {
		defer s.endReadyHook(row.ID)
		_, _ = s.executeReadyHook(execCtx, row, sha, "ready")
	}()
}

// readyHookDispatched reports whether the automatic on_ready attempt for this
// job is accounted for: a non-manual hook.on_ready outcome exists, or a
// dispatch marker exists and this process still runs the hook. A marker with
// neither is the crash window between the marker commit and the hook's
// outcome, so it reads as NOT dispatched and recovery re-dispatches it: the
// hook runs at least once. An unreadable event stream is an error: it proves
// neither a dispatch nor its absence.
func (s *Service) readyHookDispatched(ctx context.Context, jobID string) (bool, error) {
	if s.ReadyHook == nil || strings.TrimSpace(s.ReadyHook.Command) == "" {
		return true, nil
	}
	events, err := s.Jobs.Events(ctx, jobID)
	if err != nil {
		return false, fmt.Errorf("reading on_ready dispatch events for job %s: %w", jobID, err)
	}
	marked := false
	// A hook process can outlive the daemon: an unresolved filing reservation
	// (reserved, never released) fences replay so a second copy cannot run
	// beside it. Startup releases dead owners' reservations before recovery.
	reservations := map[string]struct{}{}
	for _, event := range events {
		kind, _ := event["kind"].(string)
		if kind == "hook.filing_reserved" || kind == "hook.filing_released" {
			detail, _ := event["detail"].(map[string]any)
			id, _ := detail["reservation_id"].(string)
			if kind == "hook.filing_reserved" {
				reservations[id] = struct{}{}
			} else {
				delete(reservations, id)
			}
			continue
		}
		if kind != "hook.on_ready" && kind != "hook.on_ready_dispatched" {
			continue
		}
		detail, _ := event["detail"].(map[string]any)
		if trigger, _ := detail["trigger"].(string); trigger == "manual" {
			continue
		}
		if kind == "hook.on_ready" {
			return true, nil
		}
		marked = true
	}
	if !marked {
		return false, nil
	}
	if len(reservations) > 0 {
		return true, nil
	}
	s.hookMu.Lock()
	defer s.hookMu.Unlock()
	_, running := s.hookInFlight[jobID]
	return running, nil
}

// recoverMissingReadyHook dispatches one settled job whose automatic on_ready
// attempt is not accounted for: no hook.on_ready outcome and no live
// in-process run (a bare dispatch marker left by a crash counts as neither).
// The hook therefore runs at least once per ready transition; a hook that ran
// but lost its outcome event runs again.
func (s *Service) recoverMissingReadyHook(ctx context.Context, row *job.Row) error {
	if s.ReadyHook == nil || strings.TrimSpace(s.ReadyHook.Command) == "" {
		return nil
	}
	if strings.TrimSpace(row.ArtifactSHA256) == "" || s.Artifacts.Verify(row.ArtifactSHA256) != nil {
		return nil
	}
	dispatched, err := s.readyHookDispatched(ctx, row.ID)
	if err != nil || dispatched {
		return err
	}
	s.runReadyHook(ctx, row, row.ArtifactSHA256)
	return nil
}

// recoverMissingReadyHookForSettled replays the detached hook launch for
// settled jobs whose ready transition crashed before dispatching it. It runs
// at startup after prepared-publication recovery, where no hook can be
// in flight yet, so launched jobs are bounded by the query rather than by an
// extra in-memory guard.
func (s *Service) recoverMissingReadyHookForSettled(ctx context.Context) error {
	if s.ReadyHook == nil || strings.TrimSpace(s.ReadyHook.Command) == "" {
		return nil
	}
	// Jobs that settled before a hook was ever configured were never owed a
	// dispatch: recovery reads only jobs whose latest ready transition is newer
	// than the instant this store first saw a non-empty on_ready command. The
	// insert is one statement, so two daemons cannot write two epochs.
	if _, err := s.Jobs.S.DB().ExecContext(ctx, `
		INSERT INTO events (job_id, at, kind, detail_json)
		SELECT NULL, ?, 'hook.on_ready_epoch', '{}'
		WHERE NOT EXISTS (SELECT 1 FROM events WHERE kind = 'hook.on_ready_epoch')`,
		store.Now()); err != nil {
		return err
	}
	rows, err := s.Jobs.S.DB().QueryContext(ctx, `
		SELECT j.id
		FROM jobs j
		WHERE j.state IN ('ready', 'imported')
		  AND j.acquisition_disposition = 'active'
		  AND COALESCE((SELECT t.at FROM events t
			WHERE t.job_id = j.id AND t.kind = 'job.transition'
			  AND CASE WHEN json_valid(t.detail_json) THEN json_extract(t.detail_json, '$.to') END = 'ready'
			ORDER BY t.seq DESC LIMIT 1), '') >
			(SELECT MIN(x.at) FROM events x WHERE x.kind = 'hook.on_ready_epoch')
		  AND NOT EXISTS (
			SELECT 1 FROM events e
			WHERE e.job_id = j.id
			  AND e.kind = 'hook.on_ready'
			  AND COALESCE(CASE WHEN json_valid(e.detail_json) THEN json_extract(e.detail_json, '$.trigger') END, '') <> 'manual'
		)
		LIMIT 101`)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i, id := range ids {
		if i >= 100 {
			log.Printf("papio: %d settled jobs still lack an on_ready dispatch; rerun startup recovery after the first batch files", len(ids)-100)
			break
		}
		row, err := s.Jobs.Get(ctx, id)
		if err != nil {
			log.Printf("papio: on_ready recovery skipped job %s: %v", id, err)
			continue
		}
		if err := s.recoverMissingReadyHook(ctx, row); err != nil {
			// One job's unreadable history must not stop the scan or fail
			// startup: log it and let every other job file.
			log.Printf("papio: on_ready recovery skipped job %s: %v", id, err)
		}
	}
	return nil
}

// RefilePreview is what `papio jobs refile` would run for one job: the command
// is the daemon's configured on_ready hook, run through the system shell.
type RefilePreview struct {
	JobID   string `json:"job_id"`
	State   string `json:"state"`
	Command string `json:"command"`
}

// refilePreflight returns the job RefileJob would run the hook for, or the
// refusal it would give, before anything executes.
func (s *Service) refilePreflight(ctx context.Context, jobID string) (*job.Row, error) {
	row, err := s.Jobs.Get(ctx, jobID)
	if err != nil {
		return nil, err
	}
	disposition, err := s.Jobs.Disposition(ctx, jobID)
	if err != nil {
		return nil, err
	}
	if disposition.Disposition == job.DispositionArchived {
		return nil, fmt.Errorf("job %s is archived; run `papio jobs restore %s` first: %w", jobID, jobID, job.ErrConflict)
	}
	if row.State != job.StateReady && row.State != job.StateImported {
		return nil, fmt.Errorf("job %s is %s; refile needs ready or imported: %w", jobID, row.State, job.ErrConflict)
	}
	if s.ReadyHook == nil || strings.TrimSpace(s.ReadyHook.Command) == "" {
		return nil, ErrReadyHookNotConfigured
	}
	return row, nil
}

// refuseFiledPaper returns a conflict when the newest on_ready run for jobID
// succeeded: there is nothing left to refile.
func (s *Service) refuseFiledPaper(ctx context.Context, jobID string) error {
	var latestStatus string
	err := s.Jobs.S.DB().QueryRowContext(ctx, `
		SELECT COALESCE(json_extract(detail_json, '$.status'), '')
		FROM events
		WHERE job_id = ? AND kind = 'hook.on_ready'
		ORDER BY seq DESC
		LIMIT 1`, jobID).Scan(&latestStatus)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if latestStatus == "ok" {
		return fmt.Errorf("paper is already filed; run `papio jobs unfiled` to list jobs that need filing: %w", job.ErrConflict)
	}
	return nil
}

// PreviewRefile reports the command RefileJob would run, applying the same
// refusals up to the point of execution. It runs nothing and records nothing.
func (s *Service) PreviewRefile(ctx context.Context, jobID string) (RefilePreview, error) {
	row, err := s.refilePreflight(ctx, jobID)
	if err != nil {
		return RefilePreview{}, err
	}
	if err := s.refuseFiledPaper(ctx, row.ID); err != nil {
		return RefilePreview{}, err
	}
	return RefilePreview{JobID: row.ID, State: row.State, Command: s.ReadyHook.Command}, nil
}

// RefileJob synchronously reruns the configured on_ready hook for a settled
// acquisition. It changes no job state and records the manual attempt.
func (s *Service) RefileJob(ctx context.Context, jobID string) (RefileResult, error) {
	row, err := s.refilePreflight(ctx, jobID)
	if err != nil {
		return RefileResult{}, err
	}
	if !s.beginReadyHook(row.ID) {
		if s.hookAdmissionClosed() {
			return RefileResult{}, fmt.Errorf("daemon is shutting down; filing hook not started for %s: %w", row.ID, job.ErrConflict)
		}
		return RefileResult{}, fmt.Errorf("a filing hook is already running for %s; wait for it to finish: %w", row.ID, job.ErrConflict)
	}
	defer s.endReadyHook(row.ID)
	if err := s.refuseFiledPaper(ctx, row.ID); err != nil {
		return RefileResult{}, err
	}
	execCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.readyHookContext(), cancel)
	defer func() {
		stop()
		cancel()
	}()
	return s.executeReadyHook(execCtx, row, row.ArtifactSHA256, "manual")
}

// hookProcessToken is this process's hook reservation owner identity. It is
// process-wide (not per Service) so two Services in one process, and a
// recovery pass in the process that reserved, always recognise their own
// reservations as live. Two daemons, or a daemon and a `papio mcp` from before
// mcp.call_v1, run in their own processes and so attest different tokens.
var hookProcessToken = sync.OnceValue(func() string { return job.NewID("hookowner") })

// beginReadyHook admits one filing run for jobID. The closing check, the
// in-flight insert, and the hookWG registration are one atomic step under
// hookMu, so a DrainHooks that starts after admission returns always observes
// the admitted run: admitting first and registering after the unlock let a
// drain observe a zero counter while the admitted hook still runs.
func (s *Service) beginReadyHook(jobID string) bool {
	s.hookMu.Lock()
	defer s.hookMu.Unlock()
	if s.hooksClosing {
		return false
	}
	if s.hookInFlight == nil {
		s.hookInFlight = make(map[string]struct{})
	}
	if _, running := s.hookInFlight[jobID]; running {
		return false
	}
	s.hookInFlight[jobID] = struct{}{}
	s.hookWG.Add(1)
	return true
}

// endReadyHook releases one admission from beginReadyHook, pairing its hookWG
// registration under the same lock.
func (s *Service) endReadyHook(jobID string) {
	s.hookMu.Lock()
	defer s.hookMu.Unlock()
	delete(s.hookInFlight, jobID)
	s.hookWG.Done()
}

// readyHookContext returns the context every hook run shares, so CancelHooks
// stops all of them at once. New builds the pair; the lazy branch covers a
// Service built as a struct literal. CancelHooks builds it too, under the same
// lock, so an already-cancelled service can never hand out a live context
// here (see its comment).
func (s *Service) readyHookContext() context.Context {
	s.hookMu.Lock()
	defer s.hookMu.Unlock()
	if s.hookCtx == nil {
		s.hookCtx, s.hookCancel = context.WithCancel(context.Background())
	}
	return s.hookCtx
}

// hookAdmissionClosed reports whether CloseHookAdmission (or CancelHooks) has
// refused all future filing runs.
func (s *Service) hookAdmissionClosed() bool {
	s.hookMu.Lock()
	defer s.hookMu.Unlock()
	return s.hooksClosing
}

// CloseHookAdmission refuses every future filing run without stopping the
// ones already admitted. Shutdown calls it before the first DrainHooks so a
// hook admitted after a zero-count drain cannot outlive the store close;
// CancelHooks keeps setting the same flag for callers that cancel without a
// prior close. Closing twice is safe.
func (s *Service) CloseHookAdmission() {
	s.hookMu.Lock()
	defer s.hookMu.Unlock()
	s.hooksClosing = true
}

// CancelHooks stops active hook commands and prevents new hook runs. Their
// outcome records remain active through context.WithoutCancel in the executor.
// The cancellation and the shared context's existence are one step under
// hookMu: New pre-initializes the pair, but a Service built as a struct
// literal initializes it lazily in readyHookContext, and a nil hookCancel
// used to read as "no active work to stop". A run admitted by beginReadyHook
// before this call then created its own fresh, uncancelled context afterwards
// and kept executing through shutdown. Creating the pair here instead means
// the admitted run's readyHookContext either observes this cancelled context
// or is the one that creates it and is cancelled below — never neither.
func (s *Service) CancelHooks() {
	s.hookMu.Lock()
	s.hooksClosing = true
	if s.hookCancel == nil {
		s.hookCtx, s.hookCancel = context.WithCancel(context.Background())
	}
	cancel := s.hookCancel
	s.hookMu.Unlock()
	cancel()
}

func (s *Service) executeReadyHook(ctx context.Context, row *job.Row, sha, trigger string) (RefileResult, error) {
	eventCtx := context.WithoutCancel(ctx)
	out := RefileResult{JobID: row.ID, ExitCode: -1}
	// Reserve against Archive in one SQLite statement before any external
	// execution. The reservation attests its owner (this process's pid and
	// token) so startup recovery can tell a live owner's reservation from a
	// dead one's: a kill before the deferred release leaves an orphan that
	// recovery closes, while a concurrent live holder keeps its fence.
	// Until either release lands the Archive fence stays closed, fail-closed.
	reservation := job.NewID("hook")
	reserved, err := s.Jobs.S.DB().ExecContext(eventCtx, `
		INSERT INTO events(job_id, at, kind, detail_json)
		SELECT id, ?, 'hook.filing_reserved', json_object('reservation_id', ?, 'owner_pid', ?, 'owner_token', ?)
		FROM jobs WHERE id = ? AND acquisition_disposition = 'active'`,
		store.Now(), reservation, os.Getpid(), hookProcessToken(), row.ID)
	if err != nil {
		return out, err
	}
	count, err := reserved.RowsAffected()
	if err != nil {
		return out, err
	}
	if count != 1 {
		return out, job.ErrConflict
	}
	defer func() {
		if err := s.Jobs.RecordEvent(eventCtx, row.ID, "hook.filing_released", map[string]any{"reservation_id": reservation}); err != nil {
			log.Printf("papio: releasing hook filing reservation for %s: %v", row.ID, err)
		}
	}()
	detail := map[string]any{"trigger": trigger}
	pdfPath, err := s.Artifacts.ArtifactPath(sha)
	if err == nil && !filepath.IsAbs(pdfPath) {
		// The env contract promises an absolute path; a relative data_dir
		// must not leak a cwd-dependent PAPIO_PDF to the hook.
		pdfPath, err = filepath.Abs(pdfPath)
	}
	if err != nil {
		out.Status = "failed"
		detail["status"] = out.Status
		detail["exit_code"] = out.ExitCode
		detail["duration_ms"] = out.DurationMS
		detail["reason"] = "artifact_path"
		if recordErr := s.Jobs.RecordEvent(eventCtx, row.ID, "hook.on_ready", detail); recordErr != nil {
			return RefileResult{}, recordErr
		}
		return out, nil
	}
	env := map[string]string{
		"PAPIO_JOB_ID":     row.ID,
		"PAPIO_REQUEST_ID": row.WorkRequestID,
		"PAPIO_DOI":        row.Work.DOI,
		"PAPIO_ARXIV":      row.Work.ArXiv,
		"PAPIO_PMID":       row.Work.PMID,
		"PAPIO_PMCID":      row.Work.PMCID,
		"PAPIO_TITLE":      row.Work.Title,
		"PAPIO_SHA256":     sha,
		"PAPIO_PDF":        pdfPath,
		"PAPIO_STATE":      "ready",
	}
	result := s.ReadyHook.Run(ctx, env)
	out.ExitCode = result.ExitCode
	out.DurationMS = result.Duration.Milliseconds()
	switch {
	case result.Err == nil && result.ExitCode == 0:
		// A zero exit with nil Err is a success, including the supported
		// background handoff: runShell maps exec.ErrWaitDelay after a zero
		// exit to success because the leader already exited 0.
		out.Status = "ok"
	case errors.Is(result.Err, context.DeadlineExceeded):
		out.Status = "timeout"
	case errors.Is(result.Err, context.Canceled):
		out.Status = "cancelled"
	default:
		out.Status = "failed"
	}
	detail["status"] = out.Status
	detail["exit_code"] = out.ExitCode
	detail["duration_ms"] = out.DurationMS
	if err := s.Jobs.RecordEvent(eventCtx, row.ID, "hook.on_ready", detail); err != nil {
		return RefileResult{}, err
	}
	return out, nil
}

// UnfiledJobs returns ready and imported jobs whose newest on_ready outcome is
// absent or unsuccessful. A dispatched marker without an outcome keeps the job
// listed as missing with zero attempts: the marker proves an attempt was
// queued, never that the hook launched or what it did, so this read model
// reports unknown launch status rather than a proven failure. The window query
// derives the newest event and attempt count in SQLite, so the read stays
// bounded by limit plus its truncation probe.
func (s *Service) UnfiledJobs(ctx context.Context, filter UnfiledFilter, limit int) ([]UnfiledJob, bool, error) {
	if s.ReadyHook == nil || strings.TrimSpace(s.ReadyHook.Command) == "" {
		return nil, false, ErrReadyHookNotConfigured
	}
	if filter == "" {
		filter = UnfiledAll
	}
	switch filter {
	case UnfiledFailed, UnfiledMissing, UnfiledAll:
	default:
		return nil, false, fmt.Errorf("filter must be failed, missing, or all")
	}
	effective := job.EffectiveListLimit(limit)
	rows, err := s.Jobs.S.DB().QueryContext(ctx, `
		WITH hook_events AS (
			SELECT job_id, at, detail_json,
			       ROW_NUMBER() OVER (PARTITION BY job_id ORDER BY seq DESC) AS newest,
			       COUNT(*) OVER (PARTITION BY job_id) AS attempts
			FROM events
			WHERE kind = 'hook.on_ready'
		)
		SELECT j.id, j.state, COALESCE(w.title, ''), COALESCE(doi.value, ''),
		       CASE WHEN h.job_id IS NULL THEN 'missing' ELSE 'failed' END,
		       COALESCE(json_extract(h.detail_json, '$.status'), ''),
		       COALESCE(CAST(json_extract(h.detail_json, '$.exit_code') AS INTEGER), 0),
		       COALESCE(h.at, ''), COALESCE(h.attempts, 0)
		FROM jobs j
		JOIN work_requests w ON w.id = j.work_request_id
		LEFT JOIN identifiers doi
		  ON doi.work_request_id = j.work_request_id AND doi.kind = 'doi'
		LEFT JOIN hook_events h ON h.job_id = j.id AND h.newest = 1
		WHERE j.state IN ('ready', 'imported')
		  AND j.acquisition_disposition = 'active'
		  AND (h.job_id IS NULL OR COALESCE(json_extract(h.detail_json, '$.status'), '') <> 'ok')
		  AND (? = 'all'
		       OR (? = 'missing' AND h.job_id IS NULL)
		       OR (? = 'failed' AND h.job_id IS NOT NULL))
		ORDER BY j.created_at DESC, j.id DESC
		LIMIT ?`, filter, filter, filter, effective+1)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]UnfiledJob, 0, effective)
	for rows.Next() {
		var item UnfiledJob
		if err := rows.Scan(&item.JobID, &item.State, &item.Title, &item.DOI,
			&item.Filing, &item.LastStatus, &item.LastExitCode, &item.LastAttemptAt,
			&item.Attempts); err != nil {
			return nil, false, err
		}
		if item.LastAttemptAt != "" {
			at, err := time.Parse(time.RFC3339Nano, item.LastAttemptAt)
			if err != nil {
				return nil, false, fmt.Errorf("parsing filing attempt time for job %s: %w", item.JobID, err)
			}
			item.LastAttemptAt = at.UTC().Format(time.RFC3339)
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	truncated := len(out) > effective
	if truncated {
		out = out[:effective]
	}
	return out, truncated, nil
}

// DrainHooks waits up to timeout for launched on_ready hooks to finish and
// record their events. Registration happens inside beginReadyHook under hookMu,
// so any return from beginReadyHook is already visible to this wait: an
// admitted hook can never hide in the gap between admission and registration.
// Shutdown calls it before the store closes so a hook outcome insert does not
// race the SQLite connection teardown; hooks that outlive the timeout are
// abandoned (their own deadline still bounds them).
func (s *Service) DrainHooks(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		s.hookWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// InstitutionalOpenURLHandoffDetail describes the ordinary resolver handoff.
// The browser bridge uses this same durable detail when a one-time OA offer
// fails, so a re-park cannot alternate back to the OA candidate.
const InstitutionalOpenURLHandoffDetail = "institutional OpenURL handoff: sign in to your institution first, then run 'papio actions open' — a fresh link is generated on each open; if the provider reports a stale or expired session, re-run 'papio actions open'"

// InstitutionalBookOpenURLHandoffDetail explains the deliberately human-
// assisted ISBN route. Before this action is opened, the job policy is
// durably narrowed to assisted; the detail itself remains the existing
// HumanAction wire payload and is not used as an access-mode signal.
const InstitutionalBookOpenURLHandoffDetail = "institutional OpenURL handoff: sign in to your institution first, then run 'papio actions open' — this ISBN route can locate a catalogue or ebook record, but papio cannot automatically fetch or validate a book PDF; if you obtain a file, papio can adopt it; if the provider reports a stale or expired session, re-run 'papio actions open'"

// OABrowserHandoffDetail identifies a handoff that must open the public OA
// candidate itself rather than constructing an institutional OpenURL. The
// second line is consumed only by the local browser bridge; protocol frames
// continue to use their frozen openurl field.
const OABrowserHandoffDetail = "open-access fetch via browser"

func OABrowserHandoffActionDetail(url string) string {
	return OABrowserHandoffDetail + "\n" + url
}

// OABrowserHandoffURL returns the live OA offer URL stored in an OA browser
// handoff detail. The strict two-line shape avoids accepting an arbitrary
// human-action message as a browser URL.
func OABrowserHandoffURL(detail string) (string, bool) {
	const prefix = OABrowserHandoffDetail + "\n"
	url, ok := strings.CutPrefix(detail, prefix)
	if !ok || url == "" || strings.ContainsAny(url, "\r\n") || !strings.HasPrefix(url, "https://") {
		return "", false
	}
	return url, true
}

func isOABrowserBlocked(candidate resolver.Candidate, err error) bool {
	if candidate.AccessBasis != resolver.AccessOpen || !strings.HasPrefix(candidate.URL, "https://") {
		return false
	}
	var fe *fetch.Error
	if !errors.As(err, &fe) {
		return false
	}
	if fe.HTTPStatus == http.StatusForbidden {
		return true
	}
	// Fetch keeps the classification message redacted. Challenge/captcha
	// payloads are meaningful here: the ordinary browser can clear a public
	// anti-bot gate without presenting an institutional credential. fetch
	// names a response whose WAF header marks a challenge this way (an AWS
	// WAF challenge is a 202 with an empty body, not a 403).
	msg := strings.ToLower(fe.Msg)
	return strings.Contains(msg, "challenge") || strings.Contains(msg, "anti-bot") || strings.Contains(msg, "captcha")
}

func fetchFailure(err error) (class string, status int, delay time.Duration) {
	var fe *fetch.Error
	if errors.As(err, &fe) {
		return fe.Class, fe.HTTPStatus, fe.RetryAfter
	}
	return fetch.ClassRetryable, 0, 0
}

// fetchAttemptDetail renders the attempts.detail value for a failed daemon
// fetch: the fetch failure kind, the candidate host, and the responding host
// when one answered (`*fetch.Error(<kind>) host=<h> [final=<h>]`), so a
// challenge reads differently from a plain 403 in the store (I11-obs) and a
// redirector's 403 is attributed to the host that answered (ADR-0031). It
// keeps the historical "*fetch.Error" prefix, so rows from before the kind
// existed still read as the same error family. Non-fetch errors keep the
// safeType contract: type name only, never upstream text. Hostnames only:
// bearer query values never reach it (see fetch.Error.PersistedDetail).
func fetchAttemptDetail(err error, rawURL string) string {
	var fe *fetch.Error
	if errors.As(err, &fe) {
		return fe.PersistedDetail(rawURL)
	}
	return safeType(err)
}

func safeType(err error) string {
	if err == nil {
		return ""
	}
	// A typed local-budget refusal carries WHY in a closed vocabulary papio
	// defines, and the type alone cannot express it: a job parked because it
	// took its share of the day and a job parked because the whole day is
	// spent are both *budget.ErrExceeded, and an operator reading the attempt
	// row has no way to tell a fair-share wait from an exhausted allowance.
	// Kind and Window are enums with fixed strings, so recording them cannot
	// leak upstream text.
	var exceeded *budget.ErrExceeded
	if errors.As(err, &exceeded) {
		return fmt.Sprintf("%T(%s/%s)", exceeded, exceeded.Kind, exceeded.Window)
	}
	// The same problem, one budget layer up, and it is the more expensive one
	// to lack: 87,471 of 241,093 attempt rows on the operator's own store are
	// `*budget.ErrDeferred` with nothing to say whether papio's own token
	// bucket declined to make the request or the provider gated us. Those are
	// opposite diagnoses — one is a local pacing choice the operator can
	// change, the other is the provider's answer — and telling them apart
	// required knowing out of band that OpenAIRE has never once returned 429.
	var deferred *budget.ErrDeferred
	if errors.As(err, &deferred) {
		if deferred.Advisory {
			return fmt.Sprintf("%T(self_paced)", deferred)
		}
		return fmt.Sprintf("%T(source_gate)", deferred)
	}
	// Persist only the type/category, never arbitrary upstream text that may
	// contain a bearer URL, query, body, token, or credential.
	return fmt.Sprintf("%T", err)
}

func autoImportErrorInfo(err error) (class, hint string, httpStatus int) {
	class = "unknown"
	var classified classifiedAutoImportError
	if errors.As(err, &classified) {
		if value := strings.TrimSpace(classified.ErrorClass()); value != "" {
			class = value
		}
		hint = strings.TrimSpace(classified.ErrorHint())
		httpStatus = classified.ErrorHTTPStatus()
	}
	return class, hint, httpStatus
}

func conflicts(base, observed work.Work) bool {
	for _, pair := range [][2]string{
		{base.DOI, observed.DOI}, {base.PMID, observed.PMID}, {base.PMCID, observed.PMCID}, {base.ArXiv, observed.ArXiv},
		{base.ISBN, observed.ISBN}, {base.OpenAlex, observed.OpenAlex},
	} {
		if pair[0] != "" && pair[1] != "" && !strings.EqualFold(pair[0], pair[1]) {
			return true
		}
	}
	return false
}

func sameWork(a, b work.Work) bool {
	if a.DOI != b.DOI || a.PMID != b.PMID || a.PMCID != b.PMCID || a.ArXiv != b.ArXiv || a.ISBN != b.ISBN ||
		a.OpenAlex != b.OpenAlex || a.Title != b.Title || a.Year != b.Year || len(a.Authors) != len(b.Authors) {
		return false
	}
	for i := range a.Authors {
		if a.Authors[i] != b.Authors[i] {
			return false
		}
	}
	return true
}

func fillMissing(base, observed work.Work) work.Work {
	if conflicts(base, observed) {
		return base
	}
	for _, pair := range []struct {
		dst   *string
		value string
	}{
		{&base.DOI, observed.DOI}, {&base.PMID, observed.PMID}, {&base.PMCID, observed.PMCID}, {&base.ArXiv, observed.ArXiv},
		{&base.ISBN, observed.ISBN}, {&base.OpenAlex, observed.OpenAlex}, {&base.Title, observed.Title},
	} {
		if *pair.dst == "" {
			*pair.dst = pair.value
		}
	}
	if len(base.Authors) == 0 && len(observed.Authors) > 0 {
		base.Authors = append([]string(nil), observed.Authors...)
	}
	if base.Year == 0 {
		base.Year = observed.Year
	}
	return base
}
