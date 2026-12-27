// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"papio/internal/api"
	"papio/internal/batch"
	"papio/internal/config"
	"papio/internal/ipc"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/zotio"
)

const batchJSONLFixture = `{"doi":"10.1000/Bare","title":"Bare work","authors":["Ada"],"year":2024,"desired_version":"published"}
{"work":{"arxiv":"arXiv:2601.12345v2","title":"Discovered work","authors":["Grace"],"year":2025}}
`

const batchRISFixture = "\ufeff\r\nTY  - JOUR\r\nTI  - First work\r\nAU  - Ada Lovelace\r\nPY  - 2024\r\nDO  - https://doi.org/10.1000/First\r\nER  - \r\n\r\nTY  - JOUR\r\nTI  - Second work\r\nAU  - Grace Hopper\r\nPY  - 2025\r\nDO  - doi:10.1000/Second\r\nER  - \r\n\r\n"

func TestParseBatchAcceptsBareAndDiscoveredWork(t *testing.T) {
	input, err := parseBatch(strings.NewReader(batchJSONLFixture))
	requests := input.Requests
	if err != nil {
		t.Fatal(err)
	}
	if len(requests) != 2 {
		t.Fatalf("parsed %d requests, want 2", len(requests))
	}
	if requests[0].Identifiers == nil || requests[0].Identifiers.DOI != "10.1000/bare" || requests[0].DesiredVersion != "published" {
		t.Fatalf("bare request = %+v", requests[0])
	}
	if requests[1].Identifiers == nil || requests[1].Identifiers.ArXiv != "2601.12345v2" || requests[1].DesiredVersion != "any" {
		t.Fatalf("enveloped request = %+v", requests[1])
	}
	if requests[0].RequestID != "batch-96f16ac2250ffe5e559407598d50052f" {
		t.Fatalf("bare request ID = %q, want the deterministic doi:10.1000/bare identity", requests[0].RequestID)
	}
	if requests[1].RequestID != "batch-9ba68b77e35f8b358b61ddd9642d7169" {
		t.Fatalf("enveloped request ID = %q, want the deterministic arxiv:2601.12345v2 identity", requests[1].RequestID)
	}
}

func TestParseBatchAcceptsSearchJSONArray(t *testing.T) {
	input, err := parseBatch(strings.NewReader(`[{"work":{"doi":"10.1000/one"}},{"work":{"doi":"10.1000/two"}}]
`))
	requests := input.Requests
	if err != nil {
		t.Fatal(err)
	}
	if len(requests) != 2 || requests[0].Identifiers.DOI != "10.1000/one" || requests[1].Identifiers.DOI != "10.1000/two" {
		t.Fatalf("requests = %+v", requests)
	}
}

func TestParseBatchReportsBadLine(t *testing.T) {
	_, err := parseBatch(strings.NewReader("{\"doi\":\"10.1000/valid\"}\nnot-json\n"))
	if err == nil || !strings.Contains(err.Error(), "batch line 2") {
		t.Fatalf("error = %v, want line number", err)
	}
}

func TestParseBatchRejectsMoreThanFiftyWorks(t *testing.T) {
	line := "{\"doi\":\"10.1000/repeated\"}\n"
	_, err := parseBatch(strings.NewReader(strings.Repeat(line, 51)))
	if err == nil || !strings.Contains(err.Error(), "maximum of 50") {
		t.Fatalf("error = %v, want batch size rejection", err)
	}
}

func TestParseBatchInputRIS(t *testing.T) {
	input, err := parseBatchInput("references.ris", strings.NewReader(batchRISFixture))
	requests := input.Requests
	if err != nil {
		t.Fatal(err)
	}
	if len(requests) != 2 {
		t.Fatalf("parsed %d requests, want 2", len(requests))
	}
	for i, want := range []struct{ doi, requestID string }{
		{"10.1000/first", "batch-a6f248218485053db2e9c2c6772925f6"},
		{"10.1000/second", "batch-3e2875a1e37f9b7ae3541436e0bae4b4"},
	} {
		if requests[i].Identifiers == nil || requests[i].Identifiers.DOI != want.doi {
			t.Fatalf("request %d = %+v, want DOI %q", i, requests[i], want.doi)
		}
		if requests[i].RequestID != want.requestID {
			t.Fatalf("request %d ID = %q, want %q", i, requests[i].RequestID, want.requestID)
		}
	}
}

