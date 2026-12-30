// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"papio/internal/bench"
	"papio/internal/livecohort"
)

func TestCitations(t *testing.T) {
	dir := t.TempDir()
	save := func(name, body string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	const panel = `{"schema_version":"papio-bench-cohort/1","id":"test","works":[
		{"key":"z","request":{"doi":"https://doi.org/10.5555/A","year":2023},"source":"keep","expected_class":"autonomous_ready"},
		{"key":"a","request":{"doi":"10.5555//a"},"expected_class":"honest_unavailable"},
		{"key":"b","request":{"pmid":"123"},"expected_class":"identity_review"}]}`
	const record = `{"DOI":"10.5555/a","title":["A test"],"subtitle":["Two sites"],"author":[{"family":"Doe"},{"family":"Lee"}],"issued":{"date-parts":[[2023,1,2]]}}`
	list := func(items ...string) string {
		return `{"status":"ok","message":{"items":[` + strings.Join(items, ",") + `]}}`
	}
	source := save("panel", panel)
	var buf bytes.Buffer
	if err := run([]string{"-cohort", source, "-citations", save("works", list(record, `{"DOI":"10.5555/b","title":["Correction to: A test"]}`))}, &buf); err != nil {
		t.Fatal(err)
	}
	got, err := bench.DecodeCohort(&buf)
	if err != nil {
		t.Fatal(err)
	}
	want, err := bench.LoadCohort(source)
	if err != nil {
		t.Fatal(err)
	}
	want.Works[0].ExpectedCitation = &bench.ExpectedCitation{Title: "A test: Two sites", Authors: []string{"Doe", "Lee"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	for _, tc := range []struct{ name, panel, file string }{
		{"duplicate record", panel, list(record, strings.Replace(record, "10.5555/a", "doi:10.5555/A", 1))},
		{"duplicate request", strings.Replace(panel, "//a", "/a", 1), list(record)},
		{"year conflict", panel, list(strings.Replace(record, "2023", "2020", 1))},
		{"author conflict", strings.Replace(panel, `"year":2023`, `"authors":["Smith","Lee"]`, 1), list(record)},
		{"citation conflict", strings.Replace(panel, `"source":"keep"`, `"expected_citation":{"title":"Different"}`, 1), list(record)},
		{"two titles", panel, list(strings.Replace(record, `"A test"`, `"A test","Another"`, 1))},
		{"notice", panel, list(strings.Replace(record, "A test", "Correction to: A test", 1))},
		{"update", panel, list(strings.Replace(record, `"title"`, `"update-to":[{"DOI":"10.5555/b"}],"title"`, 1))},
		{"missing family", panel, list(strings.Replace(record, "Doe", " ", 1))},
		{"missing year", panel, list(strings.Replace(record, "2023,1,2", "", 1))},
		{"report", panel, `{"results":[]}`},
		{"mixed message", panel, `{"message":{"items":[],"DOI":"10.5555/a"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			if err := run([]string{"-cohort", save("input", tc.panel), "-citations", save("records", tc.file)}, &out); err == nil || out.Len() != 0 {
				t.Fatalf("got %v, %s", err, out.String())
			}
		})
	}
	valid := save("valid", list(record))
	for _, args := range [][]string{
		{"-cohort", source, "-citations", ""},
		{"-citations", valid},
		{"-cohort", source, "-citations", valid, "-panel-only"},
		{"-cohort", source, "-citations", valid, "report"},
	} {
		var out bytes.Buffer
		if err := run(args, &out); err == nil || out.Len() != 0 {
			t.Fatalf("accepted %v", args)
		}
	}
}

func TestReauditBindsPanelAndRedacts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell script converter")
	}
	tools := t.TempDir()
	t.Setenv("PATH", tools)
	// Page 1 prints the retained file. This one-page PDF has no page 2.
	script := "#!/bin/sh\n[ \"$2\" = 1 ] || exit 99\nfor last; do file=$path; path=$last; done\n/bin/cat \"$file\"\n"
	if err := os.WriteFile(filepath.Join(tools, "pdftotext"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	if err := os.MkdirAll(filepath.Join(data, "artifacts"), 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(path string, body []byte) string {
		t.Helper()
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	encode := func(name string, value any) string {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return write(filepath.Join(dir, name), body)
	}
	write(filepath.Join(data, "papio.db"), nil)
	const title = "Adaptive sampling for community detection in sparse networks"
	page := []byte(title + "\nElena Vargas\nDepartment of Examples\n")
	sha := fmt.Sprintf("%x", sha256.Sum256(page))
	write(filepath.Join(data, "artifacts", sha+".pdf"), page)

	panel := func(change func([]bench.Work)) bench.Cohort {
		c := bench.Cohort{ID: "secret-cohort", SchemaVersion: bench.CohortSchemaVersion}
		for _, k := range []string{"secret-a", "secret-b"} {
			c.Works = append(c.Works, bench.Work{Key: k, Request: bench.Request{DOI: "10.5555/" + k}, ExpectedClass: bench.AutonomousReady, Source: "note"})
		}
		if change != nil {
			change(c.Works)
		}
		return c
	}
	cite := func(works []bench.Work) {
		works[0].ExpectedCitation = &bench.ExpectedCitation{Title: title, Authors: []string{"Elena Vargas"}, Year: 2024}
	}
	report := func(name string, c bench.Cohort) string {
		s, err := livecohort.SelectPanel(c, nil, livecohort.PanelOptions{})
		if err != nil {
			t.Fatal(err)
		}
		ready := livecohort.Result{
			Key: "secret-a", Request: "doi:10.5555/secret-a", Expected: bench.AutonomousReady, Outcome: livecohort.AutonomousReady, ArtifactSHA256: sha,
			Audit: &livecohort.PDFAudit{Bytes: livecohort.AuditIntact, Identity: livecohort.AuditInconclusive, Evidence: []string{"secret-evidence"}},
		}
		missing := livecohort.Result{Key: "secret-b", Request: "doi:10.5555/secret-b", Expected: bench.AutonomousReady, Outcome: livecohort.Unavailable}
		ready.Verdict, missing.Verdict = ready.ExpectedVerdict(), missing.ExpectedVerdict()
		return encode(name, livecohort.Report{
			CohortID: c.ID, PanelSHA256: s.PanelDigest, RunID: "secret-run", StartedAt: "2026-02-01T00:00:00Z", FinishedAt: "2026-02-01T01:00:00Z",
			Measured: 2, Results: []livecohort.Result{ready, missing},
		})
	}
	past, cited := report("secret-past", panel(nil)), report("secret-cited", panel(cite))
	citeSecond := func(w []bench.Work) { cite(w[1:]) }
	mixed := report("secret-mixed", panel(citeSecond))
	record := `{"DOI":"10.5555/secret-a","title":["` + title + `"],"author":[{"family":"Vargas"}],"issued":{"date-parts":[[2024]]}}`
	works := write(filepath.Join(dir, "works"), []byte(`{"message":`+record+`}`))
	second := write(filepath.Join(dir, "second"), []byte(`{"message":`+strings.Replace(record, "secret-a", "secret-b", 1)+`}`))

	for _, tc := range []struct {
		name      string
		report    string
		change    func([]bench.Work)
		citations string
		added     int
		after     livecohort.AuditIdentity
	}{
		{"original panel", past, nil, "", 0, livecohort.AuditInconclusive},
		{"added citation", past, nil, "", 1, livecohort.AuditMatch},
		{"citation in the original", cited, cite, "", 0, livecohort.AuditMatch},
		{"mixed panel adds retained citation", mixed, citeSecond, works, 1, livecohort.AuditMatch},
		{"mixed panel adds only missing PDF citation", cited, cite, second, 0, livecohort.AuditMatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			path := encode("cohort", panel(tc.change))
			if tc.added != 0 && tc.citations == "" {
				if err := run([]string{"-cohort", path, "-citations", works}, &buf); err != nil {
					t.Fatal(err)
				}
				path = write(filepath.Join(dir, "augmented"), buf.Bytes())
				buf.Reset()
			}
			args := []string{"-cohort", path}
			if tc.citations != "" {
				args = append(args, "-citations", tc.citations)
			}
			if err := run(append(args, "-reaudit-dir", data, tc.report), &buf); err != nil {
				t.Fatal(err)
			}
			for _, private := range []string{"secret", "10.5555", title, "Vargas", sha, dir} {
				if strings.Contains(buf.String(), private) {
					t.Fatalf("output names %q: %s", private, buf.String())
				}
			}
			var got struct {
				Measured int          `json:"measured"`
				Without  int          `json:"without_retained_pdf"`
				Audited  int          `json:"audited"`
				Added    int          `json:"audited_with_added_citation"`
				Audits   []auditCount `json:"audits"`
			}
			if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			want := []auditCount{{auditChange{livecohort.AuditIntact, livecohort.AuditInconclusive, livecohort.AuditIntact, tc.after}, 1}}
			if got.Measured != 2 || got.Without != 1 || got.Audited != 1 || got.Added != tc.added || !slices.Equal(got.Audits, want) {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}

	reject := func(name string, args ...string) {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			err := run(args, &buf)
			if err == nil || buf.Len() != 0 {
				t.Fatalf("accepted: %v %s", err, buf.String())
			}
			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), dir) {
				t.Fatalf("error names private data: %v", err)
			}
		})
	}
	for name, change := range map[string]func([]bench.Work){
		"request":     func(w []bench.Work) { cite(w); w[0].Request.PMID = "12345" },
		"expectation": func(w []bench.Work) { cite(w); w[1].ExpectedClass = bench.HonestUnavailable },
		"source":      func(w []bench.Work) { cite(w); w[1].Source = "changed" },
		"key":         func(w []bench.Work) { cite(w); w[0].Key = "secret-c" },
	} {
		reject("changed "+name, "-reaudit-dir", data, "-cohort", encode("changed-"+name, panel(change)), past)
	}
	recited := encode("recited", panel(func(w []bench.Work) {
		cite(w)
		w[0].ExpectedCitation.Year = 2020
	}))
	reject("changed original citation", "-reaudit-dir", data, "-cohort", recited, cited)
	cohort := encode("cohort", panel(cite))
	conflict := write(filepath.Join(dir, "conflict"), []byte(`{"message":`+strings.Replace(record, "2024", "2020", 1)+`}`))
	reject("substituted original citation", "-cohort", recited, "-citations", second, "-reaudit-dir", data, cited)
	reject("pre-enriched original", "-cohort", cohort, "-citations", second, "-reaudit-dir", data, past)
	reject("conflicting Crossref citation", "-cohort", cohort, "-citations", conflict, "-reaudit-dir", data, cited)
	reject("empty Crossref path", "-cohort", cohort, "-citations", "", "-reaudit-dir", data, cited)
	reject("extra panel flag", "-cohort", cohort, "-citations", second, "-reaudit-dir", data, "-limit", "0", cited)
	reject("missing store", "-reaudit-dir", filepath.Join(dir, "absent"), "-cohort", cohort, past)
	reject("unreadable report", "-reaudit-dir", data, "-cohort", cohort, filepath.Join(dir, "absent"))
	reject("invalid cohort", "-reaudit-dir", data, "-cohort", past, past)
	reject("empty directory", "-reaudit-dir", "", "-cohort", cohort, past)
	reject("no cohort", "-reaudit-dir", data, past)
	reject("two reports", "-reaudit-dir", data, "-cohort", cohort, past, cited)
	reject("another flag", "-reaudit-dir", data, "-cohort", cohort, "-metrics-only", past)
}

func TestMetricsOnlyAcrossCohorts(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, r livecohort.Report) string {
		t.Helper()
		r.Measured = len(r.Results)
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	row := func(run, key, request string, outcome livecohort.Outcome, digest string) livecohort.Result {
		r := livecohort.Result{
			Key: key, Request: request, Expected: bench.AutonomousReady, Outcome: outcome,
			JobID: run + "-job-" + key, RequestID: run + "-req-" + key, CreatedByRun: true,
		}
		r.Verdict = r.ExpectedVerdict()
		if digest != "" {
			r.VerifiedFullText, r.ArtifactSHA256 = true, strings.Repeat(digest, 64)
			r.Audit = &livecohort.PDFAudit{Bytes: livecohort.AuditIntact, Identity: livecohort.AuditMatch}
		}
		return r
	}
	first := func() livecohort.Report {
		return livecohort.Report{
			RunID: "run-a", CohortID: "alpha", StartedAt: "2026-02-01T00:00:00Z", FinishedAt: "2026-02-01T01:00:00Z",
			Results: []livecohort.Result{
				row("a", "p1", "doi:10.5555/shared", livecohort.AutonomousReady, "a"),
				row("a", "k", "doi:10.5555/one", livecohort.AutonomousReady, "b"),
				row("a", "untitled", "A synthetic title", livecohort.Unavailable, ""),
			},
		}
	}
	second := func() livecohort.Report {
		return livecohort.Report{
			RunID: "run-b", CohortID: "beta", StartedAt: "2026-02-02T00:00:00Z", FinishedAt: "2026-02-02T01:00:00Z",
			Results: []livecohort.Result{
				row("b", "q9", "doi:10.5555/shared", livecohort.AutonomousReady, "a"),
				row("b", "k", "doi:10.5555/two", livecohort.HumanBoundary, ""),
			},
		}
	}
	a, b := write("a", first()), write("b", second())
	var buf bytes.Buffer
	if err := run([]string{"-metrics-only", a, b}, &buf); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Matched  *bool `json:"matched_comparison"`
		Arms     []arm `json:"arms"`
		Combined livecohort.Metrics
	}
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Matched == nil || *got.Matched || len(got.Arms) != 2 || got.Arms[0].CohortID != "alpha" || got.Arms[1].CohortID != "beta" {
		t.Fatalf("arms not described separately: %s", buf.String())
	}
	type counts struct{ rows, works, repeated, unidentified, verifiedRows, verifiedWorks, pdfs, fresh, human, unmeasured int }
	for _, tc := range []struct {
		name string
		m    livecohort.Metrics
		want counts
	}{
		{"alpha", got.Arms[0].Metrics, counts{3, 2, 0, 1, 2, 2, 2, 2, 0, 3}},
		{"beta", got.Arms[1].Metrics, counts{2, 2, 0, 0, 1, 1, 1, 1, 1, 2}},
		// p1 and q9 are one paper with one PDF; the two "k" rows are two papers.
		{"combined", got.Combined, counts{5, 3, 1, 1, 3, 2, 2, 2, 1, 5}},
	} {
		m := tc.m
		if c := (counts{m.Rows, m.RequestedWorks, m.RepeatedRows, m.UnidentifiedRows, m.VerifiedRows, m.VerifiedWorks, m.ExactPDFs, m.FreshAuditedWorks, m.HumanBoundaryRows, m.UnmeasuredRows}); c != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.name, c, tc.want)
		}
	}

	changed := func(name string, change func(*livecohort.Report)) string {
		r := second()
		change(&r)
		return write(name, r)
	}
	for name, args := range map[string][]string{
		"no reports":   {"-metrics-only"},
		"same report":  {"-metrics-only", a, a},
		"reused run":   {"-metrics-only", a, changed("run", func(r *livecohort.Report) { r.RunID = "run-a" })},
		"reused job":   {"-metrics-only", a, changed("job", func(r *livecohort.Report) { r.Results[0].JobID = "a-job-k" })},
		"repeated job": {"-metrics-only", changed("within", func(r *livecohort.Report) { r.Results[0].JobID = r.Results[1].JobID })},
		"reused corrected job": {"-metrics-only", a, changed("corrected", func(r *livecohort.Report) {
			r.Results[1].CorrectedJobID = "a-job-p1"
		})},
		"reused request": {"-metrics-only", a, changed("request", func(r *livecohort.Report) { r.Results[0].RequestID = "a-req-k" })},
		"invalid report": {"-metrics-only", a, changed("invalid", func(r *livecohort.Report) {
			r.Results[1].Verdict = livecohort.VerdictMet
			r.Results[1].Outcome = livecohort.Failed
		})},
		"panel flag":   {"-metrics-only", "-limit", "1", a, b},
		"cohort flag":  {"-metrics-only", "-cohort", a, b},
		"default mode": {a, b},
	} {
		buf.Reset()
		if err := run(args, &buf); err == nil || buf.Len() != 0 {
			t.Errorf("%s: accepted: %v %s", name, err, buf.String())
		}
	}
}

func TestReplayCommand(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, value any) string {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	c := bench.Cohort{ID: "test", SchemaVersion: bench.CohortSchemaVersion}
	for _, k := range []string{"b", "a", "c"} {
		c.Works = append(c.Works, bench.Work{Key: k, Request: bench.Request{Title: k}, ExpectedClass: bench.AutonomousReady})
	}
	path := write("cohort", c)
	report := func(k, day string) string {
		s, err := livecohort.SelectPanel(c, nil, livecohort.PanelOptions{Keys: []string{k}})
		if err != nil {
			t.Fatal(err)
		}
		stamp := "2026-02-" + day + "T00:00:00Z"
		return write(k, livecohort.Report{CohortID: c.ID, PanelSHA256: s.PanelDigest, RunID: k, StartedAt: stamp, FinishedAt: stamp, Measured: 1, Results: []livecohort.Result{{Key: k, Request: k, JobID: "j" + k, Expected: bench.AutonomousReady, Outcome: livecohort.Failed, Verdict: livecohort.VerdictMissed, SpentUSD: 0.5}}})
	}
	a, b := report("a", "01"), report("b", "02")
	var buf bytes.Buffer
	if err := run([]string{"-cohort", path, "-resume", "-panel-only", b, a}, &buf); err != nil {
		t.Fatal(err)
	}
	panel, err := bench.DecodeCohort(&buf)
	if err != nil || len(panel.Works) != 1 || panel.Works[0].Key != "c" {
		t.Fatal(panel, err)
	}
	buf.Reset()
	if err := run([]string{"-cohort", path, "-outcome", "failed", b, a}, &buf); err != nil {
		t.Fatal(err)
	}
	var result struct {
		Keys    []string         `json:"selected_keys"`
		Preview livecohort.Usage `json:"historical_cost_preview"`
		livecohort.Replay
	}
	if err := json.Unmarshal(buf.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(result.Keys, []string{"b"}) || result.Preview.Spend != 0.5 || !slices.Equal(result.NeverSubmitted, []string{"c"}) || result.Timeline[0].RunID != "a" {
		t.Fatal(result)
	}
	for _, args := range [][]string{{"-resume", a}, {"-panel-only"}, {"-cohort", path, "-key", "unknown"}, {a, a}, {path}} {
		buf.Reset()
		if err := run(args, &buf); err == nil || buf.Len() != 0 {
			t.Fatalf("invalid %v: %v %s", args, err, buf.String())
		}
	}
}
