// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"papio/internal/app"
	"papio/internal/job"
	"papio/internal/pdf"
	"papio/internal/protocol"
	"papio/internal/work"
)

// settleUnavailable parks a job and then settles it unavailable.
func settleUnavailable(t *testing.T, jobs *job.Store, reqID string, w work.Work) string {
	t.Helper()
	id := park(t, jobs, reqID, w)
	if err := jobs.Transition(context.Background(), id, job.StateAwaitingHuman, job.StateUnavailable,
		map[string]any{"reason": string(job.TerminalReasonNoEntitlement)}, job.WithTerminalReason(job.TerminalReasonNoEntitlement)); err != nil {
		t.Fatal(err)
	}
	return id
}

func pickedPDF(t *testing.T, b *Bridge, jobID, name string) string {
	t.Helper()
	dir, err := app.SuppliedPDFDownloadDir(b.cfg.EffectiveAdoptionRoot(), jobID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("%PDF-1.7\npicked\n%%EOF\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func listUnavailable(t *testing.T, b *Bridge) *protocol.UnavailableListResponsePayload {
	t.Helper()
	msgs, _ := runSync(t, b, inFrame(t, protocol.MsgUnavailableListRequest, "", protocol.UnavailableListRequestPayload{RequestID: "request-list-1"}))
	reply := firstOfType(msgs, protocol.MsgUnavailableListResponse)
	if reply == nil {
		t.Fatalf("no unavailable_list_response in %v", msgs)
	}
	return reply.Payload.(*protocol.UnavailableListResponsePayload)
}

// The list holds the papers a person can still act on: a work another job took
// over is not one of them, and only the newest outcome of a work is shown.
func TestUnavailableListShowsOnlyWhatIsStillUnrecovered(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	runSync(t, b, helloAs("1.2.3"))

	settleUnavailable(t, jobs, "wr_list_old", work.Work{DOI: "10.1002/twice", Title: "Tried twice"})
	newer := settleUnavailable(t, jobs, "wr_list_new", work.Work{DOI: "10.1002/twice", Title: "Tried twice"})
	settleUnavailable(t, jobs, "wr_list_taken", work.Work{DOI: "10.1002/active", Title: "Active again"})
	park(t, jobs, "wr_list_active", work.Work{DOI: "10.1002/active", Title: "Active again"})
	titleOnly := settleUnavailable(t, jobs, "wr_list_title", work.Work{Title: "No identifier\x1b[31m at all"})

	got := listUnavailable(t, b)
	if got.Total != 2 || len(got.Items) != 2 || got.Items[0].JobID != titleOnly || got.Items[1].JobID != newer {
		t.Fatalf("list = %+v; want %s then %s", got, titleOnly, newer)
	}
	item := got.Items[1]
	if item.Title != "Tried twice" || item.Identifier != "doi:10.1002/twice" || item.Guidance == "" ||
		len(item.NextSteps) == 0 || item.NextSteps[0].Kind != "supply_pdf" {
		t.Fatalf("item = %+v; want title, identifier, guidance and supply_pdf first", item)
	}
	if got.Items[0].Identifier != "" || got.Items[0].Title == "No identifier\x1b[31m at all" {
		t.Fatalf("title-only item = %+v; want no identifier and no control bytes", got.Items[0])
	}
}

func TestUnavailableListIsBounded(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	runSync(t, b, helloAs("1.2.3"))
	for i := range protocol.MaxUnavailableItems + 2 {
		suffix := string(rune('a' + i))
		settleUnavailable(t, jobs, "wr_bound_"+suffix, work.Work{DOI: "10.1002/bound." + suffix})
	}
	got := listUnavailable(t, b)
	older, _ := runSync(t, b, inFrame(t, protocol.MsgUnavailableListRequest, "",
		protocol.UnavailableListRequestPayload{RequestID: "request-list-2", Offset: protocol.MaxUnavailableItems}))
	if page := firstOfType(older, protocol.MsgUnavailableListResponse).Payload.(*protocol.UnavailableListResponsePayload); len(page.Items) != 2 || page.Total != got.Total {
		t.Fatalf("second page = %d items of %d, want the 2 oldest", len(page.Items), page.Total)
	}
	if len(got.Items) != protocol.MaxUnavailableItems || got.Total != protocol.MaxUnavailableItems+2 {
		t.Fatalf("items %d total %d", len(got.Items), got.Total)
	}
}

func TestPdfSupplyTakesThePickedFileThroughValidation(t *testing.T) {
	const name = "supplied-01.pdf"
	for _, tc := range []struct {
		name        string
		identity    string
		settle      bool
		save        bool
		wantOutcome string
		wantState   string
	}{
		{"matching", pdf.IdentityPass, true, true, protocol.PdfSupplyAccepted, job.StateReady},
		{"wrong work", pdf.IdentityReject, true, true, protocol.PdfSupplyRejected, job.StateUnavailable},
		{"no saved file", pdf.IdentityPass, true, false, protocol.PdfSupplyError, job.StateUnavailable},
		{"already cancelled", pdf.IdentityPass, false, true, protocol.PdfSupplyRefused, job.StateCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, jobs, _, _ := newBridge(t)
			runSync(t, b, helloAs("1.2.3"))
			b.svc.Validate = func(context.Context, string, string, work.Work) (pdf.ValidationReport, error) {
				return pdf.ValidationReport{
					Payload: pdf.PayloadReport{OK: true}, Structural: pdf.StructuralReport{Valid: true, Pages: 3},
					Text: pdf.TextReport{Chars: 4000}, Identity: pdf.IdentityDecision{Result: tc.identity},
				}, nil
			}
			var id string
			if tc.settle {
				id = settleUnavailable(t, jobs, "wr_picked", handoffWork())
			} else {
				id = park(t, jobs, "wr_picked", handoffWork())
				if err := jobs.Cancel(context.Background(), id, job.TerminalReasonBrowserCancelled); err != nil {
					t.Fatal(err)
				}
			}
			var path string
			if tc.save {
				path = pickedPDF(t, b, id, name)
			}
			msgs, _ := runSync(t, b, inFrame(t, protocol.MsgPdfSupplyRequest, "", protocol.PdfSupplyRequestPayload{
				RequestID: "request-supply-1", JobID: id, Filename: name,
			}))
			reply := firstOfType(msgs, protocol.MsgPdfSupplyResult)
			if reply == nil {
				t.Fatalf("no pdf_supply_result in %v", msgs)
			}
			got := reply.Payload.(*protocol.PdfSupplyResultPayload)
			if got.Outcome != tc.wantOutcome || got.State != tc.wantState || got.JobID != id {
				t.Fatalf("result = %+v; want %s, job %s", got, tc.wantOutcome, tc.wantState)
			}
			if tc.save && tc.settle {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatalf("picked copy after supply: %v; want it removed", err)
				}
			}
		})
	}
}

