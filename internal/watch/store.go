// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Package watch owns durable scheduled discovery watchlists and their bounded
// execution over the existing discovery, Zotio, acquisition, batch, and notify
// services.
package watch

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"papio/internal/batch"
	"papio/internal/config"
	"papio/internal/discovery"
	"papio/internal/ownership"
	"papio/internal/protocol"
	"papio/internal/store"
	"papio/internal/work"
)

const (
	DefaultPerRunCap     = 10
	MaxPerRunCap         = 50
	DisableAfterFailures = 5

	KindDiscovery = "discovery"
	KindBackfill  = "backfill"
	ModeAcquire   = "acquire"
	ModeAlert     = "alert"

	MaxCadenceHours = 87600 // 10 years; safe for time.Duration math.
)

// DigestLimitMax and DigestLimitDefault bound Store.Digest's limit parameter:
// an unspecified limit uses DigestLimitDefault and an over-large one clamps
// down to DigestLimitMax, so asking for more never returns fewer.
// Exported so internal/cli can compute the same effective
// limit the daemon will actually use — see internal/agentjson.Capped and its
// callers.
const (
	DigestLimitMax     = 500
	DigestLimitDefault = 100
)

// Filters is the persisted subset of discovery search filters that a watch may
// apply. Query and limit live on Watch so the search is always bounded by its
// per-run cap.
type Filters struct {
	YearFrom  int    `json:"year_from,omitempty"`
	YearTo    int    `json:"year_to,omitempty"`
	OAOnly    bool   `json:"oa_only,omitempty"`
	Cites     string `json:"cites,omitempty"`
	CitedBy   string `json:"cited_by,omitempty"`
	RelatedTo string `json:"related_to,omitempty"`

	// The fields below travel only on the _v2 watch methods; see Watch.V1.

	// AuthorID is an ORCID iD or an OpenAlex author ID.
	AuthorID string `json:"author_id,omitempty"`
	// SourceISSN is an ISSN or an OpenAlex source ID.
	SourceISSN string `json:"source_issn,omitempty"`
	// CitesLibrary names a [[library.sources]] entry, and CitesCollection a
	// Zotero collection key, whose papers' new citations the watch follows.
	CitesLibrary    string `json:"cites_library,omitempty"`
	CitesCollection string `json:"cites_collection,omitempty"`
	// Source pins one discovery backend. Empty searches every configured one.
	Source string `json:"source,omitempty"`
}

// Watch is one durable scheduled discovery search or library backfill.
type Watch struct {
	ID                  int64    `json:"id"`
	Label               string   `json:"label"`
	Kind                string   `json:"kind"`
	Mode                string   `json:"mode"`
	Query               string   `json:"query"`
	Filters             Filters  `json:"filters"`
	Collection          string   `json:"collection,omitempty"`
	CadenceHours        int      `json:"cadence_hours"`
	PerRunCap           int      `json:"per_run_cap"`
	Enabled             bool     `json:"enabled"`
	LastRunAt           string   `json:"last_run_at,omitempty"`
	CreatedAt           string   `json:"created_at"`
	ConsecutiveFailures int      `json:"consecutive_failures"`
	LastError           string   `json:"last_error,omitempty"`
	Tags                []string `json:"tags,omitempty"`
}

// CreateInput is the strict API and CLI input for a new watch.
type CreateInput struct {
	Label        string  `json:"label,omitempty"`
	Kind         string  `json:"kind,omitempty"`
	Mode         string  `json:"mode,omitempty"`
	Query        string  `json:"query"`
	Filters      Filters `json:"filters,omitempty"`
	Collection   string  `json:"collection,omitempty"`
	CadenceHours int     `json:"cadence_hours"`
	PerRunCap    int     `json:"per_run_cap"`
	// OnChange also runs a Zotero backfill watch soon after the library
	// changes. It is omitted when false, so an older daemon still accepts
	// every other request.
	OnChange bool `json:"on_change,omitempty"`
	// Tags arrive through TaggedCreateInput.
	Tags []string `json:"-"`
}

// IDInput names one durable watch.
type IDInput struct {
	ID int64 `json:"id"`
}

// FailureResult describes a recorded execution failure.
type FailureResult struct {
	ConsecutiveFailures int
	Disabled            bool
}

// DigestEntry is one previously unowned discovery reported by an alert watch.
type DigestEntry struct {
	WorkKey      string                `json:"work_key"`
	TitleKey     string                `json:"-"`
	Title        string                `json:"title"`
	Authors      string                `json:"authors"`
	AuthorNames  []string              `json:"-"`
	Year         int                   `json:"year"`
	DOI          string                `json:"doi,omitempty"`
	IsOA         bool                  `json:"is_oa"`
	Abstract     string                `json:"abstract,omitempty"`
	FirstSeenAt  string                `json:"first_seen_at"`
	Identifiers  *protocol.Identifiers `json:"identifiers,omitempty"`
	titleAliases []string
	// rowID is the durable watch_digest_entries id. It survives
	// RecordDigest key rewrites (title key to DOI), so alert identity keyed
	// on row IDs stays stable across upgrades where work keys move.
	rowID int64 `json:"-"`
}

const maxDigestAbstractRunes = 2000

func truncateDigestAbstract(value string) string {
	value = strings.TrimSpace(value)
	runes := 0
	for index := range value {
		if runes == maxDigestAbstractRunes {
			return value[:index]
		}
		runes++
	}
	return value
}

// ErrDigestEntryNotFound indicates a requested digest work key is absent.
var ErrDigestEntryNotFound = errors.New("watch digest entry not found")

// ErrWatchNotDisabled reports a Resume of a watch that is already enabled.
var ErrWatchNotDisabled = errors.New("watch is not disabled")

// ErrWatchRecoveryRunRequired reports a Resume of a disabled watch whose most
// recent run was a failure: no forced run has succeeded since it was disabled,
// so resuming would put a still-broken dependency back on the schedule.
var ErrWatchRecoveryRunRequired = errors.New("watch has no successful run since it was disabled")

// Store layers watch semantics over the process-wide single-writer SQLite
// handle.
type Store struct {
	S *store.Store
	// submissionMu fences removal against an in-flight acquisition submit.
	submissionMu sync.Mutex
	// triggerMu makes turning a change trigger on or off wait for the change
	// run's submission in flight. Take it after submissionMu, never before.
	triggerMu sync.Mutex
}

// NewStore creates the watch store over the existing process-wide database.
func NewStore(s *store.Store) *Store { return &Store{S: s} }

// Create persists one enabled watch.
func (s *Store) Create(ctx context.Context, input CreateInput) (*Watch, error) {
	if s == nil || s.S == nil {
		return nil, errors.New("watch store is not configured")
	}
	input, err := normalizeCreateInput(input)
	if err != nil {
		return nil, err
	}
	filters, err := json.Marshal(input.Filters)
	if err != nil {
		return nil, fmt.Errorf("encoding watch filters: %w", err)
	}
	tags, err := encodeTags(input.Tags)
	if err != nil {
		return nil, fmt.Errorf("encoding watch tags: %w", err)
	}
	tx, err := s.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("starting watch create transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	createdAt := store.Now()
	result, err := tx.ExecContext(ctx, `
		INSERT INTO watches (label, kind, mode, query, filters_json, collection, cadence_hours, per_run_cap, enabled, created_at, import_tags_json)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)`,
		input.Label, input.Kind, input.Mode, input.Query, string(filters), input.Collection, input.CadenceHours, input.PerRunCap, createdAt, tags)
	if err != nil {
		return nil, fmt.Errorf("creating watch: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("reading watch ID: %w", err)
	}
	if input.OnChange {
		if err := enableChangeTriggerTx(ctx, tx, id, createdAt); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("committing watch create: %w", err)
	}
	return s.Get(ctx, id)
}

// Get returns one watch by durable ID.
func (s *Store) Get(ctx context.Context, id int64) (*Watch, error) {
	if s == nil || s.S == nil {
		return nil, errors.New("watch store is not configured")
	}
	if id <= 0 {
		return nil, errors.New("watch id must be positive")
	}
	return scanWatch(s.S.DB().QueryRowContext(ctx, watchSelect+` WHERE id = ?`, id))
}

// List returns watches in creation order so the scheduler executes due watches
// serially and deterministically.
func (s *Store) List(ctx context.Context) ([]Watch, error) {
	if s == nil || s.S == nil {
		return nil, errors.New("watch store is not configured")
	}
	rows, err := s.S.DB().QueryContext(ctx, watchSelect+` ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("listing watches: %w", err)
	}
	defer rows.Close()
	watches := make([]Watch, 0)
	for rows.Next() {
		watch, err := scanWatch(rows)
		if err != nil {
			return nil, err
		}
		watches = append(watches, *watch)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating watches: %w", err)
	}
	return watches, nil
}

// RecordDigest stores alert-watch discoveries, retaining each identity's first
// sighting even after it has been cleared or acquired.
func (s *Store) RecordDigest(ctx context.Context, watchID int64, at time.Time, entries []DigestEntry) (int, error) {
	if s == nil || s.S == nil {
		return 0, errors.New("watch store is not configured")
	}
	if watchID <= 0 {
		return 0, errors.New("watch id must be positive")
	}
	if _, err := s.Get(ctx, watchID); err != nil {
		return 0, err
	}
	tx, err := s.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("starting watch digest transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	firstSeenAt := store.FormatTime(at)
	reported := 0
	for _, entry := range entries {
		entry, err := normalizeDigestEntry(entry)
		if err != nil {
			return 0, err
		}

		existing, duplicates, err := findDigestIdentities(ctx, tx, watchID, entry)
		if err != nil {
			return 0, err
		}
		if existing != nil {
			identifiersJSON, doi, err := mergeDigestIdentifiers(existing.identifiersJSON, entry)
			if err != nil {
				return 0, err
			}
			for _, duplicate := range duplicates {
				identifiersJSON, err = mergeDigestIdentifierJSON(identifiersJSON, duplicate.identifiersJSON, duplicate.doi)
				if err != nil {
					return 0, err
				}
			}
			workKey, err := canonicalDigestWorkKey(entry, identifiersJSON)
			if err != nil {
				return 0, err
			}
			authorsJSON, err := mergeDigestAuthors(existing.authorsJSON, entry)
			if err != nil {
				return 0, err
			}
			authors := entry.Authors
			if authors == "" {
				authors = existing.authors
			}
			firstSeenAt := existing.firstSeenAt
			consumed := existing.consumed
			for _, duplicate := range duplicates {
				if authors == "" {
					authors = duplicate.authors
				}
				if authorsJSON == "" {
					authorsJSON = duplicate.authorsJSON
				}
				if duplicate.firstSeenAt < firstSeenAt {
					firstSeenAt = duplicate.firstSeenAt
				}
				consumed = consumed || duplicate.consumed
				if _, err := tx.ExecContext(ctx, `DELETE FROM watch_digest_entries WHERE id = ?`, duplicate.id); err != nil {
					return 0, fmt.Errorf("merging duplicate watch digest identity: %w", err)
				}
			}
			// Move alert receipts to the new canonical key in the same
			// transaction that rewrites the digest row. A title-keyed receipt
			// must follow its work to the DOI key so the renamed entry stays
			// suppressed under strict matching; the old title receipt is
			// removed so a different identified work sharing the title is not
			// falsely suppressed. Consumed merges drop their receipts.
			mergedPayload, err := decodeDigestIdentifierPayload(identifiersJSON)
			if err != nil {
				return 0, err
			}
			mergedEntry := DigestEntry{WorkKey: workKey, TitleKey: entry.TitleKey, Title: entry.Title, DOI: doi}
			if mergedPayload.Identifiers != (protocol.Identifiers{}) {
				identifiers := mergedPayload.Identifiers
				mergedEntry.Identifiers = &identifiers
			}
			mergedEntry.titleAliases = append(mergedEntry.titleAliases, mergedPayload.TitleAliases...)
			if err := migrateDigestAlertReceiptsTx(ctx, tx, watchID, workKey, digestIdentityAliases(mergedEntry), consumed); err != nil {
				return 0, err
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE watch_digest_entries
				SET work_key = ?, title = ?, authors = ?, authors_json = ?, year = ?, doi = ?,
					identifiers_json = ?, is_oa = ?, abstract = ?, first_seen_at = ?, consumed = ?
				WHERE id = ?`,
				workKey, entry.Title, authors, authorsJSON, entry.Year, doi,
				identifiersJSON, entry.IsOA, entry.Abstract, firstSeenAt, consumed, existing.id,
			); err != nil {
				return 0, fmt.Errorf("migrating watch digest: %w", err)
			}
			continue
		}

		identifiersJSON, doi, err := mergeDigestIdentifiers("", entry)
		if err != nil {
			return 0, err
		}
		workKey, err := canonicalDigestWorkKey(entry, identifiersJSON)
		if err != nil {
			return 0, err
		}
		authorsJSON, err := mergeDigestAuthors("", entry)
		if err != nil {
			return 0, err
		}
		result, err := tx.ExecContext(ctx, `
			INSERT INTO watch_digest_entries
				(watch_id, work_key, title, authors, authors_json, year, doi, identifiers_json, is_oa, abstract, first_seen_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(watch_id, work_key) DO NOTHING`,
			watchID, workKey, entry.Title, entry.Authors, authorsJSON, entry.Year,
			doi, identifiersJSON, entry.IsOA, entry.Abstract, firstSeenAt)
		if err != nil {
			return 0, fmt.Errorf("recording watch digest: %w", err)
		}
		count, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		reported += int(count)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("committing watch digest: %w", err)
	}
	return reported, nil
}

