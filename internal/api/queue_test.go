// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"strings"
	"testing"

	"papio/internal/job"
	"papio/internal/protocol"
)

// The method a submission arrives on is the whole mapping: no param names a
// class, so a caller cannot pick one.
func TestSubmitMethodsAssignTheQueueClass(t *testing.T) {
	system := testSystem(t)
	router := Router(system)
	for method, want := range map[string]job.QueueClass{
		"acquire.submit":          job.QueueInteractive,
		"acquire.submit_v2":       job.QueueInteractive,
		"acquire.submit_v3":       job.QueueInteractive,
		"acquire.submit_batch_v1": job.QueueNormal,
		"acquire.submit_once_v1":  job.QueueBackground,
	} {
		t.Run(method, func(t *testing.T) {
			request := protocol.WorkRequest{
				SchemaVersion: protocol.WorkRequestSchemaVersion, RequestID: "request_" + strings.ReplaceAll(method, ".", "_"),
				Identifiers: &protocol.Identifiers{DOI: "10.1000/" + method},
			}
			var result map[string]any
			if rpcErr := callMethod(t, router, method, map[string]any{"request": request}, &result); rpcErr != nil {
				t.Fatal(rpcErr)
			}
			id := result["job_id"].(string)
			status, err := system.Jobs.QueueStatus(context.Background(), id)
			if err != nil || status == nil || status.Class != want {
				t.Fatalf("queue status = %+v, %v; want class %q", status, err, want)
			}
			var diagnosis JobDiagnosisV3
			if rpcErr := callMethod(t, router, "jobs.diagnose_v3", map[string]any{"job_id": id}, &diagnosis); rpcErr != nil {
				t.Fatal(rpcErr)
			}
			if diagnosis.JobID != id || diagnosis.Queue == nil || diagnosis.Queue.Class != want {
				t.Fatalf("diagnosis = %+v, queue %+v", diagnosis, diagnosis.Queue)
			}
			var v2 map[string]any
			if rpcErr := callMethod(t, router, "jobs.diagnose_v2", map[string]any{"job_id": id}, &v2); rpcErr != nil {
				t.Fatal(rpcErr)
			}
			if _, widened := v2["queue"]; widened {
				t.Fatal("jobs.diagnose_v2 grew a queue field; strict older clients reject it")
			}
			for _, key := range []string{"queue_class", "priority"} {
				rpcErr := callMethod(t, router, method, map[string]any{"request": request, key: "interactive"}, nil)
				if rpcErr == nil || rpcErr.Code != "invalid_argument" {
					t.Fatalf("param %q = %+v, want invalid_argument", key, rpcErr)
				}
			}
		})
	}
	var summary QueueSummaryResult
	if rpcErr := callMethod(t, router, "jobs.queue_v1", map[string]any{}, &summary); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if len(summary.Classes) != 3 || summary.Classes[0].Waiting != 3 || summary.Classes[1].Waiting != 1 || summary.Classes[2].Waiting != 1 {
		t.Fatalf("queue summary = %+v", summary.Classes)
	}
}
