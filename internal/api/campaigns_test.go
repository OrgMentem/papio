// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"papio/internal/batch"
	"papio/internal/daemon"
	"papio/internal/protocol"
)

func TestCampaignMethodsClassifyRefusals(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	dir := filepath.Join(system.Config.DataDir, "campaigns")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Staged against another ownership executable than this daemon's.
	body := `{"version":1,"id":"campaign_other","created_at":"2026-01-01T00:00:00Z","source_digest":"d","format":"jsonl","library_fingerprint":"","zotio_executable":"other","paused":false,"records":[{"ordinal":1,"citation":{"SourceKey":"","DOI":"10.1000/a","PMID":"","ArXiv":"","Title":"","Authors":null,"Year":0},"work_index":0}],"works":[{"schema_version":"work-request/1","request_id":"batch-0123456789","identifiers":{"doi":"10.1000/a"},"desired_version":"any"}],"chunks":[{"start":0,"end":1,"batch_id":"BATCH","state":"pending"}]}`
	work, err := batch.ParseWork([]byte(`{"doi":"10.1000/a"}`))
	if err != nil {
		t.Fatal(err)
	}
	batchID := batch.ScopedID([]protocol.WorkRequest{work}, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), "campaign_other")
	path := filepath.Join(dir, "campaign_other.json")
	if err := os.WriteFile(path, []byte(strings.Replace(body, "BATCH", batchID, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"campaigns.start_v1", "campaigns.status_v1"} {
		for id, code := range map[string]string{"../x": "invalid_argument", "campaign_none": "not_found"} {
			if rpcErr := callMethod(t, router, method, CampaignParams{CampaignID: id}, nil); rpcErr == nil || rpcErr.Code != code {
				t.Fatalf("%s %q = %#v, want %s", method, id, rpcErr, code)
			}
		}
	}
	if rpcErr := callMethod(t, router, "campaigns.start_v1", CampaignParams{CampaignID: "campaign_other"}, nil); rpcErr == nil || rpcErr.Code != "precondition_failed" {
		t.Fatalf("start under another configuration = %#v, want precondition_failed", rpcErr)
	}
}

func TestAttachCampaignAdvancerKeepsOtherMaintenance(t *testing.T) {
	system := testSystem(t)
	before := len(system.Scheduler.Config.Maintenance.(daemon.MaintenanceRunners))
	AttachCampaignAdvancer(system)
	runners := system.Scheduler.Config.Maintenance.(daemon.MaintenanceRunners)
	if len(runners) != before+1 {
		t.Fatalf("runners = %d, want %d", len(runners), before+1)
	}
	if err := runners[before].RunDue(context.Background()); err != nil {
		t.Fatalf("a data directory without campaigns: %v", err)
	}
}
