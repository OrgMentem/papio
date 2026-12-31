// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package browser

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"papio/internal/acquisitionagent"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/store"
	"papio/internal/work"
)

const (
	agentFallbackFeature = "agent_fallback_v1"
	// Defaults for SetAgentLimits.
	agentDecisionLimit   = 60
	agentAttemptDuration = 10 * time.Minute
	agentRequestDuration = 30 * time.Second
)

// agentRequest is one decision request of either wire, normalized so the
// mailbox, budget, and authority code serve both. observation is what the
// backend sees: a v1 observation converted to v2, or a v2 observation whose
// text_sources were intersected with what the daemon can resolve. wireDigest
// is the exact wire payload, for retransmission matching.
type agentRequest struct {
	wire           int
	requestID      string
	driveAttemptID string
	ordinal        int64
	strategy       string
	revision       string
	observation    acquisitionagent.ObservationV2
	wireDigest     string
}

func agentRequestV1(p *protocol.AgentDecideRequestV1Payload) agentRequest {
	raw, _ := json.Marshal(p)
	return agentRequest{wire: 1, requestID: p.RequestID, driveAttemptID: p.DriveAttemptID, ordinal: p.Ordinal,
		strategy: p.Strategy, revision: p.Revision, observation: p.Observation.V2(), wireDigest: string(raw)}
}

func agentRequestV2(p *protocol.AgentDecideRequestV2Payload) agentRequest {
	raw, _ := json.Marshal(p)
	observation := p.Observation
	observation.Controls = slices.Clone(p.Observation.Controls)
	return agentRequest{wire: 2, requestID: p.RequestID, driveAttemptID: p.DriveAttemptID, ordinal: p.Ordinal,
		strategy: p.Strategy, revision: p.Revision, observation: observation, wireDigest: string(raw)}
}

// agentOutcome is a result before it is framed for its wire.
type agentOutcome struct {
	outcome string
	detail  string
	choice  string                  // wire 1
	action  *protocol.AgentActionV2 // wire 2
}

// An in-memory reply mailbox, not acquisition authority. The existing durable
// effect permit authorizes the attempt; job events reserve its inference budget.
// A restart discards every decision, and a repeated durable request cannot spend
// again. No cloud credential or page text enters either storage tier.
type pendingAgentDecision struct {
	sessionID  string
	jobID      string
	generation int64
	permitID   string
	deadline   time.Time
	request    agentRequest
	// texts and urls hold the resolved value of each text and url source
	// offered to the backend. They live only in this mailbox, never in a
	// receipt.
	texts  map[string]string
	urls   map[string]string
	cancel context.CancelFunc
	result *agentOutcome
}

// SetAcquisitionBackend is called during bootstrap, before serving browser IPC.
// A local backend implements the same interface without cloud credentials.
func (b *Bridge) SetAcquisitionBackend(backend acquisitionagent.Backend) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, pending := range b.agentDecisions {
		pending.cancel()
	}
	b.agentDecisions = make(map[string]*pendingAgentDecision)
	b.agentBackend = backend
}

// SetAgentLimits sets the decision count and attempt wall time of one drive
// attempt, and the deadline of one backend request. A non-positive argument
// keeps that limit's default (60 decisions, 10 minutes, 30 seconds).
func (b *Bridge) SetAgentLimits(maxDecisions int, attempt, request time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.agentMaxDecisions, b.agentAttemptLimit, b.agentRequestLimit = agentDecisionLimit, agentAttemptDuration, agentRequestDuration
	if maxDecisions > 0 {
		b.agentMaxDecisions = maxDecisions
	}
	if attempt > 0 {
		b.agentAttemptLimit = attempt
	}
	if request > 0 {
		b.agentRequestLimit = request
	}
}

// CloseAcquisitionBackend fences completions before the owning System closes
// its database. Network cancellation cannot leave an asynchronous store writer.
// It also ends the adoptions that a Sync started, and waits for them: one that is
// cut short parks its job again with the file still in the landing directory.
func (b *Bridge) CloseAcquisitionBackend() {
	b.closeAcquisition()
	b.stopAdoptions()
	b.adoptionRuns.Wait()
}

func (b *Bridge) closeAcquisition() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.agentClosed = true
	b.retireNativeDownloads("")
	for _, pending := range b.agentDecisions {
		pending.cancel()
	}
	b.agentDecisions = nil
}

func agentResult(outcome, detail string) agentOutcome {
	return agentOutcome{outcome: outcome, detail: detail}
}