func TestParseBatchInputJSONLMatchesParseBatch(t *testing.T) {
	want, err := parseBatch(strings.NewReader(batchJSONLFixture))
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseBatchInput("works.jsonl", strings.NewReader(batchJSONLFixture))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("requests = %+v, want %+v", got, want)
	}
}

func TestParseBatchInputSniffsRISFromStandardInput(t *testing.T) {
	want, err := parseBatchInput("references.ris", strings.NewReader(batchRISFixture))
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseBatchInput("-", strings.NewReader(batchRISFixture))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("requests = %+v, want %+v", got, want)
	}
}

func TestParseBatchInputRejectsMoreThanFiftyRISWorks(t *testing.T) {
	var input strings.Builder
	for i := range 51 {
		fmt.Fprintf(&input, "TY  - JOUR\nDO  - 10.1000/cap-%d\nER  - \n", i)
	}
	_, err := parseBatchInput("references.ris", strings.NewReader(input.String()))
	if err == nil || err.Error() != "batch exceeds maximum of 50 works" {
		t.Fatalf("error = %v, want batch size rejection", err)
	}
}

func TestParseBatchInputRejectsOversizeInput(t *testing.T) {
	_, err := parseBatchInput("works.jsonl", bytes.NewReader(make([]byte, 8<<20+1)))
	if err == nil || err.Error() != "batch input exceeds 8 MiB" {
		t.Fatalf("error = %v, want input size rejection", err)
	}
}

func TestApplyBatchOwnershipSkipsOwnedCopiesAndPinsMissingPDF(t *testing.T) {
	requests := []protocol.WorkRequest{
		{RequestID: "new"},
		{RequestID: "complete"},
		{RequestID: "missing"},
	}
	ownership := zotio.LookupWorksResult{Works: []zotio.WorkOwnership{
		{Status: zotio.OwnershipNotOwned},
		{Status: zotio.OwnershipOwnedWithPDF, ItemKey: "PDF00001"},
		{Status: zotio.OwnershipOwnedMissingPDF, ItemKey: "MISS0001"},
	}}

	pending, skipped, err := batch.ApplyOwnership(requests, ownership, " Reading ", false)
	if err != nil {
		t.Fatal(err)
	}
	if skipped != 1 || len(pending) != 2 {
		t.Fatalf("pending=%+v skipped=%d", pending, skipped)
	}
	if pending[0].Collection != "Reading" || pending[1].Collection != "Reading" || pending[1].ZotioItemKey != "MISS0001" {
		t.Fatalf("batch routes = %+v", pending)
	}

	included, skipped, err := batch.ApplyOwnership(requests, ownership, "Reading", true)
	if err != nil {
		t.Fatal(err)
	}
	if skipped != 0 || len(included) != 3 || included[2].ZotioItemKey != "MISS0001" {
		t.Fatalf("include-owned routes=%+v skipped=%d", included, skipped)
	}
}

func TestBatchAcceptsResolverFlag(t *testing.T) {
	command := newAcquireCommand(&options{})
	if err := command.Flags().Set("resolver", "institute"); err != nil {
		t.Fatal(err)
	}
	if err := validateBatchFlags(command, nil, false, false); err != nil {
		t.Fatalf("--batch rejected --resolver: %v", err)
	}
}