// The reserved directory sits in the adoption root, where the sweeps walk.
func TestSweepsLeaveThePickerDirectoryAlone(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	id := settleUnavailable(t, jobs, "wr_sweep_picked", handoffWork())
	path := pickedPDF(t, b, id, "supplied-01.pdf")
	if err := b.SweepTerminalAdoptions(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := b.SweepAdoptions(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("picked copy after the sweeps: %v; want it kept", err)
	}
	if row, err := jobs.Get(context.Background(), id); err != nil || row.State != job.StateUnavailable {
		t.Fatalf("job after the sweeps = %+v, %v", row, err)
	}
}

// A title that is only control characters cleans to nothing; an empty title
// would fail the frame and end the session.
func TestUnavailableListNamesAPaperWhoseTitleCleansToNothing(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	runSync(t, b, helloAs("1.2.3"))
	identified := settleUnavailable(t, jobs, "wr_blank_doi", work.Work{DOI: "10.1002/blank", Title: "\x1b[31m\x07"})
	anonymous := settleUnavailable(t, jobs, "wr_blank_none", work.Work{Title: "\x1b[31m"})

	got := listUnavailable(t, b)
	titles := map[string]string{}
	for _, item := range got.Items {
		titles[item.JobID] = item.Title
	}
	if titles[identified] != "doi:10.1002/blank" || titles[anonymous] != anonymous {
		t.Fatalf("titles = %v", titles)
	}
}
