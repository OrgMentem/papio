// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"testing"

	"papio/internal/protocol"
)

func TestNormalizeIdentifiersPMCID(t *testing.T) {
	for _, in := range []string{
		"PMC8053968", "pmc8053968", "pmcid:PMC8053968",
		"https://pmc.ncbi.nlm.nih.gov/articles/PMC8053968/",
		"https://www.ncbi.nlm.nih.gov/pmc/articles/PMC8053968/",
		"https://europepmc.org/article/PMC/PMC8053968",
	} {
		ids, err := normalizeIdentifiers([]string{in}, "", "", "", "", "", "")
		if err != nil || *ids != (protocol.Identifiers{PMCID: "PMC8053968"}) {
			t.Errorf("normalizeIdentifiers(%q) = %+v, %v", in, ids, err)
		}
	}
	ids, err := normalizeIdentifiers(nil, "10.1000/x", "33883583", "PMC8053968", "", "", "")
	if err != nil || ids.PMCID != "PMC8053968" || ids.PMID != "33883583" || ids.DOI != "10.1000/x" {
		t.Errorf("flags = %+v, %v", ids, err)
	}
	if _, err := normalizeIdentifiers(nil, "", "", "8053968", "", "", ""); err == nil {
		t.Error("--pmcid accepted a bare number")
	}
	ids, err = normalizeIdentifiers([]string{"8053968"}, "", "", "", "", "", "")
	if err != nil || *ids != (protocol.Identifiers{PMID: "8053968"}) {
		t.Errorf("a bare number is a PMID, got %+v, %v", ids, err)
	}
}