// normalizeDigestEntry trims an incoming digest entry the way it is stored,
// so matching and recording see the same identity.
func normalizeDigestEntry(entry DigestEntry) (DigestEntry, error) {
	entry.WorkKey = strings.TrimSpace(entry.WorkKey)
	entry.TitleKey = strings.TrimSpace(entry.TitleKey)
	entry.Title = strings.TrimSpace(entry.Title)
	entry.Authors = strings.TrimSpace(entry.Authors)
	entry.DOI = strings.TrimSpace(entry.DOI)
	entry.Abstract = truncateDigestAbstract(entry.Abstract)
	if entry.Authors == "" && len(entry.AuthorNames) > 0 {
		entry.Authors = strings.Join(entry.AuthorNames, ", ")
	}
	if entry.WorkKey == "" || entry.Title == "" {
		return DigestEntry{}, errors.New("watch digest entry requires work_key and title")
	}
	return entry, nil
}

// KnownDigestEntries reports, aligned by index, which entries already belong
// to a digest identity of the watch — pending, cleared, or acquired — under
// the matching RecordDigest itself uses. An alert run checks it before its
// per-run cap, so a work reported once never takes a slot from a new one and
// is never reported again, however many pages or runs meet it later.
func (s *Store) KnownDigestEntries(ctx context.Context, watchID int64, entries []DigestEntry) ([]bool, error) {
	if s == nil || s.S == nil {
		return nil, errors.New("watch store is not configured")
	}
	if watchID <= 0 {
		return nil, errors.New("watch id must be positive")
	}
	known := make([]bool, len(entries))
	if len(entries) == 0 {
		return known, nil
	}
	identities, err := loadDigestIdentities(ctx, s.S.DB(), watchID)
	if err != nil {
		return nil, err
	}
	for i, entry := range entries {
		entry, err := normalizeDigestEntry(entry)
		if err != nil {
			// RecordDigest refuses this entry. Reporting it unknown leaves
			// that refusal to the run that actually records it.
			continue
		}
		existing, _ := matchDigestIdentities(identities, entry)
		known[i] = existing != nil
	}
	return known, nil
}

