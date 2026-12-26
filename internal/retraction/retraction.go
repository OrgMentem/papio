// Copyright 2026 OrgMentem. Licensed under MIT.

// Package retraction monitors the Crossref Retraction Watch dataset for ready
// works and, when configured, every DOI in the user's library.
//
// The source choice follows two bounded live probes made on 2026-09-15.
// The proposed Crossref works sweep returned these fragments verbatim:
//
//	HTTP/2 400
//	"type":"select-not-available","value":"updated"
//	Select 'updated' specified but there is no such select for this route.
//
// Thus the proposed select shape did not provide a verified incremental
// watermark. The Retraction Watch dataset probe used
// `curl --max-time 20 -r 0-65535` and returned these fragments verbatim:
//
//	HTTP/2 200
//	content-disposition: attachment; filename=retractions.csv
//	Record ID,Title,Subject,Institution,Journal,Publisher,Country,Author,URLS,ArticleType,RetractionDate,RetractionDOI,RetractionPubMedID,OriginalPaperDate,OriginalPaperDOI,OriginalPaperPubMedID,RetractionNature,Reason,Paywalled,Notes,
//
// The server ignored the byte range and sent 66.7 MB. The 256 MiB response
// limit admits that measured dataset with headroom. One daily request replaces
// a request for every corpus DOI, and the last valid CSV remains available when
// a later fetch fails.
package retraction

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"papio/internal/config"
	"papio/internal/notify"
	"papio/internal/ownershipsnapshot"
	"papio/internal/resolver"
	"papio/internal/store"
	"papio/internal/triage"
	"papio/internal/work"
)

const (
	defaultBaseURL = "https://api.labs.crossref.org/data/retractionwatch"
	// DefaultMaxResponseBytes admits the 66.7 MB, 72,526-row dataset measured
	// on 2026-09-15 with enough headroom for sustained growth.
	DefaultMaxResponseBytes int64 = 256 << 20
	maxCacheBody            int64 = 1 << 20
	cacheFileName                 = "retraction-cache.json"
	datasetFileName               = "retraction-watch.csv"
	sweepEvery                    = 24 * time.Hour
	maxNotices                    = 1000
	cacheVersion                  = 1
	maxDatasetFieldBytes          = 64 << 10
	maxDatasetRecordBytes         = 1 << 20
	maxDatasetColumns             = 64
)

// Nature classifies an update notice recognized by the sentinel.
type Nature string

const (
	NatureRetraction Nature = "retraction"
	NatureCorrection Nature = "correction"
	NatureConcern    Nature = "concern"
)

// Finding is one current Crossref update notice for a monitored library work.
type Finding struct {
	DOI       string    `json:"doi"`
	Nature    Nature    `json:"nature"`
	NoticedAt time.Time `json:"noticed_at"`
	NoticeDOI string    `json:"notice_doi,omitempty"`
	Title     string    `json:"title,omitempty"`
}

// HTTPClient is the injected dependency used for Crossref metadata requests.
type HTTPClient interface {
	Do(*http.Request) (*http.Response, error)
}

// BudgetAcquirer is the budget surface needed before every metadata request.
type BudgetAcquirer interface {
	Acquire(context.Context, string, config.Source, float64) error
}

// LibraryDOILister supplies every configured library DOI when library scope is
// enabled.
type LibraryDOILister interface {
	LibraryDOIs(context.Context) ([]string, error)
}

type libraryDOITitleProvider interface {
	libraryDOITitle(string) string
}

type Options struct {
	Store            *store.Store
	Budgets          BudgetAcquirer
	Policy           config.Source
	Client           HTTPClient
	DataDir          string
	BaseURL          string
	ContactEmail     string
	MaxResponseBytes int64
	Notifier         notify.Sink
	Scope            string
	LibraryDOIs      LibraryDOILister
	Now              func() time.Time
}

// Sentinel performs at most one Crossref sweep each day and provides the
// cached current notices to the triage read model.
type Sentinel struct {
	store       *store.Store
	budgets     BudgetAcquirer
	policy      config.Source
	client      HTTPClient
	dataDir     string
	baseURL     string
	email       string
	maxBody     int64
	notifier    notify.Sink
	scope       string
	libraryDOIs LibraryDOILister
	now         func() time.Time

	reportedOnly bool
	mu           sync.Mutex
	sweepMu      sync.Mutex
}

// New constructs a sentinel with production defaults.
func New(options Options) *Sentinel {
	client := options.Client
	if client == nil {
		client = http.DefaultClient
	}
	baseURL := options.BaseURL
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	maxBody := options.MaxResponseBytes
	if maxBody <= 0 {
		maxBody = DefaultMaxResponseBytes
	}
	now := options.Now
	if now == nil {
		now = time.Now
	}
	return &Sentinel{
		store: options.Store, budgets: options.Budgets, policy: options.Policy,
		client: client, dataDir: options.DataDir, baseURL: baseURL,
		email: strings.TrimSpace(options.ContactEmail), maxBody: maxBody,
		notifier: options.Notifier, scope: options.Scope,
		libraryDOIs: options.LibraryDOIs, now: now,
	}
}

