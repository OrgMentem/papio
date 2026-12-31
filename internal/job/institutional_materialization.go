package job

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"papio/internal/store"
)

// ErrMaterializationConflict reports a compare-and-swap that lost to a newer
// durable state. ErrMaterializationStale is returned when a caller's holder or
// authority fence no longer names the current claim.
var (
	ErrMaterializationConflict = errors.New("materialization state conflict")
	ErrMaterializationStale    = errors.New("materialization state stale")
	ErrMaterializationBusy     = errors.New("materialization claim busy")
)

// InstitutionAuthorityKey returns the singleton daemon-private HMAC key,
// creating it transactionally on first use. The key is returned only to
// daemon code that derives opaque authority identities; it is never serialized
// into protocol, event, diagnostic, or configuration data.
func (js *Store) InstitutionAuthorityKey(ctx context.Context) ([]byte, error) {
	var generated [32]byte
	if _, err := rand.Read(generated[:]); err != nil {
		return nil, err
	}
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	// INSERT OR IGNORE is deliberately the first statement: concurrent
	// processes cannot hold a stale read snapshot while upgrading to a writer.
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO daemon_authority_key(singleton, hmac_key, created_at)
		VALUES (1, ?, ?)`, generated[:], store.Now()); err != nil {
		return nil, err
	}
	var key []byte
	if err := tx.QueryRowContext(ctx,
		`SELECT hmac_key FROM daemon_authority_key WHERE singleton=1`,
	).Scan(&key); err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, errors.New("invalid daemon authority key length")
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return append([]byte(nil), key...), nil
}

// NextMaterializationHolderGeneration allocates the next daemon holder
// generation transactionally. The durable counter prevents a daemon restart
// from reusing a live claim's generation.
func (js *Store) NextMaterializationHolderGeneration(ctx context.Context) (int64, error) {
	const maxGeneration int64 = 1<<53 - 1
	var generated [32]byte
	if _, err := rand.Read(generated[:]); err != nil {
		return 0, err
	}
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO daemon_authority_key(singleton, hmac_key, created_at)
		VALUES (1, ?, ?)`, generated[:], store.Now()); err != nil {
		return 0, err
	}
	update, err := tx.ExecContext(ctx, `
		UPDATE daemon_authority_key SET holder_generation = holder_generation + 1
		WHERE singleton=1 AND holder_generation < ?`, maxGeneration)
	if err != nil {
		return 0, err
	}
	changed, err := update.RowsAffected()
	if err != nil {
		return 0, err
	}
	if changed != 1 {
		return 0, errors.New("daemon holder generation exhausted")
	}
	var generation int64
	if err := tx.QueryRowContext(ctx,
		`SELECT holder_generation FROM daemon_authority_key WHERE singleton=1`,
	).Scan(&generation); err != nil {
		return 0, err
	}
	if generation < 1 || generation > maxGeneration {
		return 0, errors.New("daemon holder generation exhausted")
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return generation, nil
}

// InstitutionProfileSpec is the daemon-computed authority for one configured
// institution. AuthenticationClaimID is opaque and is supplied by the daemon's
// identity reconciler; it is never derived from a provider/entity identifier.
type InstitutionProfileSpec struct {
	ConfiguredName        string
	AuthorityDigest       string
	AuthenticationClaimID string
}

// InstitutionProfile is the durable identity and revision of one configured
// institution profile. Tombstoned profiles are never reused.
type InstitutionProfile struct {
	ID                    string
	ConfiguredName        string
	Revision              int64
	AuthorityDigest       string
	AuthenticationClaimID string
	TombstonedAt          string
	CreatedAt             string
	UpdatedAt             string
}