func (b *Bridge) agentReply(jobID string, req *agentRequest, o agentOutcome) ([]json.RawMessage, error) {
	var frame json.RawMessage
	var err error
	if req.wire == 2 {
		frame, err = b.frame(protocol.MsgAgentDecideResultV2, jobID, protocol.AgentDecideResultV2Payload{
			RequestID: req.requestID, ObservationRevision: req.observation.Revision, Outcome: o.outcome, Detail: o.detail, Action: o.action})
	} else {
		frame, err = b.frame(protocol.MsgAgentDecideResultV1, jobID, protocol.AgentDecideResultV1Payload{
			RequestID: req.requestID, ObservationRevision: req.observation.Revision, Outcome: o.outcome, Detail: o.detail, Choice: o.choice})
	}
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

// agentAuthority is always called under b.mu. It checks the existing permit,
// holder, the wire's negotiated feature, current epoch, delegated handoff,
// safety domain, and work identity. Possession of a request ID or of a model
// answer grants none of these.
func (b *Bridge) agentAuthority(ctx context.Context, sessionID, jobID string, req *agentRequest) (*job.EffectPermit, *job.Row, bool) {
	if b.agentClosed || b.agentBackend == nil || req == nil || req.strategy != "generic" {
		return nil, nil, false
	}
	feature := agentFallbackFeature
	if req.wire == 2 {
		feature = protocol.AgentActionsV2Feature
	}
	holder := b.arbitration.holderSession()
	if holder == nil || !slices.Contains(holder.Features, feature) {
		return nil, nil, false
	}
	permit, ok := b.currentGenericDriveAuthority(ctx, sessionID, jobID, req.driveAttemptID, req.ordinal, req.strategy, req.revision)
	if !ok {
		return nil, nil, false
	}
	row, err := b.jobs.Get(ctx, jobID)
	if err != nil {
		return nil, nil, false
	}
	doi, err := work.NormalizeDOI(row.Work.DOI)
	return permit, row, err == nil && doi == req.observation.DOI
}

// Session lifecycle calls this under b.mu, including for already completed
// replies. A browser that never polls again cannot occupy a decision slot.
func (b *Bridge) retireAgentDecisions(sessionID string) {
	b.retireNativeDownloads(sessionID)
	for id, pending := range b.agentDecisions {
		if pending.sessionID == sessionID || pending.generation != b.arbitration.generation() {
			pending.cancel()
			delete(b.agentDecisions, id)
		}
	}
}

// Called by Sync under b.mu for agent_decide_request_v1.
func (b *Bridge) agentDecide(ctx context.Context, sessionID, jobID string, p *protocol.AgentDecideRequestV1Payload) ([]json.RawMessage, error) {
	req := agentRequestV1(p)
	return b.agentDecideRequest(ctx, sessionID, jobID, &req)
}

// Called by Sync under b.mu for agent_decide_request_v2.
func (b *Bridge) agentDecideV2(ctx context.Context, sessionID, jobID string, p *protocol.AgentDecideRequestV2Payload) ([]json.RawMessage, error) {
	req := agentRequestV2(p)
	return b.agentDecideRequest(ctx, sessionID, jobID, &req)
}

// agentTexts resolves every text source this job can supply: the work's DOI
// and title, and the institution profile's institution_name, else its
// OpenAthens domain. A value longer than the wire's typed-text limit is left
// out, never truncated.
func (b *Bridge) agentTexts(row *job.Row) map[string]string {
	texts := make(map[string]string, 3)
	add := func(source, value string) {
		if strings.TrimSpace(value) != "" && utf8.ValidString(value) && utf8.RuneCountInString(value) <= acquisitionagent.MaxTypedTextRunes {
			texts[source] = value
		}
	}
	if doi, err := work.NormalizeDOI(row.Work.DOI); err == nil {
		add(acquisitionagent.TextSourceDOI, doi)
	}
	add(acquisitionagent.TextSourceTitle, row.Work.Title)
	inst, _ := b.cfg.InstitutionFor(row.Policy.Resolver)
	name := inst.InstitutionName
	if name == "" {
		name = inst.OpenAthensDomain
	}
	add(acquisitionagent.TextSourceInstitution, name)
	return texts
}

// It reserves paid work durably then returns at once; the ordinary
// native-host poll carries the eventual correlated response.
func (b *Bridge) agentDecideRequest(ctx context.Context, sessionID, jobID string, req *agentRequest) ([]json.RawMessage, error) {
	if b.agentBackend == nil || b.agentClosed {
		return b.agentReply(jobID, req, agentResult("unavailable", "No acquisition decision backend is configured."))
	}
	permit, row, authorized := b.agentAuthority(ctx, sessionID, jobID, req)
	if !authorized {
		return b.agentReply(jobID, req, agentResult("stale", "The acquisition attempt is no longer current."))
	}
	// A departed holder cannot consume a mailbox forever. Its durable call
	// reservation remains, but its response has no authority in this session.
	for oldJobID, pending := range b.agentDecisions {
		if pending.sessionID != sessionID || pending.generation != b.arbitration.generation() {
			pending.cancel()
			delete(b.agentDecisions, oldJobID)
		}
	}
	if pending := b.agentDecisions[jobID]; pending != nil {
		// An exact retransmission waits for the original response. Any other
		// concurrent observation must wait; it never starts a second call.
		if pending.sessionID == sessionID && pending.request.wire == req.wire && pending.request.wireDigest == req.wireDigest {
			return nil, nil
		}
		return b.agentReply(jobID, req, agentResult("stale", "Another decision is pending for this attempt."))
	}
	events, err := b.jobs.Events(ctx, jobID)
	if err != nil {
		return b.agentReply(jobID, req, agentResult("unavailable", "The decision budget is unavailable."))
	}
	count := 0
	deadline := b.now().Add(b.agentAttemptLimit)
	for _, event := range events {
		if event["kind"] != "browser.agent_decision_requested" {
			continue
		}
		d, _ := event["detail"].(map[string]any)
		if stringDetail(d, "permit_id") != permit.ID {
			continue
		}
		count++
		if stringDetail(d, "request_id") == req.requestID {
			return b.agentReply(jobID, req, agentResult("stale", "This decision request was already consumed."))
		}
		firstDeadline, parseErr := time.Parse(time.RFC3339Nano, stringDetail(d, "deadline"))
		if parseErr != nil {
			return b.agentReply(jobID, req, agentResult("exhausted", "The saved decision budget cannot be resumed."))
		}
		if firstDeadline.Before(deadline) {
			deadline = firstDeadline
		}
	}
	if count >= b.agentMaxDecisions || !b.now().Before(deadline) {
		return b.agentReply(jobID, req, agentResult("exhausted", "The acquisition attempt reached its decision or time budget."))
	}
	if len(b.agentDecisions) >= maxOutstandingOffers {
		return b.agentReply(jobID, req, agentResult("unavailable", "The decision backend is busy."))
	}
	var texts, urls map[string]string
	if req.wire == 2 {
		// The backend is offered only the sources this job can resolve, so a
		// model never names one that cannot be typed or loaded.
		texts = b.agentTexts(row)
		offered := make([]string, 0, len(req.observation.TextSources))
		for _, source := range req.observation.TextSources {
			if _, ok := texts[source]; ok {
				offered = append(offered, source)
			}
		}
		req.observation.TextSources = offered
		urls = b.agentURLs(ctx, row)
		req.observation.URLSources = nil
		for _, source := range []string{acquisitionagent.URLSourceDOI, acquisitionagent.URLSourceRoute} {
			if _, ok := urls[source]; ok {
				req.observation.URLSources = append(req.observation.URLSources, source)
			}
		}
	}
	err = b.jobs.S.AppendEvent(ctx, jobID, "browser.agent_decision_requested", map[string]any{
		"permit_id": permit.ID, "request_id": req.requestID, "observation_revision": req.observation.Revision,
		"decision_number": count + 1, "deadline": deadline.UTC().Format(time.RFC3339Nano), "wire": req.wire,
	})
	if err != nil {
		return b.agentReply(jobID, req, agentResult("unavailable", "The decision budget could not be reserved."))
	}
	requestContext, cancel := context.WithTimeout(context.Background(), min(b.agentRequestLimit, deadline.Sub(b.now())))
	pending := &pendingAgentDecision{sessionID: sessionID, jobID: jobID, generation: b.arbitration.generation(), permitID: permit.ID,
		deadline: deadline, request: *req, texts: texts, urls: urls, cancel: cancel}
	if b.agentDecisions == nil {
		b.agentDecisions = make(map[string]*pendingAgentDecision)
	}
	b.agentDecisions[jobID] = pending
	backend := b.agentBackend
	// #nosec G118 -- the decision outlives this poll by design: its context is
	// bounded by the decision deadline, and cancellation arrives through
	// pending.cancel and the job-state observer, not the browser request.
	go b.runAgentDecision(requestContext, pending, backend)
	return nil, nil
}

var (
	agentMediaType   = regexp.MustCompile(`^[a-z]+/[a-z0-9][a-z0-9.+-]*$`)
	agentFileLabel   = regexp.MustCompile(`(?i)\b(?:pdf|download)\b`)
	agentPDFPathPart = regexp.MustCompile(`(?i)/(?:pdf|epdf|pdfft|pdfdirect)(?:/|$)`)
)

// agentPageFacts says what kind of page the model decided on. It holds counts
// and flags, never the page's host, path, title, text, labels, or addresses.
// Controls, LinksPDF, and FileControls count enabled controls only. A v1
// observation carries no page, so there only the control counts say anything.
type agentPageFacts struct {
	ContentType  string `json:"content_type,omitempty"`
	HTTPStatus   int    `json:"http_status,omitempty"`
	Controls     int    `json:"controls"`
	LinksPDF     int    `json:"links_pdf"`
	FileControls int    `json:"file_controls"`
	TextLines    int    `json:"text_lines"`
	PDFPath      bool   `json:"pdf_path"`
}

func agentPageFactsOf(o *acquisitionagent.ObservationV2) agentPageFacts {
	facts := agentPageFacts{HTTPStatus: o.Page.HTTPStatus, TextLines: len(o.Text), PDFPath: agentPDFPathPart.MatchString(o.Page.Path)}
	mediaType, _, _ := strings.Cut(o.Page.ContentType, ";")
	if mediaType = strings.ToLower(strings.TrimSpace(mediaType)); agentMediaType.MatchString(mediaType) {
		facts.ContentType = mediaType
	}
	for i := range o.Controls {
		c := &o.Controls[i]
		if c.Disabled {
			continue
		}
		facts.Controls++
		pdf := c.PDF != nil && *c.PDF
		if pdf {
			facts.LinksPDF++
		}
		if pdf || agentFileLabel.MatchString(c.Label) {
			facts.FileControls++
		}
	}
	return facts
}

func (b *Bridge) runAgentDecision(ctx context.Context, pending *pendingAgentDecision, backend acquisitionagent.Backend) {
	defer pending.cancel()
	finished := make(chan struct{})
	// Job cancellation can arrive through CLI/MCP, without a browser poll.
	// The short observer cancels inference; it never grants or settles effects.
	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-finished:
				return
			case <-ticker.C:
				b.mu.Lock()
				_, _, current := b.agentAuthority(ctx, pending.sessionID, pending.jobID, &pending.request)
				current = current && b.agentDecisions[pending.jobID] == pending && pending.generation == b.arbitration.generation()
				b.mu.Unlock()
				if !current {
					pending.cancel()
					return
				}
			}
		}
	}()
	decision, err := backend.Decide(ctx, pending.request.observation)
	close(finished)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.agentClosed || b.agentDecisions[pending.jobID] != pending {
		return
	}
	result := agentResult("unavailable", "The decision backend did not return a usable answer.")
	// Keep receipts useful for local repair and cost measurement without storing
	// the projection, typed text, raw model text, credentials, or a full URL.
	detail := map[string]any{"permit_id": pending.permitID, "request_id": pending.request.requestID,
		"observation_revision": pending.request.observation.Revision, "wire": pending.request.wire,
		"page": agentPageFactsOf(&pending.request.observation)}
	checkCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, current := b.agentAuthority(checkCtx, pending.sessionID, pending.jobID, &pending.request)
	if !current || pending.generation != b.arbitration.generation() {
		result = agentResult("stale", "The acquisition attempt changed while the decision was pending.")
	} else if !b.now().Before(pending.deadline) {
		result = agentResult("exhausted", "The acquisition attempt reached its time budget.")
	} else if err == nil && ctx.Err() == nil {
		if answer, ok := b.agentAnswer(pending, decision, detail); ok {
			result = answer
		}
	}
	detail["outcome"] = result.outcome
	if err == nil {
		detail["input_tokens"], detail["output_tokens"] = decision.InputTokens, decision.OutputTokens
	}
	if result.choice != "" {
		detail["choice"] = result.choice
	}
	if b.jobs.S.AppendEvent(checkCtx, pending.jobID, "browser.agent_decision_completed", detail) != nil {
		result = agentResult("unavailable", "The decision receipt could not be recorded.")
	}
	pending.result = &result
	if b.sessionByID(pending.sessionID) == nil {
		delete(b.agentDecisions, pending.jobID)
	}
}

