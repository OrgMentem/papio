// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"papio/internal/api"
	"papio/internal/batch"
	"papio/internal/bootstrap"
)

// Use the real router and an isolated store without running any workers.
func acquireBatchJSON(t *testing.T, system *bootstrap.System, text string) (batchSubmitResult, error) {
	t.Helper()
	var out, stderr bytes.Buffer
	root := NewInProcessRoot(&out, &stderr, system.Config, routerCall(api.Router(system)))
	root.SetIn(strings.NewReader(text))
	root.SetArgs([]string{"acquire", "--batch", "-", "--json"})
	err := root.ExecuteContext(context.Background())
	var result batchSubmitResult
	if decodeErr := json.Unmarshal(out.Bytes(), &result); decodeErr != nil {
		t.Fatalf("batch stdout = %q (%v), stderr = %q, err = %v", out.String(), decodeErr, stderr.String(), err)
	}
	return result, err
}

func TestAcquireBatchIdentifierRows(t *testing.T) {
	ctx := context.Background()
	cfg := mcpTestConfig(t)
	system, err := bootstrap.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Close() })
	const text = "\ufeff# papers\r\n10.1000/Alpha\r\n\r\n1234567890\r\narXiv:2601.12345v2\r\nPMID:1234567890\r\n"
	out, err := acquireBatchJSON(t, system, text)
	if err == nil || !strings.Contains(err.Error(), "line 4") || !strings.Contains(err.Error(), "ISBN:") {
		t.Fatalf("want an actionable line 4 error, got %v", err)
	}
	if out.Submitted != 3 || len(out.Jobs) != 3 || out.Failed != 1 || len(out.LineErrors) != 1 || out.LineErrors[0].Line != 4 {
		t.Fatalf("partial CLI result = %+v", out)
	}
	report, err := api.BatchReport(ctx, system, out.BatchID)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Works) != 4 || report.Summary.Outcomes[batch.OutcomeFailed] != 1 {
		t.Fatalf("report = %+v", report)
	}
	failed := report.Works[1]
	if failed.JobID != "" || failed.PrimaryReason() != "invalid_identifier" || !strings.Contains(failed.ErrorHint, "line 4") {
		t.Fatalf("invalid row = %+v", failed)
	}
	for i, index := range []int{0, 2, 3} {
		if report.Works[index].JobID != out.Jobs[i].JobID || out.Jobs[i].JobID == "" {
			t.Fatalf("work %d lost its job: %+v", index, report.Works[index])
		}
	}
	if report.Works[0].Work.Identifiers.DOI != "10.1000/alpha" || report.Works[2].Work.Identifiers.ArXiv != "2601.12345v2" || report.Works[3].Work.Identifiers.PMID != "1234567890" {
		t.Fatalf("wrong works: %+v", report.Works)
	}
	c, _ := serveMCPDaemon(t, cfg, api.Router(system))
	for _, works := range []any{text, []any{"10.1000/alpha", "1234567890", "2601.12345v2", "pmid:1234567890"}} {
		payload, isError := callMCP(t, c, "papio_acquire_batch", map[string]any{"works": works})
		var got batch.SubmitOutput
		if !isError || json.Unmarshal([]byte(strings.SplitN(payload, "\n", 2)[0]), &got) != nil || got.BatchID != out.BatchID || got.Failed != 1 || len(got.Submitted) != 3 || len(got.LineErrors) != 1 {
			t.Fatalf("MCP partial result = %q, isError = %t", payload, isError)
		}
		wantLine := 2
		if _, pasted := works.(string); pasted {
			wantLine = 4
		}
		if got.LineErrors[0].Line != wantLine || !strings.Contains(got.LineErrors[0].Message, "PMID:") {
			t.Fatalf("MCP error = %+v, want line %d and remedy", got.LineErrors, wantLine)
		}
		for i, entry := range got.Submitted {
			if !entry.Existing || entry.JobID != out.Jobs[i].JobID {
				t.Fatalf("MCP retry created a different job: %+v", entry)
			}
		}
	}
}

func TestAcquireBatchCallerIdentityAcrossCLIAndMCP(t *testing.T) {
	ctx := context.Background()
	cfg := mcpTestConfig(t)
	system, err := bootstrap.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = system.Close() })
	// A generated-looking key is still the caller's key.
	const id = "batch-96f16ac2250ffe5e559407598d50052f"
	const doc = `{"schema_version":"work-request/1","request_id":"` + id + `","identifiers":{"doi":"10.1000/Bare"},"collection":"Papers"}`
	out, err := acquireBatchJSON(t, system, doc)
	if err != nil || len(out.Jobs) != 1 || out.Jobs[0].RequestID != id || out.Jobs[0].Existing {
		t.Fatalf("CLI submit = %+v, %v", out, err)
	}
	row, err := system.Jobs.Get(ctx, out.Jobs[0].JobID)
	if err != nil || row.WorkRequestID != id || row.Policy.Collection != "Papers" {
		t.Fatalf("durable request = %+v, %v", row, err)
	}
	c, _ := serveMCPDaemon(t, cfg, api.Router(system))
	for _, works := range [][]any{{json.RawMessage(doc)}, {"PMC7000001", json.RawMessage(doc)}} {
		text, isError := callMCP(t, c, "papio_acquire_batch", map[string]any{"works": works})
		var result batch.SubmitOutput
		if isError || json.Unmarshal([]byte(text), &result) != nil || len(result.Submitted) != len(works) {
			t.Fatalf("MCP retry = %q, isError = %t", text, isError)
		}
		last := result.Submitted[len(works)-1]
		if !last.Existing || last.JobID != row.ID || last.RequestID != id {
			t.Fatalf("lost caller receipt: %+v", last)
		}
		manifest, err := batch.Load(cfg.DataDir, result.BatchID)
		if err != nil || manifest.Works[len(works)-1].Work.RequestID != id {
			t.Fatalf("manifest = %+v, %v", manifest, err)
		}
	}
	conflict := strings.Replace(doc, "10.1000/Bare", "10.1000/other", 1)
	text, isError := callMCP(t, c, "papio_acquire_batch", map[string]any{"works": []any{json.RawMessage(conflict)}})
	if !isError || !strings.Contains(text, "new request_id") || strings.Contains(text, row.ID) {
		t.Fatalf("another paper reused the original receipt: %q", text)
	}
	jobs, err := system.Jobs.List(ctx, "", 10)
	if err != nil || len(jobs) != 2 {
		t.Fatalf("jobs = %+v, %v; want one job per paper", jobs, err)
	}
}
