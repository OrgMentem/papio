// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"papio/internal/batch"
	"papio/internal/config"
	"papio/internal/ipc"
	"papio/internal/protocol"
)

// The column order is a published contract (docs/guide/user-guide.md): scripts
// read it by position. Only append.
const reportCSVHeader = "record,citation_key,title,authors,year,doi,pmid,arxiv,isbn,openalex,outcome,reason,detail,source,access_basis,provider,job_id,pmcid"

func readReportCSV(t *testing.T, out string) []map[string]string {
	t.Helper()
	header, _, _ := strings.Cut(out, "\n")
	if header != reportCSVHeader {
		t.Fatalf("header = %q", header)
	}
	records, err := csv.NewReader(strings.NewReader(out)).ReadAll()
	if err != nil {
		t.Fatalf("%v in:\n%s", err, out)
	}
	var rows []map[string]string
	for _, record := range records[1:] {
		row := map[string]string{}
		for i, name := range records[0] {
			row[name] = record[i]
		}
		rows = append(rows, row)
	}
	return rows
}

// requireCountsMatch checks one breakdown against the CSV column it counts and
// against the number of records.
func requireCountsMatch(t *testing.T, column string, counts map[string]int, rows []map[string]string) {
	t.Helper()
	tally := map[string]int{}
	for _, row := range rows {
		key := row[column]
		if key == "" {
			key = batch.CountNone
		}
		tally[key]++
	}
	if !reflect.DeepEqual(tally, counts) {
		t.Errorf("CSV %s tally = %v, summary = %v", column, tally, counts)
	}
}

func TestSafeCSVCell(t *testing.T) {
	for in, want := range map[string]string{
		"Plain, title":            "Plain, title",
		"=HYPERLINK(\"x\")":       "'=HYPERLINK(\"x\")",
		"+1":                      "'+1",
		"-2+3":                    "'-2+3",
		"@SUM(A1)":                "'@SUM(A1)",
		"  =1":                    "'  =1",
		"\t=1":                    "' =1",
		"\r=1":                    "'\n=1",
		"\ufeff=1":                "'\ufeff=1",
		"＝1":                      "'＝1",
		"one\r\ntwo":              "one\ntwo",
		"red \x1b[31mtitle\u009b": "red [31mtitle",
		"":                        "",
	} {
		if got := safeCSVCell(in); got != want {
			t.Errorf("safeCSVCell(%q) = %q, want %q", in, got, want)
		}
	}
}

func csvTestReport() batch.Report {
	title := func(title string) protocol.WorkRequest { return protocol.WorkRequest{Title: title} }
	report := batch.Report{BatchID: "batch-csv", Summary: batch.ReportSummary{Total: 4, Outcomes: map[string]int{}}, Works: []batch.ReportWork{
		{JobID: "job_1", Outcome: "acquired", Reason: "import_skipped", Provenance: batch.Provenance{Source: "unpaywall", AccessBasis: "open_access", Provider: "repo.example.org"},
			Work: protocol.WorkRequest{Title: "Commas, \"quotes\"\nand lines", Authors: []string{"Ada Lovelace", "=Evil"}, Year: 2020, Identifiers: &protocol.Identifiers{DOI: "10.1000/a", PMCID: "PMC1234567", ISBN: "9780306406157"}}},
		{JobID: "job_2", Outcome: "failed", FailureClass: "no_identifier", Work: title("=cmd|' /C calc'!A0")},
		{Outcome: "skipped_owned", Work: title("Owned")},
		{Outcome: "failed", FailureClass: "submission", Work: title("Refused")},
	}}
	for _, item := range report.Works {
		report.Summary.Outcomes[item.Outcome]++
		report.Summary.Add(item.Provenance, item.PrimaryReason())
	}
	return report
}

// runBatchReport answers acquire.report_v2, or only acquire.report when legacy.
func runBatchReport(t *testing.T, legacy bool, args ...string) (string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	report := csvTestReport()
	root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, _ any, result any) error {
		switch {
		case method == "acquire.report_v2" && !legacy:
			*result.(*batch.Report) = report
		case method == "acquire.report_v2":
			return &ipc.RemoteError{Code: "unknown_method", Message: "unknown method"}
		case method == "acquire.report" && legacy:
			*result.(*batch.Report) = *report.WithoutProvenance()
		default:
			t.Fatalf("unexpected method %q", method)
		}
		return nil
	})
	root.SetArgs(args)
	err := root.ExecuteContext(context.Background())
	return out.String(), err
}