func TestAcquireBatchMalformedJSONArrayFailsClosed(t *testing.T) {
	batchFile := filepath.Join(t.TempDir(), "works.jsonl")
	if err := os.WriteFile(batchFile, []byte(`[{"doi": "10.1000/x"`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	root := NewInProcessRoot(&out, &errOut, config.Config{},
		func(_ context.Context, method string, _ any, _ any) error {
			t.Fatalf("malformed batch reached the daemon (%q)", method)
			return nil
		})
	root.SetArgs([]string{"acquire", "--batch", batchFile})
	err := root.ExecuteContext(context.Background())
	if err == nil {
		t.Fatal("acquire --batch with malformed JSON array succeeded; want parse error")
	}
	combined := err.Error() + errOut.String()
	if !strings.Contains(combined, "decoding JSON array") {
		t.Fatalf("error = %v stderr = %q, want decoding JSON array context", err, errOut.String())
	}
}

func TestAcquireBatchPassesLoadedLibraryFingerprint(t *testing.T) {
	var out, errOut bytes.Buffer
	cfg := config.Config{
		DataDir: t.TempDir(),
		Library: config.Library{Sources: []config.LibrarySource{{
			Name: "papers", Kind: config.LibraryKindFile, Path: "/library/papers.bib", Claim: config.LibraryClaimPDFPresent,
		}}},
	}
	var gotFingerprint string
	root := NewInProcessRoot(&out, &errOut, cfg, func(_ context.Context, method string, params, result any) error {
		switch method {
		case "library.lookup_works":
			data, err := json.Marshal(params)
			if err != nil {
				return err
			}
			var request struct {
				ExpectedFingerprint string `json:"expected_fingerprint"`
			}
			if err := json.Unmarshal(data, &request); err != nil {
				return err
			}
			gotFingerprint = request.ExpectedFingerprint
			return json.Unmarshal([]byte(`{"works":[{}]}`), result)
		case "acquire.submit_batch_v1":
			return json.Unmarshal([]byte(`{"job_id":"job-library-fingerprint","existing":false}`), result)
		case "jobs.get":
			return json.Unmarshal([]byte(`{"job":{"state":"queued"}}`), result)
		default:
			return fmt.Errorf("unexpected method %q", method)
		}
	})
	root.SetIn(strings.NewReader(`{"doi":"10.1000/library-fingerprint"}`))
	root.SetArgs([]string{"acquire", "--batch", "-"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("acquire --batch: %v (%s)", err, errOut.String())
	}
	if gotFingerprint != cfg.LibraryFingerprint() {
		t.Fatalf("library lookup fingerprint = %q, want %q", gotFingerprint, cfg.LibraryFingerprint())
	}
}

func TestAcquireWaitUsesCurrentOpenActionGuidance(t *testing.T) {
	var out, errOut bytes.Buffer
	detail := api.JobDetailV2{
		Job: &api.JobRow{Row: job.Row{
			ID:     "doi:10.1177/0018720814547570",
			State:  job.StateAwaitingHuman,
			Policy: job.Policy{AccessMode: config.ModeDelegated},
		}},
		Events: []map[string]any{{"kind": "job.transition", "detail": map[string]any{
			"to": job.StateAwaitingHuman, "reason": "login_required",
		}}},
		Actions: []api.ActionRow{{HumanAction: job.HumanAction{
			ID: 228, JobID: "doi:10.1177/0018720814547570", Kind: "manual_download", Status: "open", RequiresAuth: true, BlockedBy: "landing_page",
		}}},
	}
	root := NewInProcessRoot(&out, &errOut, config.Config{AccessMode: config.ModeDelegated},
		func(_ context.Context, method string, _ any, result any) error {
			switch method {
			case "acquire.submit_v2":
				*result.(*api.SubmitV2Result) = api.SubmitV2Result{JobID: detail.Job.ID}
			case "jobs.get_v2":
				*result.(*api.JobDetailV2) = detail
			default:
				return fmt.Errorf("unexpected method %q", method)
			}
			return nil
		})
	root.SetArgs([]string{"acquire", "--doi", "10.1177/0018720814547570", "--wait"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("acquire --wait: %v (%s)", err, errOut.String())
	}
	got := out.String()
	for _, want := range []string{"[manual_download]", "`papio actions open --action 228`"} {
		if !strings.Contains(got, want) {
			t.Fatalf("output = %q, want %q", got, want)
		}
	}
}

// The v2 submit shape is the contract: --force maps to Force, and the daemon's
// Existing marker is what the operator sees. One row per observable shape.
func TestAcquireSubmitV2RequestShape(t *testing.T) {
	for _, tc := range []struct {
		name      string
		extraArgs []string
		wantForce bool
		reply     api.SubmitV2Result
		wantOut   string
		exactOut  bool
	}{
		{
			name:    "an existing in-flight job is reported, not requeued",
			reply:   api.SubmitV2Result{JobID: "job_existing", Existing: true},
			wantOut: "Matched existing in-flight job job_existing",
		},
		{
			name:      "--force requests a fresh job",
			extraArgs: []string{"--force"},
			wantForce: true,
			reply:     api.SubmitV2Result{JobID: "job_fresh"},
			wantOut:   "Queued job_fresh\n",
			exactOut:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, params, result any) error {
				if method != "acquire.submit_v2" {
					return fmt.Errorf("unexpected method %q", method)
				}
				got, ok := params.(acquireSubmitV2Params)
				if !ok || got.Force != tc.wantForce {
					t.Fatalf("submit params = %#v, want a v2 request with Force = %t", params, tc.wantForce)
				}
				*result.(*api.SubmitV2Result) = tc.reply
				return nil
			})
			root.SetArgs(append([]string{"acquire", "--doi", "10.1000/shape"}, tc.extraArgs...))
			if err := root.ExecuteContext(context.Background()); err != nil {
				t.Fatalf("acquire: %v (%s)", err, errOut.String())
			}
			got := out.String()
			if tc.exactOut && got != tc.wantOut || !tc.exactOut && !strings.Contains(got, tc.wantOut) {
				t.Fatalf("output = %q, want %q", got, tc.wantOut)
			}
		})
	}
}

func TestAcquireSubmitFallsBackToLegacyDaemon(t *testing.T) {
	var out, errOut bytes.Buffer
	const requestedID = "request_force_legacy_01"
	var fallbackID string
	root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, params, result any) error {
		switch method {
		case "acquire.submit_v2":
			return &ipc.RemoteError{Code: "unknown_method", Message: "unknown method"}
		case "acquire.submit":
			request, ok := params.(protocol.WorkRequest)
			if !ok {
				t.Fatalf("legacy params = %#v, want work request", params)
			}
			fallbackID = request.RequestID
			*result.(*api.SubmitResult) = api.SubmitResult{JobID: "job_legacy"}
			return nil
		default:
			return fmt.Errorf("unexpected method %q", method)
		}
	})
	root.SetArgs([]string{"acquire", "--doi", "10.1000/legacy", "--force", "--request-id", requestedID})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("acquire fallback: %v (%s)", err, errOut.String())
	}
	if fallbackID == "" || fallbackID == requestedID {
		t.Fatalf("legacy forced request ID = %q, want fresh id distinct from %q", fallbackID, requestedID)
	}
}