// RunDue performs one daily Retraction Watch dataset request when the source
// policy is enabled. The corpus is matched locally, so request count does not
// grow with library size. A failed fetch uses the last valid dataset; without
// one, the current notice cache remains intact.
func (s *Sentinel) RunDue(ctx context.Context) error {
	if s == nil || !s.policy.Enabled {
		return nil
	}
	if s.store == nil {
		return errors.New("retraction: store is required")
	}
	if s.budgets == nil {
		return errors.New("retraction: budget manager is required")
	}

	s.sweepMu.Lock()
	defer s.sweepMu.Unlock()

	// A daemon killed mid-download or mid-parse leaves its temp file behind;
	// reclaim any from earlier attempts before starting this one.
	s.sweepStaleTemps(time.Now())

	now := s.now().UTC()
	s.mu.Lock()
	cached, ok := s.readCache()
	latestAttempt := cached.CheckedAt
	if cached.LastFetchErrorAt.After(latestAttempt) {
		latestAttempt = cached.LastFetchErrorAt
	}
	fresh := ok && !latestAttempt.IsZero() && !latestAttempt.After(now) && now.Sub(latestAttempt) < sweepEvery
	s.mu.Unlock()
	if fresh {
		// A previous sweep may have published notices without delivering
		// their notification; repair that without waiting for the next sweep.
		s.repairPendingNotifications(ctx, cached)
		return nil
	}

	corpus, libraryIncomplete, libraryCount, libraryErr, err := s.corpusWorks(ctx)
	if err != nil {
		return err
	}
	previous := validNotices(cached.Notices)
	prevLibraryCount := 0
	if ok {
		prevLibraryCount = cached.LibraryCount
	}

	// A collapsed export remains incomplete until consecutive complete reads
	// report the same smaller count over at least 72 hours. Restored exports,
	// different counts, and failed enumerations reset this persisted window.
	collapse := cached.LibraryCollapse
	cached.LibraryCollapse = ownershipsnapshot.CollapseObservation{}
	if libraryErr == nil && !libraryIncomplete && s.scope == config.RetractionScopeLibrary && s.libraryDOIs != nil && ok {
		isCollapse := (libraryCount == 0 && prevLibraryCount > 0) ||
			(prevLibraryCount >= libraryCountCollapseFloor && libraryCount*10 < prevLibraryCount)
		if isCollapse && !collapse.Accept(libraryCount, now) {
			cached.LibraryCollapse = collapse
			libraryErr = fmt.Errorf("retraction: library enumeration collapsed from %d to %d DOIs; awaiting 72 hours of consistent reads", prevLibraryCount, libraryCount)
		}
	}
	if libraryErr != nil {
		libraryIncomplete = true
	}

	current := make(map[string]Finding)
	addCurrent := func(finding Finding) {
		if prior, exists := current[finding.DOI]; !exists || prefer(finding, prior) {
			current[finding.DOI] = finding
		}
	}

	var lastFetchErr error
	if libraryErr != nil {
		lastFetchErr = libraryErr
	}
	if len(corpus) != 0 {
		if err := s.budgets.Acquire(ctx, config.SourceRetractionWatch, s.policy, 0); err != nil {
			budgetErr := fmt.Errorf("retraction: acquire Retraction Watch budget: %w", err)
			// Enumeration already changed the collapse observation. Preserve
			// that change even when the budget prevents the dataset lookup.
			s.recordFetchFailure(cached, ok, now, budgetErr)
			return budgetErr
		}
		updates, sourceErr, lookupErr := s.lookup(ctx, corpus)
		if lookupErr != nil {
			s.recordFetchFailure(cached, ok, now, lookupErr)
			return lookupErr
		}
		if sourceErr != nil {
			if lastFetchErr != nil {
				lastFetchErr = fmt.Errorf("%w; %w", lastFetchErr, sourceErr)
			} else {
				lastFetchErr = sourceErr
			}
		}
		for doi, records := range updates {
			local := corpus[doi]
			for _, update := range records {
				title := local.Title
				if title == "" {
					title = update.Title
				}
				finding := Finding{DOI: doi, Nature: update.Nature, NoticeDOI: update.NoticeDOI, Title: title}
				key := findingKey(finding)
				if old, exists := previous[key]; exists {
					finding.NoticedAt = old.NoticedAt
					if finding.Title == "" {
						finding.Title = old.Title
					}
				} else {
					finding.NoticedAt = now
				}
				addCurrent(finding)
			}
		}
	}

	findings := make([]Finding, 0, len(current))
	for _, finding := range current {
		findings = append(findings, finding)
	}
	sort.Slice(findings, func(i, j int) bool { return findings[i].DOI < findings[j].DOI })
	truncated := libraryIncomplete || len(findings) > maxNotices
	if len(findings) > maxNotices {
		findings = findings[:maxNotices]
	}
	notices := make(map[string]Finding, len(findings))
	for _, finding := range findings {
		notices[findingKey(finding)] = finding
	}
	if libraryIncomplete && ok {
		// The enumeration is partial: an empty read, a collapse, or a page
		// bound. Previously published notices stay current rather than
		// vanishing with the unread half of the library; their delivery
		// markers below keep them from re-notifying.
		for key, finding := range previous {
			if _, exists := notices[key]; !exists {
				notices[key] = finding
			}
		}
	}

	// Fit the merged set to what the cache reader accepts before publishing.
	// An oversize cache would otherwise fail the write and drop every new notice.
	var fitTruncated bool
	notices, fitTruncated = fitNotices(notices, findings)
	if fitTruncated {
		truncated = true
		kept := findings[:0:0]
		for _, finding := range findings {
			if _, exists := notices[findingKey(finding)]; exists {
				kept = append(kept, finding)
			}
		}
		findings = kept
	}

	s.mu.Lock()
	seenNotices := make(map[string]bool, len(previous))
	newFindings := make([]Finding, 0)
	for _, finding := range previous {
		seenNotices[noticeKey(finding)] = true
	}
	for _, finding := range findings {
		key := noticeKey(finding)
		if seenNotices[key] {
			continue
		}
		seenNotices[key] = true
		newFindings = append(newFindings, finding)
	}
	scanID := cached.ScanID
	if scanID == "" || !ok || !fresh {
		scanID = fmt.Sprintf("scan:%d", now.UnixNano())
	}
	// nextNotified carries forward delivery markers for notices that stay
	// current. Notices from a pre-tracking cache count as delivered, so an
	// upgrade notifies only genuinely new findings.
	nextNotified := make(map[string]bool, len(notices))
	for key := range notices {
		switch _, wasPrevious := previous[key]; {
		case s.notifier == nil:
			nextNotified[key] = true
		case cached.Notified == nil:
			if wasPrevious {
				nextNotified[key] = true
			}
		case cached.Notified[key]:
			nextNotified[key] = true
		}
	}
	// repair resends notices that an earlier sweep published without a
	// successful notification. It keeps the publishing sweep as its aggregate
	// key so retries coalesce instead of opening a new aggregate per sweep.
	var repair []Finding
	for key, finding := range notices {
		if _, wasPrevious := previous[key]; wasPrevious && !nextNotified[key] {
			repair = append(repair, finding)
		}
	}
	sort.Slice(repair, func(i, j int) bool { return repair[i].DOI < repair[j].DOI })
	repairScanID := cached.ScanID
	if repairScanID == "" {
		repairScanID = scanID
	}
	nextCache := cache{Version: cacheVersion, CheckedAt: now, ScanID: scanID, Notices: notices, Notified: nextNotified, Truncated: truncated}
	nextCache.LibraryCollapse = cached.LibraryCollapse
	if !libraryIncomplete && s.scope == config.RetractionScopeLibrary && s.libraryDOIs != nil {
		// Accept the smaller baseline only after the confirmation window;
		// transient truncations never replace the last good count.
		nextCache.LibraryCount = libraryCount
	} else if ok {
		nextCache.LibraryCount = prevLibraryCount
	}
	if lastFetchErr != nil {
		nextCache.LastFetchError = boundedFetchError(lastFetchErr)
		nextCache.LastFetchErrorAt = now
	}
	// A partial sweep can match a dismissal, but cannot prove a notice
	// disappeared. Synchronize before publishing anything eligible for retry.
	if err := s.syncReportedDismissals(ctx, notices); err != nil {
		s.mu.Unlock()
		return err
	}
	if err := s.writeCache(nextCache); err != nil {
		s.mu.Unlock()
		return fmt.Errorf("retraction: write cache: %w", err)
	}
	if !truncated {
		// A partial enumeration cannot tell a resolved notice from an unread
		// one, so its acknowledgements stay until a complete sweep decides.
		if err := s.pruneAcks(ctx, notices); err != nil {
			s.mu.Unlock()
			return err
		}
	}
	s.mu.Unlock()
	if len(repair) > 0 {
		// Retry under the publishing sweep's identity so the ledger
		// sees the same notification across retry and crash.
		repairAt := cached.CheckedAt
		if repairAt.IsZero() {
			repairAt = now
		}
		s.routeIntegrityFindings(ctx, repairScanID, repair, repairAt)
	}
	if len(newFindings) > 0 && s.notifier != nil {
		s.routeIntegrityFindings(ctx, scanID, newFindings, now)
	}
	return nil
}

