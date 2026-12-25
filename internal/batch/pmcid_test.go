// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package batch

import (
	"testing"

	"papio/internal/protocol"
)

func TestParseWorkAcceptsPMCID(t *testing.T) {
	request, err := ParseWork([]byte(`{"pmcid":"pmc8053968"}`))
	if err != nil || request.Identifiers == nil || request.Identifiers.PMCID != "PMC8053968" {
		t.Fatalf("request = %+v, %v", request, err)
	}
	if _, err := ParseWork([]byte(`{"pmcid":"8053968"}`)); err == nil {
		t.Fatal("a bare number was accepted as a PMCID")
	}
	other, err := ParseWork([]byte(`{"pmcid":"PMC8053969"}`))
	if err != nil || other.RequestID == request.RequestID {
		t.Fatalf("two PMCIDs share request id %q (%v)", other.RequestID, err)
	}
}

func TestPMCIDDoesNotChangeExistingBatchIdentity(t *testing.T) {
	doi := protocol.WorkRequest{Identifiers: &protocol.Identifiers{DOI: "10.1000/x", PMID: "1"}}
	both := protocol.WorkRequest{Identifiers: &protocol.Identifiers{DOI: "10.1000/x", PMID: "1", PMCID: "PMC2"}}
	if workIdentity(doi) != workIdentity(both) {
		t.Fatalf("identity %q != %q", workIdentity(doi), workIdentity(both))
	}
	if got := workIdentity(protocol.WorkRequest{Identifiers: &protocol.Identifiers{PMCID: "PMC2"}}); got != "pmcid:PMC2" {
		t.Fatalf("identity = %q", got)
	}
}
