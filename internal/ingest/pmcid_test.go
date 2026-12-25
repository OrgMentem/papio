// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package ingest

import "testing"

func TestNBIBPMCIDReachesTheRequestWithoutChangingItsID(t *testing.T) {
	const record = "PMID- 33883583\nTI  - A synthetic study\nLID - 10.1000/synthetic [doi]\n"
	with, err := Parse(FormatNBIB, []byte(record+"PMC - PMC8053968\n"))
	if err != nil {
		t.Fatal(err)
	}
	without, err := Parse(FormatNBIB, []byte(record))
	if err != nil {
		t.Fatal(err)
	}
	ids := with[0].Identifiers
	if ids.PMCID != "PMC8053968" || ids.PMID != "33883583" || ids.DOI != "10.1000/synthetic" {
		t.Fatalf("identifiers = %+v", ids)
	}
	// Request ids are convergence keys; the same export must keep its own.
	if with[0].RequestID != without[0].RequestID {
		t.Fatalf("request id changed: %q != %q", with[0].RequestID, without[0].RequestID)
	}
}
