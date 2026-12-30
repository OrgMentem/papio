// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"context"
	"fmt"
	"time"

	"papio/internal/api"
	"papio/internal/job"
)

// Keep the journal and request id tied to the submitted job. Only a proven
// successor can become the target of observation and cleanup.
func (r *Result) measuredJobID() string {
	if r.CorrectedJobID != "" {
		return r.CorrectedJobID
	}
	return r.JobID
}

func observeJob(ctx context.Context, opts Options, row *Result) (*api.JobDetailV3, error) {
	detail, err := jobDetail(ctx, opts, row.measuredJobID())
	if err != nil || row.CorrectedJobID != "" || !row.CreatedByRun || detail.Job.State != job.StateUnavailable ||
		detail.Job.TerminalReason != string(job.TerminalReasonInsufficientIdentityEvidence) {
		return detail, err
	}
	for _, event := range detail.Events {
		if event["kind"] != "job.metadata_corrected" {
			continue
		}
		link, _ := event["detail"].(map[string]any)
		id, _ := link["new_job_id"].(string)
		doi, _ := link["corrected_doi"].(string)
		if id == "" || id == row.JobID || detail.Job.ID != row.JobID || link["existing"] != false ||
			link["source"] != "crossref_metadata" || link["evidence"] != "unique_title_authors_doi_echo" ||
			doi == "" || doi == detail.Job.Work.DOI || link["original_doi"] != detail.Job.Work.DOI {
			row.CorrectionNote = "no corroborated new job; original result retained"
			return detail, nil
		}
		child, err := jobDetail(ctx, opts, id)
		if err != nil {
			row.CorrectionNote = fmt.Sprintf("cannot confirm correction job %s: %v", id, err)
			return nil, err
		}
		for _, creation := range child.Events {
			data, _ := creation["detail"].(map[string]any)
			if creation["kind"] == "job.created" && data["correction_of"] == row.JobID &&
				child.Job.ID == id && child.Job.Work.DOI == doi && child.Job.Policy.AutoImport == row.AutoImport &&
				child.Job.Policy.Resolver == detail.Job.Policy.Resolver {
				row.CorrectedJobID = id
				row.CorrectedDOI = doi
				row.CorrectionNote = ""
				row.originalSpend = detail.Job.SpentUSD
				for _, event := range detail.Events {
					row.originalModel.observe(event)
				}
				row.originalActions = allActionKinds(detail.Actions)
				row.originalMeasurement = measureJob(detail)
				row.parkedSince = time.Time{}
				return child, nil
			}
		}
		row.CorrectionNote = fmt.Sprintf("job %s lacks a matching creation record or policy; not followed", id)
		return detail, nil
	}
	return detail, nil
}