// agentAnswer validates a backend decision against the observation the
// backend saw and resolves its sources. It writes the action's kind and
// references to receipt, plus a refusal code when the answer is unusable:
// invalid_decision, not_v1_action (a v1 request answered with an action v1
// cannot carry), source_unavailable, or private_address (a model-supplied
// goto naming a host inside the user's network: page text is untrusted and
// must not steer the browser there). A model-supplied URL is recorded by
// host only; typed text is never recorded.
func (b *Bridge) agentAnswer(pending *pendingAgentDecision, decision acquisitionagent.DecisionV2, receipt map[string]any) (agentOutcome, bool) {
	a := decision.Action
	if !acquisitionagent.IsActionKind(a.Kind) {
		receipt["refusal"] = "invalid_decision"
		return agentOutcome{}, false
	}
	receipt["kind"] = a.Kind
	if pending.request.wire == 1 {
		if _, err := decision.V1(); err != nil {
			receipt["refusal"] = "not_v1_action"
			return agentOutcome{}, false
		}
	}
	if acquisitionagent.ValidateDecisionV2(pending.request.observation, decision) != nil {
		receipt["refusal"] = "invalid_decision"
		return agentOutcome{}, false
	}
	for _, field := range [...]struct{ key, value string }{{"control", a.Control}, {"blocker", a.Blocker}, {"text_source", a.TextSource}, {"url_source", a.URLSource}} {
		if field.value != "" {
			receipt[field.key] = field.value
		}
	}
	if a.URL != "" {
		receipt["url_host"], _ = acquisitionagent.GotoURLHost(a.URL)
		if acquisitionagent.PrivateGotoHost(a.URL) {
			receipt["refusal"] = "private_address"
			return agentOutcome{}, false
		}
	}
	if pending.request.wire == 1 {
		v1, _ := decision.V1()
		return agentOutcome{outcome: "decision", choice: v1.Choice}, true
	}
	action := &protocol.AgentActionV2{Kind: a.Kind, Control: a.Control, Submit: a.Submit, Option: a.Option, URL: a.URL, Direction: a.Direction, Blocker: a.Blocker}
	switch {
	case a.TextSource != "":
		text, ok := pending.texts[a.TextSource]
		if !ok {
			receipt["refusal"] = "source_unavailable"
			return agentOutcome{}, false
		}
		action.Text = text
	case a.URLSource != "":
		target, ok := pending.urls[a.URLSource]
		if !ok {
			receipt["refusal"] = "source_unavailable"
			return agentOutcome{}, false
		}
		action.URL = target
	}
	if action.Validate() != nil {
		receipt["refusal"] = "invalid_decision"
		return agentOutcome{}, false
	}
	return agentOutcome{outcome: "decision", action: action}, true
}

