// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/pdf"
	"papio/internal/protocol"
	"papio/internal/work"
)

func supplementBridge(t *testing.T, tweak ...func(*config.Config)) (*Bridge, *job.Store, config.Config) {
	t.Helper()
	tweak = append([]func(*config.Config){func(c *config.Config) { c.Acquisition.Supplements = config.SupplementsSamePage }}, tweak...)
	b, jobs, cfg, _ := newBridgeWithHoldingsAndZotio(t, nil, nil, tweak...)
	return b, jobs, cfg
}

func syncSupplementPeer(t *testing.T, b *Bridge) *protocol.BrowserMessage {
	t.Helper()
	msgs, _ := runSync(t, b, helloWithFeatures(t, "1.2.3", protocol.SupplementFeature))
	return firstOfType(msgs, protocol.MsgHelloAck)
}

func askSupplements(t *testing.T, b *Bridge, id string, count int) *protocol.SupplementGrantPayload {
	t.Helper()
	msgs, _ := runSync(t, b, inFrame(t, protocol.MsgSupplementRequest, id,
		map[string]any{"adapter_id": "acs", "adapter_version": "0.1.0", "count": count}))
	reply := firstOfType(msgs, protocol.MsgSupplementGrant)
	if reply == nil || reply.JobID != id {
		t.Fatalf("no supplement_grant for %s: %+v", id, msgs)
	}
	return reply.Payload.(*protocol.SupplementGrantPayload)
}

// deliverMain takes the job to ready the way a real browser delivery does.
func deliverMain(t *testing.T, b *Bridge, cfg config.Config, id string) {
	t.Helper()
	path := filepath.Join(cfg.EffectiveAdoptionRoot(), id, "paper.pdf")
	writeFixturePDF(t, path)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	runSync(t, b, inFrame(t, protocol.MsgDownloadComplete, id,
		map[string]any{"download_id": 1, "filename": "paper.pdf", "size_bytes": info.Size()}))
	assertJobReady(t, b, id)
}

func assertJobReady(t *testing.T, b *Bridge, id string) {
	t.Helper()
	row, err := b.jobs.Get(context.Background(), id)
	if err != nil || row.State != job.StateReady {
		t.Fatalf("job = %+v, %v", row, err)
	}
}

