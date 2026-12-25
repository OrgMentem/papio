// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cite

import (
	"strings"
	"testing"

	"papio/internal/work"
)

func TestPMCIDIsProjectedAndKeepsCitationKeys(t *testing.T) {
	record := FromWork(work.Work{Title: "A study", PMID: "1", PMCID: "PMC2"})
	csl, err := CSLJSON([]Record{record})
	if err != nil {
		t.Fatal(err)
	}
	for name, pair := range map[string][2]string{
		"csl":    {string(csl), `"PMCID": "PMC2"`},
		"ris":    {string(RIS([]Record{record})), "C2  - PMC2\r\n"},
		"bibtex": {string(BibTeX([]Record{record})), "pmcid = {PMC2}"},
	} {
		if !strings.Contains(pair[0], pair[1]) {
			t.Errorf("%s output lacks %q:\n%s", name, pair[1], pair[0])
		}
	}
	plain := FromWork(work.Work{Title: "A study", PMID: "1"})
	if record.Key() != plain.Key() {
		t.Errorf("a PMCID beside a PMID changed the key: %q != %q", record.Key(), plain.Key())
	}
	if out := string(RIS([]Record{plain})); strings.Contains(out, "C2") {
		t.Errorf("a record without a PMCID wrote C2:\n%s", out)
	}
}