func TestBatchReportCSV(t *testing.T) {
	out, err := runBatchReport(t, false, "batch", "report", "latest", "--format", "csv")
	if err != nil {
		t.Fatal(err)
	}
	rows := readReportCSV(t, out)
	if len(rows) != 4 {
		t.Fatalf("rows = %d, want one per work", len(rows))
	}
	if first := rows[0]; first["title"] != "Commas, \"quotes\"\nand lines" || first["authors"] != "Ada Lovelace; =Evil" || first["doi"] != "10.1000/a" ||
		first["isbn"] != "9780306406157" || first["year"] != "2020" || first["source"] != "unpaywall" || first["access_basis"] != "open_access" || first["provider"] != "repo.example.org" {
		t.Errorf("first row = %v", first)
	}
	if rows[0]["pmcid"] != "PMC1234567" {
		t.Errorf("lost PMCID: %v", rows[0])
	}
	if rows[1]["title"] != "'=cmd|' /C calc'!A0" {
		t.Errorf("formula title = %q, want it neutralised", rows[1]["title"])
	}
	summary := csvTestReport().Summary
	requireCountsMatch(t, "source", summary.BySource, rows)
	requireCountsMatch(t, "access_basis", summary.ByAccessBasis, rows)
	requireCountsMatch(t, "reason", summary.ByReason, rows)
	requireCountsMatch(t, "outcome", summary.Outcomes, rows)
}

func TestBatchReportTextAddsOnlyProvenance(t *testing.T) {
	old, err := runBatchReport(t, true, "batch", "report", "latest")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(old, "source=") || strings.Contains(old, "By ") {
		t.Fatalf("an older daemon's report gained lines:\n%s", old)
	}
	current, err := runBatchReport(t, false, "batch", "report", "latest")
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(old, "import_skipped", "import_skipped source=unpaywall access=open_access provider=repo.example.org", 1) +
		"By source: 3 none, 1 unpaywall\nBy access basis: 3 none, 1 open_access\nBy reason: 1 import_skipped, 1 no_identifier, 1 none, 1 submission\n"
	if current != want {
		t.Fatalf("report = %q\nwant %q", current, want)
	}
}

func TestReportCSVNeedsProvenanceAndRejectsConflicts(t *testing.T) {
	if out, err := runBatchReport(t, true, "batch", "report", "latest", "--format", "csv"); err == nil || !strings.Contains(err.Error(), "daemon stop") || out != "" {
		t.Fatalf("CSV from an older daemon = %q, %v; want a refusal that names the fix", out, err)
	}
	for _, args := range [][]string{
		{"batch", "report", "latest", "--format", "tsv"},
		{"batch", "report", "latest", "--format", "csv", "--markdown"},
		{"--json", "batch", "report", "latest", "--format", "csv"},
		{"campaign", "report", "campaign_x", "--format", "tsv"},
		{"campaign", "report", "campaign_x", "--markdown", "--format", "csv"},
		{"campaign", "report", "campaign_x", "--markdown", "--json"},
		{"--json", "campaign", "report", "campaign_x", "--format", "csv"},
	} {
		if _, _, err := runExport(t, config.Config{}, args...); exitCode(err) != 2 {
			t.Errorf("%v = %v, want a usage error before any daemon call", args, err)
		}
	}
}

// provenanceDaemon settles every submitted job as a ready open-access PDF.
type provenanceDaemon struct {
	flowDaemon
	legacy bool
}

func (d *provenanceDaemon) call(ctx context.Context, method string, params, result any) error {
	switch method {
	case "jobs.get":
		return json.Unmarshal([]byte(`{"job":{"id":"job_x","state":"ready","artifact_sha256":"aa"}}`), result)
	case "jobs.provenance_v1":
		if d.legacy {
			return &ipc.RemoteError{Code: "unknown_method", Message: "unknown method"}
		}
		return json.Unmarshal([]byte(`{"source":"unpaywall","access_basis":"open_access","provider":"repo.example.org"}`), result)
	}
	return d.flowDaemon.call(ctx, method, params, result)
}

func (d *provenanceDaemon) run(t *testing.T, cfg config.Config, args ...string) (string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	root := NewInProcessRoot(&out, &errOut, cfg, d.call)
	root.SetArgs(args)
	err := root.ExecuteContext(context.Background())
	return out.String(), err
}

