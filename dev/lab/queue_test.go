// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

//go:build darwin

package lab

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"papio/internal/job"
	"papio/internal/store"
	"papio/internal/store/storetest"
	"papio/internal/work"
)

// TestQueue mixes papers that cannot finish with papers that can. The browser
// drives one paper at a time. The daemon may open one paper by itself, so
// nothing but the queue can move the others.
func TestQueue(t *testing.T) {
	run, root, ext, id := setup(t)
	for _, name := range []string{"return", "away", "probe-only", "wall"} {
		t.Run(name, func(t *testing.T) {
			probeOnly := name == "probe-only"
			away := name == "away" || probeOnly
			watch(t, ext, away)
			var queue []*fixture
			add := func(kind string, auth bool) *fixture {
				f := newFixture(kind, len(queue))
				f.auth = auth
				queue = append(queue, f)
				return f
			}
			var first *fixture
			switch name {
			case "wall":
				first = add("signin", true)
			case "probe-only":
				first = add("refused", true)
			default:
				first = add("direct", true)
			}
			if name != "wall" {
				first.signIn = 10 * time.Second
				// A signed-in resolver landing would release the siblings
				// independently of the download.
				first.direct = away
			}
			// This peer holds the drive before the sign-in opens, about a
			// minute in, and still holds it when the session returns.
			add("direct", false).hold = 90 * time.Second
			add("ungranted", false)
			add("refused", false)
			add("redirect", false)
			add("direct", false)
			kind := "direct"
			if name == "wall" {
				kind = "signin"
			}
			for range 4 {
				add(kind, true)
			}
			// This paper is first offered with the session already proved.
			late := add(kind, true)
			late.late = true
			var menu chan struct{}
			if away {
				menu = make(chan struct{})
			}
			lc := trialConfig(t, "", "max_opens_per_hour = 1\n", "")
			lc.accountReady = menu
			l := startWith(t, run, root, ext, id, name, lc, queue)
			t.Cleanup(func() { l.timeline(t) })
			waiting := map[string]*fixture{}
			owner := trial{lab: l, paper: first}
			beforeProbe := 0
			for jid, f := range l.pending {
				if f == first {
					owner.jid = jid
				}
				if f.runnable() {
					waiting[jid] = f
					if !f.auth || f == first {
						beforeProbe++
					}
				}
			}
			if late.runnable() {
				// It counts as waiting before its job exists.
				waiting[""] = late
			}
			runnable := len(waiting)
			var lateID string
			var returnAt time.Time
			for deadline := time.Now().Add(6 * time.Minute); len(waiting) > 0; time.Sleep(500 * time.Millisecond) {
				must(t, context.Cause(l.ctx))
				// Leave the account menu blank until the owner has returned
				// and every runnable paper outside the waiting group is ready.
				// A PDF without a probe must not start a sibling.
				if menu != nil && beforeProbe == 0 &&
					owner.count(t, `SELECT count(*) FROM events WHERE job_id=? AND kind='browser.auth_returned'`, owner.jid) > 0 {
					l.checkHeldBack(t, first)
					if l.confirmations(t) != 0 {
						t.Fatal("the library confirmed the session before it showed the account menu")
					}
					close(menu)
					menu = nil
				}
				if waiting[""] != nil && menu == nil && l.confirmations(t) > 0 {
					lateID = l.submit(t, late)
					waiting[lateID] = late
					delete(waiting, "")
				}
				// The worker arms the 45s fallback before reporting the late
				// paper's hold. It does not report an unchanged reason twice.
				// Stay idle through the retry and allow its traffic to arrive.
				if probeOnly && lateID != "" && !l.present.Load() {
					if returnAt.IsZero() {
						if owner.count(t, `SELECT count(*) FROM events WHERE job_id=? AND kind='browser.queue_hold'
							AND json_extract(detail_json,'$.reason')='presence'`, lateID) > 0 {
							l.checkHeldBack(t, first)
							returnAt = time.Now().Add(45*time.Second + 5*time.Second)
						}
					} else if time.Now().After(returnAt) {
						l.checkHeldBack(t, first)
						l.present.Store(true)
					}
				}
				for jid, f := range waiting {
					if jid == "" {
						if time.Now().After(deadline) {
							t.Error("the session was never confirmed: the late paper did not run")
							delete(waiting, jid)
						}
						continue
					}
					row, err := l.jobs.Get(l.ctx, jid)
					must(t, err)
					if row.State == job.StateReady {
						l.verify(t, row, f)
						if !f.auth || f == first {
							beforeProbe--
						}
						t.Logf("%6.1fs %s ready", time.Since(l.began).Seconds(), f.doi)
						delete(waiting, jid)
					} else if time.Now().After(deadline) || row.TerminalReason != "" || row.State == job.StateNeedsReview {
						events, err := l.jobs.Events(l.ctx, jid)
						must(t, err)
						t.Errorf("%s stalled: state=%s events=%v", f.doi, row.State, events)
						delete(waiting, jid)
					}
				}
			}
			if name == "wall" {
				l.checkHeldBack(t, first)
			}
			if probeOnly && !l.present.Load() {
				t.Error("the late paper did not wait for the operator after the refusal")
			}
			l.checkTurns(t, first)
			if !t.Failed() {
				l.settled(t, runnable)
				if away {
					owner.checkIdleReturn(t, probeOnly)
				}
				must(t, os.WriteFile(root+"/completed", nil, 0600))
			}
		})
	}
}