// SubmittedJobs reports, aligned by index, the job this watch already queued
// for each work, or "" when it queued none, regardless of arXiv version or the
// identifier set a later discovery backend supplies. Receipts retain their
// exact request IDs; identity matching uses the durable submitted/verified
// identifiers of their jobs, including pre-existing receipts. A job matches
// when it shares an identifier with the work and no identifier kind both
// know disagrees: two works with different DOIs are different works even if
// a backend gave them one OpenAlex ID. When several receipts match, the
// earliest wins.
func (s *Store) SubmittedJobs(ctx context.Context, watchID int64, requests []protocol.WorkRequest) ([]string, error) {
	if s == nil || s.S == nil {
		return nil, errors.New("watch store is not configured")
	}
	submitted := make([]string, len(requests))
	if len(requests) == 0 {
		return submitted, nil
	}
	rows, err := s.S.DB().QueryContext(ctx, `
		SELECT r.request_id, r.job_id, COALESCE(i.kind, ''), COALESCE(i.value, '')
		FROM submission_receipts r
		JOIN jobs j ON j.id = r.job_id
		LEFT JOIN identifiers i ON i.work_request_id = j.work_request_id
			AND i.provenance IN ('submitted', 'verified')
		WHERE r.request_id GLOB ?
		ORDER BY r.created_at, r.request_id`, fmt.Sprintf("watch-%d-*", watchID))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	receipts := make(map[string]string)
	// jobs keeps receipt order; each job's identifiers are grouped by kind.
	var jobs []submittedJobIdentity
	jobIndex := make(map[string]int)
	for rows.Next() {
		var requestID, jobID, kind, value string
		if err := rows.Scan(&requestID, &jobID, &kind, &value); err != nil {
			return nil, err
		}
		receipts[requestID] = jobID
		index, seen := jobIndex[jobID]
		if !seen {
			index = len(jobs)
			jobIndex[jobID] = index
			jobs = append(jobs, submittedJobIdentity{jobID: jobID, keys: map[string]map[string]struct{}{}})
		}
		if key := submissionIdentityKey(kind, value); key != "" {
			kindKey, _, _ := strings.Cut(key, ":")
			if jobs[index].keys[kindKey] == nil {
				jobs[index].keys[kindKey] = map[string]struct{}{}
			}
			jobs[index].keys[kindKey][key] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	prefix := fmt.Sprintf("watch-%d", watchID)
	for i, request := range requests {
		submitted[i] = receipts[batch.RequestID(prefix, request)]
		if submitted[i] != "" {
			continue
		}
		keys := submissionIdentityKeys(request.Identifiers)
		for _, job := range jobs {
			if job.matches(keys) {
				submitted[i] = job.jobID
				break
			}
		}
	}
	return submitted, nil
}

// submittedJobIdentity is one queued job's durable identifiers, grouped by
// kind ("doi", "arxiv", "openalex", "pmid") as normalized identity keys.
type submittedJobIdentity struct {
	jobID string
	keys  map[string]map[string]struct{}
}

// matches reports whether the job is the work named by keys: they share an
// identifier, and every kind both know agrees. A job may know several values
// of a kind (submitted and verified); the work's value must be one of them.
func (j submittedJobIdentity) matches(keys []string) bool {
	shared := false
	for _, key := range keys {
		kind, _, _ := strings.Cut(key, ":")
		known := j.keys[kind]
		if len(known) == 0 {
			continue
		}
		if _, ok := known[key]; !ok {
			return false
		}
		shared = true
	}
	return shared
}

func submissionIdentityKey(kind, value string) string {
	if kind == "openalex" {
		if normalized, err := work.NormalizeOpenAlex(value); err == nil && normalized != "" {
			return kind + ":" + normalized
		}
		return ""
	}
	if id, ok := ownership.NormalizeIdentifier(ownership.Identifier{Kind: kind, Value: value}); ok {
		return id.Key()
	}
	return ""
}

func submissionIdentityKeys(ids *protocol.Identifiers) []string {
	if ids == nil {
		return nil
	}
	keys := make([]string, 0, 4)
	for _, id := range []ownership.Identifier{
		{Kind: ownership.KindDOI, Value: ids.DOI},
		{Kind: ownership.KindArXiv, Value: ids.ArXiv},
		{Kind: "openalex", Value: ids.OpenAlex},
		{Kind: ownership.KindPMID, Value: ids.PMID},
		{Kind: ownership.KindPMCID, Value: ids.PMCID},
	} {
		if key := submissionIdentityKey(id.Kind, id.Value); key != "" {
			keys = append(keys, key)
		}
	}
	return keys
}

// Digest returns recent alert-watch discoveries, newest first.
func (s *Store) Digest(ctx context.Context, watchID int64, limit int) ([]DigestEntry, error) {
	if s == nil || s.S == nil {
		return nil, errors.New("watch store is not configured")
	}
	if watchID <= 0 {
		return nil, errors.New("watch id must be positive")
	}
	if _, err := s.Get(ctx, watchID); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = DigestLimitDefault
	}
	if limit > DigestLimitMax {
		limit = DigestLimitMax
	}
	rows, err := s.S.DB().QueryContext(ctx, `
		SELECT work_key, title, authors, authors_json, year, doi, is_oa, abstract, first_seen_at, identifiers_json
		FROM watch_digest_entries
		WHERE watch_id = ? AND consumed = 0
		ORDER BY id DESC
		LIMIT ?`, watchID, limit)
	if err != nil {
		return nil, fmt.Errorf("listing watch digest: %w", err)
	}
	defer rows.Close()
	entries := make([]DigestEntry, 0)
	for rows.Next() {
		var entry DigestEntry
		var identifiersJSON, authorsJSON string
		if err := rows.Scan(
			&entry.WorkKey, &entry.Title, &entry.Authors, &authorsJSON, &entry.Year,
			&entry.DOI, &entry.IsOA, &entry.Abstract, &entry.FirstSeenAt, &identifiersJSON,
		); err != nil {
			return nil, err
		}
		if err := decodeDigestAuthors(&entry, authorsJSON); err != nil {
			return nil, err
		}
		if err := decodeDigestIdentifiers(&entry, identifiersJSON); err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating watch digest: %w", err)
	}
	return entries, nil
}

// ClearDigest consumes every pending alert discovery for watchID.
func (s *Store) ClearDigest(ctx context.Context, watchID int64) (int, error) {
	if s == nil || s.S == nil {
		return 0, errors.New("watch store is not configured")
	}
	if watchID <= 0 {
		return 0, errors.New("watch id must be positive")
	}
	if _, err := s.Get(ctx, watchID); err != nil {
		return 0, err
	}
	result, err := s.S.DB().ExecContext(ctx, `
		UPDATE watch_digest_entries
		SET consumed = 1
		WHERE watch_id = ? AND consumed = 0`, watchID)
	if err != nil {
		return 0, fmt.Errorf("clearing watch digest: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("counting cleared watch digest entries: %w", err)
	}
	// Drop alert receipts for the consumed entries: a consumed work key never
	// returns to pending (RecordDigest preserves the consumed flag on merge),
	// so the receipts are dead weight. Clearing keeps a re-recorded identity
	// from inheriting a stale receipt if it ever becomes pending again.
	// The watch_digest_alerts table comes from migration 0057; every open
	// store has migrated past it, so no CREATE TABLE IF NOT EXISTS here.
	if _, err := s.S.DB().ExecContext(ctx, `DELETE FROM watch_digest_alerts WHERE watch_id = ?`, watchID); err != nil {
		return 0, fmt.Errorf("clearing watch digest alert receipts: %w", err)
	}
	return int(count), nil
}

// UnalertedDigestEntries returns pending (unconsumed) digest entries that have
// no durable alert receipt. The alert path routes one alert for these after
// every RecordDigest — including entries stranded by a crash or a notifier
// failure on an earlier run, which RecordDigest deduplicates to reported=0
// and would otherwise never be announced.
//
// Receipt matching is identity-aware, not an exact work_key comparison.
// RecordDigest rewrites a title-derived work_key to its canonical DOI (or
// arXiv/OpenAlex) key when a later sighting supplies the stable identifier,
// and migrates the receipt to the new key in the same transaction, so an
// exact work_key join would lose the earlier receipt and re-alert the same
// work. An entry is therefore considered alerted only when a receipt shares
// a stable identity with it — canonical key or stable identifier — never on
// a bare title overlap. A title-only receipt must not suppress a different
// identified work that happens to share the title: RecordDigest retains both
// rows when their stable IDs conflict, and a title match would hide the
// second work forever; see digestAlertReceiptSuppressesEntry.
func (s *Store) UnalertedDigestEntries(ctx context.Context, watchID int64) ([]DigestEntry, error) {
	if s == nil || s.S == nil {
		return nil, errors.New("watch store is not configured")
	}
	if watchID <= 0 {
		return nil, errors.New("watch id must be positive")
	}
	if _, err := s.Get(ctx, watchID); err != nil {
		return nil, err
	}
	rows, err := s.S.DB().QueryContext(ctx, `
		SELECT id, work_key, title, authors, authors_json, year, doi, is_oa, abstract, first_seen_at, identifiers_json
		FROM watch_digest_entries
		WHERE watch_id = ? AND consumed = 0
		ORDER BY id DESC`, watchID)
	if err != nil {
		return nil, fmt.Errorf("listing unalerted watch digest: %w", err)
	}
	defer rows.Close()
	pending := make([]DigestEntry, 0)
	for rows.Next() {
		var entry DigestEntry
		var identifiersJSON, authorsJSON string
		if err := rows.Scan(
			&entry.rowID, &entry.WorkKey, &entry.Title, &entry.Authors, &authorsJSON, &entry.Year,
			&entry.DOI, &entry.IsOA, &entry.Abstract, &entry.FirstSeenAt, &identifiersJSON,
		); err != nil {
			return nil, err
		}
		if err := decodeDigestAuthors(&entry, authorsJSON); err != nil {
			return nil, err
		}
		if err := decodeDigestIdentifiers(&entry, identifiersJSON); err != nil {
			return nil, err
		}
		pending = append(pending, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating unalerted watch digest: %w", err)
	}
	if len(pending) == 0 {
		return pending, nil
	}
	receiptRows, err := s.S.DB().QueryContext(ctx, `
		SELECT work_key FROM watch_digest_alerts WHERE watch_id = ?`, watchID)
	if err != nil {
		return nil, fmt.Errorf("listing watch digest alert receipts: %w", err)
	}
	defer receiptRows.Close()
	receipts := make([]string, 0)
	for receiptRows.Next() {
		var workKey string
		if err := receiptRows.Scan(&workKey); err != nil {
			return nil, err
		}
		receipts = append(receipts, workKey)
	}
	if err := receiptRows.Err(); err != nil {
		return nil, fmt.Errorf("iterating watch digest alert receipts: %w", err)
	}
	if len(receipts) == 0 {
		return pending, nil
	}
	entries := make([]DigestEntry, 0, len(pending))
	for _, entry := range pending {
		aliases := digestIdentityAliases(entry)
		stable := digestStableIdentityAliases(entry)
		alerted := false
		for _, receipt := range receipts {
			if digestAlertReceiptSuppressesEntry(aliases, stable, receipt) {
				alerted = true
				break
			}
		}
		if !alerted {
			entries = append(entries, entry)
		}
	}
	return entries, nil
}

// MarkDigestAlerted records durable alert receipts for digest entries whose
// alert has been routed. Callers must invoke it only after the route
// succeeds: the receipt suppresses future catch-up alerts, so recording it
// before delivery would reintroduce the loss it exists to prevent.
//
// All receipts for the one routed alert commit atomically. Writing each row
// in its own statement would leave a crash between two inserts with a
// partial receipt set: the next run would re-alert the entries still
// missing receipts, duplicating an alert that already reached the user.
func (s *Store) MarkDigestAlerted(ctx context.Context, watchID int64, workKeys []string, at time.Time) error {
	if s == nil || s.S == nil {
		return errors.New("watch store is not configured")
	}
	if watchID <= 0 {
		return errors.New("watch id must be positive")
	}
	if len(workKeys) == 0 {
		return errors.New("watch digest alert keys are required")
	}
	if _, err := s.Get(ctx, watchID); err != nil {
		return err
	}
	cleaned := make([]string, 0, len(workKeys))
	for _, workKey := range workKeys {
		workKey = strings.TrimSpace(workKey)
		if workKey == "" {
			return errors.New("watch digest alert key must not be empty")
		}
		cleaned = append(cleaned, workKey)
	}
	tx, err := s.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting watch digest alert transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	alertedAt := store.FormatTime(at)
	for _, workKey := range cleaned {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO watch_digest_alerts (watch_id, work_key, alerted_at)
			VALUES (?, ?, ?)
			ON CONFLICT(watch_id, work_key) DO NOTHING`, watchID, workKey, alertedAt); err != nil {
			return fmt.Errorf("recording watch digest alert: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing watch digest alert: %w", err)
	}
	return nil
}

// TakeDigest returns pending alert discoveries without removing them.
func (s *Store) TakeDigest(ctx context.Context, watchID int64, keys []string) ([]DigestEntry, error) {
	if s == nil || s.S == nil {
		return nil, errors.New("watch store is not configured")
	}
	if watchID <= 0 {
		return nil, errors.New("watch id must be positive")
	}
	if _, err := s.Get(ctx, watchID); err != nil {
		return nil, err
	}

	query := `
		SELECT work_key, title, authors, authors_json, year, doi, is_oa, abstract, first_seen_at, identifiers_json
		FROM watch_digest_entries
		WHERE watch_id = ? AND consumed = 0`
	args := []any{watchID}
	requested := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if key == "" {
			return nil, errors.New("watch digest key must not be empty")
		}
		requested[key] = struct{}{}
	}
	query += ` ORDER BY id DESC`

	rows, err := s.S.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("taking watch digest: %w", err)
	}
	defer rows.Close()
	candidates := make([]DigestEntry, 0)
	for rows.Next() {
		var entry DigestEntry
		var identifiersJSON, authorsJSON string
		if err := rows.Scan(
			&entry.WorkKey, &entry.Title, &entry.Authors, &authorsJSON, &entry.Year,
			&entry.DOI, &entry.IsOA, &entry.Abstract, &entry.FirstSeenAt, &identifiersJSON,
		); err != nil {
			return nil, err
		}
		if err := decodeDigestAuthors(&entry, authorsJSON); err != nil {
			return nil, err
		}
		if err := decodeDigestIdentifiers(&entry, identifiersJSON); err != nil {
			return nil, err
		}
		candidates = append(candidates, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating watch digest: %w", err)
	}
	if len(requested) == 0 {
		return candidates, nil
	}

	selected := make(map[int]struct{})
	for key := range requested {
		directMatches := make([]int, 0, 1)
		titleMatches := make([]int, 0, 1)
		for i, entry := range candidates {
			if digestEntryMatchesKey(entry, key) {
				directMatches = append(directMatches, i)
			} else if digestEntryMatchesTitle(entry, key) {
				titleMatches = append(titleMatches, i)
			}
		}
		if len(directMatches) > 0 {
			for _, i := range directMatches {
				selected[i] = struct{}{}
			}
			continue
		}
		if len(titleMatches) != 1 {
			return nil, fmt.Errorf("%w: %q", ErrDigestEntryNotFound, key)
		}
		selected[titleMatches[0]] = struct{}{}
	}
	entries := make([]DigestEntry, 0, len(selected))
	for i, entry := range candidates {
		if _, ok := selected[i]; ok {
			entries = append(entries, entry)
		}
	}
	return entries, nil
}

// ConsumeDigest marks the specified pending digest entries as consumed. Keys
// use the same identity matching as TakeDigest so callers may address a work
// by a stable identifier rather than its current canonical work key.
func (s *Store) ConsumeDigest(ctx context.Context, watchID int64, workKeys []string) (int, error) {
	if s == nil || s.S == nil {
		return 0, errors.New("watch store is not configured")
	}
	if watchID <= 0 {
		return 0, errors.New("watch id must be positive")
	}
	if len(workKeys) == 0 {
		return 0, errors.New("watch digest keys are required")
	}
	entries, err := s.TakeDigest(ctx, watchID, workKeys)
	if err != nil {
		return 0, err
	}
	tx, err := s.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("starting watch digest consume transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, entry := range entries {
		result, err := tx.ExecContext(ctx, `
			UPDATE watch_digest_entries
			SET consumed = 1
			WHERE watch_id = ? AND work_key = ? AND consumed = 0`, watchID, entry.WorkKey)
		if err != nil {
			return 0, fmt.Errorf("consuming watch digest entry: %w", err)
		}
		count, err := result.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("counting consumed watch digest entries: %w", err)
		}
		if count != 1 {
			return 0, fmt.Errorf("%w: %q", ErrDigestEntryNotFound, entry.WorkKey)
		}
		if err := deleteDigestAlertReceiptsForEntryTx(ctx, tx, watchID, entry); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("committing watch digest consume: %w", err)
	}
	return len(entries), nil
}

func (s *Store) consumeDigestEntry(ctx context.Context, watchID int64, workKey string) error {
	if s == nil || s.S == nil {
		return errors.New("watch store is not configured")
	}
	if watchID <= 0 {
		return errors.New("watch id must be positive")
	}
	workKey = strings.TrimSpace(workKey)
	if workKey == "" {
		return errors.New("watch digest key must not be empty")
	}
	tx, err := s.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting watch digest consume transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var entry DigestEntry
	var identifiersJSON, authorsJSON string
	if err := tx.QueryRowContext(ctx, `
		SELECT work_key, title, authors, authors_json, year, doi, is_oa, abstract, first_seen_at, identifiers_json
		FROM watch_digest_entries
		WHERE watch_id = ? AND work_key = ? AND consumed = 0`, watchID, workKey).Scan(
		&entry.WorkKey, &entry.Title, &entry.Authors, &authorsJSON, &entry.Year,
		&entry.DOI, &entry.IsOA, &entry.Abstract, &entry.FirstSeenAt, &identifiersJSON,
	); err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("%w: %q", ErrDigestEntryNotFound, workKey)
		}
		return fmt.Errorf("reading watch digest entry: %w", err)
	}
	if err := decodeDigestAuthors(&entry, authorsJSON); err != nil {
		return err
	}
	if err := decodeDigestIdentifiers(&entry, identifiersJSON); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE watch_digest_entries
		SET consumed = 1
		WHERE watch_id = ? AND work_key = ? AND consumed = 0`, watchID, workKey)
	if err != nil {
		return fmt.Errorf("consuming watch digest entry: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("counting consumed watch digest entries: %w", err)
	}
	if count != 1 {
		return fmt.Errorf("%w: %q", ErrDigestEntryNotFound, workKey)
	}
	if err := deleteDigestAlertReceiptsForEntryTx(ctx, tx, watchID, entry); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing watch digest consume: %w", err)
	}
	return nil
}

func (s *Store) consumeDigestEntriesTx(ctx context.Context, entries []DigestEntry, watchIDs []int64) error {
	if s == nil || s.S == nil {
		return errors.New("watch store is not configured")
	}
	tx, err := s.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting watch digest consume transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for i, entry := range entries {
		watchID := watchIDs[i]
		result, err := tx.ExecContext(ctx, `
			UPDATE watch_digest_entries
			SET consumed = 1
			WHERE watch_id = ? AND work_key = ? AND consumed = 0`, watchID, entry.WorkKey)
		if err != nil {
			return fmt.Errorf("consuming watch digest entry: %w", err)
		}
		count, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("counting consumed watch digest entries: %w", err)
		}
		if count != 1 {
			return fmt.Errorf("%w: %q", ErrDigestEntryNotFound, entry.WorkKey)
		}
		if err := deleteDigestAlertReceiptsForEntryTx(ctx, tx, watchID, entry); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing watch digest consume: %w", err)
	}
	return nil
}

type digestIdentity struct {
	id              int64
	workKey         string
	title           string
	doi             string
	identifiersJSON string
	authors         string
	authorsJSON     string
	firstSeenAt     string
	consumed        bool
	// identity is the row's matching view (work key, title, DOI, and decoded
	// identifiers), decoded once when the row is loaded.
	identity DigestEntry
}

// digestQuerier is the read surface *sql.DB and *sql.Tx share.
type digestQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func findDigestIdentities(ctx context.Context, tx *sql.Tx, watchID int64, entry DigestEntry) (*digestIdentity, []digestIdentity, error) {
	rows, err := loadDigestIdentities(ctx, tx, watchID)
	if err != nil {
		return nil, nil, err
	}
	existing, duplicates := matchDigestIdentities(rows, entry)
	return existing, duplicates, nil
}

// loadDigestIdentities reads every digest identity of a watch, consumed or
// not, oldest first — the order matchDigestIdentities relies on.
func loadDigestIdentities(ctx context.Context, querier digestQuerier, watchID int64) ([]digestIdentity, error) {
	rows, err := querier.QueryContext(ctx, `
		SELECT id, work_key, title, doi, identifiers_json, authors, authors_json, first_seen_at, consumed
		FROM watch_digest_entries
		WHERE watch_id = ?
		ORDER BY first_seen_at ASC, id ASC`, watchID)
	if err != nil {
		return nil, fmt.Errorf("finding watch digest identity: %w", err)
	}
	defer rows.Close()
	identities := make([]digestIdentity, 0)
	for rows.Next() {
		var row digestIdentity
		if err := rows.Scan(
			&row.id, &row.workKey, &row.title, &row.doi, &row.identifiersJSON, &row.authors,
			&row.authorsJSON, &row.firstSeenAt, &row.consumed,
		); err != nil {
			return nil, err
		}
		row.identity = DigestEntry{
			WorkKey: row.workKey,
			Title:   row.title,
			DOI:     row.doi,
		}
		if err := decodeDigestIdentifiers(&row.identity, row.identifiersJSON); err != nil {
			return nil, err
		}
		identities = append(identities, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating watch digest identities: %w", err)
	}
	return identities, nil
}

// matchDigestIdentities picks the stored identity an entry belongs to, plus
// any further stable-identifier matches RecordDigest merges into it. A nil
// match means the entry is a new work for this watch.
func matchDigestIdentities(rows []digestIdentity, entry DigestEntry) (*digestIdentity, []digestIdentity) {
	want := digestIdentityAliases(entry)
	wantStable := digestStableIdentityAliases(entry)
	var stableMatches []digestIdentity
	var exactMatch, match *digestIdentity
	for _, row := range rows {
		existingAliases := digestIdentityAliases(row.identity)
		if !digestIdentitiesOverlap(want, existingAliases) {
			continue
		}
		existingStable := digestStableIdentityAliases(row.identity)
		if digestStableIdentifiersConflict(entry, row.identity) {
			continue
		}
		if digestIdentitiesOverlap(wantStable, existingStable) {
			stableMatches = append(stableMatches, row)
			continue
		}
		if len(wantStable) > 0 && len(existingStable) > 0 {
			// A shared title or legacy key cannot establish that two differently
			// identified works are the same work.
			continue
		}
		if row.workKey == entry.WorkKey {
			candidate := row
			exactMatch = &candidate
			continue
		}
		if match == nil {
			candidate := row
			match = &candidate
		}
	}
	if len(stableMatches) > 0 {
		return &stableMatches[0], stableMatches[1:]
	}
	if exactMatch != nil {
		return exactMatch, nil
	}
	return match, nil
}

func digestStableIdentifiersConflict(left, right DigestEntry) bool {
	leftIDs := digestEntryIdentifiers(left)
	rightIDs := digestEntryIdentifiers(right)
	return (leftIDs.DOI != "" && rightIDs.DOI != "" && !strings.EqualFold(leftIDs.DOI, rightIDs.DOI)) ||
		(leftIDs.ArXiv != "" && rightIDs.ArXiv != "" && !strings.EqualFold(leftIDs.ArXiv, rightIDs.ArXiv)) ||
		(leftIDs.OpenAlex != "" && rightIDs.OpenAlex != "" && !strings.EqualFold(leftIDs.OpenAlex, rightIDs.OpenAlex)) ||
		(leftIDs.PMCID != "" && rightIDs.PMCID != "" && !strings.EqualFold(leftIDs.PMCID, rightIDs.PMCID)) ||
		(leftIDs.PMID != "" && rightIDs.PMID != "" && leftIDs.PMID != rightIDs.PMID)
}

func digestIdentitiesOverlap(left, right map[string]struct{}) bool {
	for alias := range left {
		if _, ok := right[alias]; ok {
			return true
		}
	}
	return false
}

func digestIdentityAliases(entry DigestEntry) map[string]struct{} {
	aliases := make(map[string]struct{})
	add := func(kind, value string) {
		value = strings.TrimSpace(value)
		if value != "" {
			aliases[kind+":"+strings.ToLower(value)] = struct{}{}
		}
	}
	addTitle := func(value string) {
		if value = normalizeDigestTitle(value); value != "" {
			aliases["title:"+value] = struct{}{}
		}
	}

	add("key", entry.WorkKey)
	addTitle(entry.TitleKey)
	addTitle(entry.Title)
	for _, titleAlias := range entry.titleAliases {
		addTitle(titleAlias)
	}
	for alias := range digestStableIdentityAliases(entry) {
		aliases[alias] = struct{}{}
	}
	if entry.Identifiers != nil {
		add("isbn", entry.Identifiers.ISBN)
	}
	return aliases
}

// digestAlertReceiptMatchesEntry reports whether a stored alert receipt
// suppresses entry. Receipts hold the canonical work_key at the time of the
// alert, but RecordDigest may later rewrite that key (title key to DOI, or
// one stable identifier to another) while the logical work stays the same.
// The receipt therefore matches when it shares any identity alias with the
// current entry: the canonical key, a normalized title, or a stable
// identifier (DOI, arXiv, OpenAlex, PMID) plus the legacy ISBN alias.
func digestAlertReceiptMatchesEntry(entryAliases map[string]struct{}, receipt string) bool {
	receipt = strings.TrimSpace(receipt)
	if receipt == "" || len(entryAliases) == 0 {
		return false
	}
	lower := strings.ToLower(receipt)
	if _, ok := entryAliases["key:"+lower]; ok {
		return true
	}
	if title := normalizeDigestTitle(receipt); title != "" {
		if _, ok := entryAliases["title:"+title]; ok {
			return true
		}
	}
	if _, ok := entryAliases["doi:"+lower]; ok {
		return true
	}
	if _, ok := entryAliases["arxiv:"+lower]; ok {
		return true
	}
	if stripped := strings.TrimPrefix(lower, "arxiv:"); stripped != lower {
		if _, ok := entryAliases["arxiv:"+stripped]; ok {
			return true
		}
	}
	if _, ok := entryAliases["openalex:"+lower]; ok {
		return true
	}
	if stripped := strings.TrimPrefix(lower, "openalex:"); stripped != lower {
		if _, ok := entryAliases["openalex:"+stripped]; ok {
			return true
		}
	}
	// OpenAlex discoveries may record a full URL in one sighting and a bare
	// identifier in another; match either form so the receipt survives.
	if strings.Contains(lower, "openalex.org/") {
		if parts := strings.Split(lower, "/"); len(parts) > 0 {
			if id := strings.TrimSpace(parts[len(parts)-1]); id != "" {
				if _, ok := entryAliases["openalex:"+id]; ok {
					return true
				}
				if _, ok := entryAliases["key:openalex:"+id]; ok {
					return true
				}
			}
		}
	}
	if _, ok := entryAliases["pmcid:"+strings.TrimPrefix(lower, "pmcid:")]; ok {
		return true
	}
	if _, ok := entryAliases["pmid:"+strings.TrimPrefix(lower, "pmid:")]; ok {
		return true
	}
	if _, ok := entryAliases["isbn:"+lower]; ok {
		return true
	}
	return false
}

// digestAlertReceiptSuppressesEntry reports whether a stored alert receipt
// keeps entry from being unalerted. Identified entries (those with a DOI,
// arXiv, or OpenAlex identifier) match only on a shared stable identity —
// canonical key or stable identifier — never on a bare title overlap. A
// title-only receipt must not suppress a different identified work that
// happens to share the title: RecordDigest retains both rows when their
// stable IDs conflict, and a title match would hide the second work forever.
// Title-only entries, which have no stable identity to share, keep the
// broader title/key matching. Title-to-stable migration is preserved by
// RecordDigest, which moves the receipt to the new canonical key in the same
// transaction that rewrites the work key.
func digestAlertReceiptSuppressesEntry(entryAliases, entryStable map[string]struct{}, receipt string) bool {
	receipt = strings.TrimSpace(receipt)
	if receipt == "" || len(entryAliases) == 0 {
		return false
	}
	if len(entryStable) == 0 {
		return digestAlertReceiptMatchesEntry(entryAliases, receipt)
	}
	lower := strings.ToLower(receipt)
	if _, ok := entryAliases["key:"+lower]; ok {
		return true
	}
	if _, ok := entryAliases["doi:"+lower]; ok {
		return true
	}
	if _, ok := entryAliases["arxiv:"+lower]; ok {
		return true
	}
	if stripped := strings.TrimPrefix(lower, "arxiv:"); stripped != lower {
		if _, ok := entryAliases["arxiv:"+stripped]; ok {
			return true
		}
	}
	if _, ok := entryAliases["openalex:"+lower]; ok {
		return true
	}
	if stripped := strings.TrimPrefix(lower, "openalex:"); stripped != lower {
		if _, ok := entryAliases["openalex:"+stripped]; ok {
			return true
		}
	}
	if strings.Contains(lower, "openalex.org/") {
		if parts := strings.Split(lower, "/"); len(parts) > 0 {
			if id := strings.TrimSpace(parts[len(parts)-1]); id != "" {
				if _, ok := entryAliases["openalex:"+id]; ok {
					return true
				}
				if _, ok := entryAliases["key:openalex:"+id]; ok {
					return true
				}
			}
		}
	}
	if _, ok := entryAliases["pmcid:"+strings.TrimPrefix(lower, "pmcid:")]; ok {
		return true
	}
	if _, ok := entryAliases["pmid:"+strings.TrimPrefix(lower, "pmid:")]; ok {
		return true
	}
	if _, ok := entryAliases["isbn:"+lower]; ok {
		return true
	}
	return false
}

// migrateDigestAlertReceiptsTx moves alert receipts from a merged digest
// identity's old keys to its new canonical key in the same transaction that
// rewrites the digest row. A title-keyed receipt must follow its work when
// RecordDigest canonicalizes the key to a DOI: without the move the renamed
// entry would re-alert under strict suppression (which ignores bare title
// overlap for identified entries), and without deleting the old title receipt
// a different identified work sharing the title would stay falsely
// suppressed. Matching uses the broad alias overlap so pre-existing orphans
// are caught; the survivors are keyed by the stable identity, so later
// same-title distinct works no longer collide. When the merged result is
// consumed the receipts are dead weight and are all removed instead.
func migrateDigestAlertReceiptsTx(ctx context.Context, tx *sql.Tx, watchID int64, newWorkKey string, mergedAliases map[string]struct{}, consumed bool) error {
	newWorkKey = strings.TrimSpace(newWorkKey)
	if newWorkKey == "" || len(mergedAliases) == 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT work_key, alerted_at FROM watch_digest_alerts WHERE watch_id = ?`, watchID)
	if err != nil {
		return fmt.Errorf("listing watch digest alert receipts: %w", err)
	}
	defer rows.Close()
	type receipt struct{ key, at string }
	matching := make([]receipt, 0)
	for rows.Next() {
		var r receipt
		if err := rows.Scan(&r.key, &r.at); err != nil {
			return err
		}
		if digestAlertReceiptMatchesEntry(mergedAliases, r.key) {
			matching = append(matching, r)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating watch digest alert receipts: %w", err)
	}
	if len(matching) == 0 {
		return nil
	}
	if consumed {
		for _, r := range matching {
			if _, err := tx.ExecContext(ctx, `DELETE FROM watch_digest_alerts WHERE watch_id = ? AND work_key = ?`, watchID, r.key); err != nil {
				return fmt.Errorf("clearing consumed watch digest alert receipt: %w", err)
			}
		}
		return nil
	}
	alreadyStored := false
	earliest := ""
	for _, r := range matching {
		if earliest == "" || r.at < earliest {
			earliest = r.at
		}
		if strings.EqualFold(strings.TrimSpace(r.key), newWorkKey) {
			alreadyStored = true
		}
	}
	if !alreadyStored {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO watch_digest_alerts (watch_id, work_key, alerted_at)
			VALUES (?, ?, ?)
			ON CONFLICT(watch_id, work_key) DO NOTHING`, watchID, newWorkKey, earliest); err != nil {
			return fmt.Errorf("migrating watch digest alert receipt: %w", err)
		}
	}
	for _, r := range matching {
		if strings.EqualFold(strings.TrimSpace(r.key), newWorkKey) {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM watch_digest_alerts WHERE watch_id = ? AND work_key = ?`, watchID, r.key); err != nil {
			return fmt.Errorf("clearing superseded watch digest alert receipt: %w", err)
		}
	}
	return nil
}

// deleteDigestAlertReceiptsForEntryTx removes every alert receipt for watchID
// that suppresses entry under identity-aware matching. Consuming an entry
// must clear not only the receipt stored under its current canonical key
// but also any older receipt stored under a previous key for the same work
// (for example a title key later rewritten to a DOI); otherwise the orphan
// would linger and could suppress a different re-recorded work that happens
// to share the old title. Callers must hold the transaction that consumed
// the entry so the consume and its receipt cleanup commit atomically.
func deleteDigestAlertReceiptsForEntryTx(ctx context.Context, tx *sql.Tx, watchID int64, entry DigestEntry) error {
	rows, err := tx.QueryContext(ctx, `SELECT work_key FROM watch_digest_alerts WHERE watch_id = ?`, watchID)
	if err != nil {
		return fmt.Errorf("listing watch digest alert receipts: %w", err)
	}
	defer rows.Close()
	receipts := make([]string, 0)
	for rows.Next() {
		var workKey string
		if err := rows.Scan(&workKey); err != nil {
			return err
		}
		receipts = append(receipts, workKey)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating watch digest alert receipts: %w", err)
	}
	if len(receipts) == 0 {
		return nil
	}
	aliases := digestIdentityAliases(entry)
	for _, receipt := range receipts {
		if !digestAlertReceiptMatchesEntry(aliases, receipt) {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM watch_digest_alerts WHERE watch_id = ? AND work_key = ?`, watchID, receipt); err != nil {
			return fmt.Errorf("clearing consumed watch digest alert receipt: %w", err)
		}
	}
	return nil
}

func digestEntryMatchesKey(entry DigestEntry, key string) bool {
	key = strings.ToLower(strings.TrimSpace(key))
	aliases := digestIdentityAliases(entry)
	if _, ok := aliases["key:"+key]; ok && !digestEntryMatchesTitle(entry, key) {
		return true
	}
	if _, ok := aliases[key]; ok {
		return true
	}
	_, ok := aliases["doi:"+key]
	return ok
}

func digestEntryMatchesTitle(entry DigestEntry, key string) bool {
	_, ok := digestIdentityAliases(entry)["title:"+normalizeDigestTitle(key)]
	return ok
}

func digestStableIdentityAliases(entry DigestEntry) map[string]struct{} {
	identifiers := digestEntryIdentifiers(entry)
	aliases := make(map[string]struct{}, 4)
	add := func(kind, value string) {
		value = strings.TrimSpace(value)
		if value != "" {
			aliases[kind+":"+strings.ToLower(value)] = struct{}{}
		}
	}
	add("doi", identifiers.DOI)
	add("arxiv", identifiers.ArXiv)
	add("openalex", identifiers.OpenAlex)
	add("pmid", identifiers.PMID)
	add("pmcid", identifiers.PMCID)
	return aliases
}

func digestEntryIdentifiers(entry DigestEntry) protocol.Identifiers {
	var identifiers protocol.Identifiers
	if entry.Identifiers != nil {
		identifiers = *entry.Identifiers
	}
	if doi := strings.TrimSpace(entry.DOI); doi != "" {
		identifiers.DOI = doi
	}
	workKey := strings.TrimSpace(entry.WorkKey)
	lowerWorkKey := strings.ToLower(workKey)
	if identifiers.ArXiv == "" && strings.HasPrefix(lowerWorkKey, "arxiv:") {
		identifiers.ArXiv = workKey[len("arxiv:"):]
	}
	if identifiers.OpenAlex == "" && strings.HasPrefix(lowerWorkKey, "openalex:") {
		identifiers.OpenAlex = workKey[len("openalex:"):]
	}
	if identifiers.PMCID == "" && strings.HasPrefix(lowerWorkKey, "pmcid:") {
		identifiers.PMCID = workKey[len("pmcid:"):]
	}
	if identifiers.PMID == "" && strings.HasPrefix(lowerWorkKey, "pmid:") {
		identifiers.PMID = workKey[len("pmid:"):]
	}
	if identifiers.DOI == "" && strings.HasPrefix(lowerWorkKey, "10.") && strings.Contains(workKey, "/") {
		identifiers.DOI = workKey
	}
	return identifiers
}

func canonicalDigestWorkKey(entry DigestEntry, identifiersJSON string) (string, error) {
	identifiers := digestEntryIdentifiers(entry)
	if identifiersJSON != "" {
		if err := json.Unmarshal([]byte(identifiersJSON), &identifiers); err != nil {
			return "", fmt.Errorf("decoding watch digest identifiers: %w", err)
		}
	}
	if doi := strings.TrimSpace(identifiers.DOI); doi != "" {
		return doi, nil
	}
	if arXiv := strings.TrimSpace(identifiers.ArXiv); arXiv != "" {
		return "arxiv:" + strings.TrimPrefix(arXiv, "arXiv:"), nil
	}
	if openAlex := strings.TrimSpace(identifiers.OpenAlex); openAlex != "" {
		return "openalex:" + strings.TrimPrefix(openAlex, "openalex:"), nil
	}
	if pmid := strings.TrimSpace(identifiers.PMID); pmid != "" {
		return "pmid:" + pmid, nil
	}
	if pmcid := strings.TrimSpace(identifiers.PMCID); pmcid != "" {
		return "pmcid:" + pmcid, nil
	}
	if titleKey := normalizeDigestTitle(entry.TitleKey); titleKey != "" {
		return titleKey, nil
	}
	if titleKey := normalizeDigestTitle(entry.Title); titleKey != "" {
		return titleKey, nil
	}
	return strings.TrimSpace(entry.WorkKey), nil
}

func normalizeDigestTitle(value string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(value))), " ")
}