// ReconcileInstitutionProfiles atomically projects the daemon's configured
// profile set. Existing active names retain their opaque IDs; authority changes
// increment their revision. Removed rows are tombstoned and therefore cannot be
// reused by a later profile with the same configured name.
func (js *Store) ReconcileInstitutionProfiles(ctx context.Context, specs []InstitutionProfileSpec) ([]InstitutionProfile, error) {
	seen := make(map[string]struct{}, len(specs))
	for _, spec := range specs {
		if strings.TrimSpace(spec.ConfiguredName) == "" || strings.TrimSpace(spec.AuthorityDigest) == "" {
			return nil, errors.New("institution profile requires configured name and authority digest")
		}
		if _, ok := seen[spec.ConfiguredName]; ok {
			return nil, fmt.Errorf("duplicate institution profile %q", spec.ConfiguredName)
		}
		seen[spec.ConfiguredName] = struct{}{}
	}

	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	now := store.Now()
	rows, err := tx.QueryContext(ctx, `
		SELECT id, configured_name, revision, authority_digest,
		       authentication_claim_id, COALESCE(tombstoned_at,''), created_at, updated_at
		  FROM institution_profiles
		 WHERE tombstoned_at IS NULL`)
	if err != nil {
		return nil, err
	}
	active := make(map[string]InstitutionProfile)
	for rows.Next() {
		var p InstitutionProfile
		if err := rows.Scan(&p.ID, &p.ConfiguredName, &p.Revision, &p.AuthorityDigest,
			&p.AuthenticationClaimID, &p.TombstonedAt, &p.CreatedAt, &p.UpdatedAt); err != nil {
			_ = rows.Close()
			return nil, err
		}
		active[p.ConfiguredName] = p
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	out := make([]InstitutionProfile, 0, len(specs))
	for _, spec := range specs {
		if old, ok := active[spec.ConfiguredName]; ok {
			claimID := spec.AuthenticationClaimID
			if claimID == "" {
				claimID = old.AuthenticationClaimID
			}
			if claimID == "" {
				claimID, err = opaqueMaterializationID("auth")
				if err != nil {
					return nil, err
				}
			}
			changed := old.AuthorityDigest != spec.AuthorityDigest || old.AuthenticationClaimID != claimID
			if changed {
				old.Revision++
				old.AuthorityDigest = spec.AuthorityDigest
				old.AuthenticationClaimID = claimID
				old.UpdatedAt = now
				if _, err := tx.ExecContext(ctx, `
					UPDATE institution_profiles
					   SET revision=?, authority_digest=?, authentication_claim_id=?, updated_at=?
					 WHERE id=? AND tombstoned_at IS NULL AND revision=?`,
					old.Revision, old.AuthorityDigest, old.AuthenticationClaimID, now, old.ID, old.Revision-1); err != nil {
					return nil, err
				}
			}
			out = append(out, old)
			delete(active, spec.ConfiguredName)
			continue
		}
		id, err := opaqueMaterializationID("profile")
		if err != nil {
			return nil, err
		}
		claimID := spec.AuthenticationClaimID
		if claimID == "" {
			claimID, err = opaqueMaterializationID("auth")
			if err != nil {
				return nil, err
			}
		}
		p := InstitutionProfile{ID: id, ConfiguredName: spec.ConfiguredName, Revision: 1,
			AuthorityDigest: spec.AuthorityDigest, AuthenticationClaimID: claimID,
			CreatedAt: now, UpdatedAt: now}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO institution_profiles
				(id, configured_name, revision, authority_digest, authentication_claim_id, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, p.ID, p.ConfiguredName, p.Revision,
			p.AuthorityDigest, p.AuthenticationClaimID, now, now); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	for _, old := range active {
		if _, err := tx.ExecContext(ctx, `
			UPDATE institution_profiles
			   SET tombstoned_at=?, updated_at=?
			 WHERE id=? AND tombstoned_at IS NULL`, now, now, old.ID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

// GetInstitutionProfile loads a profile by opaque ID. Tombstoned rows remain
// readable for audit and stale-fence diagnostics.
func (js *Store) GetInstitutionProfile(ctx context.Context, id string) (*InstitutionProfile, error) {
	return getInstitutionProfileTx(ctx, js.S.DB(), id)
}

func getInstitutionProfileTx(ctx context.Context, q dbtx, id string) (*InstitutionProfile, error) {
	var p InstitutionProfile
	err := q.QueryRowContext(ctx, `
		SELECT id, configured_name, revision, authority_digest,
		       authentication_claim_id, COALESCE(tombstoned_at,''), created_at, updated_at
		  FROM institution_profiles WHERE id=?`, id).Scan(
		&p.ID, &p.ConfiguredName, &p.Revision, &p.AuthorityDigest,
		&p.AuthenticationClaimID, &p.TombstonedAt, &p.CreatedAt, &p.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// InstitutionProfileByConfiguredName returns the current active profile with
// the exact configured name. Tombstoned profiles are intentionally invisible
// to operational callers.
func (js *Store) InstitutionProfileByConfiguredName(ctx context.Context, configuredName string) (*InstitutionProfile, error) {
	var p InstitutionProfile
	err := js.S.DB().QueryRowContext(ctx, `
		SELECT id, configured_name, revision, authority_digest,
		       authentication_claim_id, COALESCE(tombstoned_at,''), created_at, updated_at
		  FROM institution_profiles
		 WHERE configured_name=? AND tombstoned_at IS NULL`, configuredName).Scan(
		&p.ID, &p.ConfiguredName, &p.Revision, &p.AuthorityDigest,
		&p.AuthenticationClaimID, &p.TombstonedAt, &p.CreatedAt, &p.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// ListInstitutionProfiles returns active profiles unless includeTombstoned is
// true. Results are deterministic by configured name then opaque ID.
func (js *Store) ListInstitutionProfiles(ctx context.Context, includeTombstoned bool) ([]InstitutionProfile, error) {
	q := `SELECT id, configured_name, revision, authority_digest, authentication_claim_id,
	             COALESCE(tombstoned_at,''), created_at, updated_at
	        FROM institution_profiles`
	if !includeTombstoned {
		q += ` WHERE tombstoned_at IS NULL`
	}
	q += ` ORDER BY configured_name, id`
	rows, err := js.S.DB().QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InstitutionProfile
	for rows.Next() {
		var p InstitutionProfile
		if err := rows.Scan(&p.ID, &p.ConfiguredName, &p.Revision, &p.AuthorityDigest,
			&p.AuthenticationClaimID, &p.TombstonedAt, &p.CreatedAt, &p.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// BrowserCandidate is an URL-free, authority-fenced institutional candidate.
type BrowserCandidate struct {
	ID                         string
	JobID                      string
	JobAttemptRevision         int64
	InstitutionProfileID       string
	InstitutionProfileRevision int64
	RouteRevision              int64
	RouteClass                 string
	IdentifierStrategy         string
	PreRouteSafetyKey          string
	SafetyDomainID             string
	AdapterRevision            string
	EffectContractID           string
	Status                     string
	CreatedAt                  string
	UpdatedAt                  string
}

// BrowserCandidateInput supplies immutable authority fields for a candidate.
type BrowserCandidateInput struct {
	ID                         string
	JobID                      string
	JobAttemptRevision         int64
	InstitutionProfileID       string
	InstitutionProfileRevision int64
	RouteRevision              int64
	RouteClass                 string
	IdentifierStrategy         string
	PreRouteSafetyKey          string
	SafetyDomainID             string
	AdapterRevision            string
	EffectContractID           string
	Status                     string
}

func (js *Store) CreateBrowserCandidate(ctx context.Context, in BrowserCandidateInput) (*BrowserCandidate, error) {
	if strings.TrimSpace(in.JobID) == "" || strings.TrimSpace(in.InstitutionProfileID) == "" {
		return nil, errors.New("browser candidate requires job and institution profile")
	}
	if in.ID == "" {
		var err error
		in.ID, err = opaqueMaterializationID("candidate")
		if err != nil {
			return nil, err
		}
	}
	if in.Status == "" {
		in.Status = "eligible"
	}
	now := store.Now()
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var active int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM institution_profiles WHERE id=? AND tombstoned_at IS NULL AND revision=?`, in.InstitutionProfileID, in.InstitutionProfileRevision).Scan(&active); err != nil {
		return nil, err
	}
	if active != 1 {
		return nil, ErrMaterializationStale
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO browser_candidates
			(id, job_id, job_attempt_revision, institution_profile_id, institution_profile_revision,
			 route_revision, route_class, identifier_strategy, pre_route_safety_key, safety_domain_id,
			 adapter_revision, effect_contract_id, status, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		in.ID, in.JobID, in.JobAttemptRevision, in.InstitutionProfileID, in.InstitutionProfileRevision,
		in.RouteRevision, in.RouteClass, in.IdentifierStrategy, in.PreRouteSafetyKey, in.SafetyDomainID,
		in.AdapterRevision, in.EffectContractID, in.Status, now, now)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &BrowserCandidate{ID: in.ID, JobID: in.JobID, JobAttemptRevision: in.JobAttemptRevision,
		InstitutionProfileID: in.InstitutionProfileID, InstitutionProfileRevision: in.InstitutionProfileRevision,
		RouteRevision: in.RouteRevision, RouteClass: in.RouteClass, IdentifierStrategy: in.IdentifierStrategy,
		PreRouteSafetyKey: in.PreRouteSafetyKey, SafetyDomainID: in.SafetyDomainID, AdapterRevision: in.AdapterRevision,
		EffectContractID: in.EffectContractID, Status: in.Status, CreatedAt: now, UpdatedAt: now}, nil
}

func scanBrowserCandidate(s interface{ Scan(...any) error }) (*BrowserCandidate, error) {
	var c BrowserCandidate
	if err := s.Scan(&c.ID, &c.JobID, &c.JobAttemptRevision, &c.InstitutionProfileID, &c.InstitutionProfileRevision,
		&c.RouteRevision, &c.RouteClass, &c.IdentifierStrategy, &c.PreRouteSafetyKey, &c.SafetyDomainID,
		&c.AdapterRevision, &c.EffectContractID, &c.Status, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return nil, err
	}
	return &c, nil
}

func browserCandidateSelect() string {
	return `SELECT id, job_id, job_attempt_revision, institution_profile_id, institution_profile_revision,
	               route_revision, route_class, identifier_strategy, pre_route_safety_key, safety_domain_id,
	               adapter_revision, effect_contract_id, status, created_at, updated_at FROM browser_candidates`
}

func (js *Store) GetBrowserCandidate(ctx context.Context, id string) (*BrowserCandidate, error) {
	return getBrowserCandidateTx(ctx, js.S.DB(), id)
}

func getBrowserCandidateTx(ctx context.Context, q dbtx, id string) (*BrowserCandidate, error) {
	c, err := scanBrowserCandidate(q.QueryRowContext(ctx, browserCandidateSelect()+` WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

// EligibleBrowserCandidateForJob returns the oldest current eligible
// institutional candidate for the specified job attempt.
func (js *Store) EligibleBrowserCandidateForJob(ctx context.Context, jobID string, attemptRevision int64) (*BrowserCandidate, error) {
	if strings.TrimSpace(jobID) == "" || attemptRevision < 1 {
		return nil, nil
	}
	c, err := scanBrowserCandidate(js.S.DB().QueryRowContext(ctx, `SELECT browser_candidates.id, browser_candidates.job_id,
		browser_candidates.job_attempt_revision, browser_candidates.institution_profile_id,
		browser_candidates.institution_profile_revision, browser_candidates.route_revision,
		browser_candidates.route_class, browser_candidates.identifier_strategy,
		browser_candidates.pre_route_safety_key, browser_candidates.safety_domain_id,
		browser_candidates.adapter_revision, browser_candidates.effect_contract_id,
		browser_candidates.status, browser_candidates.created_at, browser_candidates.updated_at
		FROM browser_candidates
		JOIN institution_profiles p ON p.id=browser_candidates.institution_profile_id
		WHERE browser_candidates.job_id=? AND browser_candidates.job_attempt_revision=?
		  AND browser_candidates.status='eligible'
		  AND p.tombstoned_at IS NULL
		  AND p.revision=browser_candidates.institution_profile_revision
		ORDER BY browser_candidates.created_at, browser_candidates.id LIMIT 1`,
		jobID, attemptRevision))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

// CurrentBrowserCandidateForJob returns the oldest nonterminal current
// candidate, including one already claimed by an in-flight materialization.
func (js *Store) CurrentBrowserCandidateForJob(ctx context.Context, jobID string, attemptRevision int64) (*BrowserCandidate, error) {
	if strings.TrimSpace(jobID) == "" || attemptRevision < 1 {
		return nil, nil
	}
	c, err := scanBrowserCandidate(js.S.DB().QueryRowContext(ctx, `SELECT browser_candidates.id, browser_candidates.job_id,
		browser_candidates.job_attempt_revision, browser_candidates.institution_profile_id,
		browser_candidates.institution_profile_revision, browser_candidates.route_revision,
		browser_candidates.route_class, browser_candidates.identifier_strategy,
		browser_candidates.pre_route_safety_key, browser_candidates.safety_domain_id,
		browser_candidates.adapter_revision, browser_candidates.effect_contract_id,
		browser_candidates.status, browser_candidates.created_at, browser_candidates.updated_at
		FROM browser_candidates
		JOIN institution_profiles p ON p.id=browser_candidates.institution_profile_id
		WHERE browser_candidates.job_id=? AND browser_candidates.job_attempt_revision=?
		  AND browser_candidates.status IN ('eligible','claimed','materializing')
		  AND p.tombstoned_at IS NULL
		  AND p.revision=browser_candidates.institution_profile_revision
		ORDER BY browser_candidates.created_at, browser_candidates.id LIMIT 1`,
		jobID, attemptRevision))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

// TerminalMaterializationJobIDLimit bounds one poll's durable cancel batch so
// a terminal-claim backlog cannot make browser.sync exceed ipc.MaxResultBytes
// and fail the native transport. The stable job-id order means retiring the
// first page makes the next poll advance monotonically through the backlog.
const TerminalMaterializationJobIDLimit = 32

// TerminalMaterializationJobIDs returns terminal jobs which still own a live
// browser materialization claim. Bridge poll uses this durable set to emit
// cancel after a daemon restart: the in-memory offered/materializationTracked
// maps are gone, but the extension may still hold the tab and its browser-local
// job state.
func (js *Store) TerminalMaterializationJobIDs(ctx context.Context) ([]string, error) {
	rows, err := js.S.DB().QueryContext(ctx, `
		SELECT DISTINCT c.job_id
		  FROM materialization_claims m
		  JOIN browser_candidates c ON c.id=m.candidate_id
		  JOIN jobs j ON j.id=c.job_id
		 WHERE j.state IN ('ready','imported','unavailable','failed','cancelled')
		   AND m.phase IN ('claimed','bound','route_issued','navigated','parked')
		 ORDER BY c.job_id
		 LIMIT ?`, TerminalMaterializationJobIDLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ids, nil
}

// MaterializationAttemptRevision returns the explicit retry decision epoch
// for a job. A retry_requested event starts the next materialization attempt;
// ordinary transitions do not.
func (js *Store) MaterializationAttemptRevision(ctx context.Context, jobID string) (int64, error) {
	if strings.TrimSpace(jobID) == "" {
		return 0, nil
	}
	var retries int64
	if err := js.S.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM events WHERE job_id=? AND kind='job.retry_requested'`,
		jobID).Scan(&retries); err != nil {
		return 0, err
	}
	return retries + 1, nil
}

// StartNextMaterializationAttemptForSpentCandidate records the explicit retry
// decision for a job whose CURRENT attempt is provably finished and
// undelivered, so the next candidate can mint. It exists because the
// one-navigation-per-attempt invariant above has an escape hatch nothing could
// reach.
//
// A candidate whose claim navigated keeps the candidate owned until an artifact
// winner closes it (ReconcileMaterializationClaims' comment states this
// deliberately, and TestSettledInstitutionalPermitKeepsExpiredClaimOwnedUntilWinner
// pins it) - the guard against repeating an irreversible provider navigation.
// The other way out is a new attempt, since MaterializationAttemptRevision
// counts job.retry_requested events. But Retry only accepts retry_wait/failed/
// unavailable and RepairAwaitingHuman requires no open actions, so a paper
// parked awaiting a sign-in that never completed could reach neither: measured
// live 2026-08-20, three papers pinned by navigated claims from dead holder
// generations, re-offered every poll and answered 'busy' about once a second,
// with `papio actions open` unable to produce a surface ever again.
//
// The operator asking again IS the retry decision, so the explicit-open path
// records it here rather than inventing a second retirement rule for spent
// claims. Every fence stays: an unsettled permit (an effect possibly in
// flight), a live claim on a fresh attempt, or an artifact winner all make this
// a no-op, and the decision lands in the event log where an attempt bump
// belongs.
//
// A claim that EndSignInRoute parked is spent too once its hold has lapsed at
// holdNow, the clock that stamped the report (lapsedRouteEndedBindingTx). It has
// no lease to lapse, so it is retired here: a parked claim left behind would
// still read as a tab somebody can sign in on.
func (js *Store) StartNextMaterializationAttemptForSpentCandidate(ctx context.Context, jobID string, holdNow time.Time) (bool, error) {
	if strings.TrimSpace(jobID) == "" {
		return false, nil
	}
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	now := store.Now()
	var attempt int64
	if err := tx.QueryRowContext(ctx,
		`SELECT 1 + COUNT(*) FROM events WHERE job_id=? AND kind='job.retry_requested'`,
		jobID).Scan(&attempt); err != nil {
		return false, err
	}
	binding, err := lapsedRouteEndedBindingTx(ctx, tx, jobID, attempt, holdNow)
	if err != nil {
		return false, err
	}
	if binding != "" {
		if _, err := abandonMaterializationClaimByBindingTx(ctx, tx, binding, now); err != nil {
			return false, err
		}
		if err := consumeCloseAuthorizationsTx(ctx, tx, []string{binding}, now); err != nil {
			return false, err
		}
	}
	spent, err := spentMaterializationCandidateTx(ctx, tx, jobID, attempt, now)
	if err != nil {
		return false, err
	}
	if !spent {
		// The rollback also keeps a claim retired above parked.
		return false, nil
	}
	detail, _ := json.Marshal(map[string]any{"reason": "explicit_open_spent_attempt", "attempt": attempt})
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO events(job_id, at, kind, detail_json) VALUES(?, ?, 'job.retry_requested', ?)`,
		jobID, now, string(detail)); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// lapsedRouteEndedBindingTx returns the binding of the claim that
// EndSignInRoute parked for the job's attempt, once nothing on its tab is worth
// keeping: the job's newest sign-in report is still route_ended, and that report
// is at least StrandedBoundEntryGrace old. It returns "" for every other claim.
//
// The claim must carry the timestamp of a route_ended report, which only
// EndSignInRoute's own transaction gives it; nothing rewrites a parked claim
// without changing its phase. A claim parked for terms carries another time. A
// person who has since reached a sign-in, terms or any provider page in that tab
// has a newer report, and finishes there. An open does not count as a report, so
// raising the tab during the hold neither ends nor extends it.
func lapsedRouteEndedBindingTx(ctx context.Context, q dbtx, jobID string, attempt int64, now time.Time) (string, error) {
	var binding string
	err := q.QueryRowContext(ctx, `SELECT m.binding_id
		  FROM materialization_claims m
		  JOIN browser_candidates c ON c.id=m.candidate_id
		  JOIN events newest ON newest.seq=(SELECT MAX(e.seq) FROM events e
		       WHERE e.job_id=c.job_id AND `+signInReportEvent+`)
		 WHERE c.job_id=? AND c.job_attempt_revision=? AND m.phase='parked'
		   AND newest.kind='`+HandoffFailedEvent+`' AND newest.at <= ?
		   AND EXISTS (SELECT 1 FROM events r
		     WHERE r.job_id=c.job_id AND r.at=m.updated_at AND r.kind='`+HandoffFailedEvent+`'
		       AND json_extract(r.detail_json,'$.outcome')='`+HandoffRouteEnded+`')
		   AND NOT EXISTS (SELECT 1 FROM effect_permits p
		     WHERE p.job_id=c.job_id AND p.status IN ('held','unknown_completion'))
		 LIMIT 1`, jobID, attempt, store.FormatTime(now.Add(-StrandedBoundEntryGrace))).Scan(&binding)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return binding, err
}

// SpentMaterializationCandidate reports whether a job's current attempt has a
// candidate that is owned but finished: its claim navigated (or issued a route)
// with no unsettled effect, its diagnostic lease is over, and no artifact
// winner ever closed it. Nothing the extension can be offered will advance such
// a candidate - a claim request against it can only answer busy - so the offer
// loop stops offering it, and only an explicit operator ask starts the next
// attempt.
func (js *Store) SpentMaterializationCandidate(ctx context.Context, jobID string) (bool, error) {
	if strings.TrimSpace(jobID) == "" {
		return false, nil
	}
	attempt, err := js.MaterializationAttemptRevision(ctx, jobID)
	if err != nil {
		return false, err
	}
	return spentMaterializationCandidateTx(ctx, js.S.DB(), jobID, attempt, store.Now())
}

func spentMaterializationCandidateTx(ctx context.Context, q dbtx, jobID string, attempt int64, now string) (bool, error) {
	var spent int
	// The subquery mirrors CurrentBrowserCandidateForJob's selection exactly,
	// because the question is whether the candidate the offer loop WOULD hand
	// out is spent. Asking it of any candidate on the attempt is wrong: a
	// second row for the same attempt (a legacy or seeded one) would let a
	// finished sibling suppress a live candidate's offers.
	err := q.QueryRowContext(ctx, `SELECT 1 FROM (
		SELECT c.id AS candidate_id, c.status AS status, c.job_attempt_revision AS attempt
		  FROM browser_candidates c
		  JOIN institution_profiles p ON p.id=c.institution_profile_id
		 WHERE c.job_id=? AND c.job_attempt_revision=?
		   AND c.status IN ('eligible','claimed','materializing')
		   AND p.tombstoned_at IS NULL
		   AND p.revision=c.institution_profile_revision
		 ORDER BY c.created_at, c.id LIMIT 1) cur
		WHERE cur.status IN ('claimed','materializing')
		  AND EXISTS (SELECT 1 FROM materialization_claims m
		    WHERE m.candidate_id=cur.candidate_id
		      AND m.phase IN ('route_issued','navigated','settled','abandoned')
		      AND m.lease_until IS NOT NULL AND m.lease_until <= ?
		      AND NOT EXISTS (SELECT 1 FROM effect_permits p
		        WHERE p.claim_id=m.id AND p.status IN ('held','unknown_completion')))
		  AND NOT EXISTS (SELECT 1 FROM materialization_claims live
		    WHERE live.candidate_id=cur.candidate_id
		      AND live.phase IN ('claimed','bound','route_issued','navigated')
		      AND (live.lease_until IS NULL OR live.lease_until > ?))
		  AND NOT EXISTS (SELECT 1 FROM artifact_winners w
		    WHERE w.candidate_id=cur.candidate_id AND w.job_attempt_revision=cur.attempt)`,
		jobID, attempt, now, now).Scan(&spent)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// SetBrowserCandidateStatus performs a status CAS; immutable authority columns
// are never included in this update.
func (js *Store) SetBrowserCandidateStatus(ctx context.Context, id, expectedStatus, nextStatus string) error {
	now := store.Now()
	res, err := js.S.DB().ExecContext(ctx, `UPDATE browser_candidates SET status=?, updated_at=? WHERE id=? AND status=?`, nextStatus, now, id, expectedStatus)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrMaterializationConflict
	}
	return nil
}

// RefenceBrowserCandidate corrects a candidate's provider fence in place.
//
// The fence is derived state - which provider this route actually crosses - and
// every candidate used to be minted with the institution's, including routes
// that reach doi.org and never touch the library. The surface such a candidate
// may already own is identified by its id, its binding, and its tab id, none of
// which this touches, so correcting the value is strictly less invasive than
// retiring the row: retiring abandons a tab the operator can see, and leaving
// it blocks every sibling at the named provider through the scheduler's
// anti-join. The compare-and-set makes a concurrent correction idempotent
// rather than racing.
func (js *Store) RefenceBrowserCandidate(ctx context.Context, id, expectedDomain, nextDomain string) error {
	if strings.TrimSpace(id) == "" || strings.TrimSpace(nextDomain) == "" {
		return errors.New("refencing a browser candidate requires an id and a domain")
	}
	res, err := js.S.DB().ExecContext(ctx,
		`UPDATE browser_candidates SET safety_domain_id=?, updated_at=? WHERE id=? AND safety_domain_id=?`,
		nextDomain, store.Now(), id, expectedDomain)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrMaterializationConflict
	}
	return nil
}

// MaterializationClaim is a fenced daemon claim. Routes are intentionally not
// represented; only their issuance ordinal is durable.
type MaterializationClaim struct {
	ID                      string
	CandidateID             string
	BrowserHolderGeneration int64
	MaterializationKind     string
	BindingID               string
	TabID                   int64
	Phase                   string
	RouteIssuanceOrdinal    int64
	EffectOrdinal           int64
	LeaseUntil              string
	CreatedAt               string
	UpdatedAt               string
}

type MaterializationClaimInput struct {
	CandidateID                string
	BrowserHolderGeneration    int64
	JobAttemptRevision         int64
	InstitutionProfileRevision int64
	RouteRevision              int64
	MaterializationKind        string
	BindingID                  string
	LeaseUntil                 time.Time
}

func claimScan(s interface{ Scan(...any) error }) (*MaterializationClaim, error) {
	var c MaterializationClaim
	if err := s.Scan(&c.ID, &c.CandidateID, &c.BrowserHolderGeneration, &c.MaterializationKind,
		&c.BindingID, &c.TabID, &c.Phase, &c.RouteIssuanceOrdinal, &c.EffectOrdinal, &c.LeaseUntil, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return nil, err
	}
	return &c, nil
}

const claimSelect = `SELECT id, candidate_id, browser_holder_generation, materialization_kind,
	COALESCE(binding_id,''), tab_id, phase, route_issuance_ordinal, effect_ordinal,
	COALESCE(lease_until,''), created_at, updated_at FROM materialization_claims`

// evictLostSurfaceClaimTx retires a lapsed claim whose surface the browser has
// just proved it no longer holds, and reports whether it did.
//
// The proof is the request itself: the browser in charge does not ask papio to
// mint a fresh surface for a paper it still has one for. That is the consult
// self-heal's first-hand reasoning inverted — there the daemon directs a job at
// a surface that turns out not to exist; here the browser asks for a surface it
// would already have.
//
// Three guards make the evidence trustworthy, and each is load-bearing:
//
//   - The claim's LEASE HAS ALREADY LAPSED. The caller reaches this only after
//     the live-lease select above found nothing, so a claim whose holder was
//     recently active is never touched. This is what stops a concurrent request
//     from another generation — a reconnect racing an in-flight claim, a dev
//     harness beside the operator's browser — from evicting a surface that
//     really exists.
//   - Only a STRICTLY NEWER holder generation counts. An older generation is a
//     stale straggler and says nothing about the current surface.
//   - An IN-FLIGHT institutional permit vetoes eviction outright. `settled`
//     means the provider effect is over, so retiring loses nothing; `held` or
//     `unknown_completion` means something may be happening at the provider
//     right now, and papio must never start a second attempt across an
//     irreversible effect. A request is evidence about a surface, never
//     permission to interrupt one.
//
// Without this, a settled effect whose page died was unretirable in principle:
// the claim is held until an artifact winner is decided, no winner can arrive
// once the page is gone, and the loss report that would retire it needs an
// identity only a later bind provides — which the held claim itself refuses.
// Measured live 2026-08-21: five claims stranded exactly so, one job re-asking
// roughly once a second, 925 refusals and climbing.
func evictLostSurfaceClaimTx(ctx context.Context, tx *sql.Tx,
	in MaterializationClaimInput, stamp string) (bool, error) {
	lapsed, err := claimScan(tx.QueryRowContext(ctx, claimSelect+` WHERE candidate_id=?
		AND phase IN ('claimed','bound','route_issued','navigated')
		AND browser_holder_generation < ?
		AND NOT EXISTS (
		  SELECT 1 FROM effect_permits p
		   WHERE p.binding_id=materialization_claims.binding_id
		     AND p.effect_kind='institutional'
		     AND p.status IN ('held','unknown_completion'))
		ORDER BY id LIMIT 1`, in.CandidateID, in.BrowserHolderGeneration))
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE materialization_claims SET phase='abandoned', updated_at=?
		WHERE id=?`, stamp, lapsed.ID); err != nil {
		return false, err
	}
	bindings := []string{lapsed.BindingID}
	if err := consumeCloseAuthorizationsTx(ctx, tx, bindings, stamp); err != nil {
		return false, err
	}
	// The surface is gone, so its institution must not stay held — the same
	// reason the expiry and terminal paths release it.
	if err := releaseEntryLeasesForBindingsTx(ctx, tx, bindings, ClaimReleaseSurfaceLost, stamp); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE browser_candidates SET status='eligible', updated_at=?
		WHERE id=?`, stamp, in.CandidateID); err != nil {
		return false, err
	}
	return true, nil
}

func (js *Store) ClaimMaterialization(ctx context.Context, in MaterializationClaimInput) (*MaterializationClaim, error) {
	if in.CandidateID == "" || in.MaterializationKind == "" || in.LeaseUntil.IsZero() {
		return nil, errors.New("materialization claim requires candidate, kind, and lease")
	}
	claimID, err := opaqueMaterializationID("claim")
	if err != nil {
		return nil, err
	}
	bindingID := in.BindingID
	if bindingID == "" {
		bindingID, err = opaqueMaterializationID("binding")
		if err != nil {
			return nil, err
		}
	}
	now := store.Now()
	nowTime := time.Now().UTC()
	if !in.LeaseUntil.After(nowTime) {
		return nil, errors.New("materialization lease must be in the future")
	}
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	// Take SQLite's writer lock before reading the sweep marker. A holder
	// promotion and this claim now serialize: either the sweep retires the
	// claim, or this transaction sees the completed sweep and refuses it.
	if _, err := tx.ExecContext(ctx, `UPDATE daemon_authority_key
		SET fenced_through_generation=fenced_through_generation WHERE singleton=1`); err != nil {
		return nil, err
	}
	var fencedThrough sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT fenced_through_generation
		FROM daemon_authority_key WHERE singleton=1`).Scan(&fencedThrough)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if fencedThrough.Valid && in.BrowserHolderGeneration <= fencedThrough.Int64 {
		return nil, ErrMaterializationStale
	}

	// The candidate's profile is an authority fence, not merely a historical
	// foreign key. A tombstoned profile or a revision drift invalidates the
	// candidate before any claim state is inspected or changed.
	var jobRev, profileRev, routeRev int64
	var candidateStatus string
	err = tx.QueryRowContext(ctx, `SELECT c.job_attempt_revision, c.institution_profile_revision,
		c.route_revision, c.status
		FROM browser_candidates c
		JOIN institution_profiles p ON p.id=c.institution_profile_id
		WHERE c.id=? AND p.tombstoned_at IS NULL
		  AND p.revision=c.institution_profile_revision
		  AND c.job_attempt_revision = 1 + (
			SELECT COUNT(*) FROM events e
			 WHERE e.job_id=c.job_id AND e.kind='job.retry_requested'
		  )`, in.CandidateID).
		Scan(&jobRev, &profileRev, &routeRev, &candidateStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrMaterializationStale
	}
	if err != nil {
		return nil, err
	}
	if jobRev != in.JobAttemptRevision || profileRev != in.InstitutionProfileRevision || routeRev != in.RouteRevision {
		return nil, ErrMaterializationStale
	}

	// Only an explicit unused return proves a settled permit did not
	// navigate. All other permits keep the candidate owned until a winner.
	var expiringBindingID sql.NullString
	if err := tx.QueryRowContext(ctx, `UPDATE materialization_claims AS m
		SET phase='abandoned', updated_at=?
		WHERE candidate_id=? AND `+expirableMaterializationClaim+` RETURNING binding_id`,
		now, in.CandidateID, now).Scan(&expiringBindingID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if expiringBindingID.Valid {
		if err := consumeCloseAuthorizationsTx(ctx, tx, []string{expiringBindingID.String}, now); err != nil {
			return nil, err
		}
		// Release the institution slot the retired claim still occupies.
		// ReconcileMaterializationClaims does this for every binding it
		// retires; this inline path must too, because the claim is now
		// 'abandoned' and reconciliation will never select it again. Without
		// the release the authentication lease stays bound to a dead surface
		// and every sibling job at that institution reads a sign-in already
		// in progress until the stranded-bound grace sweep runs.
		if err := releaseEntryLeasesForBindingsTx(ctx, tx, []string{expiringBindingID.String}, ClaimReleaseClaimExpired, now); err != nil {
			return nil, err
		}
	}
	// The same artifact_winners anti-join the two sweeps carry. Without it a
	// winner-bearing candidate that reconciliation deliberately left parked in
	// 'claimed' is flipped back to 'eligible' by the very next claim request,
	// and a fresh claim — and therefore a fresh route issuance — mints the
	// second irreversible provider effect the anti-join exists to prevent.
	if _, err := tx.ExecContext(ctx, `UPDATE browser_candidates SET status='eligible', updated_at=?
		WHERE id=? AND status='claimed'
		  AND NOT EXISTS (SELECT 1 FROM materialization_claims
		    WHERE candidate_id=?
		      AND phase IN ('claimed','bound','route_issued','navigated')
		      AND ((lease_until IS NULL OR lease_until > ?)
		        OR EXISTS (SELECT 1 FROM effect_permits p
		          WHERE p.claim_id=materialization_claims.id)))
		  AND NOT EXISTS (SELECT 1 FROM artifact_winners
		    WHERE candidate_id=browser_candidates.id
		      AND job_attempt_revision=browser_candidates.job_attempt_revision)`,
		now, in.CandidateID, in.CandidateID, now); err != nil {
		return nil, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT status FROM browser_candidates WHERE id=?`, in.CandidateID).Scan(&candidateStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrMaterializationStale
		}
		return nil, err
	}

	// A caller may have lost the response after the insert committed. Return
	// that exact live claim (including its durable binding) instead of making a
	// retry look busy. Authority and revision fences above make this safe.
	//
	// This select only ever finds claims whose lease is still LIVE, so a
	// nonmatching holder is refused here unconditionally: a live lease means the
	// holder of record was recently active, and a concurrent request from
	// another generation is a race, never evidence. Eviction belongs below,
	// where the lease has already lapsed.
	existing, err := claimScan(tx.QueryRowContext(ctx, claimSelect+` WHERE candidate_id=?
		AND phase IN ('claimed','bound','route_issued','navigated')
		AND (lease_until IS NULL OR lease_until > ?) ORDER BY id LIMIT 1`, in.CandidateID, now))
	if err == nil {
		if existing.BrowserHolderGeneration == in.BrowserHolderGeneration &&
			existing.MaterializationKind == in.MaterializationKind {
			if err := tx.Commit(); err != nil {
				return nil, err
			}
			return existing, nil
		}
		return nil, ErrMaterializationBusy
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	if candidateStatus != "eligible" {
		if candidateStatus == "claimed" || candidateStatus == "materializing" {
			// The candidate is held but no LIVE-leased claim holds it, so the
			// holder of record has lapsed. If the browser now in charge is
			// asking for a fresh surface, that is first-hand proof the lapsed
			// one is gone, and this is the only signal that can retire a claim
			// whose settled provider effect will never produce a winner.
			evicted, evictErr := evictLostSurfaceClaimTx(ctx, tx, in, now)
			if evictErr != nil {
				return nil, evictErr
			}
			if !evicted {
				return nil, ErrMaterializationBusy
			}
		} else {
			return nil, ErrMaterializationConflict
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO materialization_claims
		(id, candidate_id, browser_holder_generation, materialization_kind, binding_id, tab_id, phase,
		 route_issuance_ordinal, effect_ordinal, lease_until, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, 0, 'claimed', 0, 0, ?, ?, ?)`, claimID, in.CandidateID,
		in.BrowserHolderGeneration, in.MaterializationKind, bindingID, store.FormatTime(in.LeaseUntil), now, now); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return nil, ErrMaterializationBusy
		}
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE browser_candidates SET status='claimed', updated_at=? WHERE id=? AND status='eligible'`, now, in.CandidateID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return js.GetMaterializationClaim(ctx, claimID)
}

func (js *Store) GetMaterializationClaim(ctx context.Context, id string) (*MaterializationClaim, error) {
	c, err := claimScan(js.S.DB().QueryRowContext(ctx, claimSelect+` WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

// MaterializationClaimByBindingID resolves the daemon claim owning a physical
// scaffold binding. Binding IDs are unique across claim history.
func (js *Store) MaterializationClaimByBindingID(ctx context.Context, bindingID string) (*MaterializationClaim, error) {
	return materializationClaimByBindingIDTx(ctx, js.S.DB(), bindingID)
}

func materializationClaimByBindingIDTx(ctx context.Context, q dbtx, bindingID string) (*MaterializationClaim, error) {
	if strings.TrimSpace(bindingID) == "" {
		return nil, nil
	}
	c, err := claimScan(q.QueryRowContext(ctx, claimSelect+` WHERE binding_id=?`, bindingID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

// LiveMaterializationClaimForJob resolves the claim currently materializing
// the job's exact attempt, fenced to the holder generation that owns it and
// to a profile revision that is still live. Delivery callbacks use it to bind
// arriving bytes to the browser effect that was actually authorized; a job
// with no institutional claim returns nil and keeps the legacy delivery path.
func (js *Store) LiveMaterializationClaimForJob(ctx context.Context, jobID string, jobAttemptRevision, holderGeneration int64) (*MaterializationClaim, *BrowserCandidate, error) {
	if strings.TrimSpace(jobID) == "" || jobAttemptRevision < 1 || holderGeneration < 0 {
		return nil, nil, nil
	}
	var claimID string
	err := js.S.DB().QueryRowContext(ctx, `SELECT m.id
		FROM materialization_claims m
		JOIN browser_candidates c ON c.id = m.candidate_id
		JOIN institution_profiles p ON p.id = c.institution_profile_id
		WHERE c.job_id = ? AND c.job_attempt_revision = ?
		  AND m.browser_holder_generation = ?
		  AND m.phase IN ('claimed','bound','route_issued','navigated')
		  AND p.tombstoned_at IS NULL
		  AND p.revision = c.institution_profile_revision
		ORDER BY m.id LIMIT 1`, jobID, jobAttemptRevision, holderGeneration).Scan(&claimID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	claim, err := js.GetMaterializationClaim(ctx, claimID)
	if err != nil || claim == nil {
		return nil, nil, err
	}
	candidate, err := js.GetBrowserCandidate(ctx, claim.CandidateID)
	if err != nil || candidate == nil {
		return nil, nil, err
	}
	return claim, candidate, nil
}

// SupersededMaterializationClaim reports whether a strictly NEWER non-terminal
// claim exists for the same PAPER, which is the exact fact "this claim no
// longer drives this paper" rests on.
//
// LiveMaterializationClaimForJob cannot answer this: it orders by opaque claim
// id and takes one row, so while two non-terminal claims coexist - the normal
// state after a re-drive, since the previous claim is left to lapse rather than
// abandoned - which one it names is arbitrary. Comparing a claim against that
// answer would authorize retiring the live drive's own surface roughly half the
// time. Ordering here is (created_at, id), and only a strictly newer sibling
// counts, so the newest claim is never superseded by anything.
//
// The job, not the job ATTEMPT, is the scope, and that distinction is load
// bearing: a requeue bumps the attempt revision, so a paper that went round
// through document delivery has its newer drive on a later attempt entirely.
// Scoping to one attempt found no newer sibling and refused every close, with
// the superseded surface still on screen (measured live 2026-08-26). A newer
// attempt supersedes an older one more definitively than a sibling within one
// attempt does; an OLDER attempt never supersedes anything.
//
// A newer generation's claim also supersedes: the holder fence retires older
// generations, never the reverse. The profile joins mirror the live query, so a
// tombstoned or re-revised profile's claim never counts as a newer drive and
// the answer stays false - refusing is always the safe direction here.
func (js *Store) SupersededMaterializationClaim(ctx context.Context, claimID string) (bool, error) {
	if strings.TrimSpace(claimID) == "" {
		return false, nil
	}
	var superseded bool
	err := js.S.DB().QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1
		FROM materialization_claims self
		JOIN browser_candidates selfc ON selfc.id = self.candidate_id
		JOIN materialization_claims m ON m.id <> self.id
		JOIN browser_candidates c ON c.id = m.candidate_id
		JOIN institution_profiles p ON p.id = c.institution_profile_id
		WHERE self.id = ?
		  AND c.job_id = selfc.job_id
		  AND c.job_attempt_revision >= selfc.job_attempt_revision
		  AND m.phase IN ('claimed','bound','route_issued','navigated')
		  AND m.browser_holder_generation >= self.browser_holder_generation
		  AND p.tombstoned_at IS NULL
		  AND p.revision = c.institution_profile_revision
		  AND (m.created_at > self.created_at
		       OR (m.created_at = self.created_at AND m.id > self.id)))`, claimID).Scan(&superseded)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return superseded, nil
}

// CandidateForAttempt returns this job attempt's browser candidate regardless
// of whether a claim is live now, or nil when the attempt was never
// institutional. Delivery uses it for two things: to decide that an attempt
// owes an artifact winner at all, and to attribute that winner when the claim
// that produced the bytes has already expired or been abandoned. Treating a
// missing live claim as "legacy, no fence required" let late institutional
// bytes attach with nothing having won them.
//
// The most recently created candidate wins attribution when an attempt has
// several: later candidates supersede earlier ones within one attempt.
func (js *Store) CandidateForAttempt(ctx context.Context, jobID string, jobAttemptRevision int64) (*BrowserCandidate, error) {
	if strings.TrimSpace(jobID) == "" || jobAttemptRevision < 1 {
		return nil, nil
	}
	// Attribute to the candidate that actually drove, not the newest one. An
	// authority edit mid-handoff mints a second candidate for the same attempt
	// while the original's tab is still open, so recency alone would credit the
	// bytes to a candidate that never issued a route — and leave the real
	// producer outside the artifact_winners anti-join. Rank by how far each
	// candidate's claim got first, and fall back to recency only for candidates
	// that never claimed.
	var id string
	err := js.S.DB().QueryRowContext(ctx, `SELECT c.id FROM browser_candidates c
		LEFT JOIN materialization_claims m ON m.candidate_id = c.id
		WHERE c.job_id = ? AND c.job_attempt_revision = ?
		ORDER BY CASE m.phase
			WHEN 'settled' THEN 5 WHEN 'navigated' THEN 4 WHEN 'route_issued' THEN 3
			WHEN 'bound' THEN 2 WHEN 'claimed' THEN 1 ELSE 0 END DESC,
			c.created_at DESC, c.id DESC LIMIT 1`,
		jobID, jobAttemptRevision).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return js.GetBrowserCandidate(ctx, id)
}

// ReleaseUnconsumedMaterializationClaim gives a claim back when the daemon
// itself refuses to let that job open a sign-in surface. Claiming a candidate
// and arbitrating the institution's authentication entry are two round trips,
// and the claim comes first: it flips the candidate to 'claimed', which is
// exactly the state the scheduler treats as "someone is working on this". So a
// consult answered `park`/`focus_owner` left a claim with no surface — tab 0, no
// route, no effect — holding its candidate out of the scheduler's reach for the
// claim's full lease, with nothing to retire it and nothing to retry. Observed
// live 2026-08-19: claim_009d4edb minted 05:35:26Z for
// job_eb16f955653ac52f89355d19bd, park one second later, still 'claimed' with
// tab 0 half an hour on while its paper reported itself as waiting for the
// operator.
//
// Returns whether anything was released. Only an unconsumed claim qualifies
// (phase 'claimed', tab 0, both ordinals 0, no effect permit), so a claim that
// already produced a surface or an irreversible provider effect is untouched —
// and the candidate is returned to 'eligible' under the same artifact_winners
// anti-join every other release here carries, so a winner-bearing candidate is
// never re-armed for a second route issuance.
func (js *Store) ReleaseUnconsumedMaterializationClaim(ctx context.Context, candidateID string) (bool, error) {
	if strings.TrimSpace(candidateID) == "" {
		return false, errors.New("materialization claim release requires a candidate")
	}
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	now := store.Now()
	res, err := tx.ExecContext(ctx, `UPDATE materialization_claims SET phase='abandoned', updated_at=?
		WHERE candidate_id=? AND phase='claimed' AND tab_id=0
		  AND route_issuance_ordinal=0 AND effect_ordinal=0
		  AND NOT EXISTS (SELECT 1 FROM effect_permits p WHERE p.claim_id=materialization_claims.id)`,
		now, candidateID)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected == 0 {
		return false, tx.Commit()
	}
	if _, err := tx.ExecContext(ctx, `UPDATE browser_candidates SET status='eligible', updated_at=?
		WHERE id=? AND status='claimed'
		  AND NOT EXISTS (SELECT 1 FROM materialization_claims
		    WHERE candidate_id=? AND phase IN ('claimed','bound','route_issued','navigated','parked'))
		  AND NOT EXISTS (SELECT 1 FROM artifact_winners
		    WHERE candidate_id=browser_candidates.id
		      AND job_attempt_revision=browser_candidates.job_attempt_revision)`,
		now, candidateID, candidateID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// ReleaseUnroutedMaterializationClaim gives back a claim whose surface was
// built but never navigated: the daemon refused the route, and the extension
// closes the scaffold. Like ReleaseUnconsumedMaterializationClaim it
// returns the candidate to 'eligible' only without an artifact winner, so the
// scheduler offers it again.
func (js *Store) ReleaseUnroutedMaterializationClaim(ctx context.Context, claimID, candidateID string) error {
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := store.Now()
	var bindingID string
	err = tx.QueryRowContext(ctx, `UPDATE materialization_claims AS m
		SET phase='abandoned', lease_until=?, updated_at=?
		WHERE id=? AND candidate_id=? AND phase IN ('claimed','bound')
		  AND ((route_issuance_ordinal=0 AND effect_ordinal=0)
		    OR (phase='bound' AND effect_ordinal>0 AND route_issuance_ordinal>0
		      AND EXISTS (SELECT 1 FROM effect_permits p
		        WHERE p.claim_id=m.id AND p.effect_ordinal=m.effect_ordinal)))
		  AND `+noSpentInstitutionalPermit+` RETURNING binding_id`,
		now, now, claimID, candidateID).Scan(&bindingID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := consumeCloseAuthorizationsTx(ctx, tx, []string{bindingID}, now); err != nil {
		return err
	}
	if err := releaseEntryLeasesForBindingsTx(ctx, tx, []string{bindingID}, ClaimReleaseSurfaceRetired, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE browser_candidates SET status='eligible', updated_at=?
		WHERE id=? AND status IN ('claimed','materializing')
		  AND NOT EXISTS (SELECT 1 FROM artifact_winners
		    WHERE candidate_id=browser_candidates.id
		      AND job_attempt_revision=browser_candidates.job_attempt_revision)`,
		now, candidateID); err != nil {
		return err
	}
	return tx.Commit()
}

// BindMaterialization acknowledges the physical resource for a claim. Binding
// IDs are minted at claim creation. A live claim may replace its tab while
// bound or route_issued; navigated and settled tab fences are immutable.
func (js *Store) BindMaterialization(ctx context.Context, claimID, bindingID string, holderGeneration, profileRevision, tabID int64) error {
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := bindMaterializationTx(ctx, tx, claimID, bindingID, holderGeneration, profileRevision, tabID); err != nil {
		return err
	}
	return tx.Commit()
}

// BindMaterializationWithLeaseOwner is institutionalBind's atomic entry
// point (internal/browser/bridge.go): the physical-resource acknowledgement
// and the authentication-entry lease's owner-binding side channel
// (claim-observation-protocol.md §4.1) commit or roll back together. A
// fenced no-op on the lease side (expired/reassigned/wrong holder) fails the
// whole bind with ErrMaterializationStale — matching BindMaterialization's
// own stale outcome — instead of leaving a bound scaffold whose lease never
// recorded it, which would let a later navigate_existing/focus_owner arm
// while nothing durable names this surface as the owner. authenticationClaimID
// empty means the candidate's institution profile carries no claim (nothing
// to record); the bind proceeds as a plain BindMaterialization.
func (js *Store) BindMaterializationWithLeaseOwner(ctx context.Context, claimID, bindingID string, holderGeneration, profileRevision, tabID int64, authenticationClaimID, ownerJobID string) error {
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := bindMaterializationTx(ctx, tx, claimID, bindingID, holderGeneration, profileRevision, tabID); err != nil {
		return err
	}
	if authenticationClaimID != "" {
		res, err := setAuthenticationEntryLeaseOwnerBindingTx(ctx, tx, authenticationClaimID, ownerJobID, holderGeneration, bindingID, tabID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			// Distinguish "no lease was ever reserved for this claim" (an
			// explicit focus-driven bind that never went through
			// authentication-claim arbitration — nothing to fence against,
			// a benign no-op exactly like the old best-effort side channel)
			// from "a lease row exists but did not fence-match" (expired,
			// reassigned, or a different holder generation/owner — a real
			// fence failure that must fail the whole bind rather than leave
			// a bound scaffold no lease names as owned).
			var exists int
			existsErr := tx.QueryRowContext(ctx,
				`SELECT 1 FROM authentication_entry_leases WHERE authentication_claim_id=?`,
				authenticationClaimID).Scan(&exists)
			if existsErr != nil && !errors.Is(existsErr, sql.ErrNoRows) {
				return existsErr
			}
			if existsErr == nil {
				return ErrMaterializationStale
			}
		}
	}
	return tx.Commit()
}

func bindMaterializationTx(ctx context.Context, q dbtx, claimID, bindingID string, holderGeneration, profileRevision, tabID int64) error {
	if claimID == "" || bindingID == "" || tabID < 0 {
		return errors.New("materialization binding requires claim, binding ID, and nonnegative tab ID")
	}
	now := store.Now()
	res, err := q.ExecContext(ctx, `UPDATE materialization_claims
		SET phase='bound', tab_id=?, updated_at=?
		WHERE id=? AND binding_id=? AND browser_holder_generation=? AND phase='claimed'
		  AND (lease_until IS NULL OR lease_until > ?)
		  AND EXISTS (
			SELECT 1 FROM browser_candidates c
			JOIN institution_profiles p ON p.id=c.institution_profile_id
			WHERE c.id=materialization_claims.candidate_id
			  AND c.institution_profile_revision=?
			  AND p.tombstoned_at IS NULL
			  AND p.revision=c.institution_profile_revision
			  AND c.job_attempt_revision = 1 + (
				SELECT COUNT(*) FROM events e
				 WHERE e.job_id=c.job_id AND e.kind='job.retry_requested'
			  )
		  )`,
		tabID, now, claimID, bindingID, holderGeneration, now, profileRevision)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 1 {
		return nil
	}

	// A live scaffold can disappear before navigation. Allow the same
	// holder/profile to rebind a bound or route-issued claim to its replacement
	// tab without changing its route phase or issuance ordinal.
	res, err = q.ExecContext(ctx, `UPDATE materialization_claims
		SET tab_id=?, updated_at=?
		WHERE id=? AND binding_id=? AND browser_holder_generation=? AND phase IN ('bound','route_issued')
		  AND tab_id<>?
		  AND (lease_until IS NULL OR lease_until > ?)
		  AND EXISTS (
			SELECT 1 FROM browser_candidates c
			JOIN institution_profiles p ON p.id=c.institution_profile_id
			WHERE c.id=materialization_claims.candidate_id
			  AND c.institution_profile_revision=?
			  AND p.tombstoned_at IS NULL
			  AND p.revision=c.institution_profile_revision
			  AND c.job_attempt_revision = 1 + (
				SELECT COUNT(*) FROM events e
				 WHERE e.job_id=c.job_id AND e.kind='job.retry_requested'
			  )
		  )`,
		tabID, now, claimID, bindingID, holderGeneration, tabID, now, profileRevision)
	if err != nil {
		return err
	}
	if n, err = res.RowsAffected(); err != nil {
		return err
	} else if n == 1 {
		return nil
	}

	var present int
	err = q.QueryRowContext(ctx, `SELECT 1
		FROM materialization_claims m
		JOIN browser_candidates c ON c.id=m.candidate_id
		JOIN institution_profiles p ON p.id=c.institution_profile_id
		WHERE m.id=? AND m.binding_id=? AND m.browser_holder_generation=? AND m.phase IN ('bound','route_issued')
		  AND m.tab_id=? AND c.institution_profile_revision=? AND p.tombstoned_at IS NULL
		  AND p.revision=c.institution_profile_revision
		  AND (m.lease_until IS NULL OR m.lease_until > ?)`,
		claimID, bindingID, holderGeneration, tabID, profileRevision, now).Scan(&present)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrMaterializationStale
	}
	if err != nil {
		return err
	}
	return nil
}

// IssueMaterializationRoute issues or replays a pre-permit route. Once the
// claim has an effect ordinal, only the permit transaction may replay it.
// In both cases the candidate's snapshotted institution
// profile revision must still be the active revision of the same profile.
// Routes are intentionally not represented; only their issuance ordinal is
// durable. expectedOrdinal is the last ordinal observed by the caller; the
// returned value is the newly issued or replayed ordinal.
func (js *Store) IssueMaterializationRoute(ctx context.Context, claimID, bindingID string, holderGeneration, expectedOrdinal int64) (int64, error) {
	now := store.Now()
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `UPDATE materialization_claims
		SET phase='route_issued', route_issuance_ordinal=route_issuance_ordinal+1, updated_at=?
		WHERE id=? AND binding_id=? AND browser_holder_generation=?
		  AND phase='bound' AND route_issuance_ordinal=? AND effect_ordinal=0
		  AND (lease_until IS NULL OR lease_until > ?)
		  AND EXISTS (
			SELECT 1 FROM browser_candidates c
			JOIN institution_profiles p ON p.id=c.institution_profile_id
			WHERE c.id=materialization_claims.candidate_id
			  AND p.tombstoned_at IS NULL
			  AND p.revision=c.institution_profile_revision
			  AND c.job_attempt_revision = 1 + (
				SELECT COUNT(*) FROM events e
				 WHERE e.job_id=c.job_id AND e.kind='job.retry_requested'
			  )
		  )`, now, claimID, bindingID, holderGeneration, expectedOrdinal, now)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if n == 1 {
		var ordinal int64
		if err := tx.QueryRowContext(ctx, `SELECT route_issuance_ordinal FROM materialization_claims WHERE id=?`, claimID).Scan(&ordinal); err != nil {
			return 0, err
		}
		if err := tx.Commit(); err != nil {
			return 0, err
		}
		return ordinal, nil
	}

	// A response may have been lost after route issuance committed. Replay is
	// permitted only for the exact current ordinal and the same active profile
	// revision; a drift or tombstone therefore cannot leak the old route.
	var ordinal int64
	err = tx.QueryRowContext(ctx, `SELECT m.route_issuance_ordinal
		FROM materialization_claims m
		JOIN browser_candidates c ON c.id=m.candidate_id
		JOIN institution_profiles p ON p.id=c.institution_profile_id
		WHERE m.id=? AND m.binding_id=? AND m.browser_holder_generation=?
		  AND m.phase IN ('route_issued','navigated') AND m.effect_ordinal=0
		  AND m.route_issuance_ordinal=?
		  AND (m.lease_until IS NULL OR m.lease_until > ?)
		  AND p.tombstoned_at IS NULL
		  AND p.revision=c.institution_profile_revision
		  AND c.job_attempt_revision = 1 + (
			SELECT COUNT(*) FROM events e
			 WHERE e.job_id=c.job_id AND e.kind='job.retry_requested'
		  )`, claimID, bindingID,
		holderGeneration, expectedOrdinal, now).Scan(&ordinal)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrMaterializationStale
	}
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return ordinal, nil
}

// AcknowledgeMaterializationNavigation handles only pre-permit routes.
// A historical unused return leaves the old phase intact, not navigable.
func (js *Store) AcknowledgeMaterializationNavigation(ctx context.Context, claimID, bindingID string, holderGeneration, routeOrdinal, tabID int64) error {
	if tabID < 0 {
		return ErrMaterializationStale
	}
	now := store.Now()
	res, err := js.S.DB().ExecContext(ctx, `UPDATE materialization_claims SET phase='navigated', updated_at=?
		WHERE id=? AND binding_id=? AND browser_holder_generation=? AND route_issuance_ordinal=?
		  AND tab_id=? AND phase IN ('route_issued','navigated') AND effect_ordinal=0
		  AND (lease_until IS NULL OR lease_until > ?)
		  AND EXISTS (
			SELECT 1 FROM browser_candidates c
			JOIN institution_profiles p ON p.id=c.institution_profile_id
			WHERE c.id=materialization_claims.candidate_id
			  AND p.tombstoned_at IS NULL
			  AND p.revision=c.institution_profile_revision
			  AND c.job_attempt_revision = 1 + (
				SELECT COUNT(*) FROM events e
				 WHERE e.job_id=c.job_id AND e.kind='job.retry_requested'
			  )
		  )`, now, claimID, bindingID, holderGeneration, routeOrdinal, tabID, now)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrMaterializationStale
	}
	return nil
}

// SettleMaterialization closes a materialization only after the matching
// artifact winner has been durably recorded. Replaying the same fenced,
// already-settled claim is idempotent.
func (js *Store) SettleMaterialization(ctx context.Context, claimID, bindingID string, holderGeneration, profileRevision int64) error {
	now := store.Now()
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var candidateID, jobID string
	var jobAttemptRevision int64
	err = tx.QueryRowContext(ctx, `SELECT c.id, c.job_id, c.job_attempt_revision
		FROM materialization_claims m
		JOIN browser_candidates c ON c.id=m.candidate_id
		JOIN institution_profiles p ON p.id=c.institution_profile_id
		WHERE m.id=? AND m.binding_id=? AND m.browser_holder_generation=?
		  AND m.phase IN ('navigated','settled')
		  AND (m.phase='settled' OR m.lease_until IS NULL OR m.lease_until > ?)
		  AND c.institution_profile_revision=?
		  AND p.tombstoned_at IS NULL
		  AND p.revision=c.institution_profile_revision
		  AND c.job_attempt_revision = 1 + (
			SELECT COUNT(*) FROM events e
			 WHERE e.job_id=c.job_id AND e.kind='job.retry_requested'
		  )`, claimID, bindingID, holderGeneration, now, profileRevision).
		Scan(&candidateID, &jobID, &jobAttemptRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrMaterializationStale
	}
	if err != nil {
		return err
	}
	var winnerCandidate string
	var winnerAttempt, winnerGeneration int64
	if err := tx.QueryRowContext(ctx, `SELECT candidate_id, job_attempt_revision,
		browser_holder_generation FROM artifact_winners WHERE job_id=?`, jobID).
		Scan(&winnerCandidate, &winnerAttempt, &winnerGeneration); errors.Is(err, sql.ErrNoRows) {
		return ErrMaterializationConflict
	} else if err != nil {
		return err
	}
	if winnerCandidate != candidateID || winnerAttempt != jobAttemptRevision ||
		winnerGeneration != holderGeneration {
		return ErrMaterializationConflict
	}
	res, err := tx.ExecContext(ctx, `UPDATE materialization_claims SET phase='settled', updated_at=?
		WHERE id=? AND binding_id=? AND browser_holder_generation=? AND phase IN ('navigated','settled')`,
		now, claimID, bindingID, holderGeneration)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrMaterializationStale
	}
	if err := consumeCloseAuthorizationsTx(ctx, tx, []string{bindingID}, now); err != nil {
		return err
	}
	res, err = tx.ExecContext(ctx, `UPDATE browser_candidates SET status='succeeded', updated_at=?
		WHERE id=? AND institution_profile_revision=?
		  AND EXISTS (
			SELECT 1 FROM institution_profiles p
			WHERE p.id=browser_candidates.institution_profile_id
			  AND p.tombstoned_at IS NULL
			  AND p.revision=browser_candidates.institution_profile_revision
		  )`, now, candidateID, profileRevision)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrMaterializationStale
	}
	return tx.Commit()
}

// RenewMaterializationClaim extends a live claim's lease only for its original
// holder generation. An expired or superseded claim cannot be revived.
func (js *Store) RenewMaterializationClaim(ctx context.Context, claimID string, holderGeneration int64, leaseUntil time.Time) error {
	if !leaseUntil.After(time.Now().UTC()) {
		return errors.New("materialization lease must be in the future")
	}
	res, err := js.S.DB().ExecContext(ctx, `UPDATE materialization_claims SET lease_until=?, updated_at=?
		WHERE id=? AND browser_holder_generation=? AND phase IN ('claimed','bound','route_issued','navigated')
		  AND (lease_until IS NULL OR lease_until > ?)
		  AND EXISTS (
			SELECT 1 FROM browser_candidates c
			JOIN institution_profiles p ON p.id=c.institution_profile_id
			WHERE c.id=materialization_claims.candidate_id
			  AND p.tombstoned_at IS NULL
			  AND p.revision=c.institution_profile_revision
			  AND c.job_attempt_revision = 1 + (
				SELECT COUNT(*) FROM events e
				 WHERE e.job_id=c.job_id AND e.kind='job.retry_requested'
			  )
		  )`, store.FormatTime(leaseUntil),
		store.Now(), claimID, holderGeneration, store.Now())
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrMaterializationStale
	}
	return nil
}

// An earlier unused permit cannot clear a later issue. Pre-permit routes
// have no effect ordinal and retain their existing expiry behavior.
const expirableMaterializationClaim = `m.phase IN ('claimed','bound','route_issued','navigated')
	AND m.lease_until IS NOT NULL AND m.lease_until <= ?
	AND (m.phase<>'route_issued' OR m.effect_ordinal=0 OR EXISTS (
		SELECT 1 FROM effect_permits p JOIN events a ON ` + institutionalAuthorizationKey + `
		WHERE p.claim_id=m.id AND p.effect_ordinal=m.effect_ordinal
		  AND a.kind='browser.institutional_effect_authorized'
		  AND json_extract(a.detail_json,'$.route_issuance_ordinal')=m.route_issuance_ordinal))
	AND ` + noSpentInstitutionalPermit

// ReconcileMaterializationClaims fences expired claims in one transaction and
// returns the rows it retired. Unexpired claims, including those from an older
// holder generation, are never stolen by reconciliation.
func (js *Store) ReconcileMaterializationClaims(ctx context.Context, now time.Time) ([]MaterializationClaim, error) {
	stamp := store.FormatTime(now)
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, claimSelect+` AS m WHERE `+expirableMaterializationClaim+` ORDER BY id`, stamp)
	if err != nil {
		return nil, err
	}
	var expired []MaterializationClaim
	for rows.Next() {
		var c MaterializationClaim
		if err := rows.Scan(&c.ID, &c.CandidateID, &c.BrowserHolderGeneration, &c.MaterializationKind,
			&c.BindingID, &c.TabID, &c.Phase, &c.RouteIssuanceOrdinal, &c.EffectOrdinal, &c.LeaseUntil, &c.CreatedAt, &c.UpdatedAt); err != nil {
			_ = rows.Close()
			return nil, err
		}
		expired = append(expired, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if len(expired) != 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE materialization_claims AS m
			SET phase='abandoned', updated_at=? WHERE `+expirableMaterializationClaim, stamp, stamp); err != nil {
			return nil, err
		}
	}
	retiredBindings := make([]string, len(expired))
	for i, c := range expired {
		retiredBindings[i] = c.BindingID
	}
	if err := consumeCloseAuthorizationsTx(ctx, tx, retiredBindings, stamp); err != nil {
		return nil, err
	}
	// A retired binding's surface is gone; its institution must not stay held.
	if err := releaseEntryLeasesForBindingsTx(ctx, tx, retiredBindings, ClaimReleaseClaimExpired, stamp); err != nil {
		return nil, err
	}
	// Expiry never retires a claim whose permit may have navigated.
	if _, err := tx.ExecContext(ctx, `UPDATE browser_candidates SET status='eligible', updated_at=?
		WHERE status IN ('claimed','materializing')
		  AND NOT EXISTS (SELECT 1 FROM materialization_claims WHERE candidate_id=browser_candidates.id
		    AND phase IN ('claimed','bound','route_issued','navigated','parked'))
		  AND NOT EXISTS (SELECT 1 FROM artifact_winners
		    WHERE candidate_id=browser_candidates.id
		      AND job_attempt_revision=browser_candidates.job_attempt_revision)`, stamp); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return expired, nil
}

// AbandonTerminalMaterializations retires the live claims of jobs the caller
// has ALREADY told the browser to tear down, and returns the rows it retired.
//
// The job-id argument is the ordering invariant, not a convenience. The poll's
// cancel frame is emitted because a terminal job still owns a live claim
// (TerminalMaterializationJobIDs), so retiring the row first deletes the very
// evidence that tells the extension to close the tab — the surface would then
// outlive papio's knowledge of it, which is the litter this whole subsystem
// exists to prevent. The caller therefore passes only jobs whose cancel it has
// already delivered in this session, which costs one extra poll and makes the
// worst case "the row lives 2s longer".
//
// ReconcileMaterializationClaims declines to touch a claim that may have
// navigated, even after the permit settles. For a terminal job that
// guard has nothing left to protect and makes the claim immortal: the lease can
// expire, the tab can be closed, the browser can restart, and the row stays
// `navigated` forever. Measured live on 2026-08-21: eleven claims on cancelled
// jobs, tab ids days dead, every one carrying a settled permit. The daemon even
// knew — TerminalMaterializationJobIDs names them on every poll and re-sends
// cancel to the extension — while never retiring its own row.
//
// So the permit guard here is the one RetireTerminalAuthenticationEntryLeases
// already uses for the institution's sign-in slot: only an IN-FLIGHT permit
// (`held`, `unknown_completion`) defers retirement. A `settled` permit means the
// effect is finished, and a job that has reached ready/imported/failed/
// unavailable/cancelled will never be driven again, so nothing can start.
//
// The candidate rows are deliberately left alone. Re-eligibling a candidate
// belonging to a terminal job would offer work for a paper that is done.
func (js *Store) AbandonTerminalMaterializations(ctx context.Context, now time.Time, jobIDs []string) ([]MaterializationClaim, error) {
	if len(jobIDs) == 0 {
		return nil, nil
	}
	stamp := store.FormatTime(now)
	// One id per statement, like consumeCloseAuthorizationsTx: this package has
	// no IN-clause idiom and the set is bounded by terminal jobs still holding a
	// claim, so a built placeholder list would buy nothing.
	const terminalClaimPredicate = ` phase IN ('claimed','bound','route_issued','navigated','parked')
		AND EXISTS (
		  SELECT 1 FROM browser_candidates c
		    JOIN jobs j ON j.id=c.job_id
		   WHERE c.id=materialization_claims.candidate_id
		     AND c.job_id=?
		     AND j.state IN ('cancelled','failed','imported','ready','unavailable'))
		AND NOT EXISTS (
		  SELECT 1 FROM effect_permits p
		   WHERE p.binding_id=materialization_claims.binding_id
		     AND p.effect_kind='institutional'
		     AND p.status IN ('held','unknown_completion'))`
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var retired []MaterializationClaim
	for _, jobID := range jobIDs {
		if strings.TrimSpace(jobID) == "" {
			continue
		}
		rows, err := tx.QueryContext(ctx, claimSelect+` WHERE`+terminalClaimPredicate+` ORDER BY id`, jobID)
		if err != nil {
			return nil, err
		}
		before := len(retired)
		for rows.Next() {
			var c MaterializationClaim
			if err := rows.Scan(&c.ID, &c.CandidateID, &c.BrowserHolderGeneration, &c.MaterializationKind,
				&c.BindingID, &c.TabID, &c.Phase, &c.RouteIssuanceOrdinal, &c.EffectOrdinal, &c.LeaseUntil, &c.CreatedAt, &c.UpdatedAt); err != nil {
				_ = rows.Close()
				return nil, err
			}
			retired = append(retired, c)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
		if len(retired) == before {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE materialization_claims SET phase='abandoned', updated_at=?
			WHERE`+terminalClaimPredicate, stamp, jobID); err != nil {
			return nil, err
		}
	}
	if len(retired) == 0 {
		return nil, tx.Commit()
	}
	retiredBindings := make([]string, len(retired))
	for i, c := range retired {
		retiredBindings[i] = c.BindingID
	}
	if err := consumeCloseAuthorizationsTx(ctx, tx, retiredBindings, stamp); err != nil {
		return nil, err
	}
	// Same reason as the expiry path: a retired binding's surface is gone, so
	// its institution must not stay held.
	if err := releaseEntryLeasesForBindingsTx(ctx, tx, retiredBindings, ClaimReleaseJobTerminal, stamp); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return retired, nil
}

// AbandonStaleMaterializations transactionally fences every live claim issued
// by an older browser holder generation. Claims from the current generation
// remain untouched. Candidates are made eligible again only when no other live
// claim still owns them; terminal candidate states are never rewritten.
//
// The generation mismatch IS the evidence: the browser session that created
// that surface no longer exists, so nobody is left to sign in on it, and for a
// settled institutional effect nobody is left to produce an artifact winner
// either. That is why this sweep — unlike the lease-driven expiry path, whose
// permit veto deliberately protects a claim whose own session is still alive —
// covers a lapsed lease too, and vetoes only on an IN-FLIGHT permit. Something
// may still be happening at the provider under `held` or
// `unknown_completion`, and papio must never start a second attempt across an
// irreversible effect; `settled` means it is over.
//
// Measured live 2026-08-21: five claims sat `navigated` on closed tabs from
// generations 155-206 while the holder had reached 366, each carrying a settled
// permit, and every one of them fell through BOTH sweeps — this one because its
// lease had lapsed, the expiry one because a settled permit vetoed it. They
// were unreachable from the browser too: their candidates read `claimed`, so
// the scheduler never offered them and no claim request was ever made.
func (js *Store) AbandonStaleMaterializations(ctx context.Context, currentGeneration int64) (int64, error) {
	now := store.Now()
	tx, err := js.S.DB().BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if currentGeneration < 1 {
		return 0, ErrMaterializationStale
	}
	// This write and the claim insert share SQLite's writer lock. Keep the
	// marker through a daemon restart, even when there were no claims to sweep.
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO daemon_authority_key
		(singleton, hmac_key, created_at) VALUES (1, randomblob(32), ?)`, now); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE daemon_authority_key
		SET fenced_through_generation=MAX(COALESCE(fenced_through_generation, -1), ?)
		WHERE singleton=1`, currentGeneration-1); err != nil {
		return 0, err
	}

	var retiredBindings []string
	staleRows, err := tx.QueryContext(ctx, `SELECT binding_id FROM materialization_claims
		WHERE browser_holder_generation<>?
		  AND phase IN ('claimed','bound','route_issued','navigated','parked')
		  AND NOT EXISTS (SELECT 1 FROM effect_permits p WHERE p.claim_id=materialization_claims.id
			  AND p.status IN ('held','unknown_completion'))`,
		currentGeneration)
	if err != nil {
		return 0, err
	}
	for staleRows.Next() {
		var bindingID string
		if err := staleRows.Scan(&bindingID); err != nil {
			_ = staleRows.Close()
			return 0, err
		}
		retiredBindings = append(retiredBindings, bindingID)
	}
	if err := staleRows.Err(); err != nil {
		_ = staleRows.Close()
		return 0, err
	}
	_ = staleRows.Close()
	res, err := tx.ExecContext(ctx, `UPDATE materialization_claims
		SET phase='abandoned', updated_at=?
		WHERE browser_holder_generation<>?
		  AND phase IN ('claimed','bound','route_issued','navigated','parked')
		  AND NOT EXISTS (SELECT 1 FROM effect_permits p WHERE p.claim_id=materialization_claims.id
			  AND p.status IN ('held','unknown_completion'))`,
		now, currentGeneration)
	if err != nil {
		return 0, err
	}
	count, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err := consumeCloseAuthorizationsTx(ctx, tx, retiredBindings, now); err != nil {
		return 0, err
	}
	// The retired binding no longer names a live claim, but the fenced session
	// reported nothing about its tab. Release its entry in this transaction,
	// held until the current holder reconciles that surface
	// (releaseEntryLeasesForFencedBindingsTx). Claims with an in-flight
	// institutional permit were excluded above.
	if err := releaseEntryLeasesForFencedBindingsTx(ctx, tx, retiredBindings, now); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE browser_candidates
		SET status='eligible', updated_at=?
		WHERE status IN ('claimed','materializing')
		  AND NOT EXISTS (
			SELECT 1 FROM materialization_claims
			WHERE candidate_id=browser_candidates.id
			  AND phase IN ('claimed','bound','route_issued','navigated','parked')
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM artifact_winners
			WHERE candidate_id=browser_candidates.id
			  AND job_attempt_revision=browser_candidates.job_attempt_revision
		  )`, now); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return count, nil
}

func opaqueMaterializationID(prefix string) (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return prefix + "_" + hex.EncodeToString(raw[:]), nil
}

// DefaultCandidateReapBatch bounds how many candidate rows one poll sweep
// deletes.
const DefaultCandidateReapBatch = 200

// ReapTerminalCandidates deletes browser_candidates rows whose job is terminal
// and that nothing still depends on, at most limit rows per call. It is
// idempotent: a second call finds nothing left to delete.
//
// A candidate is kept when any of these holds:
//   - ANY materialization_claims row references it, live or retired. Retired
//     claims are still read (OperatorClosedSurfaceJobs), and the claim table's
//     ON DELETE CASCADE must never fire from here. Every effect permit reaches a
//     candidate only through its claim, so this also covers in-flight permits;
//   - an artifact_winners row references it. Winners stay as provenance, and
//     that foreign key has no cascade.
//
// No other foreign key points at browser_candidates.
func (js *Store) ReapTerminalCandidates(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = DefaultCandidateReapBatch
	}
	res, err := js.S.DB().ExecContext(ctx, `
		DELETE FROM browser_candidates WHERE id IN (
		  SELECT c.id FROM browser_candidates c
		    JOIN jobs j ON j.id=c.job_id
		   WHERE j.state IN ('cancelled','failed','imported','ready','unavailable')
		     AND NOT EXISTS (SELECT 1 FROM artifact_winners w WHERE w.candidate_id=c.id)
		     AND NOT EXISTS (SELECT 1 FROM materialization_claims m WHERE m.candidate_id=c.id)
		   ORDER BY c.created_at, c.id
		   LIMIT ?)`, limit)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}