const identifierListFixture = "# reading list\n10.1000/Alpha\n\nhttps://doi.org/10.1000/Beta\narXiv:2601.12345v2\n  PMID: 12345678  \nhttps://pubmed.ncbi.nlm.nih.gov/87654321/\n"

func TestParseBatchInputIdentifierList(t *testing.T) {
	input, err := parseBatchInput("dois.txt", strings.NewReader(identifierListFixture))
	requests := input.Requests
	if err != nil {
		t.Fatalf("parseBatchInput: %v", err)
	}
	if len(requests) != 5 {
		t.Fatalf("requests = %d, want 5", len(requests))
	}
	want := []protocol.Identifiers{{DOI: "10.1000/alpha"}, {DOI: "10.1000/beta"}, {ArXiv: "2601.12345v2"}, {PMID: "12345678"}, {PMID: "87654321"}}
	for i, request := range requests {
		if request.Identifiers == nil || *request.Identifiers != want[i] {
			t.Fatalf("request %d identifiers = %#v, want %#v", i, request.Identifiers, want[i])
		}
	}
}

func TestParseBatchInputIdentifierListAllInvalid(t *testing.T) {
	_, err := parseBatchInput("list.txt", strings.NewReader("# list\n1234567890\n\nnot an identifier\n"))
	for _, want := range []string{"line 2", "PMID:", "ISBN:", "line 4"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v, want %q", err, want)
		}
	}
}

func TestParseBatchInputIdentifierListRefusesMoreThanFifty(t *testing.T) {
	var b strings.Builder
	b.WriteString("1234567890\n")
	for i := range 50 {
		fmt.Fprintf(&b, "10.1000/item%d\n", i)
	}
	if _, err := parseBatchInput("list.txt", strings.NewReader(b.String())); err == nil || !strings.Contains(err.Error(), "maximum of 50") {
		t.Fatalf("error = %v, want batch size rejection", err)
	}
}

func TestParseBatchInputJSONLStillJSONLWhenFirstByteIsBrace(t *testing.T) {
	input, err := parseBatchInput("works.txt", strings.NewReader(batchJSONLFixture))
	requests := input.Requests
	if err != nil || len(requests) != 2 {
		t.Fatalf("requests = %d, err = %v; want the 2 JSONL works", len(requests), err)
	}
	if _, err := parseBatchInput("works.txt", strings.NewReader("{\"doi\":\"10.1000/ok\"}\n10.1000/bare\n")); err == nil || !strings.Contains(err.Error(), "batch line 2") {
		t.Fatalf("error = %v, want JSONL line error", err)
	}
}

// Editors on Windows prefix UTF-8 files with a byte-order mark. Every other
// batch format reads past it, so JSONL must too.
func TestParseBatchInputAcceptsJSONLByteOrderMark(t *testing.T) {
	input, err := parseBatchInput("works.jsonl", strings.NewReader("\ufeff"+`{"doi":"10.1000/first"}`+"\n"+`{"doi":"10.1000/second"}`+"\n"))
	requests := input.Requests
	if err != nil {
		t.Fatal(err)
	}
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(requests))
	}
}
