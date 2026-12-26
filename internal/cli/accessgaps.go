// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"papio/internal/accessgap"
	"papio/internal/api"
	"papio/internal/cite"
	"papio/internal/store"
)

const refusedOnlyUsage = "only papers your library's route was asked for and did not provide"

func newAccessGapsCommand(opt *options) *cobra.Command {
	var limit int
	var refusedOnly bool
	command := &cobra.Command{
		Use:   "access-gaps",
		Short: "Show which journals and years your access did not cover",
		Long: `Group the papers papio could not get for lack of access by journal, ISSN and decade.

library_refused counts papers your library's route was asked for and did not provide.
library_not_asked counts papers with no open copy for which no library route was tried
(conservative mode, or no resolver configured); it says nothing about your library.
Temporary failures, identity problems and jobs still waiting for you are not counted.
The report is computed from the local store and is never sent anywhere. Use
"papio export gaps" to write a file for your library.`,
		Annotations: map[string]string{"mcp:read-only": "true"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var page api.AccessGapsPage
			if err := opt.call(cmd.Context(), "access_gaps.list_v1", map[string]any{
				"limit": accessgap.EffectiveJournalLimit(limit), "refused_only": refusedOnly,
			}, &page); err != nil {
				if isUnknownMethod(err) {
					return daemonUpgradeRequired("access_gaps.list_v1")
				}
				return err
			}
			if opt.jsonOutput {
				return printPage(opt, "journals", page.Journals, page.Truncated)
			}
			if len(page.Journals) == 0 {
				_, err := fmt.Fprintln(opt.out, "No access gaps recorded.")
				return err
			}
			if _, err := fmt.Fprintln(opt.out, "journal | issn | resolver | library refused | library not asked | document delivery | years | reasons | example job id"); err != nil {
				return err
			}
			for _, j := range page.Journals {
				if _, err := fmt.Fprintf(opt.out, "%s | %s | %s | %d | %d | %d | %s | %s | %s\n",
					accessGapLabel(j), dash(j.ISSN), j.Resolver, j.LibraryRefused, j.LibraryNotAsked,
					j.DocumentDelivery, accessGapYears(j.Years), accessGapReasons(j.Reasons), j.ExampleJobID); err != nil {
					return err
				}
			}
			return truncationNoticeUpTo(opt, page.Truncated, len(page.Journals), "journals", accessgap.JournalLimitMax)
		},
	}
	command.Flags().IntVar(&limit, "limit", accessgap.JournalLimitDefault, "maximum journals (1-200)")
	command.Flags().BoolVar(&refusedOnly, "refused-only", false, refusedOnlyUsage)
	return command
}

func accessGapLabel(j accessgap.Journal) string {
	switch {
	case j.Journal != "":
		return store.StripTerminalControls(j.Journal)
	case j.ISSN != "":
		return "(untitled journal)"
	case j.DOIPrefix != "":
		return "(journal unknown, DOI prefix " + store.StripTerminalControls(j.DOIPrefix) + ")"
	default:
		return "(journal unknown)"
	}
}

func dash(value string) string {
	if value == "" {
		return "-"
	}
	return value
}

func accessGapYears(years []accessgap.YearBucket) string {
	parts := make([]string, 0, len(years))
	for _, y := range years {
		label := "unknown"
		if y.From > 0 {
			label = fmt.Sprintf("%d-%d", y.From, y.To)
		}
		parts = append(parts, fmt.Sprintf("%s: %d", label, y.Papers))
	}
	return strings.Join(parts, ", ")
}

func accessGapReasons(reasons []accessgap.ReasonCount) string {
	parts := make([]string, 0, len(reasons))
	for _, r := range reasons {
		parts = append(parts, fmt.Sprintf("%s: %d", r.Reason, r.Papers))
	}
	return strings.Join(parts, ", ")
}

// newExportGapsCommand is `papio export gaps`. CSV is its own default and
// summarizes journals; the citation formats list the papers themselves.
func newExportGapsCommand(opt *options, format, output *string,
	emit func(*cobra.Command, []cite.Record, ...string) error, write func(format string, payload []byte, records, collapsed int, files *exportFilesResult) error,
) *cobra.Command {
	var refusedOnly bool
	command := &cobra.Command{
		Use:   "gaps",
		Short: "Export access gaps for your library: journals as CSV, or the papers as CSL-JSON, RIS or BibTeX",
		Long: `Write the papers your access did not cover to a file you can hand to your library.

CSV (the default here) has one row per journal and decade. The citation formats list
the papers, for example to batch interlibrary-loan requests. Neither carries URLs,
job ids or session data, and papio sends the file nowhere. Pass --refused-only to
leave out papers your library was never asked for.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			csv := strings.EqualFold(strings.TrimSpace(*format), "csv")
			if strings.TrimSpace(*format) == "" {
				ext := strings.ToLower(filepath.Ext(*output))
				csv = ext != ".json" && ext != ".ris" && ext != ".bib" && ext != ".bibtex"
			}
			gaps, err := allAccessGapWorks(cmd.Context(), opt, refusedOnly)
			if err != nil {
				return err
			}
			if csv {
				journals := accessgap.Journals(gaps)
				payload, err := accessgap.CSV(journals)
				if err != nil {
					return err
				}
				rows := 0
				for _, j := range journals {
					rows += len(j.Years)
				}
				return write("csv", payload, rows, 0, nil)
			}
			records := make([]cite.Record, 0, len(gaps))
			for _, gap := range gaps {
				records = append(records, gap.Record())
			}
			return emit(cmd, records)
		},
	}
	command.Flags().BoolVar(&refusedOnly, "refused-only", false, refusedOnlyUsage)
	return command
}

func allAccessGapWorks(ctx context.Context, opt *options, refusedOnly bool) ([]accessgap.Gap, error) {
	var gaps []accessgap.Gap
	seen := make(map[string]bool)
	for {
		var page api.AccessGapWorksPage
		if err := opt.call(ctx, "access_gaps.works_v1", map[string]any{
			"offset": len(gaps), "refused_only": refusedOnly,
		}, &page); err != nil {
			if isUnknownMethod(err) {
				return nil, daemonUpgradeRequired("access_gaps.works_v1")
			}
			return nil, err
		}
		for _, gap := range page.Works {
			if seen[gap.JobID] {
				return nil, errAccessGapsChanged
			}
			seen[gap.JobID] = true
			gaps = append(gaps, gap)
		}
		if len(gaps) == page.Total {
			return gaps, nil
		}
		if len(page.Works) == 0 || len(gaps) > page.Total {
			return nil, errAccessGapsChanged
		}
	}
}

// errAccessGapsChanged refuses a file built from pages of two different
// ledgers: it would miss or repeat a paper and still look complete.
var errAccessGapsChanged = errors.New("the access gaps changed while they were read; nothing was written. Run the export again")