func (l *lab) drives(t *testing.T, jid string) (n int) {
	t.Helper()
	must(t, l.db.DB().QueryRowContext(l.ctx, `SELECT count(*) FROM events WHERE job_id=? AND kind='browser.job_accept'
		AND json_extract(detail_json,'$.disposition') IS NULL`, jid).Scan(&n))
	return n
}

func (l *lab) checkHeldBack(t *testing.T, first *fixture) {
	t.Helper()
	for jid, f := range l.pending {
		if f == first || !f.auth {
			continue
		}
		if drives, traffic := l.drives(t, jid), f.traffic(); drives != 0 || len(traffic) != 0 {
			t.Fatalf("%s started before release: drives=%d traffic=%v", f.doi, drives, traffic)
		}
	}
}

func (c trial) checkIdleReturn(t *testing.T, probeOnly bool) {
	t.Helper()
	if !c.sawIdle.Load() {
		t.Error("the worker never saw a sign-in wall with the operator idle")
	}
	traffic := c.paper.traffic()
	if n := traffic["GET resolver.test/session 302"]; n != 1 {
		t.Errorf("got %d direct returns from sign-in, want one", n)
	}
	if probeOnly {
		if c.count(t, `SELECT count(*) FROM events WHERE job_id=? AND kind='browser.download_complete'`, c.jid) != 0 ||
			traffic["GET publisher.test/article 200"] != 1 {
			t.Error("the owner did not return to a refusal without a download")
		}
		return
	}
	if n := c.count(t, trackedDownloads, c.jid); n != 1 {
		t.Errorf("got %d tracked generic downloads between sign-in return and the first verified probe, want one", n)
	}
}

// The daemon can record a second completion to attach a file hash.
// Only the browser's own receipt carries the download ID.
const trackedDownloads = `SELECT count(*) FROM events d JOIN effect_permits p ON p.job_id=d.job_id
	AND p.drive_attempt_id=json_extract(d.detail_json,'$.producer.drive_attempt_id')
	AND p.ordinal=json_extract(d.detail_json,'$.producer.ordinal')
	AND p.revision=json_extract(d.detail_json,'$.producer.revision')
	AND p.effect_kind=json_extract(d.detail_json,'$.producer.effect_kind')
	AND p.strategy=json_extract(d.detail_json,'$.producer.strategy')
	WHERE d.job_id=? AND d.kind='browser.download_complete' AND json_extract(d.detail_json,'$.download_id') IS NOT NULL
	AND p.effect_kind='generic_drive' AND p.strategy='generic' AND p.status='settled'
	AND d.seq > (SELECT max(seq) FROM events WHERE job_id=d.job_id AND kind='browser.auth_returned')
	AND d.at < (SELECT min(producer_observed_at) FROM profile_evidence WHERE source='probe' AND verdict='warm_verified')`