type digestIdentifierPayload struct {
	protocol.Identifiers
	TitleAliases []string `json:"title_aliases,omitempty"`
}

func decodeDigestIdentifierPayload(encoded string) (digestIdentifierPayload, error) {
	var payload digestIdentifierPayload
	if encoded == "" {
		return payload, nil
	}
	if err := json.Unmarshal([]byte(encoded), &payload); err != nil {
		return digestIdentifierPayload{}, fmt.Errorf("decoding watch digest identifiers: %w", err)
	}
	return payload, nil
}

func addDigestTitleAliases(payload *digestIdentifierPayload, values ...string) {
	seen := make(map[string]struct{}, len(payload.TitleAliases)+len(values))
	aliases := make([]string, 0, len(payload.TitleAliases)+len(values))
	for _, value := range append(payload.TitleAliases, values...) {
		if value = normalizeDigestTitle(value); value != "" {
			if _, duplicate := seen[value]; !duplicate {
				seen[value] = struct{}{}
				aliases = append(aliases, value)
			}
		}
	}
	payload.TitleAliases = aliases
}

func encodeDigestIdentifierPayload(payload digestIdentifierPayload) (string, error) {
	if payload.Identifiers == (protocol.Identifiers{}) && len(payload.TitleAliases) == 0 {
		return "", nil
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("encoding watch digest identifiers: %w", err)
	}
	return string(encoded), nil
}

