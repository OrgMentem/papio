// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package browser

import (
	"context"
	"testing"

	"papio/internal/ownership"
	"papio/internal/protocol"
)

func TestPageBulkPMCIDStatusAndSubmit(t *testing.T) {
	holdings := ownership.NewRegistry(bulkHoldingsProvider{artifacts: map[string]string{
		"pmcid:PMC2": ownership.ArtifactPresent,
	}})
	b, jobs, _, _ := newBridgeWithHoldings(t, holdings)
	runSync(t, b, hello())

	msgs, _ := runSync(t, b, inFrame(t, protocol.MsgPageBulkStatusRequest, "", protocol.PageBulkStatusRequestPayload{
		RequestID: "request-bulk-pmcid01", ScanID: "scan-bulk-pmcid001",
		Identifiers: []protocol.PageBulkIdentifier{
			{LocalID: "row-1", Kind: "pmcid", Value: "pmc1"},
			{LocalID: "row-2", Kind: "pmcid", Value: "PMC2"},
			{LocalID: "row-3", Kind: "pmcid", Value: "3"},
		},
	}))
	result := firstOfType(msgs, protocol.MsgPageBulkStatusResult)
	if result == nil {
		t.Fatalf("no page_bulk_status_result in %v", msgs)
	}
	items := result.Payload.(*protocol.PageBulkStatusResultPayload).Items
	for i, want := range []struct{ status, key string }{
		{"eligible", "pmcid:PMC1"}, {"owned_with_pdf", "pmcid:PMC2"}, {"invalid", ""},
	} {
		if items[i].Status != want.status || items[i].CanonicalKey != want.key {
			t.Errorf("items[%d] = %+v, want %+v", i, items[i], want)
		}
	}

	msgs, _ = runSync(t, b, inFrame(t, protocol.MsgPageBulkSubmitRequest, "", protocol.PageBulkSubmitRequestPayload{
		RequestID: "request-bulk-pmcid02", ScanID: "scan-bulk-pmcid001",
		CanonicalKeys: []string{"pmcid:PMC1", "pmcid:PMC2", "pmcid:3"},
		Source:        protocol.PageBulkSubmitSource{Kind: "browser_page", Origin: "https://example.org", Detector: "generic-identifiers/1"},
	}))
	submit := firstOfType(msgs, protocol.MsgPageBulkSubmitResult)
	if submit == nil {
		t.Fatalf("no page_bulk_submit_result in %v", msgs)
	}
	payload := submit.Payload.(*protocol.PageBulkSubmitResultPayload)
	if payload.Submitted != 1 || payload.AlreadyOwned != 1 || payload.Invalid != 1 {
		t.Fatalf("counts = %+v, want one submitted, owned and invalid", payload)
	}
	var kind, value string
	if err := jobs.S.DB().QueryRowContext(context.Background(), `SELECT kind, value FROM identifiers`).Scan(&kind, &value); err != nil || kind != "pmcid" || value != "PMC1" {
		t.Fatalf("stored identifier = %s:%s, %v", kind, value, err)
	}
}
