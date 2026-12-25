// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package bibparse

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPMCIDPerFormat(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		format Format
		data   string
		want   string
	}{
		{"nbib", FormatNBIB, "PMID- 1\nTI  - A study\nPMC - PMC8053968\nPMCR- 2021/04/19 00:00\n", "PMC8053968"},
		{"bibtex", FormatBibTeX, "@article{a, title={A study}, pmcid={PMC0008053968}}", "PMC8053968"},
		{"csl-json", FormatCSLJSON, `[{"id":"a","title":"A study","PMCID":"pmc8053968"}]`, "PMC8053968"},
		{"bare number is dropped", FormatBibTeX, "@article{a, title={A study}, pmcid={8053968}}", ""},
		{"csl-json number is dropped", FormatCSLJSON, `[{"id":"a","title":"A study","PMCID":8053968}]`, ""},
		{"placeholder is dropped", FormatBibTeX, "@article{a, title={A study}, pmcid={PMCn/a}}", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			records, err := ParseRecords(test.format, []byte(test.data))
			if err != nil || len(records) != 1 {
				t.Fatalf("records = %+v, %v", records, err)
			}
			if records[0].PMCID != test.want {
				t.Fatalf("PMCID = %q, want %q", records[0].PMCID, test.want)
			}
		})
	}
	if !(Record{PMCID: "PMC1"}).HasIdentifier() {
		t.Error("a PMCID must count as an exact identifier")
	}
}

// An older papio reads a stored campaign manifest strictly, so a record
// without a PMCID must not write the key.
func TestRecordWithoutPMCIDKeepsItsJSONShape(t *testing.T) {
	t.Parallel()
	data, err := json.Marshal(Record{DOI: "10.1000/x"})
	if err != nil || strings.Contains(string(data), "PMCID") {
		t.Fatalf("record = %s, %v", data, err)
	}
}