// agentURLs resolves every goto url source this job can supply to a valid
// goto address: doi is https://doi.org/<doi> for the job's work; route is the
// address the bridge offers for the job's open handoff, built by the same
// handoffURL every job_offer uses. A source whose address is not a valid goto
// address (for example a route past 2000 bytes) is left out.
func (b *Bridge) agentURLs(ctx context.Context, row *job.Row) map[string]string {
	urls := make(map[string]string, 2)
	add := func(source, target string) {
		if _, ok := acquisitionagent.GotoURLHost(target); ok {
			urls[source] = target
		}
	}
	if doi, err := work.NormalizeDOI(row.Work.DOI); err == nil && !work.HasDotSegment(doi) {
		add(acquisitionagent.URLSourceDOI, (&url.URL{Scheme: "https", Host: "doi.org", Path: "/" + doi}).String())
	}
	actions, err := b.jobs.ListOpenHumanActionsForJobs(ctx, []string{row.ID})
	if err == nil {
		for _, action := range actions {
			if action.JobID == row.ID && action.Kind == handoffActionKind && action.Status == "open" {
				add(acquisitionagent.URLSourceRoute, b.handoffURL(*row, action))
				break
			}
		}
	}
	return urls
}

func (b *Bridge) drainAgentDecisions(ctx context.Context, sessionID string) ([]json.RawMessage, error) {
	var out []json.RawMessage
	for jobID, pending := range b.agentDecisions {
		if pending.sessionID != sessionID || pending.result == nil {
			continue
		}
		result := *pending.result
		if result.outcome == "decision" {
			_, _, current := b.agentAuthority(ctx, sessionID, jobID, &pending.request)
			if !current || pending.generation != b.arbitration.generation() {
				result = agentResult("stale", "The acquisition attempt is no longer current.")
			} else if !b.now().Before(pending.deadline) {
				result = agentResult("exhausted", "The acquisition attempt reached its time budget.")
			}
		}
		frames, err := b.agentReply(jobID, &pending.request, result)
		if err != nil {
			return nil, err
		}
		out = append(out, frames...)
		delete(b.agentDecisions, jobID)
	}
	return out, nil
}