func TestLibraryHandoffRollback(t *testing.T) {
	db, err := store.Open(t.Context(), storetest.DataDir(t))
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	l := &lab{ctx: t.Context(), db: db, jobs: &job.Store{S: db}}
	jid, err := l.jobs.CreateRequest(l.ctx, "wr_late", work.Work{DOI: "10.1234/lab.late"}, "", "", job.Policy{}, nil, job.PrincipalUnknown)
	must(t, err)
	_, err = db.DB().ExecContext(l.ctx, `CREATE TEMP TRIGGER reject_action BEFORE INSERT ON human_actions
		BEGIN SELECT RAISE(ABORT, 'fixture refused action'); END`)
	must(t, err)
	if err := l.parkLibrary(jid, true); err == nil || !strings.Contains(err.Error(), "fixture refused action") {
		t.Fatalf("expected action failure, got %v", err)
	}
	var state string
	must(t, db.DB().QueryRowContext(l.ctx, `SELECT state FROM jobs WHERE id=?`, jid).Scan(&state))
	if state != job.StateQueued {
		t.Fatalf("failed handoff left the job in %s, want queued", state)
	}
}

func TestTrackedDownloads(t *testing.T) {
	db, err := store.Open(t.Context(), storetest.DataDir(t))
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	c := trial{lab: &lab{ctx: t.Context(), db: db}}
	const before = "2026-12-30T14:45:21.123456100Z"
	const probe = "2026-12-30T14:45:21.123456900Z"
	const evidence = `WITH events(job_id,seq,at,kind,detail_json) AS (VALUES
		('owner',2,'2026-12-30T14:45:20.000000000Z','browser.auth_returned','{}'),
		('owner',?,?,'browser.download_complete',json_object('download_id',1,'producer',
			json_object('drive_attempt_id','attempt','ordinal',0,'revision','1','effect_kind',?,'strategy',?)))),
		effect_permits(job_id,drive_attempt_id,ordinal,revision,effect_kind,strategy,status) AS
			(VALUES ('owner','attempt',0,'1','generic_drive','generic','settled')),
		profile_evidence(source,verdict,producer_observed_at) AS (VALUES ('probe','warm_verified',?)) `
	for _, tc := range []struct {
		name, kind, strategy string
		seq                  int
		at                   string
		want                 int
	}{
		{"matching receipt", "generic_drive", "generic", 3, before, 1},
		{"wrong effect", "institutional", "generic", 3, before, 0},
		{"wrong strategy", "generic_drive", "adapter", 3, before, 0},
		{"before return", "generic_drive", "generic", 1, before, 0},
		{"at probe", "generic_drive", "generic", 3, probe, 0},
	} {
		if n := c.count(t, evidence+trackedDownloads, tc.seq, tc.at, tc.kind, tc.strategy, probe, "owner"); n != tc.want {
			t.Errorf("%s: got %d tracked downloads, want %d", tc.name, n, tc.want)
		}
	}
}