func mergeDigestIdentifiers(existingJSON string, entry DigestEntry) (string, string, error) {
	payload, err := decodeDigestIdentifierPayload(existingJSON)
	if err != nil {
		return "", "", err
	}
	incoming := digestEntryIdentifiers(entry)
	if incoming.DOI != "" {
		payload.DOI = incoming.DOI
	}
	if incoming.PMID != "" {
		payload.PMID = incoming.PMID
	}
	if incoming.PMCID != "" {
		payload.PMCID = incoming.PMCID
	}
	if incoming.ArXiv != "" {
		payload.ArXiv = incoming.ArXiv
	}
	if incoming.ISBN != "" {
		payload.ISBN = incoming.ISBN
	}
	if incoming.OpenAlex != "" {
		payload.OpenAlex = incoming.OpenAlex
	}
	addDigestTitleAliases(&payload, entry.TitleKey, entry.Title)
	encoded, err := encodeDigestIdentifierPayload(payload)
	if err != nil {
		return "", "", err
	}
	return encoded, payload.DOI, nil
}

func mergeDigestIdentifierJSON(existingJSON, incomingJSON, incomingDOI string) (string, error) {
	existing, err := decodeDigestIdentifierPayload(existingJSON)
	if err != nil {
		return "", err
	}
	incoming, err := decodeDigestIdentifierPayload(incomingJSON)
	if err != nil {
		return "", err
	}
	if incoming.DOI == "" {
		incoming.DOI = incomingDOI
	}
	if existing.DOI == "" {
		existing.DOI = incoming.DOI
	}
	if existing.PMID == "" {
		existing.PMID = incoming.PMID
	}
	if existing.PMCID == "" {
		existing.PMCID = incoming.PMCID
	}
	if existing.ArXiv == "" {
		existing.ArXiv = incoming.ArXiv
	}
	if existing.ISBN == "" {
		existing.ISBN = incoming.ISBN
	}
	if existing.OpenAlex == "" {
		existing.OpenAlex = incoming.OpenAlex
	}
	addDigestTitleAliases(&existing, incoming.TitleAliases...)
	return encodeDigestIdentifierPayload(existing)
}

