// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package browser

import (
	"strings"
	"testing"

	"papio/internal/protocol"
)

// A title may have 500 characters, and percent-encoding makes a CJK one nine
// times as long, past the longest URL an offer carries.
func TestLongNonLatinTitleIsStillOffered(t *testing.T) {
	b, jobs, _, _ := newBridge(t)
	w := handoffWork()
	w.Title = strings.Repeat("\u8ad6", 500)
	park(t, jobs, "wr_long_title", w)
	msgs, _ := runSync(t, b, hello())
	offer := firstOfType(msgs, protocol.MsgJobOffer)
	if offer == nil {
		t.Fatalf("no offer: %+v", msgs)
	}
	openURL := offer.Payload.(*protocol.JobOfferPayload).OpenURL
	if !strings.Contains(openURL, "rft_id=info%3Adoi%2F10.1002%2Fexample.42") || !strings.Contains(openURL, "rft.atitle=%E8%AB%96%E8%AB%96") {
		t.Fatalf("openurl = %q, want the DOI and the start of the title", openURL)
	}
}
