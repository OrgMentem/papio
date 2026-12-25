// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package work

import "testing"

func TestNormalizePMCID(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"PMC8053968":          "PMC8053968",
		" pmc8053968 ":        "PMC8053968",
		"PMCID: PMC8053968":   "PMC8053968",
		"pmcid:pmc0008053968": "PMC8053968",
		"https://pmc.ncbi.nlm.nih.gov/articles/PMC8053968/":              "PMC8053968",
		"https://pmc.ncbi.nlm.nih.gov/articles/PMC8053968/pdf/main.pdf":  "PMC8053968",
		"https://www.ncbi.nlm.nih.gov/pmc/articles/PMC8053968/?report=x": "PMC8053968",
		"http://ncbi.nlm.nih.gov/pmc/articles/pmc8053968":                "PMC8053968",
		"https://europepmc.org/article/PMC/PMC8053968":                   "PMC8053968",
		"https://europepmc.org/article/PMC/8053968#free-full-text":       "PMC8053968",
		"https://europepmc.org/articles/PMC8053968":                      "PMC8053968",
		"pmc.ncbi.nlm.nih.gov/articles/PMC8053968":                       "PMC8053968",
	} {
		got, err := NormalizePMCID(in)
		if err != nil || got != want {
			t.Errorf("NormalizePMCID(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"", "PMC", "PMC0", "8053968", "pmcid:8053968", "PMC8053968.2", "PMC12345678901", "PMC80539x",
		"https://europepmc.org/article/MED/33883583",
		"https://pubmed.ncbi.nlm.nih.gov/33883583/",
		"https://pmc.ncbi.nlm.nih.gov/articles/8053968/",
		"https://example.org/articles/PMC8053968",
		"https://pmc.ncbi.nlm.nih.gov.example.org/articles/PMC8053968",
		"https://pmc.ncbi.nlm.nih.gov@example.org/articles/PMC8053968",
	} {
		if got, err := NormalizePMCID(in); err == nil {
			t.Errorf("NormalizePMCID(%q) = %q, want an error", in, got)
		}
	}
}

// A new kind must not change the label, and so the dedup key, of a work that
// an older identifier already described.
func TestPMCIDDescribeKeepsExistingPriority(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		work Work
		want string
	}{
		{Work{PMCID: "PMC1"}, "pmcid:PMC1"},
		{Work{PMCID: "PMC1", PMID: "2"}, "pmid:2"},
		{Work{PMCID: "PMC1", DOI: "10.1000/x"}, "doi:10.1000/x"},
		{Work{PMCID: "PMC1", ArXiv: "2601.12345"}, "arxiv:2601.12345"},
		{Work{PMCID: "PMC1", Title: "A title"}, "pmcid:PMC1"},
	} {
		if got := test.work.Describe(); got != test.want {
			t.Errorf("Describe(%+v) = %q, want %q", test.work, got, test.want)
		}
	}
	if w := (Work{PMCID: "PMC1"}); !w.HasIdentifier() || !w.HasFetchableIdentifier() {
		t.Error("a PMCID must count as a fetchable identifier")
	}
	if (Work{ISBN: "9780306406157", PMCID: "PMC1"}).OpenBooksEligible() {
		t.Error("a work with a PMCID must not be looked up by its ISBN")
	}
}
