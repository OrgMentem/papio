// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"strings"
	"testing"

	"papio/internal/protocol"
)

func sendWorkAcquire(t *testing.T, b *Bridge, payload protocol.WorkAcquirePayload) *protocol.WorkAcquireAckPayload {
	t.Helper()
	payload.RequestID = "work-req-0001"
	msgs, _ := runSync(t, b, inFrame(t, protocol.MsgWorkAcquire, "", payload))
	ack := firstOfType(msgs, protocol.MsgWorkAcquireAck)
	if ack == nil {
		t.Fatalf("no work_acquire_ack in %v", msgs)
	}
	got := ack.Payload.(*protocol.WorkAcquireAckPayload)
	if got.RequestID != payload.RequestID {
		t.Fatalf("ack request_id = %q, want %q", got.RequestID, payload.RequestID)
	}
	return got
}

func TestWorkAcquireSubmitsEveryIdentifierKind(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	runSync(t, b, hello())
	for _, tc := range []struct {
		name    string
		payload protocol.WorkAcquirePayload
		want    string
	}{
		{"typed doi", protocol.WorkAcquirePayload{Input: "https://doi.org/10.1000/Typed.1"}, "doi:10.1000/typed.1"},
		{"typed arxiv", protocol.WorkAcquirePayload{Input: "arXiv:2301.08745"}, "arxiv:2301.08745"},
		{"typed pmid", protocol.WorkAcquirePayload{Input: "15676839"}, "pmid:15676839"},
		{"typed pmcid", protocol.WorkAcquirePayload{Input: "PMC8053968"}, "pmcid:PMC8053968"},
		{"typed isbn", protocol.WorkAcquirePayload{Input: "isbn:978-1-4613-3087-5"}, "isbn:9781461330875"},
		{"typed openalex", protocol.WorkAcquirePayload{Input: "W2036177018"}, "openalex:W2036177018"},
		{"named ten digit pmid", protocol.WorkAcquirePayload{Identifiers: &protocol.Identifiers{PMID: "1234567890"}}, "pmid:1234567890"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ack := sendWorkAcquire(t, b, tc.payload)
			if ack.Error != "" || ack.Outcome != "submitted" || ack.Duplicate || ack.Work != tc.want {
				t.Fatalf("ack = %+v, want submitted %s", ack, tc.want)
			}
			row, err := jobs.Get(context.Background(), ack.JobID)
			if err != nil {
				t.Fatal(err)
			}
			if got := row.Work.Describe(); got != tc.want {
				t.Fatalf("job work = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestWorkAcquireReportsAnExistingJob(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	runSync(t, b, hello())

	live := bulkJob(t, jobs, "wr_work_acquire_live", "10.1000/live")
	if ack := sendWorkAcquire(t, b, protocol.WorkAcquirePayload{Input: "doi:10.1000/LIVE"}); ack.JobID != live || ack.Outcome != "already_queued" || !ack.Duplicate {
		t.Fatalf("live ack = %+v, want job %s", ack, live)
	}
	ready := bulkReadyJob(t, jobs, "wr_work_acquire_ready", "10.1000/ready")
	if ack := sendWorkAcquire(t, b, protocol.WorkAcquirePayload{Input: "10.1000/ready"}); ack.JobID != ready || ack.Outcome != "already_validated" || !ack.Duplicate {
		t.Fatalf("ready ack = %+v, want job %s", ack, ready)
	}

	tuple := protocol.WorkAcquirePayload{Title: "An Example Paper", Authors: []string{"A. Researcher"}, Year: 2026}
	first, second := sendWorkAcquire(t, b, tuple), sendWorkAcquire(t, b, tuple)
	if first.Outcome != "submitted" || first.Work != "" || second.JobID != first.JobID || second.Outcome != "already_queued" {
		t.Fatalf("repeated title tuple = %+v then %+v", first, second)
	}
}

func TestWorkAcquireAppliesTheRequestSettings(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	runSync(t, b, hello())
	for _, tc := range []struct{ input, collection, label, want string }{
		{"10.1000/collection", "Reading", "seminar", "Reading"},
		{"10.1000/label", "", "seminar", "seminar"},
	} {
		on := true
		ack := sendWorkAcquire(t, b, protocol.WorkAcquirePayload{
			Input: tc.input, Collection: tc.collection, Label: tc.label, AutoImport: &on,
		})
		row, err := jobs.Get(context.Background(), ack.JobID)
		if err != nil {
			t.Fatal(err)
		}
		if row.Policy.Collection != tc.want || !row.Policy.AutoImport {
			t.Fatalf("policy = %+v, want collection %q with auto-import", row.Policy, tc.want)
		}
	}
}

// A mistyped identifier is a routine refusal: it creates nothing and leaves the
// browser session usable.
func TestWorkAcquireRefusalsKeepTheSession(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	runSync(t, b, hello())
	for _, tc := range []struct{ input, want string }{
		{"1234567890", "cannot tell which kind"}, // ISBN-10 or PMID
		{"A paper title", "cannot tell which kind"},
		{"doi:nonsense", "DOI"},
		{"isbn:12", "ISBN"},
	} {
		ack := sendWorkAcquire(t, b, protocol.WorkAcquirePayload{Input: tc.input})
		if ack.JobID != "" || !strings.Contains(ack.Error, tc.want) {
			t.Errorf("%q ack = %+v, want an error naming %q", tc.input, ack, tc.want)
		}
	}
	var count int
	if err := jobs.S.DB().QueryRowContext(context.Background(), "SELECT COUNT(*) FROM jobs").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("refused input created %d jobs", count)
	}
	if ack := sendWorkAcquire(t, b, protocol.WorkAcquirePayload{Input: "15676839"}); ack.Outcome != "submitted" {
		t.Fatalf("session after refusals = %+v", ack)
	}
}

// An identifier the receipt cannot name must be refused before a job exists:
// the oversized ack would end the browser session.
func TestWorkAcquireRefusesAnIdentifierTheAckCannotName(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	runSync(t, b, hello())
	// An arXiv version is the one part no normalizer bounds.
	ack := sendWorkAcquire(t, b, protocol.WorkAcquirePayload{Input: "2401.00001v" + strings.Repeat("7", 600)})
	if ack.JobID != "" || !strings.Contains(ack.Error, "longer than") {
		t.Fatalf("ack = %+v, want a length refusal", ack)
	}
	var count int
	if err := jobs.S.DB().QueryRowContext(context.Background(), "SELECT COUNT(*) FROM jobs").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("refused input created %d jobs", count)
	}
	// The extension reads a title off the page; a useless one is not a refusal.
	ack = sendWorkAcquire(t, b, protocol.WorkAcquirePayload{
		Identifiers: &protocol.Identifiers{ArXiv: "2401.00001"}, Title: "ab",
	})
	if ack.Outcome != "submitted" {
		t.Fatalf("short title ack = %+v", ack)
	}
}