func TestCampaignReportCSVHasOneRowPerSourceRecord(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Zotio.Executable = "zotio"
	// Fifty-one distinct works span two chunks; only the first is submitted.
	items := []string{
		`{"id":"alpha","title":"=1+1","DOI":"10.1000/w0"}`,
		`{"id":"again","title":"Alpha, again","DOI":"10.1000/w0"}`,
		`{"id":"broken","title":"Title only"}`,
	}
	for i := 1; i <= 50; i++ {
		items = append(items, fmt.Sprintf(`{"id":"w%d","title":"Work %d","DOI":"10.1000/w%d"}`, i, i, i))
	}
	export := filepath.Join(t.TempDir(), "refs.json")
	if err := os.WriteFile(export, []byte("["+strings.Join(items, ",")+"]"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := &provenanceDaemon{flowDaemon: flowDaemon{refuseDOI: "10.1000/w1"}}
	out, err := d.run(t, cfg, "--json", "campaign", "import", export)
	if err != nil {
		t.Fatal(err)
	}
	var imported struct {
		Manifest campaignManifest `json:"manifest"`
	}
	if err := json.Unmarshal([]byte(out), &imported); err != nil {
		t.Fatal(err)
	}
	id := imported.Manifest.ID
	if _, err := d.run(t, cfg, "campaign", "run", id); err != nil {
		t.Fatal(err)
	}
	stored, err := batch.Load(cfg.DataDir, imported.Manifest.Chunks[0].BatchID)
	if err != nil {
		t.Fatal(err)
	}
	stored.Works[2].Status, stored.Works[2].JobID = "skipped_owned", ""
	if err := batch.Write(cfg.DataDir, stored); err != nil {
		t.Fatal(err)
	}

	out, err = d.run(t, cfg, "campaign", "report", id, "--format", "csv")
	if err != nil {
		t.Fatal(err)
	}
	rows := readReportCSV(t, out)
	if len(rows) != len(items) {
		t.Fatalf("rows = %d, want %d", len(rows), len(items))
	}
	for i, row := range rows {
		if row["record"] != strconv.Itoa(i+1) {
			t.Fatalf("row %d has record %q", i, row["record"])
		}
	}
	for i, want := range []map[string]string{
		{"citation_key": "alpha", "title": "'=1+1", "outcome": "ready", "source": "unpaywall"},
		{"citation_key": "again", "title": "Alpha, again", "outcome": "ready", "source": "unpaywall"},
		{"citation_key": "broken", "outcome": "invalid", "reason": "invalid_record", "source": ""},
		{"citation_key": "w1", "outcome": "submission_failed", "reason": "submission", "source": ""},
		{"citation_key": "w2", "outcome": "skipped_owned", "reason": "", "source": ""},
	} {
		for column, value := range want {
			if rows[i][column] != value {
				t.Errorf("record %d %s = %q, want %q", i+1, column, rows[i][column], value)
			}
		}
	}
	if rows[2]["detail"] == "" || !strings.Contains(rows[3]["detail"], "job_live_1") || rows[0]["job_id"] != rows[1]["job_id"] {
		t.Errorf("detail or shared job lost: %v", rows[:4])
	}
	if last := rows[len(rows)-1]; last["outcome"] != "not_submitted" {
		t.Errorf("last row = %v, want not_submitted", last)
	}

	out, err = d.run(t, cfg, "--json", "campaign", "report", id)
	if err != nil {
		t.Fatal(err)
	}
	var report struct {
		Records  []batch.Provenance `json:"records"`
		Summary  map[string]int     `json:"summary"`
		BySource map[string]int     `json:"by_source"`
		ByAccess map[string]int     `json:"by_access_basis"`
		ByReason map[string]int     `json:"by_reason"`
	}
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatal(err)
	}
	if report.Records[0].Provider != "repo.example.org" {
		t.Errorf("record provenance = %+v", report.Records[0])
	}
	requireCountsMatch(t, "outcome", report.Summary, rows)
	requireCountsMatch(t, "source", report.BySource, rows)
	requireCountsMatch(t, "access_basis", report.ByAccess, rows)
	requireCountsMatch(t, "reason", report.ByReason, rows)

	out, err = d.run(t, cfg, "campaign", "report", id, "--markdown")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Records identified: 53", "Duplicate records: 1", "Invalid records: 1", "Already owned: 1",
		"Not started or missing a job: 2", "Retrieval attempted: 48", "Retrieved: 48 (48 open_access)", "Not retrieved: 0",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in campaign flow:\n%s", want, out)
		}
	}

	// An older daemon cannot say where a PDF came from: JSON leaves the
	// breakdowns out, and CSV refuses rather than print blanks.
	d.legacy = true
	out, err = d.run(t, cfg, "--json", "campaign", "report", id)
	if err != nil || strings.Contains(out, "by_source") || !strings.Contains(out, `"by_reason"`) {
		t.Errorf("older daemon JSON = %s, %v", out, err)
	}
	if _, err := d.run(t, cfg, "campaign", "report", id, "--format", "csv"); err == nil || !strings.Contains(err.Error(), "daemon stop") {
		t.Errorf("older daemon CSV = %v, want a refusal", err)
	}
}

func TestSearchSaveCitationSeeds(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	d := &flowDaemon{}
	path := filepath.Join(t.TempDir(), "seeds.json")
	if _, err := runFlow(t, cfg, d, "search", "save", path, "--cites", "10.1000/a", "--cited-by", "10.1000/b", "--related-to", "10.1000/c"); err != nil {
		t.Fatal(err)
	}
	snapshot, err := readSearchSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := snapshot.Search; got.Query != "" || got.Cites != "10.1000/a" || got.CitedBy != "10.1000/b" || got.RelatedTo != "10.1000/c" {
		t.Fatalf("saved search = %+v", got)
	}
	if _, err := runFlow(t, cfg, d, "search", "save", filepath.Join(t.TempDir(), "none.json")); exitCode(err) != 2 || d.searched != 1 {
		t.Fatalf("save with no query and no seed = %v after %d searches, want a usage error and no search", err, d.searched)
	}
}
