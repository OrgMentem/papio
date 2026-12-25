// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package typedid

import (
	"errors"
	"testing"

	"papio/internal/protocol"
)

func TestClassifyPasted(t *testing.T) {
	for in, want := range map[string]protocol.Identifiers{
		" 10.1371/Journal.pone.0187342 ":  {DOI: "10.1371/journal.pone.0187342"},
		"https://doi.org/10.1000/example": {DOI: "10.1000/example"},
		"arXiv:2301.08745":                {ArXiv: "2301.08745"},
		"2301.08745v2":                    {ArXiv: "2301.08745v2"},
		"15676839":                        {PMID: "15676839"},
		"pmid:1234567890":                 {PMID: "1234567890"},
		"https://pubmed.ncbi.nlm.nih.gov/15676839/?from=x": {PMID: "15676839"},
		"isbn:978-1-4613-3087-5":                           {ISBN: "9781461330875"},
		"W2036177018":                                      {OpenAlex: "W2036177018"},
	} {
		got, err := ClassifyPasted(in)
		if err != nil {
			t.Errorf("ClassifyPasted(%q) = %v", in, err)
		} else if *got != want {
			t.Errorf("ClassifyPasted(%q) = %+v, want %+v", in, *got, want)
		}
	}
}

// Ten digits name both a PMID and an ISBN-10; picking one acquires the wrong
// work for the other.
func TestClassifyPastedRefusesTextWithoutOneScheme(t *testing.T) {
	for _, in := range []string{"", "1234567890", "0306406152", "9781461330875", "Wnt", "A paper title"} {
		got, err := ClassifyPasted(in)
		var unknown *UnknownSchemeError
		if !errors.As(err, &unknown) {
			t.Errorf("ClassifyPasted(%q) = %+v, %v; want UnknownSchemeError", in, got, err)
		}
	}
}
