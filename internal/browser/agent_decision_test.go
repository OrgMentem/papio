// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"papio/internal/acquisitionagent"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/work"
)

// agentBackendFunc is a v1-shaped test backend: it sees the observation
// projected back to v1, and its choice becomes click, wait, or blocked.
type agentBackendFunc func(context.Context, acquisitionagent.Observation) (acquisitionagent.Decision, error)

func (f agentBackendFunc) Decide(ctx context.Context, o acquisitionagent.ObservationV2) (acquisitionagent.DecisionV2, error) {
	v1 := acquisitionagent.Observation{Revision: o.Revision, DOI: o.DOI, Title: o.Title}
	for _, c := range o.Controls {
		v1.Controls = append(v1.Controls, acquisitionagent.Control{ID: c.ID, Role: c.Role, Label: c.Label, Disabled: c.Disabled})
	}
	d, err := f(ctx, v1)
	action := acquisitionagent.BackendAction{Kind: acquisitionagent.ActionClick, Control: d.Choice}
	switch d.Choice {
	case "":
		action = acquisitionagent.BackendAction{}
	case "WAIT":
		action = acquisitionagent.BackendAction{Kind: acquisitionagent.ActionWait}
	case "BLOCKED":
		action = acquisitionagent.BackendAction{Kind: acquisitionagent.ActionBlocked, Blocker: "other"}
	}
	return acquisitionagent.DecisionV2{Action: action, Model: d.Model, InputTokens: d.InputTokens, OutputTokens: d.OutputTokens}, err
}

type agentBackendV2Func func(context.Context, acquisitionagent.ObservationV2) (acquisitionagent.DecisionV2, error)

func (f agentBackendV2Func) Decide(ctx context.Context, o acquisitionagent.ObservationV2) (acquisitionagent.DecisionV2, error) {
	return f(ctx, o)
}

func newAgentAttempt(t *testing.T, backend acquisitionagent.Backend) (*Bridge, *job.Store, string, protocol.AgentDecideRequestV1Payload) {
	t.Helper()
	b, jobs, _, _ := newBridge(t)
	b.SetAcquisitionBackend(backend)
	t.Cleanup(b.CloseAcquisitionBackend)
	effectPermitHolder(t, b)
	b.arbitration.holderSession().Features = append(b.arbitration.holderSession().Features, agentFallbackFeature)
	id := park(t, jobs, "agent-attempt", handoffWork())
	effectPermitOffer(t, jobs, id, "agent-drive", "agent-domain")
	request := protocol.AgentDecideRequestV1Payload{
		RequestID: "agent-request-1", DriveAttemptID: "agent-drive", Ordinal: 0, Strategy: "generic", Revision: "1",
		Observation: acquisitionagent.Observation{Revision: strings.Repeat("a", 64), DOI: handoffWork().DOI, Title: "Article title",
			Controls: []acquisitionagent.Control{{ID: "c1", Role: "button", Label: "Read PDF"}}},
	}
	frames, err := b.providerDriveEpochStart(context.Background(), id, &protocol.ProviderDriveEpochStartRequestPayload{DriveAttemptID: request.DriveAttemptID, Ordinal: request.Ordinal, Strategy: request.Strategy, Revision: request.Revision})
	if err != nil || permitOutcome(t, frames) != "started" {
		t.Fatalf("start: %v %s", err, frames)
	}
	return b, jobs, id, request
}

func submitAgent(t *testing.T, b *Bridge, id string, p protocol.AgentDecideRequestV1Payload) []json.RawMessage {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	frames, err := b.agentDecide(context.Background(), "permit-test-holder", id, &p)
	if err != nil {
		t.Fatal(err)
	}
	return frames
}

func decodeAgent(t *testing.T, frames []json.RawMessage) protocol.AgentDecideResultV1Payload {
	t.Helper()
	if len(frames) != 1 {
		t.Fatalf("expected one agent reply, got %d", len(frames))
	}
	msg, err := protocol.DecodeBrowserMessage(frames[0])
	if err != nil {
		t.Fatal(err)
	}
	p, ok := msg.Payload.(*protocol.AgentDecideResultV1Payload)
	if !ok {
		t.Fatalf("unexpected %T", msg.Payload)
	}
	return *p
}

