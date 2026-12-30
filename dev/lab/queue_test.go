// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

//go:build darwin

package lab

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"papio/internal/job"
)

// TestQueue mixes papers that cannot finish with papers that can. The browser
// drives one paper at a time. The daemon may open one paper by itself, so
// nothing but the queue can move the others.
func TestQueue(t *testing.T) {
	run, root, ext, id := setup(t)
	for _, name := range []string{"return", "away", "wall"} {
		t.Run(name, func(t *testing.T) {
			away := name == "away"
			watch(t, ext, away)
			var queue []*fixture
			add := func(kind string, auth bool) *fixture {
				f := newFixture(kind, len(queue))
				f.auth = auth
				queue = append(queue, f)
				return f
			}
			var first *fixture
			if name != "wall" {
				first = add("direct", true)
				first.signIn = 10 * time.Second
				first.direct = away
			} else {
				first = add("signin", true)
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
			l := start(t, run, root, ext, id, name, "[drive]\nenabled = true\nmax_opens_per_hour = 1\n", queue)
			t.Cleanup(func() { l.timeline(t) })
			waiting := map[string]*fixture{}
			for jid, f := range l.pending {
				if f.runnable() {
					waiting[jid] = f
				}
			}
			if late.runnable() {
				// It counts as waiting before its job exists.
				waiting[""] = late
			}
			runnable := len(waiting)
			var held time.Time
			for deadline := time.Now().Add(6 * time.Minute); len(waiting) > 0; time.Sleep(500 * time.Millisecond) {
				must(t, context.Cause(l.ctx))
				if waiting[""] != nil && l.confirmations(t) > 0 {
					waiting[l.submit(t, late)] = late
					delete(waiting, "")
				}
				// ADR-0028: a library page check does not lift the wall that a
				// sign-in left, so these papers wait for a person. Once only
				// they remain, the drive is free and none may take it.
				if away && !l.present.Load() && waiting[""] == nil && !slices.ContainsFunc(slices.Collect(maps.Values(waiting)), func(f *fixture) bool { return !f.auth || f == first }) {
					if held.IsZero() {
						held = time.Now()
					} else if time.Since(held) > 15*time.Second {
						for jid, f := range waiting {
							if n := l.drives(t, jid); n > 0 {
								t.Errorf("%s drove %d times with nobody there", f.doi, n)
							}
						}
						t.Logf("%6.1fs held %d papers ready for the operator", time.Since(l.began).Seconds(), len(waiting))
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
			if away && !l.present.Load() {
				t.Error("no paper waited for the operator: the scenario did not run")
			}
			l.checkTurns(t, first)
			if !t.Failed() {
				l.settled(t, runnable)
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

// checkTurns reads the browser's own accepts. A queued accept is not a drive.
func (l *lab) checkTurns(t *testing.T, first *fixture) {
	t.Helper()
	rows, err := l.db.DB().QueryContext(l.ctx, `SELECT job_id, kind, coalesce(json_extract(detail_json,'$.disposition'),json_extract(detail_json,'$.reason'),'')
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
		must(t, rows.Scan(&jid, &kind, &disposition))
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
		WHERE probe.verdict='warm_verified' AND probe.source='probe' AND probe.producer_observed_at >
			(SELECT min(at) FROM events WHERE kind='browser.auth_returned')`).Scan(&n))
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
