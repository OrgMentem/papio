// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package job

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"papio/internal/store"
)

// PublisherFirstEventKind records the one publisher-first DOI offer a job
// receives. Its presence makes the offer one-shot across rediscovery passes
// and daemon restarts, and it starts a fresh drive epoch for the DOI route.
const PublisherFirstEventKind = "handoff.publisher_first"

// LibraryFirstEventKind records that route memory put the institution's
// library route before the publisher for this job. Its detail names the
// adapter whose publisher route is the fallback and the memory key, so the
// fallback needs no second selection. It is one-shot like
// PublisherFirstEventKind, and the two exclude each other as a first route.
const LibraryFirstEventKind = "handoff.library_first"

// LibraryFirstFallbackReason is the job.retry_requested reason recorded when
// a library-first job's library route refused and the publisher route takes
// over. The new attempt gives the publisher route its own candidate, safety
// domain and drive epoch.
const LibraryFirstFallbackReason = "library_first_fallback"

// noEntitlementRequeueEventKind is the durable record that the
// institutional route proved empty for a job (app.institutionalRouteExhausted
// and the bridge read it by this name).
const noEntitlementRequeueEventKind = "browser.no_entitlement_requeue"

// Witness routes. A witness row is evidence for route memory only while its
// job holds a validated main artifact.
const (
	routeWitnessPublisherFirst      = "publisher_first"
	routeWitnessLibraryAfterRefusal = "library_after_publisher_refusal"
)

// publisherRefusalOutcome is the provider outcome that proves the publisher
// refused the institution. Other publisher failures (a page papio could not
// drive, a wrong work) say nothing about access and teach route memory
// nothing.
const publisherRefusalOutcome = "no_entitlement"

// RouteMemoryKey scopes route memory: one institution profile (its configured
// name, "default" for the unnamed profile) and one DOI registrant prefix.
type RouteMemoryKey struct {
	Profile   string
	DOIPrefix string
}

// NewRouteMemoryKey builds the key for a job's resolver profile name and DOI
// registrant prefix. It reports false when the prefix is not a registrant
// prefix ("10.<digits>"), so such a job gets no route memory.
func NewRouteMemoryKey(resolver, doiPrefix string) (RouteMemoryKey, bool) {
	profile := strings.TrimSpace(resolver)
	if profile == "" {
		profile = "default"
	}
	key := RouteMemoryKey{Profile: profile, DOIPrefix: doiPrefix}
	return key, key.valid()
}

