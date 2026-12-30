// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package job

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"papio/internal/store"
	"papio/internal/work"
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

const (
	// publisherRefusalLifetime bounds how long a refusal reorders the refused
	// work's routes while no library PDF confirms it. A refusal can be a lapsed
	// session or an embargo, so it expires sooner than a validated delivery
	// (routeProofLifetime).
	publisherRefusalLifetime = 7 * 24 * time.Hour
	// libraryFirstWorks is how many distinct works must show the library
	// delivering what the publisher refused before their prefix goes
	// library-first. Entitlement differs between titles of one registrant, so
	// one work speaks only for itself. The cost of waiting is one more
	// publisher attempt, with the library still its fallback.
	libraryFirstWorks = 2
)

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
// a work of key. It only orders the two routes: the publisher stays the
// library's fallback, so no memory can take away the one route that works.
// The strongest recent evidence decides:
//
//  1. the newest validated delivery of this exact work, by either route;
//  2. a publisher refusal of this exact work by a job that has no PDF;
//  3. for the prefix, libraryFirstWorks distinct works that the library
//     delivered after a refusal, all newer than any validated publisher
//     delivery.
//
// A publisher delivery wins a tie in time, so the default order stays.
//
// Deliveries count for routeProofLifetime and unconfirmed refusals for
// publisherRefusalLifetime. A library delivery also needs its refusal to be
// that recent, because the refusal is the reason to skip the publisher. A
// library-first job writes no new library witness, so the publisher is tried
// again when the evidence expires. Evidence from before the profile's current
// revision counts for nothing. The read starts from the witness index; the
// only job history it reads is one job's events between its witness and its
// artifact.
//
// The artifact counts for the witness's route only when the route produced
// it: the browser delivered it (an adopted browser download, not a fetched
// candidate or a supplied file), after the witness was written, and in the
// same route attempt. Between the witness and the artifact the job started no
// new attempt (job.retry_requested: a fallback, an operator redrive or an
// explicit publisher retry), never went back to rediscovery (a transition to
// resolving, after which open access or another handoff may supply the PDF),
// and was offered no provider direct GET, whose PDF comes from the publisher
// and not from the library. An explicit open-access delivery contradicts
// either witness. A resolver-selected service cannot prove publisher-first
// success, even if the browser started on the publisher.
func (js *Store) LibraryFirst(ctx context.Context, key RouteMemoryKey, w work.Work) (bool, error) {
	if !key.valid() {
		return false, nil
	}
	doi, err := work.NormalizeDOI(w.DOI)
	if err != nil {
		return false, nil
	}
	now := time.Now()
	until := store.FormatTime(now)
	provenSince := store.FormatTime(now.Add(-routeProofLifetime))
	refusedSince := store.FormatTime(now.Add(-publisherRefusalLifetime))
	rows, err := js.S.DB().QueryContext(ctx, `WITH witnesses AS (
			SELECT w.job_id, w.route, w.updated_at, i.value AS doi, i.value = ? AS exact,
				j.artifact_sha256 IS NOT NULL AS has_pdf,
				(SELECT a.created_at FROM job_artifacts a
					JOIN candidates c ON c.id = a.candidate_id AND c.job_id = w.job_id
					WHERE a.job_id = w.job_id AND a.role = 'main' AND a.artifact_sha256 = j.artifact_sha256
					AND a.identity_result IN ('pass','user_confirmed')
					AND c.source = 'browser' AND a.created_at >= w.updated_at
					AND c.browser_route IS NOT 'oa'
					AND (w.route <> ? OR c.browser_route IS NOT 'resolver')
					AND NOT EXISTS (SELECT 1 FROM events e WHERE e.job_id = w.job_id AND e.at > w.updated_at AND e.at <= a.created_at AND (
						e.kind = 'job.retry_requested'
						OR (e.kind = 'job.transition' AND json_extract(e.detail_json, '$.to') = ?)
						OR (e.kind = 'browser.direct_route' AND json_extract(e.detail_json, '$.phase') = 'offered')))
				) AS proven_at
			FROM route_memory_witnesses w
			JOIN jobs j ON j.id = w.job_id
			JOIN identifiers i ON i.work_request_id = j.work_request_id AND i.kind = 'doi'
			WHERE w.institution_profile = ? AND w.doi_prefix = ?
			AND NOT EXISTS (SELECT 1 FROM institution_profiles p WHERE p.configured_name = w.institution_profile
				AND p.tombstoned_at IS NULL AND p.updated_at > w.updated_at))
		SELECT route, doi, exact FROM witnesses
		WHERE (proven_at BETWEEN ? AND ? AND (route = ? OR updated_at >= ?))
		OR (exact AND NOT has_pdf AND route = ? AND updated_at BETWEEN ? AND ?)
		ORDER BY exact DESC, proven_at DESC, route = ? DESC, updated_at DESC, job_id DESC`,
		doi, routeWitnessPublisherFirst, StateResolving, key.Profile, key.DOIPrefix,
		provenSince, until, routeWitnessPublisherFirst, provenSince,
		routeWitnessLibraryAfterRefusal, refusedSince, until, routeWitnessPublisherFirst)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	delivered := make(map[string]struct{}, libraryFirstWorks)
	for rows.Next() {
		var route, witnessed string
		var exact bool
		if err := rows.Scan(&route, &witnessed, &exact); err != nil {
			return false, err
		}
		if exact || route == routeWitnessPublisherFirst {
			return route == routeWitnessLibraryAfterRefusal, nil
		}
		delivered[witnessed] = struct{}{}
		if len(delivered) == libraryFirstWorks {
			return true, nil
		}
	}
	return false, rows.Err()
}

