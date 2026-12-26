// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"papio/internal/accessgap"
	"papio/internal/api"
	"papio/internal/config"
	"papio/internal/ipc"
	"papio/internal/work"
)

func sampleGap(id, doi string) accessgap.Gap {
	return accessgap.Gap{
		JobID: id, Resolver: "default", Evidence: accessgap.Refused, Reason: "no_entitlement",
		Work:  work.Work{DOI: doi, Title: "Paper " + doi, Authors: []string{"Ada Lovelace"}, Year: 2001},
		Venue: work.Venue{Container: "Journal of Tests", ISSN: "0317-8471"},
	}
}

func runGaps(t *testing.T, stub func(method string, params map[string]any, result any) error, args ...string) (string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	root := NewInProcessRoot(&out, &errOut, config.Config{}, func(_ context.Context, method string, params any, result any) error {
		return stub(method, params.(map[string]any), result)
	})
	root.SetArgs(args)
	err := root.ExecuteContext(context.Background())
	return out.String(), err
}

func TestAccessGapsTableAndEnvelope(t *testing.T) {
	unknown := sampleGap("job_b", "10.2/b")
	unknown.Venue, unknown.Evidence, unknown.Reason = work.Venue{}, accessgap.NotAsked, "no legal candidates"
	stub := func(method string, params map[string]any, result any) error {
		if method != "access_gaps.list_v1" || params["limit"] != accessgap.JournalLimitMax || params["refused_only"] != false {
			t.Fatalf("call = %s %v", method, params)
		}
		*result.(*api.AccessGapsPage) = api.AccessGapsPage{Journals: accessgap.Journals([]accessgap.Gap{sampleGap("job_a", "10.1/a"), unknown}), Truncated: true}
		return nil
	}
	text, err := runGaps(t, stub, "access-gaps", "--limit", "999")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Journal of Tests | 0317-8471 | default | 1 | 0 | 0 | 2000-2009: 1 | no_entitlement: 1 | job_a\n",
		"(journal unknown, DOI prefix 10.2) | - | default | 0 | 1 | 0 | 2000-2009: 1 | no legal candidates: 1 | job_b\n",
		"truncated: showing 2 journals",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("table = %q, want %q", text, want)
		}
	}
	raw, err := runGaps(t, stub, "--json", "access-gaps", "--limit", "999")
	if err != nil {
		t.Fatal(err)
	}
	var page struct {
		Journals  []accessgap.Journal `json:"journals"`
		Truncated bool                `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(raw), &page); err != nil || len(page.Journals) != 2 || !page.Truncated {
		t.Fatalf("JSON = %s, %v", raw, err)
	}
}

func TestExportGapsFormats(t *testing.T) {
	// Two pages, so the export has to follow the offset.
	works := []accessgap.Gap{sampleGap("job_a", "10.1/a"), sampleGap("job_b", "10.1/b")}
	stub := func(method string, params map[string]any, result any) error {
		if method != "access_gaps.works_v1" || params["refused_only"] != true {
			t.Fatalf("call = %s %v", method, params)
		}
		offset := params["offset"].(int)
		*result.(*api.AccessGapWorksPage) = api.AccessGapWorksPage{Works: works[offset : offset+1], Total: len(works)}
		return nil
	}
	dir := t.TempDir()
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"default is CSV", nil, []string{"journal,issn,", "Journal of Tests,0317-8471,,default,2000,2009,2,2,0,0\n"}},
		{"explicit CSV", []string{"--format", "CSV"}, []string{"journal,issn,"}},
		{"RIS", []string{"--format", "ris"}, []string{"T2  - Journal of Tests\r\n", "SN  - 0317-8471\r\n", "DO  - 10.1/a\r\n", "DO  - 10.1/b\r\n"}},
		{"BibTeX", []string{"--format", "bibtex"}, []string{"issn = {0317-8471}"}},
		{"CSL-JSON", []string{"--format", "csl-json"}, []string{`"ISSN": "0317-8471"`, `"container-title": "Journal of Tests"`}},
		{"RIS from the extension", []string{"-o", filepath.Join(dir, "gaps.ris")}, []string{"T2  - Journal of Tests\r\n"}},
		{"CSV from the extension", []string{"-o", filepath.Join(dir, "gaps.csv")}, []string{"journal,issn,"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text, err := runGaps(t, stub, append([]string{"export", "gaps", "--refused-only"}, tc.args...)...)
			if err != nil {
				t.Fatal(err)
			}
			if len(tc.args) == 2 && tc.args[0] == "-o" {
				data, err := os.ReadFile(tc.args[1])
				if err != nil {
					t.Fatal(err)
				}
				text = string(data)
			}
			for _, want := range tc.want {
				if !strings.Contains(text, want) {
					t.Errorf("payload = %q, want %q", text, want)
				}
			}
			for _, private := range []string{"job_a", "job_b", "://"} {
				if strings.Contains(text, private) {
					t.Errorf("payload carries %q: %q", private, text)
				}
			}
		})
	}
	if _, err := runGaps(t, stub, "export", "gaps", "--refused-only", "--format", "xlsx"); err == nil || !strings.Contains(err.Error(), "unsupported export format") {
		t.Fatalf("unknown format = %v", err)
	}
	receipt, err := runGaps(t, stub, "--json", "export", "gaps", "--refused-only", "-o", filepath.Join(dir, "receipt.csv"))
	var result exportResult
	if err != nil || json.Unmarshal([]byte(receipt), &result) != nil || result.Format != "csv" || result.Records != 1 {
		t.Fatalf("receipt = %s, %v; want one csv row", receipt, err)
	}
}

func TestExportGapsRefusesAChangingLedgerAndAnOldDaemon(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gaps.csv")
	for name, page := range map[string]api.AccessGapWorksPage{
		"short":    {Total: 2},
		"repeated": {Works: []accessgap.Gap{sampleGap("job_a", "10.1/a")}, Total: 3},
	} {
		_, err := runGaps(t, func(_ string, _ map[string]any, result any) error {
			*result.(*api.AccessGapWorksPage) = page
			return nil
		}, "export", "gaps", "-o", path)
		if err == nil || !strings.Contains(err.Error(), "nothing was written") {
			t.Errorf("%s pages = %v, want a refusal", name, err)
		}
	}
	for _, args := range [][]string{{"access-gaps"}, {"export", "gaps", "-o", path}} {
		_, err := runGaps(t, func(string, map[string]any, any) error { return &ipc.RemoteError{Code: "unknown_method"} }, args...)
		if err == nil || !strings.Contains(err.Error(), "upgrade or restart the daemon") {
			t.Errorf("%v with an old daemon = %v", args, err)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a refused export left a file: %v", err)
	}
}