func (k RouteMemoryKey) valid() bool {
	if len(k.Profile) == 0 || len(k.Profile) > 256 {
		return false
	}
	if len(k.DOIPrefix) < 4 || len(k.DOIPrefix) > 64 ||
		!strings.HasPrefix(k.DOIPrefix, "10.") {
		return false
	}
	for _, c := range k.DOIPrefix[3:] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// LibraryFirst reports whether route memory puts the library route first for
// key: the newest witness whose job holds a validated main artifact records
// a library route that followed a publisher refusal. A newer validated
// publisher-first witness clears it. The read uses the witness index, never
// job history.
func (js *Store) LibraryFirst(ctx context.Context, key RouteMemoryKey) (bool, error) {
	if !key.valid() {
		return false, nil
	}
	var route string
	err := js.S.DB().QueryRowContext(ctx, `SELECT w.route FROM route_memory_witnesses w
		JOIN jobs j ON j.id = w.job_id
		JOIN job_artifacts a ON a.job_id = w.job_id AND a.role = 'main' AND a.artifact_sha256 = j.artifact_sha256
		WHERE w.institution_profile = ? AND w.doi_prefix = ? AND a.identity_result IN ('pass','user_confirmed')
		ORDER BY a.created_at DESC, w.job_id DESC LIMIT 1`, key.Profile, key.DOIPrefix).Scan(&route)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return route == routeWitnessLibraryAfterRefusal, nil
}

// RecordPublisherFirstOffer records the job's one publisher-first offer and,
// when memory is valid, its publisher-first witness, in one transaction. It
// reports false, changing nothing, when the job already received a
// publisher-first or library-first offer.
func (js *Store) RecordPublisherFirstOffer(ctx context.Context, jobID, adapterID string, memory RouteMemoryKey) (bool, error) {
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if spent, err := firstRouteChosenTx(ctx, tx, jobID); err != nil || spent {
		return false, err
	}
	now := store.Now()
	if err := insertEventTx(ctx, tx, jobID, now, PublisherFirstEventKind, map[string]any{"adapter_id": adapterID}); err != nil {
		return false, err
	}
	if memory.valid() {
		if err := upsertRouteWitnessTx(ctx, tx, jobID, memory, routeWitnessPublisherFirst, now); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

// RecordLibraryFirstOffer records that route memory put the library route
// first for the job. It reports false, changing nothing, when the job already
// received a publisher-first or library-first offer.
func (js *Store) RecordLibraryFirstOffer(ctx context.Context, jobID, adapterID string, memory RouteMemoryKey) (bool, error) {
	if !memory.valid() {
		return false, errors.New("library-first offer needs a valid route memory key")
	}
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if spent, err := firstRouteChosenTx(ctx, tx, jobID); err != nil || spent {
		return false, err
	}
	if err := insertEventTx(ctx, tx, jobID, store.Now(), LibraryFirstEventKind, map[string]any{
		"adapter_id": adapterID, "institution_profile": memory.Profile, "doi_prefix": memory.DOIPrefix,
	}); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// FallBackToPublisherAfterLibraryFirst hands a library-first job whose
// library route refused to the publisher route, once. In one transaction it
// replaces the open institutional handoff with the publisher-first handoff,
// records the publisher-first offer and its witness, and starts the next
// materialization attempt. It reports false, changing nothing, when the job
// is not library-first, its publisher route was already offered, the
// institutional route already proved empty, or its open handoff is not the
// institutional route.
func (js *Store) FallBackToPublisherAfterLibraryFirst(ctx context.Context, jobID, institutionalDetail, failure string) (bool, error) {
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE job_id=? AND kind=? ORDER BY seq DESC LIMIT 1`,
		jobID, LibraryFirstEventKind).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var eligible bool
	if err := tx.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM human_actions WHERE job_id=? AND kind='openurl_handoff' AND status='open' AND detail=?)
		AND NOT EXISTS (SELECT 1 FROM events WHERE job_id=? AND kind IN (?,?))`,
		jobID, institutionalDetail, jobID, PublisherFirstEventKind, noEntitlementRequeueEventKind).Scan(&eligible); err != nil {
		return false, err
	}
	if !eligible {
		return false, nil
	}
	var first struct {
		AdapterID string `json:"adapter_id"`
		Profile   string `json:"institution_profile"`
		DOIPrefix string `json:"doi_prefix"`
	}
	if err := json.Unmarshal([]byte(raw), &first); err != nil {
		return false, err
	}
	now := store.Now()
	if _, err := js.OpenHumanActionTx(ctx, tx, jobID, "openurl_handoff", PublisherFirstHandoffDetail, now, Access(true, "paywall")); err != nil {
		return false, err
	}
	if err := insertEventTx(ctx, tx, jobID, now, PublisherFirstEventKind, map[string]any{
		"adapter_id": first.AdapterID, "after": LibraryFirstEventKind,
	}); err != nil {
		return false, err
	}
	if memory := (RouteMemoryKey{Profile: first.Profile, DOIPrefix: first.DOIPrefix}); memory.valid() {
		if err := upsertRouteWitnessTx(ctx, tx, jobID, memory, routeWitnessPublisherFirst, now); err != nil {
			return false, err
		}
	}
	if err := insertEventTx(ctx, tx, jobID, now, "job.retry_requested", map[string]any{
		"reason": LibraryFirstFallbackReason, "failure": failure,
	}); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// RecordNoEntitlementRequeue records that the job's institutional route
// proved empty and drops the job's route witness in the same transaction: a
// refused route can no longer be what produced the job's artifact, and an
// open-access copy found later must not teach route memory anything.
func (js *Store) RecordNoEntitlementRequeue(ctx context.Context, jobID, outcome string) error {
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := insertEventTx(ctx, tx, jobID, store.Now(), noEntitlementRequeueEventKind, map[string]any{"outcome": outcome}); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM route_memory_witnesses WHERE job_id=?`, jobID); err != nil {
		return err
	}
	return tx.Commit()
}

func firstRouteChosenTx(ctx context.Context, tx *sql.Tx, jobID string) (bool, error) {
	var chosen bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM events WHERE job_id=? AND kind IN (?,?))`,
		jobID, PublisherFirstEventKind, LibraryFirstEventKind).Scan(&chosen)
	return chosen, err
}

func upsertRouteWitnessTx(ctx context.Context, tx *sql.Tx, jobID string, memory RouteMemoryKey, route, now string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO route_memory_witnesses(job_id, institution_profile, doi_prefix, route, updated_at)
		VALUES(?,?,?,?,?)
		ON CONFLICT(job_id) DO UPDATE SET institution_profile=excluded.institution_profile,
			doi_prefix=excluded.doi_prefix, route=excluded.route, updated_at=excluded.updated_at`,
		jobID, memory.Profile, memory.DOIPrefix, route, now)
	return err
}

// settleRouteWitnessAfterPublisherFirstTx converts the job's publisher-first
// witness to a library witness when the publisher refused, so the library
// route's validated artifact becomes route memory. Any other publisher
// failure is not a refusal and leaves the job no evidence.
func settleRouteWitnessAfterPublisherFirstTx(ctx context.Context, tx *sql.Tx, jobID, failure, now string) error {
	if failure == publisherRefusalOutcome {
		_, err := tx.ExecContext(ctx, `UPDATE route_memory_witnesses SET route=?, updated_at=?
			WHERE job_id=? AND route=?`, routeWitnessLibraryAfterRefusal, now, jobID, routeWitnessPublisherFirst)
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM route_memory_witnesses WHERE job_id=?`, jobID)
	return err
}

func insertEventTx(ctx context.Context, tx *sql.Tx, jobID, at, kind string, detail map[string]any) error {
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO events(job_id,at,kind,detail_json) VALUES(?,?,?,?)`, jobID, at, kind, string(raw))
	return err
}
