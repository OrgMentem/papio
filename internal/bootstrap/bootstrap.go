// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Package bootstrap wires the production acquisition core. Domain packages keep
// injected interfaces; only this package chooses concrete network, storage,
// resolver, validation, and scheduler implementations.
package bootstrap

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"papio/internal/acquisitionagent"
	"papio/internal/adaptercontrol"
	"papio/internal/agentcredential"
	"papio/internal/app"
	"papio/internal/artifact"
	"papio/internal/batch"
	"papio/internal/browser"
	"papio/internal/budget"
	"papio/internal/bundle"
	"papio/internal/captures"
	"papio/internal/config"
	"papio/internal/credential"
	"papio/internal/daemon"
	"papio/internal/delivery"
	"papio/internal/discovery"
	"papio/internal/doctor"
	"papio/internal/doiregistry"
	"papio/internal/drive"
	"papio/internal/enrich"
	"papio/internal/fetch"
	"papio/internal/hook"
	"papio/internal/job"
	"papio/internal/landingmeta"
	"papio/internal/notify"
	"papio/internal/ownership"
	"papio/internal/ownershipsnapshot"
	"papio/internal/pdf"
	"papio/internal/preview"
	"papio/internal/publicationwatch"
	"papio/internal/pulse"
	"papio/internal/recovery"
	"papio/internal/resolver"
	"papio/internal/resolvers/arxiv"
	coreresolver "papio/internal/resolvers/core"
	"papio/internal/resolvers/crossreftdm"
	"papio/internal/resolvers/europepmc"
	"papio/internal/resolvers/openaire"
	"papio/internal/resolvers/openalex"
	"papio/internal/resolvers/openbooks"
	"papio/internal/resolvers/semanticscholar"
	"papio/internal/resolvers/unpaywall"
	"papio/internal/retraction"
	"papio/internal/runtimecredential"
	"papio/internal/sourcegate"
	"papio/internal/store"
	"papio/internal/syspause"
	"papio/internal/triage"
	"papio/internal/update"
	"papio/internal/watch"
	"papio/internal/work"
	"papio/internal/zotio"
	"sort"
	"strings"
	"sync"
	"time"
)

// System owns the process-wide concrete services used by the daemon and RPC
// handlers. Closing it closes the single SQLite connection.
type System struct {
	// Config is what the process started with. Live adds the settings adopted
	// since; read those through RunningConfig.
	Config             config.Config
	Live               *config.Live
	configMu           sync.Mutex // serializes ApplyConfigPatch and ReloadConfig
	Credentials        *runtimecredential.Runtime
	Store              *store.Store
	Jobs               *job.Store
	Artifacts          *artifact.Store
	Captures           *captures.Store
	Budgets            *budget.Manager
	App                *app.Service
	Notify             *notify.Router
	Pulse              *pulse.Service
	Scheduler          *daemon.Scheduler
	Bundle             *bundle.Exporter
	Browser            *browser.Bridge
	Preview            *preview.Server
	PDFCapability      pdf.Capability
	WorkerBinary       string
	Discovery          discovery.Source
	Watches            *watch.Store
	WatchRunner        *watch.Runner
	PublicationWatches *publicationwatch.Service
	Zotio              *zotio.Service
	// Holdings answers ownership for users without zotio; empty when zotio owns
	// the answer or no generic source is configured.
	Holdings *ownership.Registry
	Updates  *update.Checker
	// AdapterControl holds the canonical signed adapter control (ADR-0021
	// Decision 4). It is always present: persisted suspensions apply even
	// while the update check that fetches new documents is off.
	AdapterControl *adaptercontrol.Service
	Retractions    *retraction.Sentinel
	Triage         *triage.Service
	// Drive is the paced drive; it runs as a maintenance runner and serves
	// drive.status / drive.pause / drive.resume.
	Drive *drive.Pacer
	// ZoteroChanges runs on-change backfill watches; nil without zotio.
	ZoteroChanges *watch.ChangeListener
	// Pause is the daemon-wide acquisition pause; it serves system.status /
	// system.pause / system.resume.
	Pause *syspause.Gate
}

const autoImportRetryBackoff = 2 * time.Second

// autoImportMinInterval spaces successive imports so papio does not drive a
// human-facing desktop application at machine speed.
//
// Measured 2026-08-22 on the operator's machine: an import-backfill run of ~78
// consecutive applies through `zotio import apply --via connector` left Zotero
// holding 44+ stacked windows titled "Progress" — one leaked per invocation —
// and blocked its main thread. It sat at 0.1% CPU and could answer neither an
// accessibility query nor a screen capture, which is what distinguishes a
// blocked app from a busy one. Roughly half the windows had been reclaimed by
// the end of the run, so Zotero does shed them; papio was simply issuing work
// faster than it could.
//
// This value is deliberately conservative and is NOT a measured optimum. The
// applies in that run already took ~3.5s each and that spacing was still too
// fast, so the floor has to sit well above it; the dismissal rate itself was
// never measured. The window lifecycle belongs to zotio/Zotero and is reported
// upstream — until it is bounded there, papio's own guard is to stay slower
// than the app can shed surfaces. Lower this only with a measurement of that
// rate, not by timing a run that happens not to wedge.
const autoImportMinInterval = 10 * time.Second

// serialAutoImporter prevents concurrent mutations through a single zotio
// mirror, and paces successive imports. The exports ledger makes the one retry
// safe to replay.
type serialAutoImporter struct {
	importer app.AutoImporter
	// slot is the one-import-at-a-time semaphore; a channel so waiting honors ctx.
	slot        chan struct{}
	deadline    time.Duration
	backoff     time.Duration
	minInterval time.Duration
	// lastApplyAt guards the interval; it is read and written only while holding slot.
	lastApplyAt time.Time
}

func newSerialAutoImporter(importer app.AutoImporter, minInterval time.Duration) *serialAutoImporter {
	return &serialAutoImporter{importer: importer, slot: make(chan struct{}, 1), backoff: autoImportRetryBackoff, deadline: autoImportDeadline, minInterval: minInterval}
}

// applyPaced runs one import, waiting out any remaining interval first. The
// caller holds the slot, so the wait also holds the serialization slot: a queued
// sibling must not slip in and issue the very work this pause exists to space.
func (s *serialAutoImporter) applyPaced(ctx context.Context, jobID string) (status, parentKey, attachmentKey string, err error) {
	if !s.lastApplyAt.IsZero() && s.minInterval > 0 {
		if remaining := s.minInterval - time.Since(s.lastApplyAt); remaining > 0 {
			if err := waitAutoImportRetry(ctx, remaining); err != nil {
				return "failed", "", "", err
			}
		}
	}
	// Stamped on return, not on entry: the interval is a gap between one apply
	// finishing and the next starting, because the leaked surface appears while
	// the apply runs.
	defer func() { s.lastApplyAt = time.Now() }()
	return s.importer.PlanAndApply(ctx, jobID)
}