func awaitAgent(t *testing.T, b *Bridge) protocol.AgentDecideResultV1Payload {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		b.mu.Lock()
		frames, err := b.drainAgentDecisions(context.Background(), "permit-test-holder")
		b.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if len(frames) > 0 {
			return decodeAgent(t, frames)
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("agent reply did not arrive")
	return protocol.AgentDecideResultV1Payload{}
}

// Use the wire entry point for hello and start: Sync's trailing poll can emit
// recovery traffic before the browser has even observed the provider page.
func startAgentViaSync(t *testing.T, backend acquisitionagent.Backend) (*Bridge, *job.Store, string, protocol.AgentDecideRequestV1Payload, []*protocol.BrowserMessage) {
	t.Helper()
	b, jobs, _, _ := newBridge(t)
	b.SetAcquisitionBackend(backend)
	t.Cleanup(b.CloseAcquisitionBackend)
	runSync(t, b, helloWithFeatures(t, "1.2.3", providerDriveEpochV1Feature, effectPermitFeature, agentFallbackFeature))
	if b.arbitration.generation() <= 0 {
		t.Fatal("hello did not allocate a durable holder generation")
	}
	id := park(t, jobs, "agent-sync-attempt", handoffWork())
	effectPermitOffer(t, jobs, id, "agent-sync-drive", "agent-domain")
	request := protocol.AgentDecideRequestV1Payload{
		RequestID: "agent-sync-request", DriveAttemptID: "agent-sync-drive", Ordinal: 0, Strategy: "generic", Revision: "1",
		Observation: acquisitionagent.Observation{Revision: strings.Repeat("a", 64), DOI: handoffWork().DOI,
			Controls: []acquisitionagent.Control{{ID: "c1", Role: "button", Label: "Read PDF"}}},
	}
	msgs, _ := runSync(t, b, inFrame(t, protocol.MsgProviderDriveEpochStartRequest, id, protocol.ProviderDriveEpochStartRequestPayload{
		RequestID: "agent-sync-start", DriveAttemptID: request.DriveAttemptID, Ordinal: request.Ordinal, Strategy: request.Strategy, Revision: request.Revision,
	}))
	started := firstOfType(msgs, protocol.MsgProviderDriveEpochStartResult)
	if started == nil || started.Payload.(*protocol.ProviderDriveEpochStartResultPayload).Outcome != "started" {
		t.Fatalf("start did not succeed: %+v", msgs)
	}
	return b, jobs, id, request, msgs
}

func noDownloadReconcileFrame(t *testing.T, msg *protocol.BrowserMessage) json.RawMessage {
	t.Helper()
	p := msg.Payload.(*protocol.EffectPermitReconcileRequestPayload)
	return inFrame(t, protocol.MsgEffectPermitReconcileResponse, msg.JobID, protocol.EffectPermitReconcileResponsePayload{
		RequestID: p.RequestID, PermitID: p.PermitID, Outcome: "recorded",
		Dispatched: false, DownloadPresent: false, Acknowledged: false, TabPresent: false,
	})
}

func TestAgentDecisionSyncPreservesLivePermitBeforeDownload(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	b, jobs, id, request, msgs := startAgentViaSync(t, agentBackendFunc(func(ctx context.Context, _ acquisitionagent.Observation) (acquisitionagent.Decision, error) {
		calls.Add(1)
		close(entered)
		select {
		case <-release:
			return acquisitionagent.Decision{Choice: "c1"}, nil
		case <-ctx.Done():
			return acquisitionagent.Decision{}, ctx.Err()
		}
	}))
	// Reproduce the live browser faithfully: if start solicits recovery, reply
	// that no download exists yet before submitting the first observation.
	if reconcile := firstOfType(msgs, protocol.MsgEffectPermitReconcileRequest); reconcile != nil {
		runSync(t, b, noDownloadReconcileFrame(t, reconcile))
	}
	msgs, _ = runSync(t, b, inFrame(t, protocol.MsgAgentDecideRequestV1, id, request))
	if result := firstOfType(msgs, protocol.MsgAgentDecideResultV1); result != nil {
		t.Fatalf("first observation refused before inference: %+v", result.Payload)
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("backend did not start")
	}
	// The same no-download window lasts throughout observation/inference,
	// not only the start response. Ordinary polls must preserve the lease.
	for range 3 {
		msgs, _ = runSync(t, b)
		if reconcile := firstOfType(msgs, protocol.MsgEffectPermitReconcileRequest); reconcile != nil {
			runSync(t, b, noDownloadReconcileFrame(t, reconcile))
			t.Fatal("live inference solicited recovery before a download existed")
		}
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		msgs, _ = runSync(t, b)
		if msg := firstOfType(msgs, protocol.MsgAgentDecideResultV1); msg != nil {
			result := msg.Payload.(*protocol.AgentDecideResultV1Payload)
			if result.Outcome != "decision" || result.Choice != "c1" || result.RequestID != request.RequestID || result.ObservationRevision != request.Observation.Revision {
				t.Fatalf("decision=%+v", result)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("decision did not arrive through Sync")
		}
		time.Sleep(5 * time.Millisecond)
	}
	permit, err := jobs.LiveEffectPermit(context.Background())
	if err != nil || permit == nil || permit.Status != job.EffectPermitHeld || calls.Load() != 1 {
		t.Fatalf("permit=%+v err=%v calls=%d", permit, err, calls.Load())
	}
	row, err := jobs.Get(context.Background(), id)
	if err != nil || row.State != job.StateAwaitingHuman {
		t.Fatalf("decision changed handoff state: row=%+v err=%v", row, err)
	}
}

func TestAgentDecisionSyncReconcilesUncertainPermit(t *testing.T) {
	for _, condition := range []string{"unknown", "expired", "missing_lease", "worker_restart", "daemon_restart", "generation_unavailable"} {
		t.Run(condition, func(t *testing.T) {
			var calls atomic.Int32
			backend := agentBackendFunc(func(context.Context, acquisitionagent.Observation) (acquisitionagent.Decision, error) {
				calls.Add(1)
				return acquisitionagent.Decision{Choice: "c1"}, nil
			})
			b, jobs, id, request, _ := startAgentViaSync(t, backend)
			permit, err := jobs.LiveEffectPermit(context.Background())
			if err != nil || permit == nil {
				t.Fatalf("permit=%+v err=%v", permit, err)
			}
			var msgs []*protocol.BrowserMessage
			switch condition {
			case "unknown":
				_, err = jobs.S.DB().Exec(`UPDATE effect_permits SET status='unknown_completion' WHERE id=?`, permit.ID)
			case "expired":
				_, err = jobs.S.DB().Exec(`UPDATE effect_permits SET lease_until=? WHERE id=?`, time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano), permit.ID)
			case "missing_lease":
				_, err = jobs.S.DB().Exec(`UPDATE effect_permits SET lease_until=NULL WHERE id=?`, permit.ID)
			case "worker_restart":
				_, err = b.Sync(context.Background(), testSessionID, true, nil)
				if err == nil {
					msgs, _ = runSync(t, b, helloWithFeatures(t, "1.2.3", providerDriveEpochV1Feature, effectPermitFeature, agentFallbackFeature))
				}
			case "daemon_restart":
				b.CloseAcquisitionBackend()
				b = NewBridge(jobs, b.svc, b.triage, b.watchRunner, b.preview, b.captureStore, b.holdings, b.zotio, b.cfg, b.Version)
				b.SetAcquisitionBackend(backend)
				t.Cleanup(b.CloseAcquisitionBackend)
				msgs, _ = runSync(t, b, helloWithFeatures(t, "1.2.3", providerDriveEpochV1Feature, effectPermitFeature, agentFallbackFeature))
			case "generation_unavailable":
				b.materializationGenerationUnavailable.Store(true)
			}
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasSuffix(condition, "restart") && b.arbitration.generation() <= permit.BrowserHolderGeneration {
				t.Fatal("restart reused the permit's holder generation")
			}
			if msgs == nil {
				msgs, _ = runSync(t, b)
			}
			reconcile := firstOfType(msgs, protocol.MsgEffectPermitReconcileRequest)
			if reconcile == nil || reconcile.Payload.(*protocol.EffectPermitReconcileRequestPayload).PermitID != permit.ID {
				t.Fatalf("uncertain permit did not solicit exact recovery: %+v", msgs)
			}
			runSync(t, b, noDownloadReconcileFrame(t, reconcile))
			got, err := jobs.GetEffectPermit(context.Background(), permit.ID)
			if err != nil || got == nil || got.Status != job.EffectPermitUnknownCompletion {
				t.Fatalf("no-download recovery permit=%+v err=%v", got, err)
			}
			msgs, _ = runSync(t, b, inFrame(t, protocol.MsgAgentDecideRequestV1, id, request))
			result := firstOfType(msgs, protocol.MsgAgentDecideResultV1)
			if result == nil || result.Payload.(*protocol.AgentDecideResultV1Payload).Outcome != "stale" || calls.Load() != 0 {
				t.Fatalf("uncertain permit admitted inference: result=%+v calls=%d", result, calls.Load())
			}
		})
	}
}

func TestAgentDecisionDoesNotBlockBridgeAndReservesBeforeCalling(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	b, jobs, id, request := newAgentAttempt(t, agentBackendFunc(func(ctx context.Context, o acquisitionagent.Observation) (acquisitionagent.Decision, error) {
		calls.Add(1)
		close(entered)
		select {
		case <-release:
			return acquisitionagent.Decision{Choice: "c1", InputTokens: 10, OutputTokens: 2}, nil
		case <-ctx.Done():
			return acquisitionagent.Decision{}, ctx.Err()
		}
	}))
	if got := submitAgent(t, b, id, request); len(got) != 0 {
		t.Fatalf("premature reply: %s", got)
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("backend did not start")
	}
	// A real Sync remains responsive while the network call is blocked.
	poll := make(chan error, 1)
	go func() { _, err := b.Sync(context.Background(), "permit-test-holder", false, nil); poll <- err }()
	select {
	case err := <-poll:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("inference held the bridge lock")
	}
	events, err := jobs.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	reserved := 0
	for _, e := range events {
		if e["kind"] == "browser.agent_decision_requested" {
			reserved++
			raw, _ := json.Marshal(e)
			if strings.Contains(string(raw), "Article title") || strings.Contains(string(raw), "Read PDF") {
				t.Fatal("projection leaked into receipt")
			}
		}
	}
	if reserved != 1 {
		t.Fatalf("budget reservations=%d", reserved)
	}
	if got := submitAgent(t, b, id, request); len(got) != 0 {
		t.Fatalf("duplicate did not coalesce: %s", got)
	}
	concurrent := request
	concurrent.RequestID = "agent-concurrent"
	if got := decodeAgent(t, submitAgent(t, b, id, concurrent)); got.Outcome != "stale" {
		t.Fatalf("concurrent=%+v", got)
	}
	close(release)
	result := awaitAgent(t, b)
	if result.Outcome != "decision" || result.Choice != "c1" || result.ObservationRevision != request.Observation.Revision {
		t.Fatalf("result=%+v", result)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls=%d", calls.Load())
	}
	if got := decodeAgent(t, submitAgent(t, b, id, request)); got.Outcome != "stale" {
		t.Fatalf("consumed replay=%+v", got)
	}
	row, _ := jobs.Get(context.Background(), id)
	if row.State != job.StateAwaitingHuman {
		t.Fatalf("model decision changed job to %s", row.State)
	}
}

func TestAgentDecisionCancellationRevokesPendingAnswer(t *testing.T) {
	entered, cancelled := make(chan struct{}), make(chan struct{})
	b, jobs, id, request := newAgentAttempt(t, agentBackendFunc(func(ctx context.Context, _ acquisitionagent.Observation) (acquisitionagent.Decision, error) {
		close(entered)
		<-ctx.Done()
		close(cancelled)
		// A misbehaving backend returning an answer after cancellation still
		// cannot revive the attempt.
		return acquisitionagent.Decision{Choice: "c1"}, nil
	}))
	submitAgent(t, b, id, request)
	<-entered
	if err := jobs.Cancel(context.Background(), id, job.TerminalReasonBrowserCancelled); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("job cancellation did not cancel inference")
	}
	if result := awaitAgent(t, b); result.Outcome != "stale" || result.Choice != "" {
		t.Fatalf("cancelled result=%+v", result)
	}
}