// routeIntegrityFindings routes one integrity notification for findings and,
// on success, durably marks them notified so a later sweep does not resend
// them. A routing failure stays pending; the next sweep retries it with the
// same scan key.
func (s *Sentinel) routeIntegrityFindings(ctx context.Context, scanID string, findings []Finding, at time.Time) {
	if s.notifier == nil || len(findings) == 0 {
		return
	}
	// Acknowledgements outlive the disposable cache. Check them for new
	// findings as well as repairs, so rebuilding the cache cannot reannounce
	// notices the operator already dismissed.
	acked, err := s.acknowledged(ctx, nil)
	if err != nil {
		log.Printf("papio: reading retraction acknowledgements: %v", err)
		return
	}
	unacked := findings[:0]
	for _, finding := range findings {
		if !acked[findingKey(finding)] {
			unacked = append(unacked, finding)
		}
	}
	findings = unacked
	if len(findings) == 0 {
		return
	}
	message := integrityNoticeMessage(findings)
	details := make([]map[string]any, 0, len(findings))
	for _, finding := range findings {
		details = append(details, map[string]any{
			"doi": finding.DOI, "nature": finding.Nature,
			"noticed_at": finding.NoticedAt.UTC().Format(time.RFC3339Nano),
			"notice_doi": finding.NoticeDOI,
		})
	}
	event := notify.Event{Kind: "library.retraction", Message: message, Count: len(findings), Detail: map[string]any{"findings": details, "scan_id": scanID}}
	intent := notify.Intent{
		EventKind: "library.retraction", Category: notify.CategoryIntegrityNotice,
		AggregateKey: scanID, Phase: notify.PhaseScan, WindowStart: at,
		ScanID: scanID, HappenedAt: at, Message: message, Detail: event,
	}
	if err := s.notifier.Route(context.WithoutCancel(ctx), intent); err != nil {
		log.Printf("papio: routing retraction notification: %v", err)
		return
	}
	s.markNotified(findings)
}

// repairPendingNotifications delivers cached notices that an earlier sweep
// published without a successful notification, without waiting for the next
// daily sweep.
func (s *Sentinel) repairPendingNotifications(ctx context.Context, cached cache) {
	if s.notifier == nil || cached.Notified == nil {
		return
	}
	pending := make([]Finding, 0)
	for key, finding := range cached.Notices {
		if cached.Notified[key] {
			continue
		}
		pending = append(pending, finding)
	}
	if len(pending) == 0 {
		return
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].DOI < pending[j].DOI })
	scanID := cached.ScanID
	if scanID == "" {
		scanID = fmt.Sprintf("scan:%d", cached.CheckedAt.UnixNano())
	}
	// Retry under the publishing sweep's identity so the ledger sees the
	// same notification across retry and crash.
	at := cached.CheckedAt
	if at.IsZero() {
		at = s.now().UTC()
	}
	s.routeIntegrityFindings(ctx, scanID, pending, at)
}

// markNotified records successful notification delivery for findings still in
// the cache. A crash between routing and this write leaves the notices
// pending, so the next sweep retries them.
func (s *Sentinel) markNotified(findings []Finding) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cached, ok := s.readCache()
	if !ok {
		return
	}
	if cached.Notified == nil {
		cached.Notified = make(map[string]bool, len(cached.Notices))
	}
	changed := false
	for _, finding := range findings {
		key := findingKey(finding)
		if _, live := cached.Notices[key]; !live || cached.Notified[key] {
			continue
		}
		cached.Notified[key] = true
		changed = true
	}
	if !changed {
		return
	}
	if err := s.writeCache(cached); err != nil {
		log.Printf("papio: recording retraction notification delivery: %v", err)
	}
}