// autoImportDeadline bounds one attempt of one import, slot wait included.
// zotio gives each subprocess its own timeout and one import runs several, so
// without an overall bound a wedged Zotero desktop (a measured state, see
// autoImportMinInterval) holds an acquisition worker for minutes per call.
const autoImportDeadline = 5 * time.Minute

// acquire takes the single import slot, or reports why ctx ended first. Unlike
// a sync.Mutex it does not park a worker past its deadline.
func (s *serialAutoImporter) acquire(ctx context.Context) error {
	select {
	case s.slot <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *serialAutoImporter) release() { <-s.slot }

// attempt runs one paced import under the slot and the overall deadline. The
// deadline covers the wait for the slot. timedOut reports that the deadline,
// not the caller, ended the attempt.
func (s *serialAutoImporter) attempt(ctx context.Context, jobID string) (status, parentKey, attachmentKey string, timedOut bool, err error) {
	attemptCtx, cancel := context.WithTimeout(ctx, s.deadline)
	defer cancel()
	if err := s.acquire(attemptCtx); err != nil {
		return "failed", "", "", ctx.Err() == nil, err
	}
	defer s.release()
	status, parentKey, attachmentKey, err = s.applyPaced(attemptCtx, jobID)
	return status, parentKey, attachmentKey, err != nil && ctx.Err() == nil && attemptCtx.Err() != nil, err
}

func (s *serialAutoImporter) PlanAndApply(ctx context.Context, jobID string) (status, parentKey, attachmentKey string, err error) {
	status, parentKey, attachmentKey, timedOut, err := s.attempt(ctx, jobID)
	if err == nil {
		return status, parentKey, attachmentKey, nil
	}
	if err := ctx.Err(); err != nil {
		return status, parentKey, attachmentKey, zotio.WithErrorInfo(err)
	}
	if timedOut {
		// A second try would pay the same timeout again with the worker held.
		return "failed", parentKey, attachmentKey, zotio.WithErrorInfo(err)
	}
	if err := waitAutoImportRetry(ctx, s.backoff); err != nil {
		return "failed", "", "", zotio.WithErrorInfo(err)
	}
	status, parentKey, attachmentKey, _, err = s.attempt(ctx, jobID)
	if err != nil && ctx.Err() != nil {
		return "failed", "", "", zotio.WithErrorInfo(ctx.Err())
	}
	return status, parentKey, attachmentKey, zotio.WithErrorInfo(err)
}

// citationEnrichingImporter fills a job's missing citation identity before the
// import runs. It wraps OUTSIDE the pacing serializer on purpose: the lookup is
// a network request, and holding the one import slot across it would make the
// pacing interval pay for enrichment latency it does not own.
//
// See app.Service.EnsureCitationMetadata for why this sits on the shared
// importer seam rather than inside the retry pass.
type citationEnrichingImporter struct {
	next app.AutoImporter
	svc  *app.Service
}

func (c citationEnrichingImporter) PlanAndApply(ctx context.Context, jobID string) (status, parentKey, attachmentKey string, err error) {
	if err := c.svc.EnsureCitationMetadata(ctx, jobID); err != nil {
		return "", "", "", err
	}
	return c.next.PlanAndApply(ctx, jobID)
}

// EnsureCitationMetadata satisfies zotio's optional citationRepairer, which the
// import backfill uses to close a metadata gap BEFORE it classifies a job as an
// expected failure and skips the importer entirely.
func (c citationEnrichingImporter) EnsureCitationMetadata(ctx context.Context, jobID string) error {
	return c.svc.EnsureCitationMetadata(ctx, jobID)
}

func waitAutoImportRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// New builds one production system without starting background goroutines.
// New constructs the production system with the development version marker.
// Daemon startup passes its build version through NewWithVersion.
func New(ctx context.Context, cfg config.Config) (*System, error) {
	return NewWithVersion(ctx, cfg, "0.1.0-dev")
}

func NewWithVersion(ctx context.Context, cfg config.Config, version string) (*System, error) {
	environment, err := runtimecredential.TakeEnvironment(cfg)
	if err != nil {
		return nil, err
	}
	return NewWithEnvironment(ctx, cfg, version, environment)
}

// NewWithEnvironment reuses an explicitly owned environment snapshot when a
// caller constructs another system for the same profile and credential bindings.
func NewWithEnvironment(ctx context.Context, cfg config.Config, version string, environment *runtimecredential.EnvironmentSnapshot) (*System, error) {
	credentials := runtimecredential.Resolve(ctx, cfg, credential.NewStore(), agentcredential.NewStore().Load, environment.Lookup(cfg))
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, status := range credentials.Statuses() {
		if status.State == "missing" || status.State == "unavailable" || status.State == "invalid" {
			_, _ = fmt.Fprintf(os.Stderr, "papio: credential for %s is %s; check papio config credentials status and restart after fixing setup\n", status.Target, status.State)
		}
	}
	db, err := store.Open(ctx, cfg.DataDir)
	if err != nil {
		return nil, err
	}
	failed := true
	defer func() {
		if failed {
			_ = db.Close()
		}
	}()
	jobs := &job.Store{S: db}
	if err := jobs.ImportLegacyStartedEpochs(ctx); err != nil {
		return nil, fmt.Errorf("importing legacy browser effects: %w", err)
	}
	artifacts, err := artifact.New(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	captureStore := captures.New(cfg.DataDir, captures.Retention{
		MaxPerHost: cfg.Captures.MaxPerHost,
		MaxAge:     time.Duration(cfg.Captures.MaxAgeDays) * 24 * time.Hour,
	})
	budgets, err := budget.Open(ctx, db, os.Getenv("PAPIO_PROVIDER_BUDGET_DIR"),
		budget.WithCreditPolicy(budget.CreditPolicyFromSource(credentials.SourcePolicy)),
		// Without this the per-job credit share never binds: an unspent
		// allowance cannot be carried forward, so deferring a job when
		// nothing else is waiting would cost throughput and buy nothing.
		budget.WithContentionProbe(jobs.OtherWorkWaiting),
	)
	if err != nil {
		return nil, fmt.Errorf("open provider budget: %w", err)
	}
	defer func() {
		if failed {
			_ = budgets.Close()
		}
	}()

	artifactPolicy := fetch.DefaultPolicy()
	artifactPolicy.MaxBytes = cfg.Fetch.MaxBytes
	artifactPolicy.Timeout = cfg.FetchTimeout()
	artifactPolicy.AllowHTTPLoopback = cfg.Fetch.AllowHTTPLoopback
	artifactPolicy.UserAgent = "papio/0.1"
	downloader, err := fetch.New(artifactPolicy, nil, nil)
	if err != nil {
		return nil, err
	}
	metadataPolicy := artifactPolicy
	metadataPolicy.MaxBytes = 8 << 20
	metadataPolicy.MaxRedirects = 3
	metadataClient, err := fetch.NewSecureHTTPClient(metadataPolicy, nil, fetch.MetadataTransport(metadataDisableKeepAlives(cfg, credentials)))
	if err != nil {
		return nil, err
	}

	entries := resolverEntries(cfg, budgets, metadataClient, credentials)
	service := app.New(cfg, jobs, artifacts, budgets)
	service.Credentials = credentials
	pause := syspause.New(jobs)
	service.Pause = pause
	// ILLiad submissions use the same policy as metadata. Like OpenAIRE's
	// token exchange, they opt into POST on a separate client so metadata
	// and discovery remain GET-only.
	illiadClient, err := fetch.NewSecureHTTPClientWithPOST(metadataPolicy, nil, http.DefaultTransport)
	if err != nil {
		return nil, err
	}
	service.Delivery = delivery.New(db, &cfg, nil)
	service.Delivery.Credentials = credentials
	service.IlliadHTTPClient = illiadClient
	discoveryBackends, err := discoverySources(cfg, budgets, metadataClient, credentials)
	if err != nil {
		return nil, err
	}
	discoveryClient := discovery.NewMulti(discoveryBackends...)
	for _, backend := range discoveryBackends {
		if lookup, ok := backend.(app.WorkLookup); ok {
			service.Discovery = lookup
			break
		}
	}
	// Not a configurable source: the Handle System is the DOI system's own
	// existence oracle, carries no quota or credential, and is consulted only
	// at the no-candidates handoff boundary.
	service.DOIRegistry = doiregistry.New(doiregistry.Options{Client: metadataClient, ContactEmail: cfg.Email, Version: version})
	// Not a second HTTP client: landingmeta only ever reads a page the app
	// layer already decided to fetch (an OA candidate's own Landing URL), so
	// it shares metadataClient's SSRF guard, redirect cap and body bound
	service.LandingReader = landingmeta.NewReader(metadataClient, metadataPolicy.MaxBytes)
	institutionRouter, err := libKeyRouter(cfg, budgets, metadataPolicy, credentials)
	if err != nil {
		return nil, err
	}
	if institutionRouter != nil {
		service.LibKey = institutionRouter
	}
	live := config.NewLive(cfg)
	service.Live = live
	routing, err := notifyRouting(cfg.Notify, credentials)
	if err != nil {
		return nil, err
	}
	revalidate := func(ctx context.Context, row notify.Record) (bool, error) {
		dbh := db.DB()
		aggregate := row.Intent.AggregateKey
		if strings.HasPrefix(aggregate, "gate:") {
			var count int
			err := dbh.QueryRowContext(ctx, `SELECT COUNT(*) FROM human_actions WHERE status='open' AND blocked_by=?`, strings.TrimPrefix(aggregate, "gate:")).Scan(&count)
			if err != nil {
				// An unreadable aggregate is not evidence of resolution. Fail
				// toward sending a possibly stale notice rather than dropping a
				// real user turn.
				return true, nil
			}
			return count > 0, nil
		}
		if strings.HasPrefix(aggregate, "action:") {
			var status string
			err := dbh.QueryRowContext(ctx, `SELECT status FROM human_actions WHERE id=?`, strings.TrimPrefix(aggregate, "action:")).Scan(&status)
			if err != nil {
				return true, nil
			}
			return status == "open", nil
		}
		if strings.HasPrefix(aggregate, "drive:paused:") {
			// The paced drive's sign-in notice is stale once the drive has
			// resumed; a notice held through quiet hours must not arrive
			// after the person already signed in.
			paused, err := drive.Paused(ctx, jobs)
			if err != nil {
				return true, nil
			}
			return paused, nil
		}
		if reason, ok := strings.CutPrefix(aggregate, app.ZoteroNoticePrefix); ok {
			// "Open Zotero" held through quiet hours is stale once Zotero
			// accepts papers or no paper waits for this reason any more.
			current, err := service.ZoteroWaitNoticeCurrent(ctx, reason)
			if err != nil {
				return true, nil
			}
			return current, nil
		}
		if strings.HasPrefix(aggregate, "decision:") || strings.HasPrefix(aggregate, "actions:") {
			var count int
			err := dbh.QueryRowContext(ctx, `SELECT COUNT(*) FROM human_actions WHERE status='open'`).Scan(&count)
			if err != nil {
				// See above: lookup failure must not silently suppress work.
				return true, nil
			}
			return count > 0, nil
		}
		if row.Intent.BatchID != "" || strings.HasPrefix(aggregate, "cohort:") {
			key := row.Intent.BatchID
			if key == "" {
				key = strings.TrimPrefix(aggregate, "cohort:")
			}
			var closed sql.NullString
			err := dbh.QueryRowContext(ctx, `SELECT closed_at FROM acquisition_batches WHERE id=? OR cohort_id=? LIMIT 1`, key, key).Scan(&closed)
			if err != nil {
				// Missing/unreadable cohort metadata is conservatively treated as
				// still unsettled, preserving a potentially real milestone.
				return true, nil
			}
			return !closed.Valid || closed.String == "", nil
		}
		return true, nil
	}
	router := notify.NewRouter(notify.RouterOptions{
		Ledger: notify.NewStoreLedger(db), Desktop: routing.Desktop, Webhook: routing.Webhook,
		Policy: routing.Policy, Activity: db, Revalidate: revalidate,
	})
	service.Notifier = router
	service.Resolvers = entries
	var publicationRelations publicationwatch.Relations
	if credentials.SourcePolicy(config.SourceCrossrefMetadata).Enabled {
		policy := credentials.SourcePolicy(config.SourceCrossrefMetadata)
		crossrefClient := providerClient(metadataClient, budgets, config.SourceCrossrefMetadata, policy, true)
		crossrefEnricher := enrich.NewWithOptions(enrich.Options{
			Client: crossrefClient, ContactEmail: cfg.Email,
			BaseURL: cfg.Sources[config.SourceCrossrefMetadata].BaseURLForDev,
		})
		service.Enricher = crossrefEnricher
		service.MetadataEnrichers = append(service.MetadataEnrichers, app.MetadataEnricherEntry{
			Name: config.SourceCrossrefMetadata, Enricher: crossrefEnricher,
		})
		gated, err := sourcegate.New(budgets, config.SourceCrossrefMetadata, policy, 0, providerClient(metadataClient, budgets, config.SourceCrossrefMetadata, policy, false))
		if err != nil {
			return nil, err
		}
		publicationRelations = enrich.NewWithOptions(enrich.Options{
			Client: gated, ContactEmail: cfg.Email,
			BaseURL: cfg.Sources[config.SourceCrossrefMetadata].BaseURLForDev,
		})
	}
	if credentials.SourcePolicy(config.SourceOpenAlex).Enabled {
		openAlexEnricher := enrich.NewOpenAlexWithOptions(enrich.OpenAlexOptions{
			// Same daily budget as the resolver and discovery paths, so the
			// enricher's own responses must feed the header-derived floor too.
			Client:       mustOpenAlexClient(budgets, cfg, credentials),
			ContactEmail: cfg.Email,
			APIKey:       credentials.SourcePolicy(config.SourceOpenAlex).APIKey,
			BaseURL:      cfg.Sources[config.SourceOpenAlex].BaseURLForDev,
		})
		service.MetadataEnrichers = append(service.MetadataEnrichers, app.MetadataEnricherEntry{
			Name: config.SourceOpenAlex, Enricher: openAlexEnricher,
		})
	}
	service.Fetch = func(ctx context.Context, candidate resolver.Candidate, path string) (fetch.Result, error) {
		return downloader.DownloadWithHeaders(ctx, candidate.URL, candidate.RequestHeaders, path)
	}
	// ADR-0031: host-aware daemon fetch suppression. The gate runs on every
	// request hop inside the downloader, so a redirect into a walled host is
	// refused before the request; with the rule disabled it admits all.
	service.EnableHostSuppression(cfg.HostSuppression)
	downloader.SetHostGate(service.HostGate)
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	capability := pdf.DetectCapability()
	if !cfg.PDF.OCREnabled {
		capability.PDFToPPM = ""
		capability.Tesseract = ""
	}
	validationOptions := pdf.ValidationOptions{
		Structural:          pdf.DefaultStructuralOptions(),
		Semantic:            pdf.DefaultSemanticOptions(),
		TitleMatchThreshold: cfg.PDF.TitleMatchThreshold,
	}
	validationOptions.Semantic.MinChars = cfg.PDF.MinTextChars
	validationOptions.Semantic.OCRPages = cfg.PDF.MaxOCRPages
	service.Validate = func(ctx context.Context, path, declaredMIME string, target work.Work) (pdf.ValidationReport, error) {
		return pdf.ValidateFile(ctx, pdf.ValidationInput{
			DeclaredMIME: declaredMIME,
			Path:         path,
			WorkerBinary: executable,
			Capability:   capability,
			Target:       target,
		}, validationOptions)
	}
	service.Sanitize = func(ctx context.Context, path, dest string) (pdf.StructuralReport, error) {
		return pdf.SanitizeEmbeddedFiles(ctx, executable, path, dest, validationOptions.Structural)
	}

	bundleExporter := &bundle.Exporter{Jobs: jobs, Artifacts: artifacts, DataDir: cfg.DataDir}
	zotioService := &zotio.Service{
		Submitter: service,
		Bundle:    bundleExporter, Store: db, DataDir: cfg.DataDir,
		AttachmentMode: cfg.Zotio.AttachmentMode, AutoEnrich: cfg.Zotio.AutoEnrich,
		ExceptionTags:      cfg.Zotio.ExceptionTags,
		RetractionTags:     cfg.Zotio.RetractionTags,
		UnavailableRecheck: time.Duration(cfg.Zotio.UnavailableRecheckDays) * 24 * time.Hour,
	}
	// The budgeted lookup enrichDOIWork uses also gives a new Zotero item the
	// abstract its registry record lacks, before Zotero desktop saves it.
	if lookup := service.Discovery; lookup != nil {
		zotioService.Abstracts = func(ctx context.Context, doi string) (string, error) {
			found, err := lookup.LookupWork(ctx, doi)
			return found.Abstract, err
		}
	}
	holdings := ownership.NewRegistry()
	// browserZotio is the page-bulk status ownership seam (nil when zotio is
	// not configured, mirroring the ADR-0008 exclusivity with holdings below):
	// the bridge must never call an unconfigured zotio service and paint
	// every item ownership_unknown when the generic holdings registry is the
	// intended answer for this daemon.
	var browserZotio *zotio.Service
	var zotioClient *zotio.Client
	if strings.TrimSpace(cfg.Zotio.Executable) != "" {
		// zotio is optional: an empty executable disables the deep Zotero
		// integration (auto-import, plan/apply, queue) while hooks remain the
		// generic hand-off seam.
		zotioClient = zotio.New(cfg.Zotio)
		zotioService.CLI = zotioClient
		browserZotio = zotioService
		service.AutoImporter = citationEnrichingImporter{
			next: newSerialAutoImporter(zotioService, autoImportMinInterval),
			svc:  service,
		}
		// An import that needs the connector waits for Zotero desktop
		// instead of failing while it is closed, when zotio can tell.
		service.ZoteroDesktop = zotioClient
	} else {
		// Generic holdings sources answer ownership only when zotio is absent.
		// Mixing them is deliberately out of scope (ADR-0008): "make this Zotero
		// item complete" and "do I hold a PDF anywhere?" are different questions,
		// and without an explicit lookup purpose there is no correct way to
		// reconcile a zotio parent that lacks a PDF with another library that has
		// one. When zotio is configured, its behaviour is untouched.
		providers := make([]ownership.Provider, 0, len(cfg.Library.Sources))
		for _, source := range cfg.Library.Sources {
			provider, err := ownershipsnapshot.NewProviderWithDataDir(source, time.Now, cfg.DataDir)
			if err != nil {
				// Config validation already rejects unusable sources, so this is a
				// programming error rather than user input; failing startup keeps a
				// half-configured registry from silently answering lookups.
				return nil, fmt.Errorf("library source %q: %w", source.Name, err)
			}
			providers = append(providers, provider)
		}
		holdings = ownership.NewRegistry(providers...)
	}
	watches := watch.NewStore(db)
	service.ManagedFilingFolder = cfg.Filing.Folder
	publicationWatches := publicationwatch.NewService(db, publicationRelations, service, router)
	service.ReadyHook = &hook.Runner{
		Command: cfg.Hooks.OnReady,
		Timeout: time.Duration(cfg.Hooks.TimeoutSeconds) * time.Second,
	}
	watchRunner := &watch.Runner{
		Store: watches, Discovery: discoveryClient, Lookup: zotioService, Submitter: service,
		Backfill: zotioService, Notifier: router, DataDir: cfg.DataDir,
		Holdings:       holdings,
		LibrarySources: cfg.Library.Sources,
	}
	var zoteroChanges *watch.ChangeListener
	if zotioClient != nil {
		watchRunner.Refresh = zotioClient.SyncItems
		zoteroChanges = &watch.ChangeListener{Runner: watchRunner, Desktop: zotioClient, Paused: pause.Paused}
	}
	if browserZotio != nil {
		watchRunner.Collections = browserZotio
	}
	var retractions *retraction.Sentinel
	if policy := credentials.SourcePolicy(config.SourceRetractionWatch); policy.Enabled {
		retractionHTTPPolicy := metadataPolicy
		retractionHTTPPolicy.MaxBytes = retraction.DefaultMaxResponseBytes
		retractionClient, err := fetch.NewSecureHTTPClientNoRedirect(
			retractionHTTPPolicy, nil, fetch.MetadataTransport(policy.DisableKeepAlives()))
		if err != nil {
			return nil, err
		}
		var retractionZotio *zotio.Client
		if strings.TrimSpace(cfg.Zotio.Executable) != "" {
			retractionZotio = zotio.New(cfg.Zotio)
		}
		libraryDOIs := retraction.NewLibraryCatalog(cfg.Library.Sources, retractionZotio)
		retractions = retraction.New(retraction.Options{
			Store: db, Budgets: budgets, Policy: policy, Client: providerClient(retractionClient, budgets, config.SourceRetractionWatch, policy, true),
			DataDir: cfg.DataDir, BaseURL: policy.BaseURLForDev, ContactEmail: cfg.Email,
			Notifier: router, Scope: cfg.Retraction.Scope, LibraryDOIs: libraryDOIs,
		})
	}
	triageService := triage.New(db, watches, jobs)
	notices := retractions
	if notices == nil {
		notices = retraction.NewReportedOnly(db, cfg.DataDir)
	}
	triageService.RegisterSource(notices)
	service.IntegrityNotices = notices
	if retractions != nil {
		zotioService.Retractions = retractions
	}
	// The paced drive (ADR-0009, amended 2026-09-23). It opens nothing unless
	// [drive] enabled = true; Browser is attached once the bridge exists below.
	pacer := &drive.Pacer{Jobs: jobs, Config: cfg, Live: live, Notifier: router, SystemPause: pause}
	// Runners that send requests or start work stop with papio pause. The rest
	// only remind, notify, or finish papers papio already has, and the signed
	// adapter control must keep arriving because it can suspend an adapter.
	freeze := func(r daemon.MaintenanceRunner) daemon.MaintenanceRunner {
		return daemon.UnlessPaused(r, pause.Paused)
	}
	maintenance := daemon.MaintenanceRunners{freeze(watchRunner), freeze(service.ImportRetrier()), freeze(service.UnavailableRechecker()), freeze(service.HandoffRepairer()), freeze(service.OfferedDeliveryRecovery()), service.ActionReminder(), pacer, freeze(retractions), router}
	maintenance = append(maintenance, service.ManagedFilingRetrier(), service.PreparedPublicationRecovery(), freeze(publicationWatches), service.RetentionSweeper())
	controlService, controlRunner, err := openAdapterControl(cfg)
	if err != nil {
		return nil, err
	}
	if controlRunner != nil {
		maintenance = append(maintenance, controlRunner)
	}
	if reconciler := zotioService.TagReconciler(); reconciler != nil {
		maintenance = append(maintenance, freeze(reconciler))
	}
	if reconciler := zotioService.RetractionTagReconciler(); reconciler != nil {
		maintenance = append(maintenance, freeze(reconciler))
	}
	// A paused config stops every automatic Zotero write, and the follow-up
	// retries are Zotero writes papio starts on its own.
	if retrier := zotioService.FollowUpRetrier(); retrier != nil && !cfg.Zotio.AutoImportPaused {
		maintenance = append(maintenance, freeze(retrier))
	}
	var background []daemon.BackgroundRunner
	if watcher := service.ZoteroDesktopWatcher(); watcher != nil {
		background = append(background, watcher)
	}
	if zoteroChanges != nil {
		background = append(background, zoteroChanges)
	}
	scheduler, err := daemon.NewScheduler(jobs, service, daemon.SchedulerConfig{
		Owner:               job.NewID("daemon"),
		Workers:             3,
		LeaseDuration:       60 * time.Second,
		HeartbeatInterval:   15 * time.Second,
		PollInterval:        250 * time.Millisecond,
		Maintenance:         maintenance,
		MaintenanceInterval: time.Minute,
		Background:          background,
		Paused:              pause.Paused,
	})
	if err != nil {
		return nil, err
	}
	var updates *update.Checker
	if cfg.Updates.Check {
		updates = update.New(cfg.DataDir)
	}

	previewServer := preview.New(jobs)
	bridge := browser.NewBridge(jobs, service, triageService, watchRunner, previewServer, captureStore, holdings, browserZotio, cfg, version)
	service.ResolverAvailability = bridge.ResolverAvailability
	// Only a resolved, explicitly configured backend reaches the browser.
	// Credential values remain in the daemon; they never enter browser IPC.
	installAcquisitionAgent(bridge, cfg, credentials.AgentKey(), os.Stderr)
	bridge.SetAdapterControl(controlService)
	router.SetPresence(bridge.PresenceProvider())
	pacer.Browser = bridge

	pulseService := &pulse.Service{
		Jobs: jobs, Cohorts: batch.New(db), EffectLimit: 1, Now: time.Now,
	}
	bridge.SetPulseService(pulseService)
	bridge.SetPauseGate(pause)
	system := &System{
		Config: cfg, Live: live, Credentials: credentials, Store: db, Jobs: jobs, Artifacts: artifacts, Captures: captureStore, Budgets: budgets,
		App: service, Notify: router, Pulse: pulseService, Scheduler: scheduler, Watches: watches, WatchRunner: watchRunner, ZoteroChanges: zoteroChanges,
		PublicationWatches: publicationWatches,
		Bundle:             bundleExporter,
		Browser:            bridge,
		Drive:              pacer,
		Pause:              pause,
		Preview:            previewServer,
		Discovery:          discoveryClient,
		Zotio:              zotioService,
		Holdings:           holdings,
		Updates:            updates,
		AdapterControl:     controlService,
		Retractions:        retractions,
		Triage:             triageService,
		PDFCapability:      capability, WorkerBinary: executable,
	}
	triageService.Retrier = &recovery.Service{Jobs: jobs, Captures: captureStore, Config: &system.Config}
	failed = false
	return system, nil
}

// hookShutdownGraceCap keeps daemon shutdown inside ordinary service-manager
// deadlines. After this grace period, cancellation leaves five seconds for the
// hook process tree to stop and its small outcome event to reach SQLite.
const (
	hookShutdownGraceCap   = 5 * time.Second
	hookShutdownCancelWait = 5 * time.Second
	watchRunShutdownWait   = 5 * time.Second
)

// Close releases the process-wide services and database connection.
func (s *System) Close() error {
	if s == nil {
		return nil
	}
	if s.Browser != nil {
		s.Browser.CloseAcquisitionBackend()
		// A watch run the browser started writes to the store, so stop it
		// before the store closes.
		s.Browser.CloseWatchRuns(watchRunShutdownWait)
	}
	// A library exporter still running at shutdown would outlive the daemon, so
	// stop it before the store closes.
	holdingsErr := s.Holdings.Close()
	var previewErr error
	if s.Preview != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		previewErr = s.Preview.Shutdown(ctx)
		cancel()
	}
	var hookErr error
	if s.App != nil {
		// Refuse new admissions before the first drain: a hook admitted
		// after a zero-count drain but before cancel would otherwise
		// outlive the store close below.
		s.App.CloseHookAdmission()
		grace := time.Duration(s.Config.Hooks.TimeoutSeconds) * time.Second
		if grace <= 0 || grace > hookShutdownGraceCap {
			grace = hookShutdownGraceCap
		}
		drained := s.App.DrainHooks(grace)
		s.App.CancelHooks()
		if !drained && !s.App.DrainHooks(hookShutdownCancelWait) {
			hookErr = errors.New("on_ready hooks did not stop after cancellation; database left open so their outcome records are not lost")
		}
	}
	if hookErr != nil {
		return errors.Join(holdingsErr, previewErr, hookErr)
	}
	if s.Store == nil {
		return errors.Join(holdingsErr, previewErr)
	}
	return errors.Join(holdingsErr, previewErr, s.Budgets.Close(), s.Store.Close())
}

// DoctorReport runs readiness checks against this live system without exposing
// credentials or opening a second database connection.
func (s *System) DoctorReport(ctx context.Context) doctor.Report {
	var report doctor.Report
	if s.Credentials == nil {
		report = doctor.Run(ctx, s.RunningConfig(), s.Store, s.PDFCapability, s.WorkerBinary, s.Discovery)
	} else {
		report = doctor.RunWithBudgets(ctx, s.RunningConfig(), s.Store, s.PDFCapability, s.WorkerBinary, s.Discovery, s.Budgets, s.Credentials)
	}
	if s.AdapterControl != nil {
		input := doctor.AdapterControlInput{
			Snapshot: s.AdapterControl.Snapshot(), Status: s.AdapterControl.Status(),
			HasKey: s.AdapterControl.HasKey(), FetchURL: s.AdapterControl.FetchURL(),
		}
		if s.Browser != nil {
			input.Sessions = s.Browser.AdapterControlSessions()
		}
		for _, check := range doctor.AdapterControlChecks(input) {
			report.Checks = append(report.Checks, check)
			if check.Status == doctor.Fail {
				report.OK = false
			}
		}
	}
	if s.Pause.Paused(ctx) {
		report.Checks = append(report.Checks, doctor.Check{
			Name: "acquisition_pause", Status: doctor.Warn,
			Detail:      "acquisition is paused; queued papers wait and papio starts nothing new",
			Remediation: "run papio resume to continue",
		})
	}
	if s.Scheduler != nil {
		failures := s.Scheduler.MaintenanceFailures()
		if len(failures) > 0 {
			names := make([]string, 0, len(failures))
			for name := range failures {
				names = append(names, name)
			}
			sort.Strings(names)
			report.Checks = append(report.Checks, doctor.Check{
				Name: "maintenance", Status: doctor.Warn,
				Detail:      "maintenance runners failed: " + strings.Join(names, ", "),
				Remediation: "inspect the daemon log for the failure; run papio doctor again after repair",
			})
		}
	}
	return report
}

// metadataDisableKeepAlives aggregates every configured source's keep-alive
// policy for the one shared metadata HTTP client. Any source that opts into
// reuse disables keep-alive suppression for the shared transport.
func metadataDisableKeepAlives(cfg config.Config, views ...sourcePolicies) bool {
	source := selectSourcePolicies(cfg, views)
	for name := range cfg.Sources {
		if !source.SourcePolicy(name).DisableKeepAlives() {
			return false
		}
	}
	return true
}

// mustOpenAlexClient is the OpenAlex metadata HTTP stack: replay-bounded
// transport, no in-client redirect following, and quota-header observation.
// Admission still happens at app.go AcquireAny sites — not in sourcegate.Client.
func mustOpenAlexClient(budgets *budget.Manager, cfg config.Config, views ...sourcePolicies) sourcegate.HTTPClient {
	source := selectSourcePolicies(cfg, views)
	policy := source.SourcePolicy(config.SourceOpenAlex)
	transport := fetch.MetadataTransport(policy.DisableKeepAlives())
	metaPolicy := fetch.DefaultPolicy()
	metaPolicy.MaxBytes = 8 << 20
	inner, err := fetch.NewSecureHTTPClientNoRedirect(metaPolicy, nil, transport)
	if err != nil {
		panic(err)
	}
	client, err := sourcegate.WrapOpenAlex(budgets, budgets, config.SourceOpenAlex, policy, inner)
	if err != nil {
		panic(err)
	}
	return client
}

func providerClient(client *fetch.SecureHTTPClient, budgets *budget.Manager, name string, policy config.Source, retry bool) *fetch.SecureHTTPClient {
	if budgets.SharedDigest() == "" {
		return client
	}
	return client.WithHopObserver(sourcegate.HopObserver(budgets, name, policy, retry))
}

// resolverEntries builds the acquisition resolver chain. Every constructor is
// explicit here — the one place that knows how to build one — and the chain's
// order is config's catalog order for RoleAcquisitionResolver, which
// TestResolverChainMatchesCatalogAcquisitionRole pins in both directions: a
// catalog source with no entry here fails, and an entry here with no catalog
// acquisition role fails. Adding a source is therefore one catalog row and one
// constructor, with no name list to keep in step.
//
// The OpenAlex adapter is the one client that reads its own daily-budget
// headers: budgets is needed for the OpenAlex egress stack (GuardedClient →
// Observer). The entry is deliberately NOT wrapped in sourcegate.Client —
// admission already happens at the app.go AcquireAny sites, and a second
// wrapper would reserve twice.
func resolverEntries(cfg config.Config, budgets *budget.Manager, client *fetch.SecureHTTPClient, views ...sourcePolicies) []app.ResolverEntry {
	source := selectSourcePolicies(cfg, views)
	observed := func(name string) *fetch.SecureHTTPClient {
		return providerClient(client, budgets, name, source.SourcePolicy(name), true)
	}
	return []app.ResolverEntry{
		{Adapter: arxiv.NewWithOptions(arxiv.Options{Client: observed(config.SourceArXiv), BaseURL: cfg.Sources[config.SourceArXiv].BaseURLForDev}), Policy: source.SourcePolicy(config.SourceArXiv)},
		{Adapter: europepmc.NewWithOptions(europepmc.Options{
			Client: observed(config.SourceEuropePMC), BaseURL: cfg.Sources[config.SourceEuropePMC].BaseURLForDev,
			Admit: func(ctx context.Context) error {
				return budgets.Acquire(ctx, config.SourceEuropePMC, source.SourcePolicy(config.SourceEuropePMC), 0)
			},
		}), Policy: source.SourcePolicy(config.SourceEuropePMC)},
		{Adapter: unpaywall.NewWithOptions(unpaywall.Options{Client: observed(config.SourceUnpaywall), ContactEmail: cfg.Email, BaseURL: cfg.Sources[config.SourceUnpaywall].BaseURLForDev}), Policy: source.SourcePolicy(config.SourceUnpaywall)},
		{Adapter: openalex.NewWithOptions(openalex.Options{Client: mustOpenAlexClient(budgets, cfg, source), ContactEmail: cfg.Email, APIKey: source.SourcePolicy(config.SourceOpenAlex).APIKey, BaseURL: cfg.Sources[config.SourceOpenAlex].BaseURLForDev, SiblingTitleSearch: cfg.Sources[config.SourceOpenAlex].SiblingTitleSearch}), Policy: source.SourcePolicy(config.SourceOpenAlex)},
		{Adapter: semanticscholar.NewWithOptions(semanticscholar.Options{Client: observed(config.SourceSemanticScholar), APIKey: source.SourcePolicy(config.SourceSemanticScholar).APIKey, BaseURL: cfg.Sources[config.SourceSemanticScholar].BaseURLForDev}), Policy: source.SourcePolicy(config.SourceSemanticScholar)},
		{Adapter: coreresolver.NewWithOptions(coreresolver.Options{Client: observed(config.SourceCORE), APIKey: source.SourcePolicy(config.SourceCORE).APIKey, BaseURL: cfg.Sources[config.SourceCORE].BaseURLForDev}), Policy: source.SourcePolicy(config.SourceCORE)},
		{Adapter: crossreftdm.NewWithOptions(crossreftdm.Options{Client: observed(config.SourceCrossrefTDM), APIKey: source.SourcePolicy(config.SourceCrossrefTDM).APIKey, BaseURL: cfg.Sources[config.SourceCrossrefTDM].BaseURLForDev}), Policy: source.SourcePolicy(config.SourceCrossrefTDM)},
		{Adapter: openaire.NewWithOptions(openaire.Options{Client: observed(config.SourceOpenAIRE), Tokens: openAIRETokens(cfg, client, source), APIKey: source.SourcePolicy(config.SourceOpenAIRE).APIKey, BaseURL: cfg.Sources[config.SourceOpenAIRE].BaseURLForDev}), Policy: source.SourcePolicy(config.SourceOpenAIRE)},
		{Adapter: openbooks.NewWithOptions(openbooks.Options{Client: observed(config.SourceOpenBooks), DSpaceServers: cfg.OpenBooks.DSpaceServers, OAPEN: cfg.OpenBooks.OAPEN, OAPENBaseURL: cfg.Sources[config.SourceOpenBooks].BaseURLForDev, ContactEmail: cfg.Email}), Policy: source.SourcePolicy(config.SourceOpenBooks)},
	}
}

// openAIRETokens selects OpenAIRE's credential path, preferring the only one
// that survives unattended: a registered service's client id and secret, which
// do not expire, exchanged for short-lived access tokens as needed. Returning
// nil leaves the adapter on its api_key fallback (or keyless).
//
// The exchange runs against OpenAIRE's AAI host rather than the Graph API, so
// it is neither metered by the Graph rate ceiling papio paces itself to nor
// admitted through the source's budget gate — one request per token lifetime
// against a different service.
func openAIRETokens(cfg config.Config, client *fetch.SecureHTTPClient, views ...sourcePolicies) openaire.TokenSource {
	source := selectSourcePolicies(cfg, views).SourcePolicy(config.SourceOpenAIRE)
	if !source.HasClientCredentials() {
		return nil
	}
	return openaire.NewClientCredentials(openaire.ClientCredentialsOptions{
		Client:       client.WithPOST(),
		ClientID:     source.ClientID,
		ClientSecret: source.ClientSecret,
	})
}

// discoveryPolicy is the budget policy for a discovery backend: the source's
// pacing and spend ceiling, but always enabled.
//
// Selection in discovery.sources IS discovery's enablement. sources.<n>.enabled
// governs the acquisition resolver chain, and the two are independent — the
// shipped default has discovery falling back to OpenAlex while the OpenAlex
// ACQUISITION source is disabled. Feeding that flag to Acquire vetoed every
// discovery request on a default config, which is a backend built and then
// silently refused. Pacing and cost still come from the source because they
// describe the provider, which both callers share.
func discoveryPolicy(cfg config.Config, name string, views ...sourcePolicies) config.Source {
	source := selectSourcePolicies(cfg, views)
	policy := source.SourcePolicy(name)
	policy.Enabled = true
	return policy
}

// discoverySources builds the discovery backends. The switch below stays
// explicit — one constructor per backend — and config's catalog declares which
// sources may appear here: config.validate() refuses a discovery.sources entry
// without RoleDiscoveryBackend, and
// TestDiscoveryBackendsMatchCatalogDiscoveryRole pins the switch against that
// role in both directions.
//
// Each backend is given the shared secure HTTP client wrapped in its source's
// budget gate, so discovery is accounted for, paced and paused exactly like the
// acquisition resolvers that hit the same providers. Left ungated it drew on
// the same provider quota invisibly and ignored a durable gate that had already
// paused acquisition.
func discoverySources(cfg config.Config, budgets *budget.Manager, client sourcegate.HTTPClient, views ...sourcePolicies) ([]discovery.Source, error) {
	source := selectSourcePolicies(cfg, views)
	names := cfg.Discovery.Sources
	if len(names) == 0 {
		names = []string{config.SourceOpenAlex}
	}
	sources := make([]discovery.Source, 0, len(names))
	for _, name := range names {
		// OpenAlex shares its keyed daily budget with the resolver and
		// enrichment paths, so discovery must refuse admission at the same
		// header-derived floor and observe the headers itself. It gains no
		// fallback identity: that stays out of scope for discovery.
		var gated sourcegate.HTTPClient
		var err error
		if name == config.SourceOpenAlex {
			// OpenAlex discovery: wire-derived identity authority at GuardedClient;
			// sourcegate.Client's construction-time policy is removed so it cannot
			// pre-empt the keyed identity CommitEgress derives from the request.
			// Identity-agnostic pacing sits outside the guarded stack.
			stack := mustOpenAlexClient(budgets, cfg, source)
			gated, err = sourcegate.NewPacingOnly(budgets, name, discoveryPolicy(cfg, name, source), 0, stack)
		} else {
			policy := discoveryPolicy(cfg, name, source)
			inner := client
			if secure, ok := client.(*fetch.SecureHTTPClient); ok {
				inner = providerClient(secure, budgets, name, policy, false)
			}
			gated, err = sourcegate.New(budgets, name, policy, 0, inner)
		}
		if err != nil {
			return nil, err
		}
		switch name {
		case config.SourceArXiv:
			sources = append(sources, discovery.NewArxivWithOptions(discovery.ArxivOptions{
				Client:  gated,
				BaseURL: cfg.Sources[config.SourceArXiv].BaseURLForDev,
			}))
		case config.SourceOpenAlex:
			sources = append(sources, discovery.NewWithOptions(discovery.Options{
				Client:       gated,
				ContactEmail: cfg.Email,
				APIKey:       source.SourcePolicy(config.SourceOpenAlex).APIKey,
				BaseURL:      cfg.Sources[config.SourceOpenAlex].BaseURLForDev,
			}))
		case config.SourceSemanticScholar:
			sources = append(sources, discovery.NewSemanticScholarWithOptions(discovery.SemanticScholarOptions{
				Client:  gated,
				APIKey:  source.SourcePolicy(config.SourceSemanticScholar).APIKey,
				BaseURL: cfg.Sources[config.SourceSemanticScholar].BaseURLForDev,
			}))
		case config.SourcePubMed:
			sources = append(sources, discovery.NewPubMedWithOptions(discovery.PubMedOptions{
				Client:       gated,
				ContactEmail: cfg.Email,
				APIKey:       source.SourcePolicy(config.SourcePubMed).APIKey,
				BaseURL:      cfg.Sources[config.SourcePubMed].BaseURLForDev,
			}))
		}
	}
	return sources, nil
}

// sourcePolicies is shared by raw legacy config and the resolved runtime view.
type sourcePolicies interface{ SourcePolicy(string) config.Source }

func selectSourcePolicies(cfg config.Config, views []sourcePolicies) sourcePolicies {
	if len(views) != 0 && views[0] != nil {
		return views[0]
	}
	return &cfg
}

// openAdapterControl loads the persisted signed adapter control and, when the
// update check is on and this build embeds a control key, returns the runner
// that fetches new documents on that check's cadence. A malformed embedded key
// is a build defect and stops the daemon rather than silently disabling safety.
func openAdapterControl(cfg config.Config) (*adaptercontrol.Service, *adaptercontrol.Runner, error) {
	key, err := adaptercontrol.TrustedKey()
	if err != nil {
		return nil, nil, err
	}
	service := adaptercontrol.Open(cfg.DataDir, key)
	if !cfg.Updates.Check || !service.HasKey() {
		return service, nil, nil
	}
	endpoint := cfg.Updates.ControlURL
	if endpoint == "" {
		endpoint = adaptercontrol.DefaultURL
	}
	service.SetFetchURL(endpoint)
	return service, &adaptercontrol.Runner{Service: service, URL: endpoint}, nil
}

// agentInstaller is the part of the browser bridge that receives the
// acquisition backend and its ceilings.
type agentInstaller interface {
	SetAcquisitionBackend(acquisitionagent.Backend)
	SetAgentLimits(maxDecisions int, attempt, request time.Duration)
}

// installAcquisitionAgent installs the configured backend, or none, and the
// configured ceilings. A backend that cannot be constructed disables only
// optional inference: ordinary acquisition never depends on it.
func installAcquisitionAgent(target agentInstaller, cfg config.Config, key string, diagnostics io.Writer) {
	backend, err := newAcquisitionBackend(cfg, key)
	if err != nil {
		_, _ = fmt.Fprintf(diagnostics, "papio: agent backend is disabled: %v; check papio config agent status and restart after fixing setup\n", err)
		backend = nil
	}
	limits := cfg.Agent.Limits()
	target.SetAcquisitionBackend(backend)
	target.SetAgentLimits(limits.MaxDecisions, limits.Attempt, limits.Request)
}

// newAcquisitionBackend constructs the backend [agent] backend selects. The
// key is the resolved agent credential: TypeSafe's, or the openai endpoint's
// when that backend is configured. TypeSafe without a key, and an empty
// backend without the legacy override, install nothing.
func newAcquisitionBackend(cfg config.Config, key string) (acquisitionagent.Backend, error) {
	agent := cfg.Agent
	if agent == nil {
		agent = &config.Agent{}
	}
	timeout := agent.Limits().Request
	var backend acquisitionagent.Backend
	var err error
	switch agent.Backend {
	case config.AgentBackendOpenAI:
		backend, err = acquisitionagent.NewOpenAI(acquisitionagent.OpenAIConfig{BaseURL: agent.BaseURL, Model: agent.Model, APIKey: key, Timeout: timeout})
	case config.AgentBackendCommand:
		backend, err = acquisitionagent.NewCommand(acquisitionagent.CommandConfig{Argv: agent.CommandArgv(), Timeout: timeout})
	default:
		if key == "" {
			return nil, nil
		}
		backend, err = acquisitionagent.NewTypeSafe(acquisitionagent.TypeSafeConfig{APIKey: key, Model: agent.Model, Timeout: timeout})
	}
	if err != nil {
		// Never a typed nil inside a non-nil interface.
		return nil, err
	}
	return backend, nil
}