func TestAgentDecisionRechecksAuthorityAtDelivery(t *testing.T) {
	for _, change := range []string{"holder", "permit", "work", "deadline", "backend_closed"} {
		t.Run(change, func(t *testing.T) {
			b, jobs, id, request := newAgentAttempt(t, agentBackendFunc(func(context.Context, acquisitionagent.Observation) (acquisitionagent.Decision, error) {
				return acquisitionagent.Decision{Choice: "c1"}, nil
			}))
			submitAgent(t, b, id, request)
			deadline := time.Now().Add(5 * time.Second)
			for {
				b.mu.Lock()
				ready := b.agentDecisions[id] != nil && b.agentDecisions[id].result != nil
				b.mu.Unlock()
				if ready {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("no completed decision")
				}
				time.Sleep(5 * time.Millisecond)
			}
			b.mu.Lock()
			switch change {
			case "deadline":
				b.agentDecisions[id].deadline = time.Now().Add(-time.Second)
			case "holder":
				b.arbitration.setHolderForTest(&browserSession{ID: "replacement", ExtensionVersion: "0.15.0", Features: []string{agentFallbackFeature, effectPermitFeature}, LastSyncAt: b.now()}, 1)
			case "permit":
				_, err := b.providerDriveEpochResult(context.Background(), id, &protocol.ProviderDriveEpochResultRequestPayload{DriveAttemptID: request.DriveAttemptID, Ordinal: request.Ordinal, Strategy: request.Strategy, Revision: request.Revision, Outcome: "unknown"})
				if err != nil {
					b.mu.Unlock()
					t.Fatal(err)
				}
			case "work":
				_, err := jobs.S.DB().Exec(`UPDATE identifiers SET value = ? WHERE kind = 'doi' AND work_request_id = (SELECT work_request_id FROM jobs WHERE id = ?)`, "10.1002/different", id)
				if err != nil {
					b.mu.Unlock()
					t.Fatal(err)
				}
			}
			b.mu.Unlock()
			if change == "backend_closed" {
				b.CloseAcquisitionBackend()
				b.mu.Lock()
				frames, err := b.drainAgentDecisions(context.Background(), "permit-test-holder")
				b.mu.Unlock()
				if err != nil || len(frames) != 0 {
					t.Fatalf("closed backend emitted %s %v", frames, err)
				}
				return
			}
			want := "stale"
			if change == "deadline" {
				want = "exhausted"
			}
			if result := awaitAgent(t, b); result.Outcome != want || result.Choice != "" {
				t.Fatalf("late reply=%+v", result)
			}
		})
	}
}

func TestAgentDecisionBudgetSurvivesCoordinatorReset(t *testing.T) {
	for _, condition := range []string{"count", "deadline", "duplicate"} {
		t.Run(condition, func(t *testing.T) {
			var calls atomic.Int32
			backend := agentBackendFunc(func(context.Context, acquisitionagent.Observation) (acquisitionagent.Decision, error) {
				calls.Add(1)
				return acquisitionagent.Decision{Choice: "WAIT"}, nil
			})
			b, jobs, id, request := newAgentAttempt(t, backend)
			permit, err := jobs.GetEffectPermitByIdentity(context.Background(), job.EffectPermitIdentity{JobID: id, Kind: job.EffectKindGenericDrive, DriveAttemptID: request.DriveAttemptID, Ordinal: request.Ordinal, Strategy: request.Strategy, Revision: request.Revision})
			if err != nil {
				t.Fatal(err)
			}
			count, deadline := 1, time.Now().Add(time.Minute)
			if condition == "count" {
				count = agentDecisionLimit
			}
			if condition == "deadline" {
				deadline = time.Now().Add(-time.Minute)
			}
			for i := 0; i < count; i++ {
				rid := fmt.Sprintf("previous-%d", i)
				if condition == "duplicate" {
					rid = request.RequestID
				}
				if err := jobs.S.AppendEvent(context.Background(), id, "browser.agent_decision_requested", map[string]any{"permit_id": permit.ID, "request_id": rid, "deadline": deadline.Format(time.RFC3339Nano)}); err != nil {
					t.Fatal(err)
				}
			}
			b.SetAcquisitionBackend(backend)
			result := decodeAgent(t, submitAgent(t, b, id, request))
			want := "exhausted"
			if condition == "duplicate" {
				want = "stale"
			}
			if result.Outcome != want || calls.Load() != 0 {
				t.Fatalf("result=%+v calls=%d", result, calls.Load())
			}
		})
	}
}

func TestAgentDecisionFailsBeforeNetworkWithoutAuthority(t *testing.T) {
	for _, condition := range []string{"feature", "doi", "epoch", "backend", "unobserved_choice", "disabled_choice"} {
		t.Run(condition, func(t *testing.T) {
			var calls atomic.Int32
			b, _, id, request := newAgentAttempt(t, agentBackendFunc(func(context.Context, acquisitionagent.Observation) (acquisitionagent.Decision, error) {
				calls.Add(1)
				choice := "invented"
				if condition == "disabled_choice" {
					choice = "c1"
				}
				return acquisitionagent.Decision{Choice: choice}, nil
			}))
			switch condition {
			case "feature":
				b.arbitration.holderSession().Features = slices.DeleteFunc(b.arbitration.holderSession().Features, func(s string) bool { return s == agentFallbackFeature })
			case "doi":
				request.Observation.DOI = "10.1002/different"
			case "epoch":
				request.Ordinal++
			case "backend":
				b.SetAcquisitionBackend(nil)
			case "disabled_choice":
				request.Observation.Controls[0].Disabled = true
			}
			frames := submitAgent(t, b, id, request)
			var result protocol.AgentDecideResultV1Payload
			if condition == "unobserved_choice" || condition == "disabled_choice" {
				result = awaitAgent(t, b)
			} else {
				result = decodeAgent(t, frames)
				if calls.Load() != 0 {
					t.Fatal("unauthorized backend call")
				}
			}
			if result.Outcome == "decision" || result.Choice != "" {
				t.Fatalf("invalid result=%+v", result)
			}
		})
	}
}

func TestAgentHelloPreservesLegacyCapAndNativeViewer(t *testing.T) {
	b, _, _, _ := newBridge(t)
	backend := agentBackendFunc(func(context.Context, acquisitionagent.Observation) (acquisitionagent.Decision, error) {
		return acquisitionagent.Decision{}, nil
	})
	for _, configured := range []bool{false, true} {
		if configured {
			b.SetAcquisitionBackend(backend)
		}
		for _, agentPeer := range []bool{false, true} {
			peer := []string{nativeViewerDownloadFeature}
			if agentPeer {
				peer = append(peer, agentFallbackFeature)
			}
			raw, err := b.helloAck(sessionRolePending, SessionRolesMinExtensionVersion, peer)
			if err != nil {
				t.Fatal(err)
			}
			msg, err := protocol.DecodeBrowserMessage(raw)
			if err != nil {
				t.Fatal(err)
			}
			features := msg.Payload.(*protocol.HelloAckPayload).Features
			if len(features) != len(b.Features) || !slices.Contains(features, nativeViewerDownloadFeature) || !slices.Contains(features, triageSnapshotSchema5Feature) {
				t.Fatalf("invalid capabilities=%v", features)
			}
			if slices.Contains(features, agentFallbackFeature) != (configured && agentPeer) {
				t.Fatalf("agent capability configured=%v peer=%v features=%v", configured, agentPeer, features)
			}
		}
	}
}

