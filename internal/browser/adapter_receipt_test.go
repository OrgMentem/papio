// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/protocol"
)

func TestAdapterDownloadReceiptNegotiation(t *testing.T) {
	b, _, _, _ := newBridge(t)
	b.hostRelayed = protocol.HostRelayedFeatures
	peer := []string{effectPermitFeature, protocol.AdapterDownloadReceiptFeature}
	for _, tc := range []struct {
		version    string
		peer, host []string
		want       bool
	}{
		{"0.14.0", peer, protocol.HostRelayedFeatures, false},
		{"0.16.0", peer[:1], protocol.HostRelayedFeatures, false},
		{"0.16.0", peer[1:], protocol.HostRelayedFeatures, false},
		{"0.16.0", peer, nil, false},
		{"0.16.0", peer, protocol.HostRelayedFeatures, true},
	} {
		ack, err := b.helloAck(sessionRoleHolder, tc.version, tc.peer, tc.host...)
		if err != nil {
			t.Fatal(err)
		}
		msg, err := protocol.DecodeBrowserMessage(ack)
		if err != nil {
			t.Fatal(err)
		}
		features := msg.Payload.(*protocol.HelloAckPayload).Features
		if slices.Contains(features, protocol.AdapterDownloadReceiptFeature) != tc.want {
			t.Fatalf("peer=%v version=%s host=%v: %v", tc.peer, tc.version, tc.host, features)
		}
	}
}