func mergeDigestAuthors(existingJSON string, entry DigestEntry) (string, error) {
	authors := entry.AuthorNames
	if len(authors) == 0 && strings.TrimSpace(entry.Authors) == "" {
		return existingJSON, nil
	}
	if len(authors) == 0 {
		for _, author := range strings.Split(entry.Authors, ",") {
			if author = strings.TrimSpace(author); author != "" {
				authors = append(authors, author)
			}
		}
	}
	encoded, err := json.Marshal(authors)
	if err != nil {
		return "", fmt.Errorf("encoding watch digest authors: %w", err)
	}
	return string(encoded), nil
}

func decodeDigestAuthors(entry *DigestEntry, encoded string) error {
	if encoded == "" {
		for _, author := range strings.Split(entry.Authors, ",") {
			if author = strings.TrimSpace(author); author != "" {
				entry.AuthorNames = append(entry.AuthorNames, author)
			}
		}
		return nil
	}
	if err := json.Unmarshal([]byte(encoded), &entry.AuthorNames); err != nil {
		return fmt.Errorf("decoding watch digest authors: %w", err)
	}
	return nil
}

func decodeDigestIdentifiers(entry *DigestEntry, encoded string) error {
	payload, err := decodeDigestIdentifierPayload(encoded)
	if err != nil {
		return err
	}
	entry.titleAliases = append(entry.titleAliases, payload.TitleAliases...)
	if payload.Identifiers != (protocol.Identifiers{}) {
		identifiers := payload.Identifiers
		entry.Identifiers = &identifiers
	}
	return nil
}

