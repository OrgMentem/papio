// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"slices"
	"strings"
	"time"

	"papio/internal/app"
	"papio/internal/errcat"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/store"
)

// unavailableRecoveryFeature gates the history page's "Couldn't get" list and
// its file picker.
const unavailableRecoveryFeature = protocol.UnavailableRecoveryFeature

// triageRetryFeature gates the inbox's Retry button.
const triageRetryFeature = protocol.TriageRetryFeature

// unavailableList answers with one page of the papers papio could not get,
// newest first, each with the explanation and next steps the CLI shows.
func (b *Bridge) unavailableList(ctx context.Context, request *protocol.UnavailableListRequestPayload) ([]json.RawMessage, error) {
	const code, message, surface = "unavailable_list_unavailable", "the list of papers papio could not get is temporarily unavailable", "unavailable list"
	if b.jobs == nil || b.jobs.S == nil {
		return b.unavailable(request.RequestID, code, message, surface, nil)
	}
	rows, total, err := b.jobs.ListUnrecovered(ctx, int(request.Offset), protocol.MaxUnavailableItems)
	if err != nil {
		return b.unavailable(request.RequestID, code, message, surface, err)
	}
	items := make([]protocol.UnavailableItem, 0, len(rows))
	for i := range rows {
		events, err := b.jobs.Events(ctx, rows[i].ID)
		if err != nil {
			return b.unavailable(request.RequestID, code, message, surface, err)
		}
		items = append(items, b.unavailableItem(&rows[i], events))
	}
	frame, err := b.frame(protocol.MsgUnavailableListResponse, "", protocol.UnavailableListResponsePayload{
		RequestID: request.RequestID, GeneratedAt: b.now().UTC().Format(time.RFC3339),
		Total: int64(total), Items: items,
	})
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

func (b *Bridge) unavailableItem(row *job.Row, events []map[string]any) protocol.UnavailableItem {
	why := errcat.Explain(row.State, row.TerminalReason, row.Policy.Resolver, row.Policy.AccessMode, b.cfg)
	// Clean before choosing a fallback: a title of control characters is no
	// title, and an empty one would fail the frame and drop the session.
	identifier := row.Work.Describe()
	if strings.HasPrefix(identifier, "title:") || identifier == "<empty work>" {
		identifier = ""
	}
	title := boundedText(row.Work.Title, 500)
	if strings.TrimSpace(title) == "" {
		title = boundedText(identifier, 500)
	}
	if strings.TrimSpace(title) == "" {
		title = row.ID
	}
	settled := b.now()
	if at, err := time.Parse(time.RFC3339Nano, row.UpdatedAt); err == nil {
		settled = at
	}
	steps := []protocol.UnavailableNextStep{}
	for _, step := range errcat.NextSteps(row, events, b.cfg) {
		steps = append(steps, protocol.UnavailableNextStep{
			Kind: step.Kind, Text: boundedText(step.Text, 1000), Command: boundedText(step.Command, 300), At: step.At,
		})
	}
	return protocol.UnavailableItem{
		JobID: row.ID, Title: title, Identifier: boundedText(identifier, 300),
		SettledAt: settled.UTC().Format(time.RFC3339), Category: boundedText(why.Category, 100),
		Guidance: boundedText(why.Guidance, 1000), NextSteps: steps,
	}
}

// boundedText strips control sequences from text that can hold third-party
// metadata and cuts it to the wire bound.
func boundedText(value string, max int) string {
	runes := []rune(store.StripTerminalControls(value))
	if len(runes) > max {
		runes = runes[:max]
	}
	return string(runes)
}

// pdfSupply gives a job the PDF the history page's picker saved. Every
// outcome a person can cause is a structured result, never an error that
// would drop the browser session. The caller holds b.mu; validation runs
// outside Sync, in order with the job's other files.
func (b *Bridge) pdfSupply(ctx context.Context, sessionID string, request *protocol.PdfSupplyRequestPayload) ([]json.RawMessage, error) {
	payload := func(ctx context.Context, outcome, detail string) any {
		result := protocol.PdfSupplyResultPayload{
			RequestID: request.RequestID, JobID: request.JobID, Outcome: outcome, Detail: boundedText(detail, 1000),
		}
		if b.jobs != nil {
			if row, err := b.jobs.Get(ctx, request.JobID); err == nil && row != nil {
				result.State = row.State
			}
		}
		return result
	}
	return b.answerFileRequest(ctx, sessionID,
		&fileReply{msgType: protocol.MsgPdfSupplyResult, requestID: request.RequestID}, request.JobID,
		protocol.PdfSupplyResultPayload{RequestID: request.RequestID, JobID: request.JobID, Outcome: protocol.PdfSupplyError, Detail: fileRequestsBusy},
		func(ctx context.Context) any {
			outcome, detail := b.supplyPickedPDF(ctx, request.JobID, request.Filename)
			return payload(ctx, outcome, detail)
		})
}

// supplyPickedPDF runs without b.mu.
func (b *Bridge) supplyPickedPDF(ctx context.Context, jobID, filename string) (outcome, detail string) {
	if b.svc == nil {
		return protocol.PdfSupplyError, "papio is not ready to take a file; try again"
	}
	dir, err := app.SuppliedPDFDownloadDir(b.cfg.EffectiveAdoptionRoot(), jobID)
	if err != nil {
		return protocol.PdfSupplyRefused, "the job id is not valid"
	}
	// The bounded listing keeps a folder macOS has not let papio read from
	// hanging this request. See readAdoptionDir.
	entries, err := b.readAdoptionDir(dir)
	switch {
	case errors.Is(err, os.ErrNotExist),
		err == nil && !slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == filename }):
		return protocol.PdfSupplyError, "papio did not find the saved copy in its download folder. Run `papio doctor` to check that folder, or use `papio jobs supply-pdf`."
	case err != nil:
		log.Printf("papio: listing the picked PDF for job %s: %v", jobID, err)
		return protocol.PdfSupplyError, "papio could not read its download folder. Run `papio doctor` to check that folder, or use `papio jobs supply-pdf`."
	}
	supplied, err := b.svc.SupplyPDFFromBrowser(ctx, jobID, filename)
	var finished *app.SuppliedPDFJobFinishedError
	switch {
	case err == nil:
	case errors.As(err, &finished):
		return protocol.PdfSupplyRefused, "this paper is already " + finished.State
	case errors.Is(err, app.ErrSuppliedPDFState), errors.Is(err, app.ErrSuppliedPDFSize), errors.Is(err, app.ErrSuppliedPDFName):
		return protocol.PdfSupplyRefused, err.Error()
	default:
		log.Printf("papio: supplying the picked PDF for job %s: %v", jobID, err)
		return protocol.PdfSupplyError, "papio could not check the file; try again, or use `papio jobs supply-pdf` to see the reason"
	}
	switch supplied.Outcome {
	case app.AdoptionAccepted:
		return protocol.PdfSupplyAccepted, ""
	case app.AdoptionNeedsReview:
		return protocol.PdfSupplyNeedsReview, ""
	case app.AdoptionRejected:
		return protocol.PdfSupplyRejected, ""
	}
	return protocol.PdfSupplyError, "papio did not report an outcome; run `papio jobs get " + jobID + "`"
}
