// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package ownership

import (
	"reflect"
	"testing"
)

func TestPMCIDMatchesExactly(t *testing.T) {
	t.Parallel()
	index := BuildIndex([]Entry{{Identifiers: []Identifier{{Kind: KindPMCID, Value: "pmcid: PMC0012345"}}, Artifact: ArtifactPresent}})
	held := QueryFor("", "", "", VersionAny, "").WithPMCID("pmc12345")
	if claims := index.Claims("library", held); !Decide(held, WorkResult{Claims: claims}).Suppress {
		t.Fatalf("claims = %+v, want a suppressing PMCID match", claims)
	}
	// The PMID with the same digits names a different article.
	pmid := QueryFor("", "", "12345", VersionAny, "")
	if claims := index.Claims("library", pmid); len(claims) != 0 {
		t.Fatalf("PMID query matched a PMCID entry: %+v", claims)
	}
	for _, raw := range []string{"12345", "PMC", "PMC0", "PMC12x"} {
		if q := (Query{}).WithPMCID(raw); len(q.Identifiers) != 0 {
			t.Errorf("WithPMCID(%q) = %+v, want it dropped", raw, q)
		}
	}
	base := QueryFor("10.1234/x", "", "", VersionAny, "")
	// Beside another identifier the PMCID is unverified, so it is not asked.
	if got := base.WithPMCID("PMC12345"); !reflect.DeepEqual(got, base) {
		t.Errorf("DOI query took the PMCID: %+v", got)
	}
	if got := base.WithPMCID(""); !reflect.DeepEqual(got, base) {
		t.Errorf("an empty PMCID changed the query: %+v", got)
	}
}
