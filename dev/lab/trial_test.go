// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

//go:build darwin

package lab

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"slices"
	"testing"
	"time"

	"papio/internal/config"
	"papio/internal/job"
)

// trialLimit bounds one request. A sign-in route can wait a minute for the
// daemon's paced open before the browser sees it.
const trialLimit = 4 * time.Minute

// trial is one request of the comparison in its own home.
type trial struct {
	*lab
	paper *fixture
	jid   string
}

// TestTrial repeats a two-group trial (A and B), open chapters (C),
// multi-page downloads and failed sign-in servers against synthetic pages,
// each with a fresh daemon, profile and store. No decision backend is
// configured: the extension suite owns the model's own steps.
func TestTrial(t *testing.T) {
	run, root, ext, id := setup(t)
	digests := map[string]string{}
	ready := func(t *testing.T, c trial) { digests[t.Name()] = c.ready(t) }
	signed := signedLanding()
	for _, arm := range []struct {
		name    string
		paper   func() *fixture
		behind  func() *fixture // a second paper, queued after the first
		browser string
		check   func(*testing.T, trial)
	}{
		{name: "A1", paper: returnedPaper, browser: "ezproxy_prefix = '" + proxyPrefix + "'\n", check: checkReturned},
		{name: "A2", check: ready, paper: func() *fixture {
			f := sharedPaper("redirect")
			f.hold, f.pdfHold = 10*time.Second, 8*time.Second
			return f
		}},
		{name: "A3", paper: spentPaper, check: checkSpent},
		{name: "B1", paper: slashPaper, check: checkHeld("ambiguous_doi", printedDOI)},
		{name: "B2", check: ready, paper: func() *fixture {
			f := sharedPaper("viewer")
			f.hold = 5 * time.Second
			return f
		}},
		{name: "B3", paper: credentialPaper, check: checkCredential},
		{name: "C1", paper: openChapter, check: func(t *testing.T, c trial) { c.ready(t) }},
		{name: "C2", paper: swappedChapter, check: checkHeld("foreign_doi", siblingDOI)},
		{name: "C3", paper: closedChapter, check: func(t *testing.T, c trial) { c.refused(t, job.OAFallbackReason) }},
		{name: "DelayedCover", paper: delayedCover, check: func(t *testing.T, c trial) { c.ready(t) }},
		{name: "SignedLanding", paper: waitingPaper, behind: func() *fixture { return signed }, check: checkSignedLanding(signed)},
		{name: "CommentaryBundle", paper: commentaryBundle, check: checkHeld("foreign_doi", siblingDOI)},
		{name: "ProviderFault", paper: providerFault, check: checkProviderFault},
		{name: "ProviderFaultStuck", paper: stuckFault, behind: queuedPaper, check: checkFaultStuck("GET ungranted.test" + faultPath + " 500")},
		{name: "GatewayFaultStuck", paper: stuckGateway, behind: queuedPaper, check: checkFaultStuck("GET " + gatewayHost + "/saml/2/sso 200")},
	} {
		t.Run(arm.name, func(t *testing.T) {
			f := arm.paper()
			// A second route after a sign-in can need a person at the browser.
			// Do not let the test machine's own idle state decide that.
			attended := f.name == "fault"
			watch(t, ext, attended)
			queue := []*fixture{f}
			if arm.behind != nil {
				queue = append(queue, arm.behind())
			}
			index := ""
			if f.handoff == listedHandoff {
				index = listing(t, f).URL
			}
			l := startWith(t, run, root, ext, id, arm.name, trialConfig(t, arm.browser, "", index), queue)
			l.present.Store(attended)
			t.Cleanup(func() { l.timeline(t) })
			arm.check(t, l.trialOf(f))
			if !t.Failed() {
				must(t, os.WriteFile(root+"/completed", nil, 0600))
			}
		})
	}
	// Each group fetched its own copy. The same work must give the same file.
	if len(digests) == 2 {
		if got := slices.Compact(slices.Collect(maps.Values(digests))); len(got) != 1 {
			t.Errorf("the two groups hold different files: %v", digests)
		}
	}
}

func (l *lab) trialOf(f *fixture) trial {
	c := trial{lab: l, paper: f}
	for jid, pending := range l.pending {
		if pending == f {
			c.jid = jid
		}
	}
	return c
}