func TestAgentDecisionStopsWhenHolderGoesSilent(t *testing.T) {
	entered, cancelled := make(chan struct{}), make(chan struct{})
	b, _, id, request := newAgentAttempt(t, agentBackendFunc(func(ctx context.Context, _ acquisitionagent.Observation) (acquisitionagent.Decision, error) {
		close(entered)
		<-ctx.Done()
		close(cancelled)
		return acquisitionagent.Decision{}, ctx.Err()
	}))
	submitAgent(t, b, id, request)
	<-entered
	b.mu.Lock()
	b.arbitration.holderSession().LastSyncAt = b.now().Add(-sessionStaleAfter - time.Second)
	b.mu.Unlock()
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("silent holder left inference running")
	}
	if result := awaitAgent(t, b); result.Outcome != "stale" {
		t.Fatalf("silent holder result=%+v", result)
	}
}

func TestAgentDecisionCompletedMailboxRetiredOnRelease(t *testing.T) {
	b, _, id, request := newAgentAttempt(t, agentBackendFunc(func(context.Context, acquisitionagent.Observation) (acquisitionagent.Decision, error) {
		return acquisitionagent.Decision{Choice: "c1"}, nil
	}))
	submitAgent(t, b, id, request)
	deadline := time.Now().Add(5 * time.Second)
	for {
		b.mu.Lock()
		ready := b.agentDecisions[id] != nil && b.agentDecisions[id].result != nil
		if ready {
			b.release("permit-test-holder")
			remaining := len(b.agentDecisions)
			b.mu.Unlock()
			if remaining != 0 {
				t.Fatal("departed session retained completed decision")
			}
			return
		}
		b.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("decision did not complete")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func newAgentAttemptV2(t *testing.T, backend acquisitionagent.Backend, w work.Work, tweak ...func(*config.Config)) (*Bridge, *job.Store, string, protocol.AgentDecideRequestV2Payload) {
	t.Helper()
	b, jobs, _, _ := newBridgeWithHoldingsAndZotio(t, nil, nil, tweak...)
	b.SetAcquisitionBackend(backend)
	t.Cleanup(b.CloseAcquisitionBackend)
	effectPermitHolder(t, b)
	holder := b.arbitration.holderSession()
	holder.Features = append(holder.Features, agentFallbackFeature, protocol.AgentActionsV2Feature)
	id := park(t, jobs, "agent-v2-attempt", w)
	effectPermitOffer(t, jobs, id, "agent-v2-drive", "agent-domain")
	doi, err := work.NormalizeDOI(w.DOI)
	if err != nil {
		t.Fatal(err)
	}
	request := protocol.AgentDecideRequestV2Payload{
		RequestID: "agent-v2-request-1", DriveAttemptID: "agent-v2-drive", Ordinal: 0, Strategy: "generic", Revision: "1",
		Observation: acquisitionagent.ObservationV2{
			Revision: strings.Repeat("b", 64), DOI: doi, Title: "Article title",
			Page: acquisitionagent.PageV2{Host: "publisher.example", Path: "/article", Title: "Article page text", ContentType: "text/html", HTTPStatus: 200},
			Text: []string{"# Article title", "Find your institution"},
			Controls: []acquisitionagent.ControlV2{
				{ID: "org", Role: "textbox", Label: "Institution"},
				{ID: "pdf", Role: "link", Label: "PDF", Href: "publisher.example/pdf"},
			},
			History:     []string{},
			TextSources: []string{acquisitionagent.TextSourceInstitution, acquisitionagent.TextSourceDOI, acquisitionagent.TextSourceTitle},
		},
	}
	frames, err := b.providerDriveEpochStart(context.Background(), id, &protocol.ProviderDriveEpochStartRequestPayload{DriveAttemptID: request.DriveAttemptID, Ordinal: request.Ordinal, Strategy: request.Strategy, Revision: request.Revision})
	if err != nil || permitOutcome(t, frames) != "started" {
		t.Fatalf("start: %v %s", err, frames)
	}
	return b, jobs, id, request
}

func submitAgentV2(t *testing.T, b *Bridge, id string, p protocol.AgentDecideRequestV2Payload) []json.RawMessage {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	frames, err := b.agentDecideV2(context.Background(), "permit-test-holder", id, &p)
	if err != nil {
		t.Fatal(err)
	}
	return frames
}

func decodeAgentV2(t *testing.T, frames []json.RawMessage) protocol.AgentDecideResultV2Payload {
	t.Helper()
	if len(frames) != 1 {
		t.Fatalf("expected one agent reply, got %d", len(frames))
	}
	msg, err := protocol.DecodeBrowserMessage(frames[0])
	if err != nil {
		t.Fatal(err)
	}
	p, ok := msg.Payload.(*protocol.AgentDecideResultV2Payload)
	if !ok {
		t.Fatalf("unexpected %T", msg.Payload)
	}
	return *p
}

func awaitAgentFrames(t *testing.T, b *Bridge) []json.RawMessage {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		b.mu.Lock()
		frames, err := b.drainAgentDecisions(context.Background(), "permit-test-holder")
		b.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if len(frames) > 0 {
			return frames
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("agent reply did not arrive")
	return nil
}

func awaitAgentReady(t *testing.T, b *Bridge, id string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		b.mu.Lock()
		ready := b.agentDecisions[id] != nil && b.agentDecisions[id].result != nil
		b.mu.Unlock()
		if ready {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no completed decision")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// agentEvents returns the details of every event of kind on the job.
func agentEvents(t *testing.T, jobs *job.Store, id, kind string) []map[string]any {
	t.Helper()
	events, err := jobs.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, e := range events {
		if e["kind"] == kind {
			d, _ := e["detail"].(map[string]any)
			out = append(out, d)
		}
	}
	return out
}

func decideAction(action acquisitionagent.BackendAction, seen *atomic.Pointer[acquisitionagent.ObservationV2]) agentBackendV2Func {
	return func(_ context.Context, o acquisitionagent.ObservationV2) (acquisitionagent.DecisionV2, error) {
		if seen != nil {
			seen.Store(&o)
		}
		return acquisitionagent.DecisionV2{Action: action, Model: "local", InputTokens: 5, OutputTokens: 1}, nil
	}
}

// The daemon fills typed text from the job and its institution profile, whole
// or not at all, and the receipt names the source without the value.
func TestAgentDecisionV2ResolvesTextSources(t *testing.T) {
	longDOI := "10.1234/" + strings.Repeat("界", 168)
	longTitle := strings.Repeat("題", 400)
	tests := []struct {
		name   string
		work   work.Work
		tweak  func(*config.Config)
		source string
		want   string
	}{
		{"institution name", handoffWork(), func(c *config.Config) {
			c.Browser.InstitutionName, c.Browser.OpenAthensDomain = "Example University", "example.edu"
		}, acquisitionagent.TextSourceInstitution, "Example University"},
		{"OpenAthens domain fallback", handoffWork(), func(c *config.Config) { c.Browser.OpenAthensDomain = "example.edu" },
			acquisitionagent.TextSourceInstitution, "example.edu"},
		{"512-byte DOI", work.Work{DOI: longDOI, Title: "T"}, nil, acquisitionagent.TextSourceDOI, longDOI},
		{"400-code-point title", work.Work{DOI: "10.1002/example.42", Title: longTitle}, nil, acquisitionagent.TextSourceTitle, longTitle},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var tweaks []func(*config.Config)
			if tt.tweak != nil {
				tweaks = append(tweaks, tt.tweak)
			}
			b, jobs, id, request := newAgentAttemptV2(t, decideAction(acquisitionagent.BackendAction{
				Kind: acquisitionagent.ActionType, Control: "org", TextSource: tt.source, Submit: true}, nil), tt.work, tweaks...)
			if got := submitAgentV2(t, b, id, request); len(got) != 0 {
				t.Fatalf("premature reply: %s", got)
			}
			result := decodeAgentV2(t, awaitAgentFrames(t, b))
			if result.Outcome != "decision" || result.Action == nil || result.Action.Kind != "type" || result.Action.Control != "org" ||
				result.Action.Text != tt.want || !result.Action.Submit {
				t.Fatalf("result=%+v action=%+v", result, result.Action)
			}
			receipts := agentEvents(t, jobs, id, "browser.agent_decision_completed")
			if len(receipts) != 1 || receipts[0]["wire"] != float64(2) || receipts[0]["kind"] != "type" ||
				receipts[0]["control"] != "org" || receipts[0]["text_source"] != tt.source || receipts[0]["outcome"] != "decision" {
				t.Fatalf("receipt=%v", receipts)
			}
			// The job's own events name its work; the agent's receipts never
			// repeat the typed value, and no event holds page text.
			agentRaw, _ := json.Marshal(append(receipts, agentEvents(t, jobs, id, "browser.agent_decision_requested")...))
			if strings.Contains(string(agentRaw), tt.want) {
				t.Fatalf("agent receipts hold the typed text: %s", agentRaw)
			}
			events, _ := jobs.Events(context.Background(), id)
			raw, _ := json.Marshal(events)
			for _, private := range []string{"Find your institution", "Article page text"} {
				if strings.Contains(string(raw), private) {
					t.Fatalf("job events hold %q", private)
				}
			}
		})
	}
}

// The extension lists every source it knows; the backend sees only the ones
// this job can resolve, and a decision naming another is refused.
func TestAgentDecisionV2IntersectsTextSources(t *testing.T) {
	for _, tt := range []struct {
		name  string
		work  work.Work
		tweak func(*config.Config)
		want  []string
	}{
		{"no institution and no title", work.Work{DOI: "10.1002/example.42"}, nil, []string{"doi"}},
		{"title past the typed-text limit", work.Work{DOI: "10.1002/example.42", Title: strings.Repeat("題", 513)}, nil, []string{"doi"}},
		{"all resolvable", handoffWork(), func(c *config.Config) { c.Browser.InstitutionName = "Example University" }, []string{"institution", "doi", "title"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var seen atomic.Pointer[acquisitionagent.ObservationV2]
			var tweaks []func(*config.Config)
			if tt.tweak != nil {
				tweaks = append(tweaks, tt.tweak)
			}
			b, jobs, id, request := newAgentAttemptV2(t, decideAction(acquisitionagent.BackendAction{
				Kind: acquisitionagent.ActionType, Control: "org", TextSource: acquisitionagent.TextSourceInstitution}, &seen), tt.work, tweaks...)
			submitAgentV2(t, b, id, request)
			result := decodeAgentV2(t, awaitAgentFrames(t, b))
			if got := seen.Load(); got == nil || !slices.Equal(got.TextSources, tt.want) {
				t.Fatalf("backend saw text sources %v, want %v", got, tt.want)
			}
			offered := slices.Contains(tt.want, "institution")
			if (result.Outcome == "decision") != offered || (result.Action != nil) != offered {
				t.Fatalf("result=%+v with institution offered=%v", result, offered)
			}
			receipts := agentEvents(t, jobs, id, "browser.agent_decision_completed")
			if !offered && (len(receipts) != 1 || receipts[0]["refusal"] != "invalid_decision" || receipts[0]["outcome"] != "unavailable") {
				t.Fatalf("receipt=%v", receipts)
			}
		})
	}
}

func TestAgentDecisionV2ResolvesURLSources(t *testing.T) {
	modelURL := "https://Publisher.Example/pdf/1?token=private-signature"
	for _, tt := range []struct {
		name   string
		action acquisitionagent.BackendAction
	}{
		{"doi", acquisitionagent.BackendAction{Kind: acquisitionagent.ActionGoto, URLSource: acquisitionagent.URLSourceDOI}},
		{"route", acquisitionagent.BackendAction{Kind: acquisitionagent.ActionGoto, URLSource: acquisitionagent.URLSourceRoute}},
		{"model url", acquisitionagent.BackendAction{Kind: acquisitionagent.ActionGoto, URL: modelURL}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b, jobs, id, request := newAgentAttemptV2(t, decideAction(tt.action, nil), handoffWork())
			want := "https://doi.org/10.1002/example.42"
			switch tt.name {
			case "route":
				row, err := jobs.Get(context.Background(), id)
				if err != nil {
					t.Fatal(err)
				}
				actions, err := jobs.ListOpenHumanActionsForJobs(context.Background(), []string{id})
				if err != nil || len(actions) != 1 {
					t.Fatalf("actions=%v err=%v", actions, err)
				}
				// The address every job_offer for this handoff carries.
				want = b.handoffURL(*row, actions[0])
				if !strings.HasPrefix(want, "https://openurl.example.edu/resolve") {
					t.Fatalf("route address %q", want)
				}
			case "model url":
				want = modelURL
			}
			submitAgentV2(t, b, id, request)
			result := decodeAgentV2(t, awaitAgentFrames(t, b))
			if result.Outcome != "decision" || result.Action == nil || result.Action.Kind != "goto" || result.Action.URL != want {
				t.Fatalf("result=%+v action=%+v, want url %q", result, result.Action, want)
			}
			receipts := agentEvents(t, jobs, id, "browser.agent_decision_completed")
			if len(receipts) != 1 || receipts[0]["kind"] != "goto" {
				t.Fatalf("receipt=%v", receipts)
			}
			raw, _ := json.Marshal(receipts[0])
			if strings.Contains(string(raw), "https:") || strings.Contains(string(raw), "private-signature") {
				t.Fatalf("receipt holds a URL: %s", raw)
			}
			if tt.action.URLSource != "" && (receipts[0]["url_source"] != tt.action.URLSource || receipts[0]["url_host"] != nil) {
				t.Fatalf("receipt=%v", receipts[0])
			}
			if tt.action.URL != "" && (receipts[0]["url_host"] != "publisher.example" || receipts[0]["url_source"] != nil) {
				t.Fatalf("receipt=%v", receipts[0])
			}
		})
	}
}

// A v1 request served by a backend that answers with a v2-only action gets an
// unusable answer, and its receipt names the kind and the refusal.
func TestAgentDecisionV1RefusesV2OnlyAction(t *testing.T) {
	b, jobs, id, request := newAgentAttempt(t, decideAction(acquisitionagent.BackendAction{
		Kind: acquisitionagent.ActionType, Control: "c1", TextSource: acquisitionagent.TextSourceDOI}, nil))
	submitAgent(t, b, id, request)
	if result := awaitAgent(t, b); result.Outcome != "unavailable" || result.Choice != "" {
		t.Fatalf("result=%+v", result)
	}
	receipts := agentEvents(t, jobs, id, "browser.agent_decision_completed")
	if len(receipts) != 1 || receipts[0]["outcome"] != "unavailable" || receipts[0]["kind"] != "type" ||
		receipts[0]["refusal"] != "not_v1_action" || receipts[0]["wire"] != float64(1) {
		t.Fatalf("receipt=%v", receipts)
	}
	requested := agentEvents(t, jobs, id, "browser.agent_decision_requested")
	if len(requested) != 1 || requested[0]["wire"] != float64(1) {
		t.Fatalf("reservation=%v", requested)
	}
}

// Every receipt says what kind of page the model saw, also when the backend
// fails, and repeats none of that page.
func TestAgentDecisionRecordsPageFacts(t *testing.T) {
	fail := agentBackendV2Func(func(context.Context, acquisitionagent.ObservationV2) (acquisitionagent.DecisionV2, error) {
		return acquisitionagent.DecisionV2{}, errors.New("backend down")
	})
	check := func(t *testing.T, jobs *job.Store, id string, want map[string]any) {
		t.Helper()
		receipts := agentEvents(t, jobs, id, "browser.agent_decision_completed")
		if len(receipts) != 1 || receipts[0]["outcome"] != "unavailable" {
			t.Fatalf("receipts=%v", receipts)
		}
		if page, _ := receipts[0]["page"].(map[string]any); !maps.Equal(page, want) {
			t.Fatalf("page=%v, want %v", receipts[0]["page"], want)
		}
		raw, _ := json.Marshal(receipts[0])
		for _, private := range []string{"publisher.example", "secret"} {
			if strings.Contains(string(raw), private) {
				t.Fatalf("receipt holds %q: %s", private, raw)
			}
		}
	}
	t.Run("v2", func(t *testing.T) {
		b, jobs, id, request := newAgentAttemptV2(t, fail, handoffWork())
		request.Observation.Page = acquisitionagent.PageV2{Host: "publisher.example", Path: "/doi/pdf/secret-path",
			Title: "secret title", ContentType: "Application/PDF; name=secret", HTTPStatus: 200}
		request.Observation.Text = []string{"secret line", "secret other line"}
		request.Observation.Controls = []acquisitionagent.ControlV2{
			{ID: "c1", Role: "button", Label: "secret Download"},
			{ID: "c2", Role: "link", Label: "secret full text", Href: "publisher.example/secret", PDF: new(true)},
			{ID: "c3", Role: "link", Label: "secret downloads", PDF: new(false)},
			{ID: "c4", Role: "link", Label: "secret PDF", PDF: new(true), Disabled: true},
		}
		submitAgentV2(t, b, id, request)
		awaitAgentFrames(t, b)
		check(t, jobs, id, map[string]any{"content_type": "application/pdf", "http_status": float64(200), "controls": float64(3),
			"links_pdf": float64(1), "file_controls": float64(2), "text_lines": float64(2), "pdf_path": true})
	})
	t.Run("v1", func(t *testing.T) {
		b, jobs, id, request := newAgentAttempt(t, fail)
		submitAgent(t, b, id, request)
		awaitAgent(t, b)
		check(t, jobs, id, map[string]any{"controls": float64(1), "links_pdf": float64(0), "file_controls": float64(1),
			"text_lines": float64(0), "pdf_path": false})
	})
}

func TestAgentPageFactsMatchWholeNames(t *testing.T) {
	for path, want := range map[string]bool{
		"/doi/pdf/10.1000/x": true, "/doi/EPDF/10.1000/x": true, "/article/pdfft": true, "/doi/pdfdirect/10.1000/x": true,
		"": false, "/article/x.pdf": false, "/pdfs/x": false, "/about-pdf/x": false,
	} {
		o := acquisitionagent.ObservationV2{Page: acquisitionagent.PageV2{Path: path}}
		if got := agentPageFactsOf(&o).PDFPath; got != want {
			t.Errorf("path %q: pdf_path=%v, want %v", path, got, want)
		}
	}
	for contentType, want := range map[string]string{
		"text/html;charset=utf-8": "text/html", " application/xhtml+xml ": "application/xhtml+xml",
		"": "", "secret": "", "secret title/page text": "", "text/html secret": "", "text/a/b": "",
	} {
		o := acquisitionagent.ObservationV2{Page: acquisitionagent.PageV2{ContentType: contentType}}
		if got := agentPageFactsOf(&o).ContentType; got != want {
			t.Errorf("content type %q: got %q, want %q", contentType, got, want)
		}
	}
}

func TestAgentDecisionV2StaleOrExhaustedAsV1(t *testing.T) {
	for _, change := range []string{"holder", "job_left_awaiting_human", "deadline", "budget"} {
		t.Run(change, func(t *testing.T) {
			var calls atomic.Int32
			b, jobs, id, request := newAgentAttemptV2(t, agentBackendV2Func(func(context.Context, acquisitionagent.ObservationV2) (acquisitionagent.DecisionV2, error) {
				calls.Add(1)
				return acquisitionagent.DecisionV2{Action: acquisitionagent.BackendAction{Kind: acquisitionagent.ActionClick, Control: "pdf"}}, nil
			}), handoffWork())
			if change == "budget" {
				permit, err := jobs.GetEffectPermitByIdentity(context.Background(), job.EffectPermitIdentity{JobID: id, Kind: job.EffectKindGenericDrive, DriveAttemptID: request.DriveAttemptID, Ordinal: request.Ordinal, Strategy: request.Strategy, Revision: request.Revision})
				if err != nil {
					t.Fatal(err)
				}
				if err := jobs.S.AppendEvent(context.Background(), id, "browser.agent_decision_requested", map[string]any{"permit_id": permit.ID, "request_id": "previous", "deadline": time.Now().Add(time.Minute).Format(time.RFC3339Nano)}); err != nil {
					t.Fatal(err)
				}
				b.SetAgentLimits(1, 0, 0)
				if result := decodeAgentV2(t, submitAgentV2(t, b, id, request)); result.Outcome != "exhausted" || result.Action != nil || calls.Load() != 0 {
					t.Fatalf("result=%+v calls=%d", result, calls.Load())
				}
				return
			}
			submitAgentV2(t, b, id, request)
			awaitAgentReady(t, b, id)
			b.mu.Lock()
			switch change {
			case "holder":
				b.arbitration.setHolderForTest(&browserSession{ID: "replacement", ExtensionVersion: "0.15.0", Features: []string{agentFallbackFeature, protocol.AgentActionsV2Feature, effectPermitFeature}, LastSyncAt: b.now()}, 1)
			case "deadline":
				b.agentDecisions[id].deadline = time.Now().Add(-time.Second)
			}
			b.mu.Unlock()
			if change == "job_left_awaiting_human" {
				if err := jobs.Cancel(context.Background(), id, job.TerminalReasonBrowserCancelled); err != nil {
					t.Fatal(err)
				}
			}
			want := "stale"
			if change == "deadline" {
				want = "exhausted"
			}
			if result := decodeAgentV2(t, awaitAgentFrames(t, b)); result.Outcome != want || result.Action != nil {
				t.Fatalf("late reply=%+v", result)
			}
		})
	}
}

func TestSetAgentLimitsKeepsDefaultsForNonPositive(t *testing.T) {
	b, _, _, _ := newBridge(t)
	b.SetAgentLimits(5, time.Minute, time.Second)
	if b.agentMaxDecisions != 5 || b.agentAttemptLimit != time.Minute || b.agentRequestLimit != time.Second {
		t.Fatalf("limits=%d %v %v", b.agentMaxDecisions, b.agentAttemptLimit, b.agentRequestLimit)
	}
	b.SetAgentLimits(0, -1, 0)
	if b.agentMaxDecisions != agentDecisionLimit || b.agentAttemptLimit != agentAttemptDuration || b.agentRequestLimit != agentRequestDuration {
		t.Fatalf("limits=%d %v %v", b.agentMaxDecisions, b.agentAttemptLimit, b.agentRequestLimit)
	}
}

func TestAgentDecisionV2RefusedWithoutNegotiatedFeature(t *testing.T) {
	var calls atomic.Int32
	b, _, id, request := newAgentAttemptV2(t, agentBackendV2Func(func(context.Context, acquisitionagent.ObservationV2) (acquisitionagent.DecisionV2, error) {
		calls.Add(1)
		return acquisitionagent.DecisionV2{Action: acquisitionagent.BackendAction{Kind: acquisitionagent.ActionWait}}, nil
	}), handoffWork())
	holder := b.arbitration.holderSession()
	holder.Features = slices.DeleteFunc(holder.Features, func(f string) bool { return f == protocol.AgentActionsV2Feature })
	if result := decodeAgentV2(t, submitAgentV2(t, b, id, request)); result.Outcome != "stale" || result.Action != nil || calls.Load() != 0 {
		t.Fatalf("old peer v2 request=%+v calls=%d", result, calls.Load())
	}
}

// agent_actions_v2 goes only to a peer that advertised it, takes the wide
// ack, and meets a live backend; it follows the unchanged baseline list.
func TestAgentHelloActionsV2Negotiation(t *testing.T) {
	b, _, _, _ := newBridge(t)
	backend := agentBackendV2Func(func(context.Context, acquisitionagent.ObservationV2) (acquisitionagent.DecisionV2, error) {
		return acquisitionagent.DecisionV2{}, nil
	})
	for _, configured := range []bool{false, true} {
		if configured {
			b.SetAcquisitionBackend(backend)
		}
		for _, version := range []string{"0.14.0", WideHelloAckMinExtensionVersion, "1.2.3"} {
			for _, advertised := range []bool{false, true} {
				peer := []string{agentFallbackFeature}
				if advertised {
					peer = append(peer, protocol.AgentActionsV2Feature)
				}
				raw, err := b.helloAck(sessionRoleHolder, version, peer)
				if err != nil {
					t.Fatal(err)
				}
				msg, err := protocol.DecodeBrowserMessage(raw)
				if err != nil {
					t.Fatal(err)
				}
				features := msg.Payload.(*protocol.HelloAckPayload).Features
				want := configured && advertised && version != "0.14.0"
				if got := slices.Contains(features, protocol.AgentActionsV2Feature); got != want {
					t.Fatalf("configured=%v version=%s advertised=%v features=%v", configured, version, advertised, features)
				}
				if len(features) < protocol.LegacyHelloAckFeatures {
					t.Fatalf("features=%v", features)
				}
				if want && (len(features) != len(b.Features)+1 || features[len(features)-1] != protocol.AgentActionsV2Feature) {
					t.Fatalf("agent_actions_v2 is not appended after the legacy prefix: %v", features)
				}
			}
		}
	}
	legacy, err := b.helloAck(sessionRoleHolder, "1.2.3", []string{agentFallbackFeature})
	if err != nil {
		t.Fatal(err)
	}
	modern, err := b.helloAck(sessionRoleHolder, "1.2.3", []string{agentFallbackFeature, protocol.AgentActionsV2Feature})
	if err != nil {
		t.Fatal(err)
	}
	l, _ := protocol.DecodeBrowserMessage(legacy)
	m, _ := protocol.DecodeBrowserMessage(modern)
	lf, mf := l.Payload.(*protocol.HelloAckPayload).Features, m.Payload.(*protocol.HelloAckPayload).Features
	if !slices.Equal(lf, mf[:len(lf)]) {
		t.Fatalf("legacy prefix changed: %v vs %v", lf, mf)
	}
	b.CloseAcquisitionBackend()
	closed, err := b.helloAck(sessionRoleHolder, "1.2.3", []string{protocol.AgentActionsV2Feature})
	if err != nil {
		t.Fatal(err)
	}
	c, _ := protocol.DecodeBrowserMessage(closed)
	if slices.Contains(c.Payload.(*protocol.HelloAckPayload).Features, protocol.AgentActionsV2Feature) {
		t.Fatal("closed backend still negotiated agent_actions_v2")
	}
}

func TestHelloDecoderAcceptsAgentActionsV2(t *testing.T) {
	msg, err := protocol.DecodeBrowserMessage(helloWithFeatures(t, "1.2.3", agentFallbackFeature, protocol.AgentActionsV2Feature))
	if err != nil || !slices.Contains(msg.Payload.(*protocol.HelloPayload).Features, protocol.AgentActionsV2Feature) {
		t.Fatalf("hello=%+v err=%v", msg, err)
	}
}

func TestAgentAdmissionNegotiatedWithoutBackend(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	msgs, _ := runSync(t, b, helloWithFeatures(t, "1.2.3", protocol.MsgAgentAdmissionV1, providerDriveEpochV1Feature, effectPermitFeature))
	features := msgs[0].Payload.(*protocol.HelloAckPayload).Features
	if !slices.Contains(features, protocol.MsgAgentAdmissionV1) || slices.Contains(features, protocol.AgentActionsV2Feature) {
		t.Fatalf("features: %v", features)
	}
	id := park(t, jobs, "agent-admission", handoffWork())
	effectPermitOffer(t, jobs, id, "agent-drive", "agent-domain")
	p := protocol.AgentAdmissionV1Payload{DriveAttemptID: "agent-drive", Strategy: "generic", Revision: "1", Reason: "backend_feature_missing"}
	for range 2 {
		runSync(t, b, inFrame(t, protocol.MsgAgentAdmissionV1, id, p))
	}
	p.Reason = "loop_started"
	p.Ordinal++
	runSync(t, b, inFrame(t, protocol.MsgAgentAdmissionV1, id, p))
	p.Ordinal--
	effectPermitOffer(t, jobs, id, "next-drive", "agent-domain")
	runSync(t, b, inFrame(t, protocol.MsgAgentAdmissionV1, id, p))
	got := agentEvents(t, jobs, id, "browser.agent_admission")
	if len(got) != 1 || got[0]["reason"] != "backend_feature_missing" || got[0]["backend_available"] != false {
		t.Fatalf("duplicate or stale diagnostics: %v", got)
	}
	if len(agentEvents(t, jobs, id, "browser.agent_decision_requested")) != 0 {
		t.Fatal("diagnostic reserved a decision")
	}
}

func TestAgentAdmissionIgnoresClosedAttempt(t *testing.T) {
	for _, kind := range []string{"job.retry_requested", "browser.provider_drive_epoch_superseded", "browser.provider_drive_epoch_result", "cancel"} {
		t.Run(kind, func(t *testing.T) {
			b, jobs, _, _ := newBridge(t)
			runSync(t, b, helloWithFeatures(t, "1.2.3", protocol.MsgAgentAdmissionV1))
			id := park(t, jobs, "closed-admission", handoffWork())
			effectPermitOffer(t, jobs, id, "agent-drive", "agent-domain")
			ctx := context.Background()
			if kind == "cancel" {
				if err := jobs.Cancel(ctx, id, job.TerminalReasonBrowserCancelled); err != nil {
					t.Fatal(err)
				}
			} else if err := jobs.RecordEvent(ctx, id, kind, map[string]any{
				"drive_attempt_id": "agent-drive", "ordinal": 0, "strategy": "generic", "revision": "1",
			}); err != nil {
				t.Fatal(err)
			}
			p := protocol.AgentAdmissionV1Payload{DriveAttemptID: "agent-drive", Strategy: "generic", Revision: "1", Reason: "permission_missing"}
			runSync(t, b, inFrame(t, protocol.MsgAgentAdmissionV1, id, p))
			if got := agentEvents(t, jobs, id, "browser.agent_admission"); len(got) != 0 {
				t.Fatalf("late notice after %s: %v", kind, got)
			}
		})
	}
}

func gateNotice(gate string) protocol.AgentGateV2Payload {
	p := protocol.AgentGateV2Payload{DriveAttemptID: "agent-gate-drive", Ordinal: 0, Strategy: "generic", Revision: "1", Gate: gate}
	if gate == protocol.AgentGateModelBlocked {
		p.Blocker, p.RequestID = "no_access", "agent-v2-request-1"
	}
	return p
}

// A gate notice is a diagnostic record: it needs the current holder and a job,
// not a held permit, and it changes nothing and sends nothing.
func TestAgentGateV2IsRecordedWithoutAuthority(t *testing.T) {
	for _, tt := range []struct {
		name     string
		gate     string
		setup    func(t *testing.T, b *Bridge, jobs *job.Store, id string) string
		recorded bool
	}{
		{"authority_lost without a permit", "authority_lost", nil, true},
		{"model_blocked", protocol.AgentGateModelBlocked, nil, true},
		{"terminal job", "credentials_required", func(t *testing.T, _ *Bridge, jobs *job.Store, id string) string {
			if err := jobs.Cancel(context.Background(), id, job.TerminalReasonBrowserCancelled); err != nil {
				t.Fatal(err)
			}
			return id
		}, true},
		{"holder without the feature", "authority_lost", func(_ *testing.T, b *Bridge, _ *job.Store, id string) string {
			holder := b.arbitration.holderSession()
			holder.Features = slices.DeleteFunc(holder.Features, func(f string) bool { return f == protocol.AgentActionsV2Feature })
			return id
		}, false},
		{"unknown job", "authority_lost", func(*testing.T, *Bridge, *job.Store, string) string { return "job-missing-0001" }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b, jobs, _, _ := newBridge(t)
			effectPermitHolder(t, b)
			holder := b.arbitration.holderSession()
			holder.Features = append(holder.Features, protocol.AgentActionsV2Feature)
			id := park(t, jobs, "agent-gate", handoffWork())
			target := id
			if tt.setup != nil {
				target = tt.setup(t, b, jobs, id)
			}
			before, err := jobs.Get(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			actionsBefore, _ := jobs.ListOpenHumanActionsForJobs(context.Background(), []string{id})
			p := gateNotice(tt.gate)
			b.mu.Lock()
			frames, err := b.agentGate(context.Background(), "permit-test-holder", target, &p)
			b.mu.Unlock()
			if err != nil || len(frames) != 0 {
				t.Fatalf("gate replied %s err=%v", frames, err)
			}
			gates := agentEvents(t, jobs, target, "browser.agent_gate_refused")
			if (len(gates) == 1) != tt.recorded || len(gates) > 1 {
				t.Fatalf("gate events=%v, want recorded=%v", gates, tt.recorded)
			}
			if tt.recorded {
				g := gates[0]
				if g["gate"] != tt.gate || g["drive_attempt_id"] != "agent-gate-drive" {
					t.Fatalf("gate event=%v", g)
				}
				if blocked := tt.gate == protocol.AgentGateModelBlocked; (g["blocker"] == "no_access") != blocked || (g["request_id"] == "agent-v2-request-1") != blocked {
					t.Fatalf("gate event=%v", g)
				}
			}
			after, err := jobs.Get(context.Background(), id)
			if err != nil || after.State != before.State {
				t.Fatalf("gate changed job state %s -> %s (%v)", before.State, after.State, err)
			}
			actionsAfter, _ := jobs.ListOpenHumanActionsForJobs(context.Background(), []string{id})
			if len(actionsAfter) != len(actionsBefore) {
				t.Fatalf("gate changed open actions %d -> %d", len(actionsBefore), len(actionsAfter))
			}
			if permit, _ := jobs.LiveEffectPermit(context.Background()); permit != nil {
				t.Fatalf("gate created a permit: %+v", permit)
			}
		})
	}
}

func TestAgentGateV2ThroughSync(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	runSync(t, b, helloWithFeatures(t, "1.2.3", providerDriveEpochV1Feature, effectPermitFeature, agentFallbackFeature, protocol.AgentActionsV2Feature))
	id := park(t, jobs, "agent-gate-sync", handoffWork())
	msgs, _ := runSync(t, b, inFrame(t, protocol.MsgAgentGateV2, id, gateNotice("authority_lost")))
	for _, msg := range msgs {
		if msg.Type == protocol.MsgError || strings.HasPrefix(msg.Type, "agent_") {
			t.Fatalf("gate notice was answered: %+v", msg)
		}
	}
	if gates := agentEvents(t, jobs, id, "browser.agent_gate_refused"); len(gates) != 1 || gates[0]["gate"] != "authority_lost" {
		t.Fatalf("gate events=%v", gates)
	}
	bad := gateNotice(protocol.AgentGateModelBlocked)
	bad.Blocker = ""
	if _, err := b.Sync(context.Background(), testSessionID, false, []json.RawMessage{inFrame(t, protocol.MsgAgentGateV2, id, bad)}); err == nil {
		t.Fatal("model_blocked without blocker was accepted")
	}
	if gates := agentEvents(t, jobs, id, "browser.agent_gate_refused"); len(gates) != 1 {
		t.Fatalf("rejected notice was recorded: %v", gates)
	}
}

// A model-supplied goto that names a host inside the user's network is an
// unusable answer; the daemon-resolved url sources are not model-supplied.
func TestAgentDecisionV2RefusesPrivateGotoTargets(t *testing.T) {
	for raw, private := range map[string]bool{
		"https://publisher.example/article":   false,
		"https://localhost:8443/admin":        true,
		"https://router.home.arpa/":           true,
		"https://192.168.1.1/setup":           true,
		"https://169.254.169.254/latest/meta": true,
		"https://[fd00::1]/":                  true,
		"https://2130706433/":                 true,
		"https://printer.local/":              true,
	} {
		t.Run(raw, func(t *testing.T) {
			b, jobs, id, request := newAgentAttemptV2(t, decideAction(acquisitionagent.BackendAction{Kind: acquisitionagent.ActionGoto, URL: raw}, nil), handoffWork())
			submitAgentV2(t, b, id, request)
			result := decodeAgentV2(t, awaitAgentFrames(t, b))
			receipts := agentEvents(t, jobs, id, "browser.agent_decision_completed")
			if len(receipts) != 1 {
				t.Fatalf("receipts=%v", receipts)
			}
			if !private {
				if result.Outcome != "decision" || result.Action == nil || result.Action.URL != raw || receipts[0]["refusal"] != nil {
					t.Fatalf("public goto refused: %+v %v", result, receipts[0])
				}
				return
			}
			if result.Outcome != "unavailable" || result.Action != nil || receipts[0]["refusal"] != "private_address" || receipts[0]["outcome"] != "unavailable" {
				t.Fatalf("private goto: result=%+v receipt=%v", result, receipts[0])
			}
		})
	}
}

// The backend is offered a url source only when it resolves to a valid goto
// address for this job, and a decision naming another is refused.
func TestAgentDecisionV2OffersOnlyResolvableURLSources(t *testing.T) {
	longTitle := strings.Repeat("題", 400) // its OpenURL route is past the 2000-byte goto limit
	for _, tt := range []struct {
		name string
		work work.Work
		want []string
	}{
		{"both", handoffWork(), []string{acquisitionagent.URLSourceDOI, acquisitionagent.URLSourceRoute}},
		{"route too long", work.Work{DOI: "10.1002/example.42", Title: longTitle, Authors: []string{"Lovelace, Ada"}, Year: 2024}, []string{acquisitionagent.URLSourceDOI}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var seen atomic.Pointer[acquisitionagent.ObservationV2]
			b, jobs, id, request := newAgentAttemptV2(t, decideAction(acquisitionagent.BackendAction{Kind: acquisitionagent.ActionGoto, URLSource: acquisitionagent.URLSourceRoute}, &seen), tt.work)
			submitAgentV2(t, b, id, request)
			result := decodeAgentV2(t, awaitAgentFrames(t, b))
			if got := seen.Load(); got == nil || !slices.Equal(got.URLSources, tt.want) {
				t.Fatalf("backend saw url sources %v, want %v", got, tt.want)
			}
			offered := slices.Contains(tt.want, acquisitionagent.URLSourceRoute)
			if (result.Outcome == "decision") != offered {
				t.Fatalf("result=%+v with route offered=%v", result, offered)
			}
			receipts := agentEvents(t, jobs, id, "browser.agent_decision_completed")
			if !offered && (len(receipts) != 1 || receipts[0]["refusal"] != "invalid_decision") {
				t.Fatalf("receipt=%v", receipts)
			}
		})
	}
}
