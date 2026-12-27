// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/csv"
	"errors"
	"io"
	"strconv"
	"strings"
	"unicode"

	"papio/internal/batch"
	"papio/internal/bibparse"
	"papio/internal/store"
)

// reportCSVColumns is the header of every CSV report, in order. The user guide
// documents it and scripts read it by position: append a column, never move,
// rename or remove one.
var reportCSVColumns = []string{
	"record", "citation_key", "title", "authors", "year", "doi", "pmid", "arxiv", "isbn", "openalex",
	"outcome", "reason", "detail", "source", "access_basis", "provider", "job_id", "pmcid",
}

// reportCSVRow is one original record. reason holds the token the report's
// by_reason summary counts; detail holds free text.
type reportCSVRow struct {
	record                  int
	citationKey             string
	citation                bibparse.Record
	isbn, openAlex          string
	outcome, reason, detail string
	provenance              batch.Provenance
	jobID                   string
}

var errProvenanceNeedsCurrentDaemon = errors.New("the running daemon does not report where a PDF came from, so a CSV report would be incomplete; run 'papio daemon stop' and retry with this papio version")

// wantsCSVReport validates a report command's --format before any daemon call.
func wantsCSVReport(opt *options, format string, markdown bool) (bool, error) {
	if markdown && opt.jsonOutput {
		return false, usagef("--markdown cannot be combined with --json")
	}
	if markdown && format != "" {
		return false, usagef("--markdown cannot be combined with --format")
	}
	switch format {
	case "":
		return false, nil
	case "text", "csv":
		if opt.jsonOutput {
			return false, usagef("--format cannot be combined with --json")
		}
		return format == "csv", nil
	default:
		return false, usagef("--format must be text or csv, got %q", format)
	}
}

func writeReportCSV(w io.Writer, rows []reportCSVRow) error {
	out := csv.NewWriter(w)
	if err := out.Write(reportCSVColumns); err != nil {
		return err
	}
	for _, row := range rows {
		year := ""
		if row.citation.Year != 0 {
			year = strconv.Itoa(row.citation.Year)
		}
		cells := []string{
			strconv.Itoa(row.record), row.citationKey, row.citation.Title, strings.Join(row.citation.Authors, "; "), year,
			row.citation.DOI, row.citation.PMID, row.citation.ArXiv, row.isbn, row.openAlex,
			row.outcome, row.reason, row.detail, row.provenance.Source, row.provenance.AccessBasis, row.provenance.Provider, row.jobID, row.citation.PMCID,
		}
		for i, cell := range cells {
			cells[i] = safeCSVCell(cell)
		}
		if err := out.Write(cells); err != nil {
			return err
		}
	}
	out.Flush()
	return out.Error()
}

// safeCSVCell makes one third-party value safe for a spreadsheet and for the
// terminal. Line breaks survive as \n and encoding/csv quotes them; other
// control characters go through the shared terminal filter. A value whose first
// visible character starts a formula gets a leading apostrophe, which makes a
// spreadsheet read it as text; the full-width forms count because some locales
// read them as the ASCII ones.
func safeCSVCell(value string) string {
	lines := strings.Split(strings.NewReplacer("\r\n", "\n", "\r", "\n", "\t", " ").Replace(value), "\n")
	for i, line := range lines {
		lines[i] = store.StripTerminalControls(line)
	}
	value = strings.Join(lines, "\n")
	visible := strings.TrimLeftFunc(value, func(r rune) bool { return unicode.IsSpace(r) || !unicode.IsPrint(r) })
	if first := []rune(visible); len(first) != 0 && strings.ContainsRune("=+-@＝＋－＠", first[0]) {
		return "'" + value
	}
	return value
}

func batchCSVRows(report *batch.Report) []reportCSVRow {
	rows := make([]reportCSVRow, 0, len(report.Works))
	for i, item := range report.Works {
		row := reportCSVRow{
			record:   i + 1,
			citation: bibparse.Record{Title: item.Work.Title, Authors: item.Work.Authors, Year: item.Work.Year},
			outcome:  item.Outcome, reason: item.PrimaryReason(), detail: item.ErrorHint,
			provenance: item.Provenance, jobID: item.JobID,
		}
		if ids := item.Work.Identifiers; ids != nil {
			row.citation.DOI, row.citation.PMID, row.citation.ArXiv = ids.DOI, ids.PMID, ids.ArXiv
			row.citation.PMCID = ids.PMCID
			row.isbn, row.openAlex = ids.ISBN, ids.OpenAlex
		}
		rows = append(rows, row)
	}
	return rows
}

func campaignCSVRows(records []campaignOutcome) []reportCSVRow {
	rows := make([]reportCSVRow, 0, len(records))
	for _, record := range records {
		reason, detail := record.reasonToken()
		rows = append(rows, reportCSVRow{
			record: record.Ordinal, citationKey: record.SourceKey, citation: record.Citation,
			outcome: record.Outcome, reason: reason, detail: detail,
			provenance: record.Provenance, jobID: record.JobID,
		})
	}
	return rows
}
