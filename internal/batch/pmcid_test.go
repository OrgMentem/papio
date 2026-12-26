// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package batch

import (
	"context"
	"strings"
	"testing"

	"papio/internal/protocol"
	"papio/internal/zotio"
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

// Zotio cannot look up a PMCID, so its not_owned answer for such a row is not a
// check. The row is still acquired, and the batch says it was not checked.
func TestZotioBatchReportsAPMCIDOnlyWorkAsUnchecked(t *testing.T) {
	requests := []protocol.WorkRequest{
		{Identifiers: &protocol.Identifiers{PMCID: "PMC8053968"}},
		{Identifiers: &protocol.Identifiers{DOI: "10.1000/x", PMCID: "PMC8053969"}},
	}
	got, err := classifyBatchOwnership(context.Background(), notOwnedCaller{}, requests, SubmitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Works[0].Status != zotio.OwnershipNotOwned || !strings.HasPrefix(got.StalenessWarning, "1 work(s) named only by PMCID") {
		t.Fatalf("ownership = %+v", got)
	}
}

type notOwnedCaller struct{}

func (notOwnedCaller) Call(_ context.Context, _ string, params, result any) error {
	works := params.(zotio.LookupWorksRequest).Works
	out := result.(*zotio.LookupWorksResult)
	out.Works = make([]zotio.WorkOwnership, len(works))
	for i := range out.Works {
		out.Works[i].Status = zotio.OwnershipNotOwned
	}
	return nil
}