// Remove permanently deletes a watch. Existing acquisition jobs and manifests
// remain durable history; only future scheduling is removed.
func (s *Store) Remove(ctx context.Context, id int64) error {
	if s == nil || s.S == nil {
		return errors.New("watch store is not configured")
	}
	if id <= 0 {
		return errors.New("watch id must be positive")
	}
	s.submissionMu.Lock()
	defer s.submissionMu.Unlock()
	result, err := s.S.DB().ExecContext(ctx, `DELETE FROM watches WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("removing watch: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// ErrWatchDigestPending refuses a watch removal that would delete unreviewed
// digest works. The caller must confirm the discard (or clear the digest)
// and retry: removal without that confirmation would silently drop works an
// alert run recorded between the caller's check and the delete.
var ErrWatchDigestPending = errors.New("watch has pending digest works; rerun with confirmation that those works are discarded too")

// RemoveIfNoPendingDigest deletes a watch only when it holds no pending
// (unconsumed) digest works, checking and deleting in one transaction so a
// concurrent alert run cannot record new works in between. When discard is
// false and pending works exist, the watch stays and the returned error wraps
// ErrWatchDigestPending with the pending count. When discard is true, pending
// works are deleted with the watch, exactly as Remove does.
func (s *Store) RemoveIfNoPendingDigest(ctx context.Context, id int64, discard bool) error {
	if s == nil || s.S == nil {
		return errors.New("watch store is not configured")
	}
	if id <= 0 {
		return errors.New("watch id must be positive")
	}
	s.submissionMu.Lock()
	defer s.submissionMu.Unlock()
	return s.removeIfNoPendingDigestLocked(ctx, id, discard, "")
}

// removeIfNoPendingDigestLocked is the shared body; the caller holds
// submissionMu.
func (s *Store) removeIfNoPendingDigestLocked(ctx context.Context, id int64, discard bool, revision string) error {
	tx, err := s.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting watch remove transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if !discard {
		var watchID, pending int64
		var ids string
		err := tx.QueryRowContext(ctx, pendingDigestSQL+" AND watch_id = ? GROUP BY watch_id", id).Scan(&watchID, &pending, &ids)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("reading pending watch digest: %w", err)
		}
		if (pending == 0 && revision != "") || (pending != 0 && revision != digestRevision(ids)) {
			return fmt.Errorf("%w: %d pending digest work(s)", ErrWatchDigestPending, pending)
		}
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM watches WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("removing watch: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return sql.ErrNoRows
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing watch remove: %w", err)
	}
	return nil
}

// Due returns enabled watches whose previous attempt is at least one cadence
// old. New watches and watches with a future last_run_at are immediately due.
func (s *Store) Due(ctx context.Context, now time.Time) ([]Watch, error) {
	watches, err := s.List(ctx)
	if err != nil {
		return nil, err
	}
	due := make([]Watch, 0, len(watches))
	for _, watch := range watches {
		if !watch.Enabled {
			continue
		}
		if watch.LastRunAt == "" {
			due = append(due, watch)
			continue
		}
		lastRun, err := time.Parse(time.RFC3339Nano, watch.LastRunAt)
		if err != nil {
			// A single corrupt/legacy last_run_at (schema drift, manual DB
			// edit, or a future writer) must not abort the whole sweep and
			// silently halt every other enabled watch. Isolate the bad row:
			// skip it and record an operator-visible diagnostic. A later forced
			// run rewrites a valid timestamp and clears the annotation.
			s.recordCorruptLastRun(ctx, watch.ID, watch.LastRunAt, err)
			continue
		}
		if lastRun.After(now) || !lastRun.Add(time.Duration(watch.CadenceHours)*time.Hour).After(now) {
			due = append(due, watch)
		}
	}
	return due, nil
}

// recordCorruptLastRun best-effort annotates a watch whose stored last_run_at
// could not be parsed so the fault surfaces via `watch list` instead of
// silently halting scheduling. It never returns an error: Due has already
// isolated the row from the sweep, and a diagnostic write must not itself abort
// scheduling of the remaining healthy watches.
func (s *Store) recordCorruptLastRun(ctx context.Context, id int64, value string, cause error) {
	if s == nil || s.S == nil {
		return
	}
	message := storedError(fmt.Errorf("unparseable last_run_at %q: %w", value, cause))
	_, _ = s.S.DB().ExecContext(ctx, `UPDATE watches SET last_error = ? WHERE id = ?`, message, id)
}

// MarkRun records a successful (including zero-new-work) execution and resets
// its consecutive failure counter.
func (s *Store) MarkRun(ctx context.Context, id int64, at time.Time) error {
	if s == nil || s.S == nil {
		return errors.New("watch store is not configured")
	}
	result, err := s.S.DB().ExecContext(ctx, `
		UPDATE watches
		SET last_run_at = ?, consecutive_failures = 0, last_error = ''
		WHERE id = ?`, store.FormatTime(at), id)
	if err != nil {
		return fmt.Errorf("recording watch run: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// MarkDegradedRun records a partially successful submission batch. It advances
// the cadence and resets consecutive complete-run failures while retaining the
// bounded failure count for the user to inspect.
func (s *Store) MarkDegradedRun(ctx context.Context, id int64, at time.Time, failed, total int) error {
	if s == nil || s.S == nil {
		return errors.New("watch store is not configured")
	}
	if failed < 1 || total < failed {
		return errors.New("invalid degraded watch run counts")
	}
	result, err := s.S.DB().ExecContext(ctx, `
		UPDATE watches
		SET last_run_at = ?, consecutive_failures = 0, last_error = ?
		WHERE id = ?`,
		store.FormatTime(at),
		fmt.Sprintf("%d of %d watch submissions failed", failed, total), id)
	if err != nil {
		return fmt.Errorf("recording degraded watch run: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// MarkPartialRun records a discovery scan that did not finish: some backends
// failed while others answered, or the bounded deeper scan stopped with
// results left unread (page limit reached, a result window a backend will not
// page past, a backend that cannot page). Like MarkDegradedRun it advances
// the cadence and resets consecutive complete-run failures — the healthy
// results stand and must not be rediscovered — but it names each reason in
// last_error so an incomplete scan is never mistaken for a clean success. A
// persistently dead backend keeps the watch degraded rather than disabling
// discoveries that still work.
func (s *Store) MarkPartialRun(ctx context.Context, id int64, at time.Time, detail string) error {
	if s == nil || s.S == nil {
		return errors.New("watch store is not configured")
	}
	if strings.TrimSpace(detail) == "" {
		return errors.New("partial watch run requires detail")
	}
	result, err := s.S.DB().ExecContext(ctx, `
		UPDATE watches
		SET last_run_at = ?, consecutive_failures = 0, last_error = ?
		WHERE id = ?`,
		store.FormatTime(at),
		"discovery scan incomplete: "+storedError(errors.New(detail)), id)
	if err != nil {
		return fmt.Errorf("recording partial watch run: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// RecordAlertUndelivered names an undelivered watch alert in last_error after
// the run's scan was recorded healthy, keeping any partial-scan detail that
// MarkPartialRun stored. It leaves consecutive_failures and enabled alone: a
// webhook outage is not a discovery failure.
func (s *Store) RecordAlertUndelivered(ctx context.Context, id int64, alertErr error) error {
	if s == nil || s.S == nil {
		return errors.New("watch store is not configured")
	}
	if _, err := s.S.DB().ExecContext(ctx, `
		UPDATE watches
		SET last_error = CASE WHEN last_error = '' THEN ? ELSE ? || '; ' || last_error END
		WHERE id = ?`,
		storedError(alertErr), storedError(alertErr), id); err != nil {
		return fmt.Errorf("recording undelivered watch alert: %w", err)
	}
	return nil
}

// RecordFailure records an execution failure as an attempted run. The fifth
// consecutive failure disables the watch so periodic scheduling cannot loop
// indefinitely on a broken dependency. Only Resume, after a successful forced
// run, puts a disabled watch back on the schedule.
func (s *Store) RecordFailure(ctx context.Context, id int64, at time.Time, runErr error) (FailureResult, error) {
	if s == nil || s.S == nil {
		return FailureResult{}, errors.New("watch store is not configured")
	}
	if runErr == nil {
		return FailureResult{}, errors.New("watch failure requires an error")
	}
	tx, err := s.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return FailureResult{}, fmt.Errorf("starting watch failure transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var failures int
	var enabled bool
	if err := tx.QueryRowContext(ctx, `SELECT consecutive_failures, enabled FROM watches WHERE id = ?`, id).Scan(&failures, &enabled); err != nil {
		return FailureResult{}, err
	}
	failures++
	newEnabled := enabled && failures < DisableAfterFailures
	disabled := enabled && !newEnabled
	if _, err := tx.ExecContext(ctx, `
		UPDATE watches
		SET last_run_at = ?, consecutive_failures = ?, last_error = ?, enabled = ?
		WHERE id = ?`,
		store.FormatTime(at), failures, storedError(runErr), newEnabled, id); err != nil {
		return FailureResult{}, fmt.Errorf("recording watch failure: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return FailureResult{}, fmt.Errorf("committing watch failure: %w", err)
	}
	return FailureResult{ConsecutiveFailures: failures, Disabled: disabled}, nil
}

// Resume re-enables a watch that RecordFailure disabled, keeping its ID, query,
// and digest history. It refuses unless a forced run has succeeded since the
// watch was disabled. Disabling leaves consecutive_failures at
// DisableAfterFailures or more, and only a run that the scheduler itself treats
// as healthy (MarkRun, MarkPartialRun, or MarkDegradedRun) resets it to zero,
// so a disabled watch with zero consecutive failures has recovered and a
// disabled watch with any failures has not. The guard and the re-enable are one
// conditional UPDATE, so a failure recorded concurrently cannot slip between
// the check and the write. The recovery run's last_run_at stays, so the watch
// next becomes due one cadence after that run.
func (s *Store) Resume(ctx context.Context, id int64) (*Watch, error) {
	if s == nil || s.S == nil {
		return nil, errors.New("watch store is not configured")
	}
	if id <= 0 {
		return nil, errors.New("watch id must be positive")
	}
	result, err := s.S.DB().ExecContext(ctx, `
		UPDATE watches
		SET enabled = 1, consecutive_failures = 0
		WHERE id = ? AND enabled = 0 AND consecutive_failures = 0`, id)
	if err != nil {
		return nil, fmt.Errorf("resuming watch: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	current, err := s.Get(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("watch %d not found: %w", id, sql.ErrNoRows)
	}
	if err != nil {
		return nil, err
	}
	if count == 1 {
		return current, nil
	}
	if current.Enabled {
		return nil, ErrWatchNotDisabled
	}
	return nil, ErrWatchRecoveryRunRequired
}

// SourceCoverage is one discovery source's deeper-scan position for a watch.
// NextToken is the opaque discovery continuation the next run's deeper scan
// resumes from; empty restarts it right after the first page. State is the
// discovery.PageState the walk last stopped on. It is daemon-internal
// scheduling state and never part of the watch IPC contract.
type SourceCoverage struct {
	Source    string
	NextToken string
	State     string
	UpdatedAt string
}

// ScanCoverage returns the stored deeper-scan position of every source the
// watch has scanned, keyed by source name. A source without a row has never
// been scanned past its first page.
func (s *Store) ScanCoverage(ctx context.Context, watchID int64) (map[string]SourceCoverage, error) {
	if s == nil || s.S == nil {
		return nil, errors.New("watch store is not configured")
	}
	if watchID <= 0 {
		return nil, errors.New("watch id must be positive")
	}
	rows, err := s.S.DB().QueryContext(ctx, `
		SELECT source, next_token, state, updated_at
		FROM watch_scan_coverage
		WHERE watch_id = ?`, watchID)
	if err != nil {
		return nil, fmt.Errorf("reading watch scan coverage: %w", err)
	}
	defer rows.Close()
	coverage := make(map[string]SourceCoverage)
	for rows.Next() {
		var row SourceCoverage
		if err := rows.Scan(&row.Source, &row.NextToken, &row.State, &row.UpdatedAt); err != nil {
			return nil, err
		}
		coverage[row.Source] = row
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating watch scan coverage: %w", err)
	}
	return coverage, nil
}

// SaveScanCoverage stores the deeper-scan position of each given source in
// one transaction, so a run never keeps one source's advance while losing
// another's. Sources not named keep their stored position.
func (s *Store) SaveScanCoverage(ctx context.Context, watchID int64, at time.Time, coverage []SourceCoverage) error {
	if s == nil || s.S == nil {
		return errors.New("watch store is not configured")
	}
	if watchID <= 0 {
		return errors.New("watch id must be positive")
	}
	if len(coverage) == 0 {
		return nil
	}
	tx, err := s.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting watch scan coverage transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	updatedAt := store.FormatTime(at)
	for _, row := range coverage {
		source := strings.TrimSpace(row.Source)
		state := strings.TrimSpace(row.State)
		if source == "" || state == "" {
			return errors.New("watch scan coverage requires source and state")
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO watch_scan_coverage (watch_id, source, next_token, state, updated_at)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(watch_id, source) DO UPDATE SET
				next_token = excluded.next_token, state = excluded.state, updated_at = excluded.updated_at`,
			watchID, source, row.NextToken, state, updatedAt); err != nil {
			return fmt.Errorf("saving watch scan coverage: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing watch scan coverage: %w", err)
	}
	return nil
}