// until waits for done. Any state the paper cannot leave by itself ends the
// wait early.
func (c trial) until(t *testing.T, what string, done func(*job.Row) bool) *job.Row {
	t.Helper()
	for {
		must(t, context.Cause(c.ctx))
		row, err := c.jobs.Get(c.ctx, c.jid)
		must(t, err)
		if done(row) {
			return row
		}
		if job.Terminal(row.State) || row.State == job.StateNeedsReview || row.State == job.StateRetryWait || time.Since(c.began) > trialLimit {
			reportPermits(t, c.db)
			events, err := c.jobs.Events(c.ctx, c.jid)
			must(t, err)
			t.Fatalf("%s: no %s: state=%s reason=%q events=%v", c.paper.doi, what, row.State, row.TerminalReason, events)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func (c trial) reaches(t *testing.T, state string) *job.Row {
	t.Helper()
	return c.until(t, state, func(row *job.Row) bool { return row.State == state })
}

// rests fails when a paper that has stopped changes state or sends a request.
func (c trial) rests(t *testing.T, state string, d time.Duration) {
	t.Helper()
	before := c.paper.traffic()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
		must(t, context.Cause(c.ctx))
		row, err := c.jobs.Get(c.ctx, c.jid)
		must(t, err)
		if row.State != state {
			t.Fatalf("%s left %s for %s", c.paper.doi, state, row.State)
		}
	}
	if after := c.paper.traffic(); !maps.Equal(before, after) {
		t.Errorf("%s sent more requests after it stopped: %v, then %v", c.paper.doi, before, after)
	}
}

func (c trial) count(t *testing.T, query string, args ...any) (n int) {
	t.Helper()
	must(t, c.db.DB().QueryRowContext(c.ctx, query, args...).Scan(&n))
	return n
}

func (c trial) openActions(t *testing.T) []job.HumanAction {
	t.Helper()
	open, err := c.jobs.ListOpenHumanActionsForJobs(c.ctx, []string{c.jid})
	must(t, err)
	return open
}

// history is the part of a paper's event log that the checks read.
type history struct {
	outcomes []string // provider outcomes in order, repeats of one ending removed
	routes   []string // why each further attempt began
	parks    int      // how many times the paper entered awaiting_human
	kinds    map[string]int
}

func (c trial) history(t *testing.T) history {
	t.Helper()
	events, err := c.jobs.Events(c.ctx, c.jid)
	must(t, err)
	h := history{kinds: map[string]int{}}
	for _, event := range events {
		kind, _ := event["kind"].(string)
		detail, _ := event["detail"].(map[string]any)
		h.kinds[kind]++
		switch kind {
		case "browser.provider_outcome":
			outcome, _ := detail["outcome"].(string)
			h.outcomes = append(h.outcomes, outcome)
		case "job.retry_requested":
			reason, _ := detail["reason"].(string)
			h.routes = append(h.routes, reason)
		case "job.transition":
			if detail["to"] == job.StateAwaitingHuman {
				h.parks++
			}
		}
	}
	h.outcomes = slices.Compact(h.outcomes)
	return h
}

func (c trial) ready(t *testing.T) string {
	t.Helper()
	sha := c.verify(t, c.reaches(t, job.StateReady), c.paper)
	c.settled(t, 1)
	if open := c.openActions(t); len(open) != 0 {
		t.Errorf("a ready paper still asks for a person: %+v", open)
	}
	if n := c.count(t, `SELECT count(*) FROM artifacts`); n != 1 {
		t.Errorf("%d artifacts in a fresh store, want 1", n)
	}
	return sha
}

// refused checks the ending both refused papers share: each route had one
// turn, and discovery did not put the paper in front of a person again.
func (c trial) refused(t *testing.T, fallback string) history {
	t.Helper()
	row := c.reaches(t, job.StateUnavailable)
	if row.TerminalReason != string(job.TerminalReasonNoEntitlement) || row.ArtifactSHA256 != "" {
		t.Errorf("stopped with reason %q and artifact %q, want no_entitlement and none", row.TerminalReason, row.ArtifactSHA256)
	}
	c.rests(t, job.StateUnavailable, 15*time.Second)
	if open := c.openActions(t); len(open) != 0 {
		t.Errorf("a finished paper still asks for a person: %+v", open)
	}
	h := c.history(t)
	if !slices.Equal(h.outcomes, []string{"ui_changed", "no_entitlement"}) || !slices.Equal(h.routes, []string{fallback}) {
		t.Errorf("outcomes %v, further attempts %v, want ui_changed, no_entitlement and one %s", h.outcomes, h.routes, fallback)
	}
	if h.parks != 1 || h.kinds["browser.no_entitlement_requeue"] != 1 {
		t.Errorf("entered awaiting_human %d times with %d requeues, want 1 and 1", h.parks, h.kinds["browser.no_entitlement_requeue"])
	}
	c.settled(t, 0)
	return h
}

func checkReturned(t *testing.T, c trial) {
	h := c.refused(t, job.PublisherFirstFallbackReason)
	if h.kinds["browser.auth_pending"] != 1 || h.kinds["browser.auth_returned"] != 1 {
		t.Errorf("sign-in pending=%d returned=%d, want 1 and 1", h.kinds["browser.auth_pending"], h.kinds["browser.auth_returned"])
	}
}

// Live 2026-12-30: discovery listed the failed open page again and the paper
// parked on it a second time.
func checkSpent(t *testing.T, c trial) {
	h := c.refused(t, job.OAFallbackReason)
	if h.kinds["job.oa_browser_hint"] != 1 || h.kinds[job.OAHandoffFallbackEvent] != 1 {
		t.Errorf("open routes found=%d spent=%d, want 1 and 1", h.kinds["job.oa_browser_hint"], h.kinds[job.OAHandoffFallbackEvent])
	}
	// Without the second listing the spent address never came back, and the
	// run would show nothing.
	if n := c.count(t, `SELECT count(*) FROM attempts WHERE job_id=? AND stage='resolve' AND source=? AND outcome='success' AND detail='candidates=1'`,
		c.jid, config.SourceUnpaywall); n != 2 {
		t.Errorf("the open page was listed %d times, want before and after the refusal", n)
	}
}

// checkHeld expects the served file in one identity review, not in the
// library: it prints the DOI found, which is not the requested one.
func checkHeld(reason, found string) func(*testing.T, trial) {
	return func(t *testing.T, c trial) {
		row := c.reaches(t, job.StateNeedsReview)
		c.rests(t, job.StateNeedsReview, 10*time.Second)
		if n := c.count(t, `SELECT count(*) FROM artifacts`); n != 0 || row.ArtifactSHA256 != "" {
			t.Errorf("an undecided file was published: %d artifacts, job artifact %q", n, row.ArtifactSHA256)
		}
		reviews, _, err := c.jobs.ReviewActions(c.ctx, true, "", 10, 0)
		must(t, err)
		if len(reviews) != 1 || reviews[0].Action.Kind != "verify_identity" || reviews[0].ReviewEvidence == nil {
			t.Fatalf("open reviews %+v, want one identity review with evidence", reviews)
		}
		if e := reviews[0].ReviewEvidence; e.Reason != reason || e.RequestedDOI != c.paper.doi || e.FoundDOI != found {
			t.Errorf("review evidence %+v, want %s: %s against %s", *e, reason, c.paper.doi, found)
		}
		if year := c.paper.year; year != 0 && reviews[0].ReviewEvidence.RequestedYear != fmt.Sprint(year) {
			t.Errorf("review requested year %q, want %d", reviews[0].ReviewEvidence.RequestedYear, year)
		}
		held, err := os.ReadFile(reviews[0].Action.QuarantinePath)
		must(t, err)
		if want := fmt.Sprintf("%x", sha256.Sum256(c.paper.pdf)); !bytes.Equal(held, c.paper.pdf) || reviews[0].Action.QuarantineSHA256 != want {
			t.Errorf("the held file is not the served one: %d bytes, sha256=%s", len(held), reviews[0].Action.QuarantineSHA256)
		}
		c.settled(t, 1)
	}
}

// Live 2027-01-02: Chrome closed the tab 11 ms after the download began, and
// papio reported that as the operator's cancellation.
func checkSignedLanding(f *fixture) func(*testing.T, trial) {
	return func(t *testing.T, waiting trial) {
		waiting.until(t, "sign-in tab", func(*job.Row) bool { return waiting.history(t).kinds["browser.auth_pending"] > 0 })
		c := trial{lab: waiting.lab, paper: f, jid: waiting.submit(t, f)}
		worker := func() (got [4]string, held bool) {
			c.mu.Lock()
			defer c.mu.Unlock()
			got, held = c.worker[c.jid]
			return got, held
		}
		tabless := false
		row := c.until(t, job.StateReady, func(row *job.Row) bool {
			got, held := worker()
			tabless = tabless || held && got[1] == "awaiting_download" && got[3] == ""
			return row.State == job.StateReady
		})
		c.verify(t, row, f)
		if !tabless {
			t.Error("the tab stayed open during the download, so this run shows nothing")
		}
		if h := c.history(t); len(h.outcomes) != 0 || len(h.routes) != 0 {
			t.Errorf("outcomes %v, further attempts %v, want none", h.outcomes, h.routes)
		}
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(250 * time.Millisecond) {
			got, held := worker()
			if !held {
				break
			}
			if time.Now().After(end) {
				t.Fatalf("the worker still holds the finished paper: %q", got[1:])
			}
		}
	}
}

// Live 2026-12-31: a publisher's sign-in server failed once after a silent
// sign-in, and the paper waited on its error page. The same route works when
// it is opened again.
func checkProviderFault(t *testing.T, c trial) {
	c.ready(t)
	h := c.history(t)
	if h.kinds["browser.auth_pending"] != 1 || h.kinds["browser.auth_returned"] != 1 {
		t.Errorf("sign-in pending=%d returned=%d, want 1 and 1", h.kinds["browser.auth_pending"], h.kinds["browser.auth_returned"])
	}
	if h.parks != 1 || len(h.routes) != 0 {
		t.Errorf("entered awaiting_human %d times with further attempts %v, want 1 and none", h.parks, h.routes)
	}
}

// Live 2026-12-31: one error page kept four papers of its institution queued,
// and in the next run another kind kept seven. One retry is enough: after it
// the page may keep its own paper, but not the next one. failure is the
// request that serves the error page.
func checkFaultStuck(failure string) func(*testing.T, trial) {
	return func(t *testing.T, c trial) {
		var next trial
		for _, f := range c.pending {
			if f != c.paper {
				next = c.trialOf(f)
			}
		}
		next.until(t, job.StateReady, func(row *job.Row) bool {
			if len(next.paper.traffic()) != 0 && c.paper.traffic()[failure] < 2 {
				t.Fatalf("%s started before the sign-in ahead of it failed twice", next.paper.doi)
			}
			return row.State == job.StateReady
		})
		next.ready(t)
		// The daemon's own open ignores the sign-in ahead, so it would prove
		// nothing about the queue.
		if n := next.count(t, `SELECT count(*) FROM events WHERE job_id=? AND kind='drive.paced_open'`, next.jid); n != 0 {
			t.Errorf("the daemon opened the queued paper itself %d times", n)
		}
		c.rests(t, job.StateAwaitingHuman, 20*time.Second)
		h := c.history(t)
		if h.kinds["browser.auth_pending"] != 1 || h.kinds["browser.auth_returned"] != 0 {
			t.Errorf("sign-in pending=%d returned=%d, want 1 and 0", h.kinds["browser.auth_pending"], h.kinds["browser.auth_returned"])
		}
		if n := c.count(t, `SELECT count(*) FROM events WHERE job_id=? AND kind='browser.handoff_failed' AND json_extract(detail_json,'$.outcome')='route_ended'`, c.jid); n != 1 {
			t.Errorf("the daemon heard %d times that the route ended, want 1", n)
		}
		if len(h.outcomes) != 0 || len(h.routes) != 0 {
			t.Errorf("outcomes %v, further attempts %v, want none", h.outcomes, h.routes)
		}
		if open := c.openActions(t); len(open) != 1 || open[0].Kind != "openurl_handoff" || !open[0].RequiresAuth {
			t.Errorf("open actions %+v, want one handoff that needs a sign-in", open)
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if got := c.worker[c.jid]; got[1] != "auth_pending" || got[3] != "tab" {
			t.Errorf("the worker last reported %q, want a sign-in wait with its tab", got[1:])
		}
	}
}

// A person has to type a password here. Waiting is the correct result.
func checkCredential(t *testing.T, c trial) {
	c.until(t, "sign-in wait", func(*job.Row) bool { return c.history(t).kinds["browser.auth_pending"] > 0 })
	c.rests(t, job.StateAwaitingHuman, 20*time.Second)
	h := c.history(t)
	if h.kinds["browser.auth_pending"] != 1 || h.kinds["browser.auth_returned"] != 0 {
		t.Errorf("sign-in pending=%d returned=%d, want 1 and 0", h.kinds["browser.auth_pending"], h.kinds["browser.auth_returned"])
	}
	if !slices.Equal(h.outcomes, []string{"ui_changed"}) || !slices.Equal(h.routes, []string{job.OAFallbackReason}) {
		t.Errorf("outcomes %v, further attempts %v, want one failed open page and one library attempt", h.outcomes, h.routes)
	}
	if open := c.openActions(t); len(open) != 1 || open[0].Kind != "openurl_handoff" || !open[0].RequiresAuth {
		t.Errorf("open actions %+v, want one handoff that needs a sign-in", open)
	}
	if n := c.count(t, `SELECT count(*) FROM human_gate_observations WHERE gate_type=? AND status=?`,
		string(job.HumanGateLogin), string(job.HumanGateOpen)); n != 1 {
		t.Errorf("%d open login gates, want 1", n)
	}
	if n := c.count(t, `SELECT count(*) FROM artifacts`); n != 0 {
		t.Errorf("%d artifacts behind an unfinished sign-in", n)
	}
	c.settled(t, 0)
}