// SnapshotItems supplies the current retraction notices for one consistent
// triage snapshot, minus the ones the user has already acknowledged. The
// notices themselves are an external metadata snapshot rather than SQLite
// state, but the acknowledgements are daemon state, so they are read inside
// the caller's snapshot transaction when one is supplied.
func (s *Sentinel) SnapshotItems(ctx context.Context, tx *sql.Tx) ([]triage.Item, error) {
	if s == nil {
		return nil, nil
	}
	// The caller may already hold the database connection. Do not wait
	// for a writer holding s.mu and waiting for that connection. Both
	// snapshots publish by atomic rename.
	dataset, cacheErr := s.inboxDataset()
	reported, reportedErr := s.readReported()
	if cacheErr != nil {
		// An existing cache that cannot be read may hide published
		// notices; report it as unavailable instead of an empty inbox.
		return nil, cacheErr
	}
	if reportedErr != nil {
		return nil, reportedErr
	}
	if len(dataset) == 0 && len(reported) == 0 {
		return nil, nil
	}
	acked, err := s.acknowledged(ctx, tx)
	if err != nil {
		return nil, err
	}
	notices := pendingNotices(dataset, reported, acked)
	findings := make([]Finding, 0, len(notices))
	for _, finding := range notices {
		findings = append(findings, finding)
	}
	sort.Slice(findings, func(i, j int) bool { return findings[i].DOI < findings[j].DOI })
	items := make([]triage.Item, 0, len(findings))
	for _, finding := range findings {
		title := strings.TrimSpace(finding.Title)
		if title == "" {
			title = "Library update notice"
		}
		nature := finding.Nature
		label := string(nature)
		if nature == problematicJournal {
			// Keep the negotiated concern carrier, but identify the journal,
			// not the article, as the subject of the warning.
			nature = NatureConcern
			label = "Problematic journal"
			title = "LibKey flagged the journal: " + title
		}
		facts := []triage.Fact{{Label: "Nature", Text: label}}
		if _, exists := reported[reportKey(finding)]; exists {
			source := "LibKey"
			if _, matched := dataset[findingKey(finding)]; matched {
				source = "Retraction Watch and LibKey"
			}
			facts = append(facts, triage.Fact{Label: "Source", Text: source})
		}
		links := []triage.Link{}
		ops := []string{"dismiss"}
		if pmid, ok := strings.CutPrefix(finding.DOI, "pmid:"); ok {
			facts = append(facts, triage.Fact{Label: "PMID", Text: pmid})
			links = append(links, triage.Link{Rel: "landing", URL: "https://pubmed.ncbi.nlm.nih.gov/" + pmid + "/"})
			ops = append(ops, "open")
		} else if !work.HasDotSegment(finding.DOI) {
			links = append(links, triage.Link{Rel: "doi", URL: "https://doi.org/" + finding.DOI})
			ops = append(ops, "open")
		}
		items = append(items, triage.Item{
			Kind:  triage.KindRetraction,
			ID:    finding.itemID(),
			Title: title,
			Facts: facts,
			Links: links,
			Ops:   ops,
			Retraction: &triage.Retraction{
				DOI: finding.DOI, Nature: string(nature), NoticedAt: finding.NoticedAt,
				NoticeDOI: finding.NoticeDOI,
			},
		})
	}
	return items, nil
}

func (f Finding) itemID() string {
	return triage.RetractionItemID(f.DOI, string(f.Nature), f.NoticeDOI)
}