func landBrowserSupplement(t *testing.T, cfg config.Config, id, name, body string) {
	t.Helper()
	dir := filepath.Join(cfg.EffectiveAdoptionRoot(), id, protocol.SupplementComponentsDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func savedSupplement(t *testing.T, id, name string, final bool) json.RawMessage {
	t.Helper()
	return inFrame(t, protocol.MsgSupplementComplete, id,
		map[string]any{"status": "saved", "download_id": 7, "filename": name, "size_bytes": 64, "final": final})
}

func supplementEvents(t *testing.T, b *Bridge, id string) (outcomes []string, settled map[string]any) {
	t.Helper()
	events, err := b.jobs.JobEventsAfter(context.Background(), id, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		switch event.Kind {
		case supplementResultEvent:
			outcomes = append(outcomes, event.Detail["outcome"].(string))
		case supplementSettledEvent:
			settled = event.Detail
		}
	}
	return outcomes, settled
}

func pdfBody(marker string) string {
	return "%PDF-1.4\n" + marker + string(make([]byte, 512)) + "\n%%EOF"
}

func TestSupplementFeatureIsAdvertisedOnlyWhenOptedInAndNamed(t *testing.T) {
	advertised := func(b *Bridge, hello json.RawMessage) bool {
		msgs, _ := runSync(t, b, hello)
		return slices.Contains(firstOfType(msgs, protocol.MsgHelloAck).Payload.(*protocol.HelloAckPayload).Features, protocol.SupplementFeature)
	}
	on, _, _ := supplementBridge(t)
	if !advertised(on, helloWithFeatures(t, "1.2.3", protocol.SupplementFeature)) {
		t.Fatal("an opted-in daemon hid the feature from a peer that named it")
	}
	silent, _, _ := supplementBridge(t)
	if advertised(silent, hello()) {
		t.Fatal("advertised to a peer that did not name it")
	}
	old, _, _ := supplementBridge(t)
	if advertised(old, helloWithFeatures(t, "0.14.0", protocol.SupplementFeature)) {
		t.Fatal("advertised to a peer with a bounded feature list")
	}
	conservative, _, _ := supplementBridge(t, func(c *config.Config) { c.AccessMode = config.ModeConservative })
	if advertised(conservative, helloWithFeatures(t, "1.2.3", protocol.SupplementFeature)) {
		t.Fatal("advertised in conservative mode")
	}
	off, _, _, _ := newBridge(t)
	if advertised(off, helloWithFeatures(t, "1.2.3", protocol.SupplementFeature)) {
		t.Fatal("advertised by default")
	}
}

func TestTwoSupplementsJoinTheReadyJob(t *testing.T) {
	b, jobs, cfg := supplementBridge(t)
	ctx := context.Background()
	id := park(t, jobs, "wr_supplements", handoffWork())
	syncSupplementPeer(t, b)
	if got := askSupplements(t, b, id, 2); got.Outcome != protocol.SupplementMainPending {
		t.Fatalf("before the paper: %+v", got)
	}
	deliverMain(t, b, cfg, id)
	want := protocol.SupplementGrantPayload{Outcome: protocol.SupplementGranted, MaxCount: config.MaxSupplementsPerJob, MaxBytes: config.MaxSupplementBytesPerJob}
	if got := askSupplements(t, b, id, 2); *got != want {
		t.Fatalf("grant = %+v, want %+v", got, want)
	}

	// The finished job's landing directory survives the sweep until the
	// capture settles.
	landBrowserSupplement(t, cfg, id, "supplement-01.pdf", pdfBody("one"))
	if err := b.SweepTerminalAdoptions(ctx); err != nil {
		t.Fatal(err)
	}
	msgs, _ := runSync(t, b, savedSupplement(t, id, "supplement-01.pdf", false))
	if firstOfType(msgs, protocol.MsgAck) != nil {
		t.Fatal("a supplement was acknowledged like the paper")
	}
	landBrowserSupplement(t, cfg, id, "supplement-02.pdf", pdfBody("two"))
	runSync(t, b, savedSupplement(t, id, "supplement-02.pdf", true))

	components, err := jobs.Components(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	roles := map[string]int{}
	for _, component := range components {
		roles[component.Role]++
	}
	if len(components) != 3 || roles[job.ComponentSupplement] != 2 {
		t.Fatalf("components = %+v", components)
	}
	assertJobReady(t, b, id)
	outcomes, settled := supplementEvents(t, b, id)
	if !slices.Equal(outcomes, []string{"filed", "filed"}) || settled["filed"] != float64(2) || settled["not_filed"] != float64(0) {
		t.Fatalf("outcomes = %v settled = %v", outcomes, settled)
	}

	if err := b.SweepTerminalAdoptions(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cfg.EffectiveAdoptionRoot(), id)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("settled landing directory remains: %v", err)
	}
	if got := askSupplements(t, b, id, 2); got.Outcome != protocol.SupplementRefused {
		t.Fatalf("second pass = %+v", got)
	}
}

func TestSupplementFailuresNeverTouchTheJob(t *testing.T) {
	b, jobs, cfg := supplementBridge(t)
	id := park(t, jobs, "wr_supplement_failures", handoffWork())
	syncSupplementPeer(t, b)
	deliverMain(t, b, cfg, id)

	// Without a grant nothing is read or recorded.
	landBrowserSupplement(t, cfg, id, "early.pdf", pdfBody("early"))
	runSync(t, b, savedSupplement(t, id, "early.pdf", false))
	if outcomes, _ := supplementEvents(t, b, id); len(outcomes) != 0 {
		t.Fatalf("ungranted outcomes = %v", outcomes)
	}

	askSupplements(t, b, id, 4)
	accept := b.svc.Validate
	b.svc.Validate = func(ctx context.Context, path, mime string, w work.Work) (pdf.ValidationReport, error) {
		body, err := os.ReadFile(path)
		if err != nil || !bytes.HasPrefix(body, []byte("%PDF")) {
			return pdf.ValidationReport{Payload: pdf.PayloadReport{OK: false}}, err
		}
		return accept(ctx, path, mime, w)
	}
	landBrowserSupplement(t, cfg, id, "html.pdf", "<html>Sign in</html>")
	landBrowserSupplement(t, cfg, id, "a.pdf", pdfBody("same"))
	landBrowserSupplement(t, cfg, id, "b.pdf", pdfBody("same"))
	runSync(t, b,
		savedSupplement(t, id, "html.pdf", false),
		savedSupplement(t, id, "a.pdf", false),
		savedSupplement(t, id, "b.pdf", false),
		savedSupplement(t, id, "absent.pdf", false),
		inFrame(t, protocol.MsgSupplementComplete, id, map[string]any{"status": "failed", "final": true}),
		savedSupplement(t, id, "early.pdf", false)) // after final
	outcomes, settled := supplementEvents(t, b, id)
	if !slices.Equal(outcomes, []string{"rejected", "filed", "duplicate", "missing", "download_failed"}) {
		t.Fatalf("outcomes = %v", outcomes)
	}
	if settled["filed"] != float64(1) || settled["not_filed"] != float64(4) {
		t.Fatalf("settled = %v", settled)
	}
	assertJobReady(t, b, id)
}

func TestSupplementRequestRefusals(t *testing.T) {
	t.Run("off", func(t *testing.T) {
		b, jobs, cfg, _ := newBridge(t)
		id := park(t, jobs, "wr_supplement_off", handoffWork())
		runSync(t, b, hello())
		deliverMain(t, b, cfg, id)
		if got := askSupplements(t, b, id, 1); got.Outcome != protocol.SupplementRefused {
			t.Fatalf("grant = %+v", got)
		}
	})
	t.Run("cancelled job", func(t *testing.T) {
		b, jobs, _ := supplementBridge(t)
		id := park(t, jobs, "wr_supplement_cancelled", handoffWork())
		syncSupplementPeer(t, b)
		if err := jobs.Transition(context.Background(), id, job.StateAwaitingHuman, job.StateCancelled, nil); err != nil {
			t.Fatal(err)
		}
		if got := askSupplements(t, b, id, 1); got.Outcome != protocol.SupplementRefused {
			t.Fatalf("grant = %+v", got)
		}
	})
	t.Run("unknown job", func(t *testing.T) {
		b, _, _ := supplementBridge(t)
		syncSupplementPeer(t, b)
		if got := askSupplements(t, b, "job_unknown", 1); got.Outcome != protocol.SupplementRefused {
			t.Fatalf("grant = %+v", got)
		}
	})
}

func TestAnAbandonedSupplementGrantLapses(t *testing.T) {
	b, jobs, cfg := supplementBridge(t)
	id := park(t, jobs, "wr_supplement_lapse", handoffWork())
	syncSupplementPeer(t, b)
	deliverMain(t, b, cfg, id)
	askSupplements(t, b, id, 1)
	landBrowserSupplement(t, cfg, id, "supplement-01.pdf", pdfBody("late"))
	ctx := context.Background()
	if !b.supplementLandingHeld(ctx, id) {
		t.Fatal("a fresh grant does not hold the landing directory")
	}
	b.now = func() time.Time { return time.Now().Add(supplementGrantWindow + time.Minute) }
	if b.supplementLandingHeld(ctx, id) {
		t.Fatal("a lapsed grant still holds the landing directory")
	}
	runSync(t, b, savedSupplement(t, id, "supplement-01.pdf", true))
	if outcomes, _ := supplementEvents(t, b, id); len(outcomes) != 0 {
		t.Fatalf("a lapsed grant filed something: %v", outcomes)
	}
	assertJobReady(t, b, id)
}