// checkTurns reads the browser's own accepts. A queued accept is not a drive.
func (l *lab) checkTurns(t *testing.T, first *fixture) {
	t.Helper()
	rows, err := l.db.DB().QueryContext(l.ctx, `SELECT job_id, kind, coalesce(json_extract(detail_json,'$.disposition'),json_extract(detail_json,'$.reason'),''),
		EXISTS (SELECT 1 FROM profile_evidence WHERE source='probe' AND verdict='warm_verified'
			AND producer_observed_at <= events.at)
		FROM events WHERE kind IN ('browser.job_accept','browser.handoff_reoffered','browser.auth_pending','browser.auth_returned') ORDER BY seq`)
	must(t, err)
	defer rows.Close()
	type turns struct{ driving, queued, reoffered int }
	count := map[string]*turns{}
	for jid := range l.pending {
		count[jid] = &turns{}
	}
	var pending, returned, resumed bool
	var ahead, order []string
	var drives, freed int
	for rows.Next() {
		var jid, kind, disposition string
		var probed bool
		must(t, rows.Scan(&jid, &kind, &disposition, &probed))
		c, f := count[jid], l.pending[jid]
		switch {
		case kind == "browser.auth_pending":
			pending = pending || f == first
			if f != first {
				t.Errorf("%s opened a second sign-in", f.doi)
			}
		case kind == "browser.auth_returned":
			returned = returned || f == first
		case kind == "browser.handoff_reoffered" && disposition == "institutional_session_live":
			c.reoffered++
		case kind == "browser.handoff_reoffered":
			freed++
		case disposition == "queued":
			c.queued++
		default:
			c.driving++
			drives++
			if first.direct && f.auth && f != first && !probed {
				t.Errorf("%s drove before the first verified resolver probe", f.doi)
			}
			order = append(order, strings.TrimPrefix(f.doi, doiPrefix))
			if returned && f == first {
				resumed = true
			} else if returned && !resumed {
				ahead = append(ahead, f.doi)
			}
		}
	}
	must(t, rows.Err())
	t.Logf("drive order: %v", order)
	reportPermits(t, l.db)
	if !pending || returned != (first.signIn > 0) {
		t.Errorf("sign-in pending=%v returned=%v: the scenario did not run", pending, returned)
	}
	if returned {
		t.Logf("sign-in confirmed by %d library page checks", l.confirmations(t))
		var gone int
		must(t, l.db.DB().QueryRowContext(l.ctx, `SELECT count(*) FROM profile_evidence WHERE verdict='signed_out'
			AND producer_observed_at > (SELECT min(at) FROM events WHERE kind='browser.auth_returned')`).Scan(&gone))
		if gone > 0 {
			t.Errorf("the library read signed out %d times after the return: waiting peers prove nothing", gone)
		}
	}
	// The browser alternates two local queues, so one other paper can go first.
	if len(ahead) > 1 {
		t.Errorf("%d papers drove ahead of the returned sign-in: %v", len(ahead), ahead)
	}
	// A turn freed by a finished drive may be offered once, to one paper.
	if freed > drives {
		t.Errorf("%d reoffers for %d drives", freed, drives)
	}
	for jid, c := range count {
		f := l.pending[jid]
		t.Logf("%s driving=%d queued=%d reoffered=%d", f.doi, c.driving, c.queued, c.reoffered)
		most := 1
		if f == first {
			most = 2 // once to sign in, once to fetch
		}
		if c.driving > most {
			t.Errorf("%s drove %d times", f.doi, c.driving)
		}
		if f.runnable() {
			if n := f.traffic()["GET publisher.test/paper.pdf 200"]; n != 1 {
				t.Errorf("%s fetched its PDF %d times, want one", f.doi, n)
			}
		}
		// A session is released once and confirmed once per paper.
		if c.reoffered > 2 {
			t.Errorf("%s churned: queued=%d reoffered=%d", f.doi, c.queued, c.reoffered)
		}
	}
}

// confirmations counts library page checks made after the sign-in returned.
// Without one no other paper may use the session, and waiting peers would
// show nothing about the queue.
func (l *lab) confirmations(t *testing.T) (n int) {
	t.Helper()
	must(t, l.db.DB().QueryRowContext(l.ctx, `SELECT count(*) FROM profile_evidence probe
		JOIN profile_evidence sign_in USING (institution_profile_id, institution_profile_revision, browser_holder_generation)
		WHERE sign_in.source='auth_return' AND sign_in.verdict='auth_returned' AND sign_in.browser_holder_generation > 0
		AND probe.verdict='warm_verified' AND probe.source='probe'
		AND probe.producer_observed_at > sign_in.producer_observed_at`).Scan(&n))
	return n
}

func (l *lab) timeline(t *testing.T) {
	rows, err := l.db.DB().Query(`SELECT coalesce(job_id,''), at, kind, detail_json FROM events
		WHERE kind LIKE 'browser.%' OR kind LIKE 'drive.%'
		UNION ALL SELECT '', producer_observed_at, 'evidence '||source||' '||verdict, '{}' FROM profile_evidence ORDER BY 2`)
	must(t, err)
	defer rows.Close()
	for rows.Next() {
		var jid, at, kind, raw string
		must(t, rows.Scan(&jid, &at, &kind, &raw))
		when, err := time.Parse(time.RFC3339Nano, at)
		must(t, err)
		var detail map[string]any
		must(t, json.Unmarshal([]byte(raw), &detail))
		name := "-"
		if f := l.pending[jid]; f != nil {
			name = strings.TrimPrefix(f.doi, doiPrefix)
		}
		b, _ := json.Marshal(detail)
		t.Logf("%6.1fs %-12s %s %.200s", when.Sub(l.began).Seconds(), name, kind, b)
	}
	must(t, rows.Err())
}