// Sync holds b.mu. A diagnostic needs an offer, not an effect permit. Check
// the durable tuple and deduplicate across reconnects and worker restarts.
func (b *Bridge) agentAdmission(ctx context.Context, sessionID, jobID string, p *protocol.AgentAdmissionV1Payload) error {
	holder := b.arbitration.holderSession()
	if holder == nil || holder.ID != sessionID || holder.Outdated ||
		compareVersion(holder.ExtensionVersion, WideHelloAckMinExtensionVersion) < 0 ||
		!slices.Contains(holder.Features, protocol.MsgAgentAdmissionV1) {
		return nil
	}
	detail, err := json.Marshal(map[string]any{
		"reason": p.Reason, "drive_attempt_id": p.DriveAttemptID, "ordinal": p.Ordinal,
		"backend_available": b.agentBackend != nil && !b.agentClosed,
	})
	if err != nil {
		return err
	}
	// A retry can commit outside b.mu before the next offer exists. Check the
	// attempt and append in one statement, reading only the latest offer's tail.
	_, err = b.jobs.S.DB().ExecContext(ctx, `
		WITH offer AS (
			SELECT job_id, seq, detail_json FROM events
			WHERE job_id = ? AND kind = 'browser.provider_drive_epoch_offered'
			ORDER BY seq DESC LIMIT 1
		)
		INSERT INTO events (job_id, at, kind, detail_json)
		SELECT o.job_id, ?, 'browser.agent_admission', ? FROM offer o JOIN jobs j ON j.id = o.job_id
		WHERE j.state = ?
		  AND json_extract(o.detail_json, '$.drive_attempt_id') = ?
		  AND json_extract(o.detail_json, '$.ordinal') = ?
		  AND json_extract(o.detail_json, '$.strategy') = 'generic'
		  AND json_extract(o.detail_json, '$.revision') = ?
		  AND NOT EXISTS (
			SELECT 1 FROM events e WHERE e.job_id = o.job_id AND e.seq > o.seq AND (
				e.kind = 'job.retry_requested'
				OR (e.kind = 'browser.agent_admission' AND json_extract(e.detail_json, '$.reason') = ?)
				OR (e.kind IN ('browser.provider_drive_epoch_superseded', 'browser.provider_drive_epoch_result')
					AND json_extract(e.detail_json, '$.drive_attempt_id') = ?
					AND json_extract(e.detail_json, '$.ordinal') = ?
					AND json_extract(e.detail_json, '$.strategy') = 'generic'
					AND json_extract(e.detail_json, '$.revision') = ?)
			)
		  )`, jobID, store.Now(), string(detail), job.StateAwaitingHuman, p.DriveAttemptID, p.Ordinal, p.Revision,
		p.Reason, p.DriveAttemptID, p.Ordinal, p.Revision)
	return err
}

// agentGate records an agent_gate_v2 notice. It needs the current holder,
// which negotiated agent_actions_v2, and an existing job; it needs no held
// permit, so authority_lost stays countable. It never changes job state,
// never releases a claim, and sends no reply. Called by Sync under b.mu.
func (b *Bridge) agentGate(ctx context.Context, sessionID, jobID string, p *protocol.AgentGateV2Payload) ([]json.RawMessage, error) {
	holder := b.arbitration.holderSession()
	if holder == nil || holder.ID != sessionID || !slices.Contains(holder.Features, protocol.AgentActionsV2Feature) {
		return nil, nil
	}
	if _, err := b.jobs.Get(ctx, jobID); err != nil {
		return nil, nil
	}
	detail := map[string]any{"gate": p.Gate, "drive_attempt_id": p.DriveAttemptID, "ordinal": p.Ordinal}
	if p.Gate == protocol.AgentGateModelBlocked {
		detail["blocker"], detail["request_id"] = p.Blocker, p.RequestID
	}
	return nil, b.jobs.S.AppendEvent(ctx, jobID, "browser.agent_gate_refused", detail)
}