// RouteFallbackAwaitingBrowser reports whether the job's current attempt is a
// route fallback (publisher-first to library, library-first to publisher, or
// an ended route to an open-access alternative) that the browser has not
// begun yet. The provider outcome carries no attempt identity, so a refusal
// that arrives in this window is a repeat of the refusal that installed the
// fallback, not the new route's answer.
//
// The browser has begun the new attempt once it acknowledged the new offer
// (browser.job_accept, sent for every job_offer before its tab is driven and
// ordered after anything the extension sent for the old route), started the
// new attempt's generic drive epoch, or claimed a materialization candidate
// of the new attempt (the claim-paced offer, which sends no job_accept, cannot
// navigate without one).
func (js *Store) RouteFallbackAwaitingBrowser(ctx context.Context, jobID string) (bool, error) {
	var waiting bool
	err := js.S.DB().QueryRowContext(ctx, `WITH f AS (
			SELECT seq, json_extract(detail_json, '$.reason') AS reason FROM events
			WHERE job_id = ? AND kind = 'job.retry_requested' ORDER BY seq DESC LIMIT 1)
		SELECT EXISTS (SELECT 1 FROM f WHERE reason IN (?, ?, ?, ?, ?, ?))
		AND NOT EXISTS (SELECT 1 FROM events e, f WHERE e.job_id = ? AND e.seq > f.seq
			AND e.kind IN ('browser.job_accept', 'browser.provider_drive_epoch_started'))
		AND NOT EXISTS (SELECT 1 FROM materialization_claims m JOIN browser_candidates c ON c.id = m.candidate_id
			WHERE c.job_id = ? AND c.job_attempt_revision =
				(SELECT COUNT(*) + 1 FROM events WHERE job_id = ? AND kind = 'job.retry_requested'))`,
		jobID, PublisherFirstFallbackReason, LibraryFirstFallbackReason, LibKeyFallbackReason, resolverFallbackReason, OAFallbackReason, OAAlternativeReason, jobID, jobID, jobID).Scan(&waiting)
	return waiting, err
}

// CurrentAttemptIsLibraryFallback reports whether the job's current attempt is
// the library route that follows a publisher-first refusal. That attempt is
// offered through the institution's resolver only: provider evidence from the
// refused publisher attempt must not turn it into a publisher direct GET.
func (js *Store) CurrentAttemptIsLibraryFallback(ctx context.Context, jobID string) (bool, error) {
	var reason sql.NullString
	err := js.S.DB().QueryRowContext(ctx, `SELECT json_extract(detail_json, '$.reason') FROM events
		WHERE job_id = ? AND kind = 'job.retry_requested' ORDER BY seq DESC LIMIT 1`, jobID).Scan(&reason)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return reason.String == PublisherFirstFallbackReason || reason.String == LibKeyFallbackReason || reason.String == resolverFallbackReason || reason.String == OAFallbackReason, err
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
// library route ended without a PDF to the publisher route, once. In one
// transaction it resolves the open institutional handoff, opens a fresh
// publisher-first handoff (its own creation time, so offer pacing does not
// treat it as already old), records the publisher-first offer and its
// witness, and starts the next materialization attempt. It reports false,
// changing nothing, when the job is not library-first, its publisher route
// was already offered, the institutional route already proved empty, or its
// open handoff is not the institutional route.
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
	if _, err := tx.ExecContext(ctx, `UPDATE human_actions SET status='resolved', resolved_at=?
		WHERE job_id=? AND kind='openurl_handoff' AND status='open'`, now, jobID); err != nil {
		return false, err
	}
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
