// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package typedid

import (
	"errors"
	"testing"

	"papio/internal/protocol"
)

func TestClassify(t *testing.T) {
	for in, want := range map[string]protocol.Identifiers{
		" 10.1371/Journal.pone.0187342 ":  {DOI: "10.1371/journal.pone.0187342"},
		"https://doi.org/10.1000/example": {DOI: "10.1000/example"},
		"arXiv:2301.08745":                {ArXiv: "2301.08745"},
		"2301.08745v2":                    {ArXiv: "2301.08745v2"},
		"15676839":                        {PMID: "15676839"},
		"pmid:1234567890":                 {PMID: "1234567890"},
		"https://pubmed.ncbi.nlm.nih.gov/15676839/?from=x": {PMID: "15676839"},
		"isbn:978-1-4613-3087-5":                           {ISBN: "9781461330875"},
		"pmc8053968":                                       {PMCID: "PMC8053968"},
		"pmcid:PMC8053968":                                 {PMCID: "PMC8053968"},
		"https://pmc.ncbi.nlm.nih.gov/articles/PMC8053968/?report=classic": {PMCID: "PMC8053968"},
		"europepmc.org/article/PMC/8053968":                                {PMCID: "PMC8053968"},
		"W2036177018":                                                      {OpenAlex: "W2036177018"},
		// A pasted link: its query and fragment are not the identifier.
		"https://doi.org/10.1000/example?utm_source=mail#cite":          {DOI: "10.1000/example"},
		"doi.org/10.1000/example?utm_source=mail":                       {DOI: "10.1000/example"},
		"https://doi.org/10.1002/%28sici%291:1%3C1::a-b%3E3.0.CO;2-%23": {DOI: "10.1002/(sici)1:1<1::a-b>3.0.co;2-#"},
		"https://arxiv.org/abs/2301.08745?context=cs#refs":              {ArXiv: "2301.08745"},
		"arxiv.org/pdf/2301.08745v2.pdf?download=1":                     {ArXiv: "2301.08745v2"},
		"https://api.openalex.org/works/W2036177018?select=id":          {OpenAlex: "W2036177018"},
	} {
		got, err := Classify(in)
		if err != nil {
			t.Errorf("Classify(%q) = %v", in, err)
		} else if *got != want {
			t.Errorf("Classify(%q) = %+v, want %+v", in, *got, want)
		}
	}
}

// Ten digits name both a PMID and an ISBN-10; picking one acquires the wrong
// work for the other.
func TestClassifyRefusesTextWithoutOneScheme(t *testing.T) {
	for _, in := range []string{"", "1234567890", "0306406152", "9781461330875", "Wnt", "PMC8053968.2", "A paper title"} {
		got, err := Classify(in)
		var unknown *UnknownSchemeError
		if !errors.As(err, &unknown) {
			t.Errorf("Classify(%q) = %+v, %v; want UnknownSchemeError", in, got, err)
		}
	}
}
