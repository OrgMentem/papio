// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"papio/internal/api"
	"papio/internal/batch"
	"papio/internal/protocol"
	"papio/internal/store"
)

func newBatchCommand(opt *options) *cobra.Command {
	command := &cobra.Command{Use: "batch", Short: "Inspect persisted acquisition batches"}
	var markdown bool
	var format string
	report := &cobra.Command{
		Use:         "report <batch-id|latest>",
		Short:       "Join a batch manifest with live acquisition outcomes",
		Annotations: map[string]string{"mcp:read-only": "true"},
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if markdown && opt.jsonOutput {
				return usagef("--markdown cannot be combined with --json")
			}
			if markdown && format != "" {
				return usagef("--markdown cannot be combined with --format")
			}
			asCSV, err := wantsCSVReport(opt, format)
			if err != nil {
				return err
			}
			result, provenance, err := batchReport(cmd.Context(), opt, args[0])
			if err != nil {
				return err
			}
			if asCSV {
				if !provenance {
					return errProvenanceNeedsCurrentDaemon
				}
				return writeReportCSV(opt.out, batchCSVRows(&result))
			}
			if opt.jsonOutput {
				return opt.printJSON(result)
			}
			if markdown {
				_, err := fmt.Fprint(opt.out, batch.Markdown(&result))
				return err
			}
			return printBatchReport(opt, &result)
		},
	}
	report.Flags().BoolVar(&markdown, "markdown", false, "emit an agent-ready Markdown digest")
	report.Flags().StringVar(&format, "format", "", "report format: text (default) or csv, one row per original record")
	command.AddCommand(report)
	return command
}

// batchReport prefers acquire.report_v2, which says where each PDF came from,
// and falls back to acquire.report against an older daemon. provenance reports
// whether the daemon answered that question.
func batchReport(ctx context.Context, opt *options, id string) (report batch.Report, provenance bool, err error) {
	params := api.AcquireReportParams{BatchID: id}
	err = opt.call(ctx, "acquire.report_v2", params, &report)
	if err == nil {
		return report, true, nil
	}
	if !isUnknownMethod(err) {
		return batch.Report{}, false, err
	}
	report = batch.Report{}
	err = opt.call(ctx, "acquire.report", params, &report)
	return report, false, err
}

func printBatchReport(opt *options, report *batch.Report) error {
	if _, err := fmt.Fprintf(opt.out, "Batch %s (%d works)\n", report.BatchID, report.Summary.Total); err != nil {
		return err
	}
	if report.Label != "" {
		if _, err := fmt.Fprintf(opt.out, "Label: %s\n", report.Label); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintln(opt.out, "OUTCOME\tJOB\tWORK\tDETAIL"); err != nil {
		return err
	}
	for _, item := range report.Works {
		detail := item.Reason
		if item.FailureClass != "" {
			detail = item.FailureClass
		}
		if item.ErrorClass != "" {
			detail = item.ErrorClass
			if item.ErrorHint != "" {
				detail += ": " + item.ErrorHint
			}
		}
		if item.ParentKey != "" || item.AttachmentKey != "" {
			keys := strings.Trim(strings.Join([]string{item.ParentKey, item.AttachmentKey}, "/"), "/")
			if detail != "" {
				detail += " "
			}
			detail += keys
		}
		if item.Collection != "" {
			if detail != "" {
				detail += " "
			}
			detail += "collection=" + item.Collection
		}
		if item.FilingStatus == "file_failed" {
			if detail != "" {
				detail += " "
			}
			detail += "collection_filing_failed"
			if item.FilingError != "" {
				detail += "=" + item.FilingError
			}
		}
		if item.Source != "" {
			if detail != "" {
				detail += " "
			}
			detail += fmt.Sprintf("source=%s access=%s provider=%s", item.Source, item.AccessBasis, item.Provider)
		}
		if _, err := fmt.Fprintf(opt.out, "%s\t%s\t%s\t%s\n", item.Outcome, item.JobID, reportWorkDescription(item.Work), detail); err != nil {
			return err
		}
	}
	for _, line := range report.Summary.Lines() {
		if _, err := fmt.Fprintln(opt.out, line); err != nil {
			return err
		}
	}
	return nil
}

// reportWorkDescription is only called from printBatchReport's text-mode
// row (the --json branch marshals *batch.Report directly and never calls
// this), so stripping here is safe and keeps a future caller safe by
// construction. request.Title and the identifiers can carry a
// discovery-sourced title/DOI the batch manifest copied verbatim from a
// search result; request.RequestID is generated internally
// (batch.RequestID/batchRequestID) and never needs stripping.
func reportWorkDescription(request protocol.WorkRequest) string {
	if request.Title != "" {
		return store.StripTerminalControls(request.Title)
	}
	if request.Identifiers == nil {
		return request.RequestID
	}
	for _, value := range []string{
		request.Identifiers.DOI,
		request.Identifiers.ArXiv,
		request.Identifiers.PMID,
		request.Identifiers.PMCID,
		request.Identifiers.ISBN,
		request.Identifiers.OpenAlex,
	} {
		if value != "" {
			return store.StripTerminalControls(value)
		}
	}
	return request.RequestID
}