// AcknowledgeRetraction clears one current notice from the inbox. It reports
// whether this call was the one that recorded the acknowledgement; a repeat is
// not an error. An unknown item, a work with no current notice, or a missing
// cache reports sql.ErrNoRows so callers can render the same conflict they
// render for a vanished watch hit. A damaged cache reports its read error
// instead, so dismissal cannot confirm removal of notices that cannot be read.
func (s *Sentinel) AcknowledgeRetraction(ctx context.Context, itemID string) (bool, error) {
	if s == nil || s.store == nil {
		return false, sql.ErrNoRows
	}
	rest, ok := strings.CutPrefix(itemID, triage.RetractionIDPrefix)
	if !ok || rest == "" {
		return false, sql.ErrNoRows
	}
	// A legacy DOI can itself contain colons.
	legacy := strings.HasPrefix(rest, "10.")
	doi := rest
	if !legacy {
		_, doi, ok = strings.Cut(rest, ":")
		if !ok || doi == "" {
			return false, sql.ErrNoRows
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	dataset, cacheErr := s.inboxDataset()
	reported, reportedErr := s.readReported()
	if cacheErr != nil {
		return false, cacheErr
	}
	if reportedErr != nil {
		return false, reportedErr
	}
	acked, err := s.acknowledged(ctx, nil)
	if err != nil {
		return false, err
	}
	target, found := pendingNotices(dataset, reported, acked)[doi]
	// A work-only retry must not advance to the next pending notice.
	// A stale notice-specific ID must never select a replacement either.
	if legacy || !found || target.itemID() != itemID {
		for key, f := range dataset {
			if f.DOI == doi && acked[key] && (legacy || f.itemID() == itemID) {
				return false, nil
			}
		}
		for _, r := range reported {
			if r.DOI == doi && r.Dismissed && (legacy || r.itemID() == itemID) {
				return false, nil
			}
		}
		if !legacy || !found {
			return false, sql.ErrNoRows
		}
	}
	if _, exists := dataset[findingKey(target)]; exists {
		if err := s.ackDataset(ctx, target); err != nil {
			return false, err
		}
	}
	id := reportKey(target)
	if r, exists := reported[id]; exists {
		r.Dismissed = true
		r.MatchedDOI = target.NoticeDOI
		reported[id] = r
		if err := s.writeReported(reported); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (s *Sentinel) ackDataset(ctx context.Context, target Finding) error {
	_, err := s.store.DB().ExecContext(ctx, `
		INSERT OR IGNORE INTO retraction_acks (doi, nature, notice_doi, acked_at)
		VALUES (?, ?, ?, ?)`,
		target.DOI, string(target.Nature), target.NoticeDOI, store.FormatTime(s.now()))
	if err != nil {
		return fmt.Errorf("retraction: acknowledge notice: %w", err)
	}
	return nil
}

// acknowledged reads the acknowledged notice keys. The snapshot transaction is
// preferred so one inbox page cannot mix pre- and post-acknowledgement state;
// callers outside a snapshot pass nil and read the writer connection.
func (s *Sentinel) acknowledged(ctx context.Context, tx *sql.Tx) (map[string]bool, error) {
	var query func(context.Context, string, ...any) (*sql.Rows, error)
	switch {
	case tx != nil:
		query = tx.QueryContext
	case s.store != nil:
		query = s.store.DB().QueryContext
	default:
		return nil, nil
	}
	rows, err := query(ctx, `SELECT doi, nature, notice_doi FROM retraction_acks`)
	if err != nil {
		return nil, fmt.Errorf("retraction: read acknowledged notices: %w", err)
	}
	defer rows.Close()
	acked := make(map[string]bool)
	for rows.Next() {
		var finding Finding
		var nature string
		if err := rows.Scan(&finding.DOI, &nature, &finding.NoticeDOI); err != nil {
			return nil, err
		}
		finding.Nature = Nature(nature)
		acked[findingKey(finding)] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return acked, nil
}

func (s *Sentinel) syncReportedDismissals(ctx context.Context, current map[string]Finding) error {
	if len(current) == 0 {
		return nil
	}
	reported, err := s.readReported()
	if err != nil {
		return err
	}
	if len(reported) != 0 {
		next := maps.Clone(reported)
		if err := s.syncDismissals(ctx, current, next); err != nil {
			return err
		}
		if !maps.Equal(next, reported) {
			return s.writeReported(next)
		}
	}
	return nil
}

// pruneAcks drops acknowledgements whose notice is no longer current, so the
// table stays bounded by the live notice set and a reissued notice is shown
// again rather than staying silently acknowledged forever. Callers hold s.mu.
func (s *Sentinel) pruneAcks(ctx context.Context, current map[string]Finding) error {
	acked, err := s.acknowledged(ctx, nil)
	if err != nil {
		return err
	}
	for key := range acked {
		if _, live := current[key]; live {
			continue
		}
		parts := strings.SplitN(key, "\x00", 3)
		if len(parts) != 3 {
			continue
		}
		if _, err := s.store.DB().ExecContext(ctx, `
			DELETE FROM retraction_acks WHERE doi = ? AND nature = ? AND notice_doi = ?`,
			parts[0], parts[1], parts[2]); err != nil {
			return fmt.Errorf("retraction: prune acknowledged notices: %w", err)
		}
	}
	return nil
}

type readyWork struct {
	DOI   string
	Title string
}

func (s *Sentinel) readyWorks(ctx context.Context) ([]readyWork, error) {
	rows, err := s.store.DB().QueryContext(ctx, `
		SELECT i.value, COALESCE(w.title, '')
		  FROM jobs j
		  JOIN work_requests w ON w.id = j.work_request_id
		  JOIN identifiers i ON i.work_request_id = j.work_request_id
		  JOIN artifacts a ON a.sha256 = j.artifact_sha256
		 WHERE j.state IN ('ready','imported') AND i.kind = 'doi'
		 ORDER BY i.value, w.title`)
	if err != nil {
		return nil, fmt.Errorf("retraction: query ready library DOIs: %w", err)
	}
	defer rows.Close()
	byDOI := make(map[string]readyWork)
	for rows.Next() {
		var raw, title string
		if err := rows.Scan(&raw, &title); err != nil {
			return nil, err
		}
		doi, err := work.NormalizeDOI(raw)
		if err != nil {
			continue
		}
		title = strings.TrimSpace(title)
		ready, exists := byDOI[doi]
		if !exists || (ready.Title == "" && title != "") {
			byDOI[doi] = readyWork{DOI: doi, Title: title}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	works := make([]readyWork, 0, len(byDOI))
	for _, ready := range byDOI {
		works = append(works, ready)
	}
	sort.Slice(works, func(i, j int) bool { return works[i].DOI < works[j].DOI })
	return works, nil
}

// libraryTruncationReporter is implemented by library listers that can report
// an incomplete enumeration.
type libraryTruncationReporter interface {
	libraryTruncated() bool
}

// libraryCountCollapseFloor is the smallest previous library count at which a
// sudden collapse reads as a torn export rather than an ordinary edit. Below
// it, a large proportional drop is unremarkable. It mirrors the holdings
// collapse floor in internal/ownershipsnapshot.
const libraryCountCollapseFloor = 20

// corpusWorks merges the ready jobs with every library DOI. A library
// enumeration failure is not fatal: the ready corpus still sweeps, and the
// caller keeps the previous notices for the unread half of the library.
func (s *Sentinel) corpusWorks(ctx context.Context) (corpus map[string]readyWork, libraryIncomplete bool, libraryCount int, libraryErr error, err error) {
	ready, err := s.readyWorks(ctx)
	if err != nil {
		return nil, false, 0, nil, err
	}
	corpus = make(map[string]readyWork, len(ready))
	for _, item := range ready {
		corpus[item.DOI] = item
	}
	if s.scope != config.RetractionScopeLibrary || s.libraryDOIs == nil {
		return corpus, false, 0, nil, nil
	}
	dois, err := s.libraryDOIs.LibraryDOIs(ctx)
	if err != nil {
		return corpus, true, 0, fmt.Errorf("retraction: enumerate library DOIs: %w", err), nil
	}
	titles, _ := s.libraryDOIs.(libraryDOITitleProvider)
	for _, raw := range dois {
		doi, err := work.NormalizeDOI(raw)
		if err != nil {
			continue
		}
		title := ""
		if titles != nil {
			title = strings.TrimSpace(titles.libraryDOITitle(doi))
		}
		if current, exists := corpus[doi]; !exists || (current.Title == "" && title != "") {
			corpus[doi] = readyWork{DOI: doi, Title: title}
		}
	}
	libraryCount = len(dois)
	if reporter, ok := s.libraryDOIs.(libraryTruncationReporter); ok {
		libraryIncomplete = reporter.libraryTruncated()
	}
	return corpus, libraryIncomplete, libraryCount, nil, nil
}

type update struct {
	Nature    Nature
	NoticeDOI string
	Title     string
}

func (s *Sentinel) lookup(ctx context.Context, corpus map[string]readyWork) (map[string][]update, error, error) {
	downloaded, sourceErr := s.downloadDataset(ctx)
	if sourceErr == nil {
		updates, rowCount, parseErr := parseDatasetFile(downloaded, corpus)
		if parseErr != nil || rowCount == 0 {
			sourceErr = fmt.Errorf("retraction: invalid Retraction Watch dataset: %w", datasetValidationError(parseErr, rowCount))
		} else if err := os.Rename(downloaded, s.datasetPath()); err != nil {
			sourceErr = fmt.Errorf("retraction: cache Retraction Watch dataset: %w", err)
		} else {
			return updates, nil, nil
		}
		_ = os.Remove(downloaded)
	}
	var updates map[string][]update
	var rowCount int
	info, cacheErr := os.Stat(s.datasetPath())
	if cacheErr == nil && info.Size() > s.maxBody {
		cacheErr = fmt.Errorf("dataset exceeds %d-byte limit", s.maxBody)
	}
	if cacheErr == nil {
		updates, rowCount, cacheErr = parseDatasetFile(s.datasetPath(), corpus)
	}
	if cacheErr != nil || rowCount == 0 {
		return nil, sourceErr, fmt.Errorf("%w; cached Retraction Watch dataset is invalid: %w", sourceErr, datasetValidationError(cacheErr, rowCount))
	}
	log.Printf("papio: Retraction Watch fetch failed; using last known-good dataset: %v", sourceErr)
	return updates, sourceErr, nil
}

// sweepStaleTemps removes dataset and cache temp files that an earlier,
// interrupted attempt left in the data directory.
func (s *Sentinel) sweepStaleTemps(start time.Time) {
	for _, pattern := range []string{".retraction-watch-*", ".retraction-cache-*"} {
		matches, err := filepath.Glob(filepath.Join(s.dataDir, pattern))
		if err != nil {
			continue
		}
		for _, path := range matches {
			info, err := os.Lstat(path)
			if err != nil || !info.Mode().IsRegular() || !info.ModTime().Before(start) {
				continue
			}
			_ = os.Remove(path)
		}
	}
}

func (s *Sentinel) downloadDataset(ctx context.Context) (string, error) {
	endpoint, err := url.Parse(s.baseURL)
	if err != nil {
		return "", errors.New("retraction: invalid configured Retraction Watch endpoint")
	}
	if s.email != "" {
		query := endpoint.Query()
		query.Set("mailto", s.email)
		endpoint.RawQuery = query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return "", fmt.Errorf("retraction: build Retraction Watch request: %w", err)
	}
	req.Header.Set("Accept", "text/csv")
	resp, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", &resolver.TemporaryError{Err: errors.New("retraction: Retraction Watch request failed")}
	}
	if resp == nil {
		return "", &resolver.TemporaryError{Err: errors.New("retraction: empty Retraction Watch response")}
	}
	if resp.Body == nil {
		return "", errors.New("retraction: Retraction Watch response body is missing")
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return "", temporaryStatus(resp)
	case resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices:
		return "", fmt.Errorf("retraction: Retraction Watch returned HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > s.maxBody {
		return "", fmt.Errorf("retraction: Retraction Watch response exceeds %d-byte limit", s.maxBody)
	}
	if contentType := strings.TrimSpace(resp.Header.Get("Content-Type")); contentType != "" {
		mediaType, _, err := mime.ParseMediaType(contentType)
		if err != nil || (mediaType != "text/csv" && mediaType != "application/csv" && mediaType != "application/octet-stream") {
			return "", fmt.Errorf("retraction: unexpected Retraction Watch content type %q", contentType)
		}
	}
	if err := os.MkdirAll(s.dataDir, 0o700); err != nil {
		return "", err
	}
	if err := os.Chmod(s.dataDir, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(s.dataDir, ".retraction-watch-*")
	if err != nil {
		return "", err
	}
	name := tmp.Name()
	keep := false
	defer func() {
		_ = tmp.Close()
		if !keep {
			_ = os.Remove(name)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return "", err
	}
	written, err := io.Copy(tmp, io.LimitReader(resp.Body, s.maxBody+1))
	if err != nil {
		return "", fmt.Errorf("retraction: read Retraction Watch response: %w", err)
	}
	if written > s.maxBody {
		return "", fmt.Errorf("retraction: Retraction Watch response exceeds %d-byte limit", s.maxBody)
	}
	if err := tmp.Sync(); err != nil {
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	keep = true
	return name, nil
}

func parseDatasetFile(path string, corpus map[string]readyWork) (map[string][]update, int, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = file.Close() }()
	if err := validateDatasetShape(file); err != nil {
		return nil, 0, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, 0, err
	}
	reader := csv.NewReader(file)
	reader.FieldsPerRecord = -1
	reader.ReuseRecord = true
	header, err := reader.Read()
	if err != nil {
		return nil, 0, err
	}
	columns := make(map[string]int, len(header))
	for i, name := range header {
		columns[strings.TrimSpace(name)] = i
	}
	required := []string{"Title", "RetractionDOI", "OriginalPaperDOI", "RetractionNature"}
	for _, name := range required {
		if _, ok := columns[name]; !ok {
			return nil, 0, fmt.Errorf("missing %q column", name)
		}
	}
	value := func(row []string, name string) string {
		index := columns[name]
		if index >= len(row) {
			return ""
		}
		return strings.TrimSpace(row[index])
	}
	updates := make(map[string][]update)
	seen := make(map[string]bool)
	rowCount := 0
	for {
		row, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, rowCount, err
		}
		nonempty := false
		for _, field := range row {
			if strings.TrimSpace(field) != "" {
				nonempty = true
				break
			}
		}
		if !nonempty {
			continue
		}
		rowCount++
		doi, err := work.NormalizeDOI(value(row, "OriginalPaperDOI"))
		if err != nil {
			continue
		}
		if _, wanted := corpus[doi]; !wanted {
			continue
		}
		nature, ok := parseNature(value(row, "RetractionNature"))
		if !ok {
			continue
		}
		noticeDOI, err := work.NormalizeDOI(value(row, "RetractionDOI"))
		if err != nil {
			noticeDOI = ""
		}
		key := doi + "\x00" + string(nature) + "\x00" + noticeDOI
		if seen[key] {
			continue
		}
		seen[key] = true
		updates[doi] = append(updates[doi], update{
			Nature: nature, NoticeDOI: noticeDOI, Title: value(row, "Title"),
		})
	}
	return updates, rowCount, nil
}

func validateDatasetShape(body io.Reader) error {
	reader := bufio.NewReaderSize(body, 64<<10)
	fieldBytes := 0
	recordBytes := 0
	columns := 1
	inQuotes := false
	atFieldStart := true
	addFieldByte := func() error {
		fieldBytes++
		if fieldBytes > maxDatasetFieldBytes {
			return fmt.Errorf("CSV field exceeds %d-byte limit", maxDatasetFieldBytes)
		}
		return nil
	}
	for {
		char, err := reader.ReadByte()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		recordBytes++
		if recordBytes > maxDatasetRecordBytes {
			return fmt.Errorf("CSV record exceeds %d-byte limit", maxDatasetRecordBytes)
		}
		if inQuotes {
			if char == '"' {
				next, peekErr := reader.Peek(1)
				if peekErr == nil && next[0] == '"' {
					if _, err := reader.ReadByte(); err != nil {
						return err
					}
					recordBytes++
					if recordBytes > maxDatasetRecordBytes {
						return fmt.Errorf("CSV record exceeds %d-byte limit", maxDatasetRecordBytes)
					}
					if err := addFieldByte(); err != nil {
						return err
					}
				} else {
					if peekErr != nil && peekErr != io.EOF {
						return peekErr
					}
					inQuotes = false
				}
				continue
			}
			if err := addFieldByte(); err != nil {
				return err
			}
			continue
		}
		switch char {
		case '"':
			if atFieldStart {
				inQuotes = true
			} else if err := addFieldByte(); err != nil {
				return err
			}
			atFieldStart = false
		case ',':
			columns++
			if columns > maxDatasetColumns {
				return fmt.Errorf("CSV record exceeds %d-column limit", maxDatasetColumns)
			}
			fieldBytes = 0
			atFieldStart = true
		case '\n':
			fieldBytes = 0
			recordBytes = 0
			columns = 1
			atFieldStart = true
		case '\r':
			next, peekErr := reader.Peek(1)
			if peekErr != nil && peekErr != io.EOF {
				return peekErr
			}
			if len(next) == 0 || next[0] != '\n' {
				if err := addFieldByte(); err != nil {
					return err
				}
				atFieldStart = false
			}
		default:
			if err := addFieldByte(); err != nil {
				return err
			}
			atFieldStart = false
		}
	}
	if inQuotes {
		return errors.New("CSV record has an unterminated quoted field")
	}
	return nil
}

func datasetValidationError(parseErr error, rowCount int) error {
	if parseErr != nil {
		return parseErr
	}
	if rowCount == 0 {
		return errors.New("dataset contains no data rows")
	}
	return nil
}

func (s *Sentinel) datasetPath() string {
	return filepath.Join(s.dataDir, datasetFileName)
}

func parseNature(value string) (Nature, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "retraction", "retracted":
		return NatureRetraction, true
	case "correction", "corrigendum", "erratum":
		return NatureCorrection, true
	case "concern", "expression of concern", "expression-of-concern":
		return NatureConcern, true
	default:
		return "", false
	}
}

func prefer(candidate, current Finding) bool {
	if candidate.Nature != current.Nature {
		return candidate.Nature == NatureRetraction || (candidate.Nature == NatureConcern && current.Nature == NatureCorrection)
	}
	return candidate.NoticeDOI < current.NoticeDOI
}

func findingKey(f Finding) string {
	return f.DOI + "\x00" + string(f.Nature) + "\x00" + f.NoticeDOI
}

func validNotices(notices map[string]Finding) map[string]Finding {
	out := make(map[string]Finding, len(notices))
	for key, finding := range notices {
		if key == findingKey(finding) && validFinding(finding) {
			out[key] = finding
		}
	}
	return out
}

func noticeKey(f Finding) string {
	if f.DOI == "" && f.NoticeDOI != "" {
		return f.NoticeDOI
	}
	return findingKey(f)
}

func validFinding(f Finding) bool {
	if _, err := work.NormalizeDOI(f.DOI); err != nil || f.DOI != strings.ToLower(f.DOI) {
		return false
	}
	if f.NoticeDOI != "" {
		if _, err := work.NormalizeDOI(f.NoticeDOI); err != nil || f.NoticeDOI != strings.ToLower(f.NoticeDOI) {
			return false
		}
	}
	return !f.NoticedAt.IsZero() && validNature(f.Nature)
}

func validNature(nature Nature) bool {
	switch nature {
	case NatureRetraction, NatureCorrection, NatureConcern:
		return true
	default:
		return false
	}
}

// integrityNoticeMessage names what one retraction scan found. A single
// finding keeps its DOI-specific identity; a whole scan reuses the shared
// integrity vocabulary in internal/notify rather than maintaining a second
// plural template. Either way the copy names the inbox, where the durable
// notices are recoverable.
func integrityNoticeMessage(findings []Finding) string {
	if len(findings) != 1 {
		return notify.ComposeMessage(notify.CategoryIntegrityNotice, len(findings), notify.Event{}, "")
	}
	return noticeMessage(findings[0])
}

func noticeMessage(f Finding) string {
	if f.NoticeDOI != "" {
		return fmt.Sprintf("Library %s notice for DOI %s (notice DOI %s) — open the papio inbox", f.Nature, f.DOI, f.NoticeDOI)
	}
	return fmt.Sprintf("Library %s notice for DOI %s — open the papio inbox", f.Nature, f.DOI)
}

type cache struct {
	Version          int                `json:"version"`
	CheckedAt        time.Time          `json:"checked_at"`
	ScanID           string             `json:"scan_id,omitempty"`
	Notices          map[string]Finding `json:"notices"`
	LastFetchError   string             `json:"last_fetch_error,omitempty"`
	LastFetchErrorAt time.Time          `json:"last_fetch_error_at,omitempty"`
	// Notified marks published notices whose integrity notification left the
	// process successfully, keyed by finding key. A missing map predates
	// delivery tracking; those notices were already surfaced through the
	// inbox, so they count as delivered and an upgrade does not resurface
	// every old notice. The key is always present in newly written caches,
	// which distinguishes "none delivered yet" from a pre-tracking cache.
	Notified map[string]bool `json:"notified"`
	// Truncated marks a sweep whose findings exceeded maxNotices, so Notices
	// is not the complete set and must never authorise removing a tag.
	Truncated bool `json:"truncated,omitempty"`
	// LibraryCount is the library DOI count of the last complete library
	// enumeration. The next sweep treats an empty or sharply collapsed
	// enumeration against it as an incomplete read, so a half-written export
	// keeps the previous notices instead of deleting them.
	LibraryCount    int                                   `json:"library_count,omitempty"`
	LibraryCollapse ownershipsnapshot.CollapseObservation `json:"library_collapse"`
}

func (s *Sentinel) cachePath() string {
	return filepath.Join(s.dataDir, cacheFileName)
}
func (s *Sentinel) recordFetchFailure(cached cache, valid bool, at time.Time, fetchErr error) {
	if !valid {
		cached = cache{Version: cacheVersion, Notices: map[string]Finding{}, Notified: map[string]bool{}}
	}
	// A future successful-sweep timestamp is not usable after a clock
	// rollback. Leave the notices intact, but let this failed attempt set the
	// retry clock instead of forcing a fetch on every maintenance pass.
	if cached.CheckedAt.After(at) {
		cached.CheckedAt = time.Time{}
	}
	cached.LastFetchError = boundedFetchError(fetchErr)
	cached.LastFetchErrorAt = at
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeCache(cached); err != nil {
		log.Printf("papio: recording Retraction Watch fetch failure: %v", err)
	}
}

func boundedFetchError(err error) string {
	if err == nil {
		return ""
	}
	const maximumRunes = 512
	message := []rune(err.Error())
	if len(message) > maximumRunes {
		message = message[:maximumRunes]
	}
	return string(message)
}

// readCache requires the caller to hold s.mu so readers cannot observe a cache
// replacement in progress.
func (s *Sentinel) readCache() (cache, bool) {
	cached, ok, _ := s.readCacheDetailed()
	return cached, ok
}

// readCacheDetailed reports why a cache is unusable. A missing file means no
// sweep has published yet and carries no error; any other failure means an
// existing cache cannot be read, which callers surface instead of an empty
// result. Writers hold s.mu across read-modify-write operations.
func (s *Sentinel) readCacheDetailed() (cache, bool, error) {
	data, err := os.ReadFile(s.cachePath())
	if err != nil {
		if os.IsNotExist(err) {
			return cache{}, false, nil
		}
		return cache{}, false, fmt.Errorf("retraction: read notice cache: %w", err)
	}
	if int64(len(data)) > maxCacheBody {
		return cache{}, false, fmt.Errorf("retraction: notice cache exceeds %d bytes", maxCacheBody)
	}
	var cached cache
	if err := decodeBoundedJSON(bytes.NewReader(data), maxCacheBody, &cached); err != nil {
		return cache{}, false, fmt.Errorf("retraction: decode notice cache: %w", err)
	}
	if cached.Version != cacheVersion {
		return cache{}, false, fmt.Errorf("retraction: notice cache version %d, want %d", cached.Version, cacheVersion)
	}
	if cached.CheckedAt.IsZero() && cached.LastFetchErrorAt.IsZero() {
		return cache{}, false, fmt.Errorf("retraction: notice cache has no sweep timestamp")
	}
	if len(cached.Notices) > maxNotices {
		return cache{}, false, fmt.Errorf("retraction: notice cache holds %d notices, limit %d", len(cached.Notices), maxNotices)
	}
	cached.Notices = validNotices(cached.Notices)
	return cached, true, nil
}

// cacheReserve leaves room for the fields fitNotices does not model: scan id,
// timestamps, fetch error, and collapse state.
const cacheReserve = 16 << 10

// fitNotices bounds notices to maxNotices entries and to a marshalled size the
// cache reader accepts, with room for a delivery marker per notice. Current
// findings are kept ahead of carried-over previous notices. It trims titles
// before dropping anything and reports whether any notice was omitted.
func fitNotices(notices map[string]Finding, current []Finding) (map[string]Finding, bool) {
	protected := make(map[string]bool, len(current))
	for _, finding := range current {
		protected[findingKey(finding)] = true
	}
	keys := make([]string, 0, len(notices))
	for key := range notices {
		keys = append(keys, key)
	}
	// Drop order: carried-over first, then by descending DOI/key.
	sort.Slice(keys, func(i, j int) bool {
		if protected[keys[i]] != protected[keys[j]] {
			return !protected[keys[i]]
		}
		return keys[i] > keys[j]
	})
	out := make(map[string]Finding, len(notices))
	for key, finding := range notices {
		out[key] = finding
	}
	truncated := false
	drop := func() {
		delete(out, keys[0])
		keys = keys[1:]
		truncated = true
	}
	for len(out) > maxNotices {
		drop()
	}
	size := func() int64 {
		notified := make(map[string]bool, len(out))
		for key := range out {
			notified[key] = true
		}
		data, err := json.Marshal(cache{Version: cacheVersion, Notices: out, Notified: notified})
		if err != nil {
			return maxCacheBody
		}
		return int64(len(data)) + cacheReserve
	}
	for _, limit := range []int{256, 0} {
		if size() <= maxCacheBody {
			break
		}
		for key, finding := range out {
			if len(finding.Title) > limit {
				finding.Title = strings.ToValidUTF8(finding.Title[:limit], "")
				out[key] = finding
			}
		}
	}
	for len(out) > 0 && size() > maxCacheBody {
		drop()
	}
	return out, truncated
}

// writeCache requires the caller to hold s.mu so replacement is atomic to
// SnapshotItems readers.
func (s *Sentinel) writeCache(cached cache) error {
	data, err := json.Marshal(cached)
	if err != nil {
		return err
	}
	// Refuse a cache readCacheDetailed would reject: replacing a good cache
	// with an unreadable one loses every published notice.
	if int64(len(data)) > maxCacheBody {
		return fmt.Errorf("retraction: notice cache would exceed %d bytes", maxCacheBody)
	}
	if len(cached.Notices) > maxNotices {
		return fmt.Errorf("retraction: notice cache would hold %d notices, limit %d", len(cached.Notices), maxNotices)
	}
	return s.replaceFile(s.cachePath(), data)
}

func decodeBoundedJSON(body io.Reader, maximum int64, destination any) error {
	if maximum <= 0 {
		return errors.New("invalid response limit")
	}
	data, err := io.ReadAll(io.LimitReader(body, maximum+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > maximum {
		return fmt.Errorf("response exceeds %d-byte limit", maximum)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			return errors.New("multiple JSON values")
		}
		return err
	}
	return nil
}

func temporaryStatus(resp *http.Response) error {
	return &resolver.TemporaryError{Err: fmt.Errorf("retraction: Crossref returned HTTP %d", resp.StatusCode), RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())}
}

func parseRetryAfter(value string, now time.Time) time.Duration {
	if seconds, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil && seconds >= 0 {
		const maxDuration = time.Duration(1<<63 - 1)
		if seconds > int64(maxDuration/time.Second) {
			return maxDuration
		}
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil && when.After(now) {
		return time.Until(when)
	}
	return 0
}