const watchSelect = `
	SELECT id, label, kind, mode, query, filters_json, collection, cadence_hours, per_run_cap,
	       enabled, COALESCE(last_run_at, ''), created_at, consecutive_failures, last_error, import_tags_json
	FROM watches`

type watchScanner interface {
	Scan(...any) error
}

func scanWatch(scanner watchScanner) (*Watch, error) {
	var watch Watch
	var filters, tags string
	if err := scanner.Scan(
		&watch.ID, &watch.Label, &watch.Kind, &watch.Mode, &watch.Query, &filters, &watch.Collection,
		&watch.CadenceHours, &watch.PerRunCap, &watch.Enabled, &watch.LastRunAt,
		&watch.CreatedAt, &watch.ConsecutiveFailures, &watch.LastError, &tags,
	); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(filters), &watch.Filters); err != nil {
		return nil, fmt.Errorf("decoding watch %d filters: %w", watch.ID, err)
	}
	if err := json.Unmarshal([]byte(tags), &watch.Tags); err != nil {
		return nil, fmt.Errorf("decoding watch %d tags: %w", watch.ID, err)
	}
	return &watch, nil
}

func (filters Filters) citationSnowballCount() int {
	count := 0
	for _, doi := range []string{filters.Cites, filters.CitedBy, filters.RelatedTo, filters.CitesLibrary, filters.CitesCollection} {
		if strings.TrimSpace(doi) != "" {
			count++
		}
	}
	return count
}

func normalizeCitationSnowballFilters(filters *Filters) error {
	for _, seed := range []struct {
		name  string
		value *string
	}{
		{name: "cites", value: &filters.Cites},
		{name: "cited_by", value: &filters.CitedBy},
		{name: "related_to", value: &filters.RelatedTo},
	} {
		if strings.TrimSpace(*seed.value) == "" {
			*seed.value = ""
			continue
		}
		if pmid := discovery.CitationPMID(*seed.value); pmid != "" {
			if filters.Source != "" && filters.Source != config.SourcePubMed {
				return invalidInput("a PMID citation seed requires the pubmed discovery source")
			}
			filters.Source = config.SourcePubMed
			*seed.value = "pmid:" + pmid
			continue
		}
		doi, err := work.NormalizeDOI(*seed.value)
		if err != nil {
			return invalidInput("watch invalid DOI for %s: %v", seed.name, err)
		}
		*seed.value = doi
	}
	return nil
}

func watchSnowballLabel(filters Filters) string {
	switch {
	case filters.Cites != "":
		return "cites: " + filters.Cites
	case filters.CitedBy != "":
		return "cited by: " + filters.CitedBy
	default:
		return "related to: " + filters.RelatedTo
	}
}

func normalizeCreateInput(input CreateInput) (CreateInput, error) {
	input.Kind = strings.TrimSpace(input.Kind)
	input.Mode = strings.TrimSpace(input.Mode)
	input.Query = strings.TrimSpace(input.Query)
	input.Label = strings.TrimSpace(input.Label)
	input.Collection = strings.TrimSpace(input.Collection)
	if err := protocol.ValidateTags("--tag", input.Tags); err != nil {
		return CreateInput{}, invalidInput("%v", err)
	}
	input.Tags = protocol.NormalizeTags(input.Tags)
	if input.Kind == "" {
		input.Kind = KindDiscovery
	}
	if input.Mode == "" {
		input.Mode = ModeAcquire
	}
	if input.Kind != KindDiscovery && input.Kind != KindBackfill {
		return CreateInput{}, invalidInput("unknown watch kind %q", input.Kind)
	}
	if input.Mode != ModeAcquire && input.Mode != ModeAlert {
		return CreateInput{}, invalidInput("unknown watch mode %q", input.Mode)
	}
	if input.CadenceHours <= 0 {
		return CreateInput{}, invalidInput("--cadence must be at least 1 hour")
	}
	if input.CadenceHours > MaxCadenceHours {
		return CreateInput{}, invalidInput("--cadence must be 1-%d hours", MaxCadenceHours)
	}
	if input.PerRunCap == 0 {
		input.PerRunCap = DefaultPerRunCap
	}
	if input.PerRunCap < 1 || input.PerRunCap > MaxPerRunCap {
		return CreateInput{}, invalidInput("--limit-per-run must be 1-%d", MaxPerRunCap)
	}
	if input.Filters.YearFrom < 0 || input.Filters.YearTo < 0 {
		return CreateInput{}, invalidInput("--year-from and --year-to cannot be negative")
	}
	if input.Filters.YearFrom > 0 && input.Filters.YearTo > 0 && input.Filters.YearFrom > input.Filters.YearTo {
		return CreateInput{}, invalidInput("--year-from cannot exceed --year-to")
	}
	input.Filters.Source = strings.TrimSpace(input.Filters.Source)
	if err := normalizeCitationSnowballFilters(&input.Filters); err != nil {
		return CreateInput{}, err
	}
	if input.Filters.Source != "" {
		backends := config.SourcesInRole(config.RoleDiscoveryBackend)
		if !slices.Contains(backends, input.Filters.Source) {
			return CreateInput{}, invalidInput("unknown discovery source %q (valid: %s)", input.Filters.Source, strings.Join(backends, ", "))
		}
	}
	if input.OnChange && input.Kind != KindBackfill {
		return CreateInput{}, invalidInput("--on-change requires --kind backfill")
	}
	if err := normalizeFollowFilters(&input.Filters); err != nil {
		return CreateInput{}, err
	}
	switch input.Kind {
	case KindDiscovery:
		snowballCount := input.Filters.citationSnowballCount()
		if input.Query == "" && snowballCount == 0 && !input.Filters.hasFollowTarget() {
			return CreateInput{}, invalidInput("watch query is required unless a citation snowball seed or follow target is supplied")
		}
		if snowballCount > 1 && input.Filters.citesSet() {
			return CreateInput{}, invalidInput("watch supports exactly one citation target: one paper, one library source or one Zotero collection")
		}
		// Unless they pin one, watches search every discovery source, so they must use the
		// common Semantic Scholar/OpenAlex snowball subset to avoid failing every
		// scheduled tick when Semantic Scholar is configured.
		if snowballCount > 1 {
			return CreateInput{}, invalidInput("watch supports exactly one citation snowball seed")
		}
		if input.Filters.RelatedTo != "" && input.Filters.Source != config.SourcePubMed {
			return CreateInput{}, invalidInput("watch related_to is unsupported without --source pubmed or a PMID seed")
		}
		if input.Query != "" && snowballCount != 0 && input.Filters.Source != discovery.SourceOpenAlex && input.Filters.Source != config.SourcePubMed {
			return CreateInput{}, invalidInput("watch query cannot be combined with a citation snowball unless the source is openalex or pubmed")
		}
		if snowballCount != 0 && input.Filters.Source == config.SourceArXiv {
			return CreateInput{}, invalidInput("discovery source %s does not support citation snowballs", input.Filters.Source)
		}
		if input.Label == "" {
			if input.Query != "" {
				input.Label = input.Query
			} else {
				input.Label = watchTargetLabel(input.Filters)
			}
		}
		if input.Collection == "" {
			if input.Query != "" {
				input.Collection = input.Query
			} else {
				input.Collection = watchTargetLabel(input.Filters)
			}
		}
	case KindBackfill:
		if input.Query != "" {
			return CreateInput{}, invalidInput("backfill watch does not accept a query")
		}
		if input.Filters != (Filters{}) {
			return CreateInput{}, invalidInput("backfill watch does not accept filters")
		}
		if input.Mode != ModeAcquire {
			return CreateInput{}, invalidInput("backfill watch mode must be acquire")
		}
		if input.Label == "" {
			input.Label = "backfill"
			if input.Collection != "" {
				input.Label += ": " + input.Collection
			}
		}
	}
	return input, nil
}

func storedError(err error) string {
	message := strings.TrimSpace(err.Error())
	message = strings.ReplaceAll(message, "\r", " ")
	message = strings.ReplaceAll(message, "\n", " ")
	if len(message) > 500 {
		message = message[:500]
	}
	if message == "" {
		return "watch execution failed"
	}
	return message
}