func TestAdapterDownloadReceiptAtAdoption(t *testing.T) {
	for _, scenario := range []string{
		"match", "launcher_spool", "no_spool", "wrong_size", "missing_start", "wrong_id", "wrong_name",
		"wrong_version", "wrong_holder", "wrong_attempt", "wrong_ordinal", "old_host", "duplicate_start",
		"consumed_offer", "superseded_offer", "retry", "cancelled", "late", "missing_file", "start_write_error",
	} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			landing := filepath.Join(t.TempDir(), "papio")
			b, jobs, _, _ := newBridgeWithHoldingsAndZotio(t, nil, nil, func(c *config.Config) { c.Browser.AdoptionRoot = landing })
			b.hostRelayed = protocol.HostRelayedFeatures
			id := park(t, jobs, "wr_receipt", handoffWork())
			filename := "adapter-0123456789abcdef0123456789abcdef.pdf"
			var spool string
			if scenario == "launcher_spool" {
				spool = t.TempDir()
				if err := os.Chmod(spool, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if spool != "" || scenario == "no_spool" {
				filename = spoolGUID
			}
			if scenario != "old_host" {
				b.HostHello(testSessionID, protocol.HostRelayedFeatures, spool, nil)
			}
			msgs, _ := runSync(t, b, inFrame(t, protocol.MsgHello, "", map[string]any{
				"extension_version": "1.2.3", "features": []string{effectPermitFeature, protocol.AdapterDownloadReceiptFeature},
				"adapter_versions": map[string]string{"example": "1.2.3"},
			}))
			ack := firstOfType(msgs, protocol.MsgHelloAck).Payload.(*protocol.HelloAckPayload)
			attempt, ordinal, ok := b.latestProviderDriveEpoch(id)
			if !ok || ack.BrowserHolderGeneration == nil {
				t.Fatalf("no offer or generation: messages=%v", msgs)
			}
			r := protocol.AdapterDownloadReceipt{AdapterID: "example", AdapterVersion: "1.2.3", DriveAttemptID: attempt,
				Ordinal: ordinal, Revision: "1", BrowserHolderGeneration: *ack.BrowserHolderGeneration}
			record := func(kind string, detail map[string]any) {
				t.Helper()
				if err := jobs.RecordEvent(ctx, id, kind, detail); err != nil {
					t.Fatal(err)
				}
			}
			record("browser.auth_returned", nil)
			start := protocol.DownloadStartedPayload{DownloadID: 7, Filename: filename}
			switch scenario {
			case "wrong_id":
				start.DownloadID++
			case "wrong_name":
				start.Filename = "paper.pdf"
			case "wrong_version":
				r.AdapterVersion = "1.2.4"
			case "wrong_holder":
				r.BrowserHolderGeneration++
			case "wrong_attempt":
				r.DriveAttemptID = "different-001"
			case "wrong_ordinal":
				r.Ordinal++
			case "consumed_offer", "superseded_offer":
				kind := "browser.provider_drive_epoch_started"
				if scenario == "superseded_offer" {
					kind = "browser.provider_drive_epoch_superseded"
				}
				record(kind, map[string]any{"drive_attempt_id": attempt, "ordinal": ordinal, "strategy": "generic", "revision": "1"})
			case "retry":
				record("job.retry_requested", nil)
			case "start_write_error":
				if _, err := jobs.S.DB().Exec(`CREATE TRIGGER receipt_fail BEFORE INSERT ON events WHEN NEW.kind='browser.download_started' BEGIN SELECT RAISE(FAIL,'test failed audit'); END`); err != nil {
					t.Fatal(err)
				}
			}
			if scenario != "missing_start" {
				runSync(t, b, inFrame(t, protocol.MsgDownloadStarted, id, start))
			}
			if scenario == "duplicate_start" {
				runSync(t, b, inFrame(t, protocol.MsgDownloadStarted, id, start))
			}
			path := filepath.Join(landing, id, filename)
			if spool != "" {
				path = filepath.Join(spool, filename)
			}
			writeFixturePDF(t, path)
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			complete := protocol.DownloadCompletePayload{DownloadID: 7, Filename: filename, SizeBytes: info.Size(), AdapterReceipt: &r}
			switch scenario {
			case "wrong_size":
				complete.SizeBytes++
			case "late":
				if err := b.SweepAdoptions(ctx); err != nil {
					t.Fatal(err)
				}
			case "cancelled":
				if err := jobs.Transition(ctx, id, job.StateAwaitingHuman, job.StateCancelled, nil); err != nil {
					t.Fatal(err)
				}
			case "missing_file":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			runSync(t, b, inFrame(t, protocol.MsgDownloadComplete, id, complete))
			if scenario == "missing_file" {
				writeFixturePDF(t, path)
				if err := b.SweepAdoptions(ctx); err != nil {
					t.Fatal(err)
				}
			}
			row, err := jobs.Get(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			var permits int
			if err := jobs.S.DB().QueryRow(`SELECT COUNT(*) FROM effect_permits WHERE job_id=?`, id).Scan(&permits); err != nil || permits != 0 {
				t.Fatalf("receipt created a permit: n=%d err=%v", permits, err)
			}
			var raw string
			err = jobs.S.DB().QueryRow(`SELECT detail_json FROM events WHERE job_id=? AND kind=?`, id, job.ArtifactProducerEvent).Scan(&raw)
			if scenario == "cancelled" {
				if row.State != job.StateCancelled || err == nil {
					t.Fatalf("terminal job changed: state=%s producer=%s", row.State, raw)
				}
				return
			}
			var got job.ArtifactProducerRecord
			if row.State != job.StateReady || err != nil || json.Unmarshal([]byte(raw), &got) != nil {
				t.Fatalf("state=%s producer=%s err=%v", row.State, raw, err)
			}
			if scenario == "match" || scenario == "launcher_spool" {
				if got.Producer != job.ProducerAdapter || got.Basis != "adapter_receipt" || got.AdapterID != r.AdapterID ||
					got.AdapterVersion != r.AdapterVersion || got.EffectKind != "" || got.AdoptionSHA256 != row.ArtifactSHA256 ||
					!slices.Equal(got.Interventions, []job.Intervention{job.InterventionSignIn}) {
					t.Fatalf("unbound adapter: %+v", got)
				}
			} else if got.Producer != job.ProducerUnknown || got.AdapterID != "" {
				t.Fatalf("unproven adapter: %+v", got)
			}
		})
	}
}
