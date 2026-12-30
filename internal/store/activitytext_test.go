// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package store

import "testing"

// The activity feed is the operator's window into what papio did; a raw
// event kind leaking through (e.g. "action.reminder") reads as a bug, which
// is exactly what the first feedback round reported. Pin the friendly
// mappings for every kind the daemon writes today plus the fallback.
func TestActivityTextCoversWrittenEventKinds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		kind   string
		detail map[string]any
		want   string
	}{
		{"job.transition", map[string]any{"to": "awaiting_human", "reason": "login_required"}, "Moved to awaiting human (login required)"},
		{"job.transition", map[string]any{"to": "resolving"}, "Moved to resolving"},
		{"job.transition", nil, "Job state changed"},
		{"artifact.producer", map[string]any{"producer": "adapter", "basis": "adapter_receipt", "adapter_id": "example", "adapter_version": "1.2.3"}, "Artifact produced by adapter example 1.2.3"},
		{"artifact.producer", map[string]any{"producer": "unknown", "basis": "adapter_stopped", "adapter_id": "example"}, "Artifact produced by unknown"},
		{"job.superseded", nil, "Superseded by a newer request"},
		{"action.reminder", map[string]any{"age_seconds": int64(8 * 3600)}, "Still waiting on you (open for 8h)"},
		{"action.reminder", nil, "Still waiting on you"},
		{"browser.download_complete", map[string]any{"filename": "paper.pdf", "size_bytes": int64(1258291)}, "Download complete (paper.pdf, 1.2 MB)"},
		{"browser.error", map[string]any{"code": "download_not_pdf"}, "Browser reported an error (download_not_pdf)"},
		{"browser.error", map[string]any{"code": "provider_permission_missing"}, "Browser permission missing. In papio Settings, enable All-sites access or allow this site under Provider access."},
		{"browser.error", map[string]any{"code": "provider_permission_lost"}, "Browser permission lost. Restore site access in papio Settings in this browser profile."},
		{"browser.queue_hold", map[string]any{"reason": "drive_slot"}, "Waiting in the browser: other papers are open"},
		{"browser.queue_hold", map[string]any{"reason": "provider_lease"}, "Waiting for another paper from this publisher to finish"},
		{"browser.queue_hold", map[string]any{"reason": "challenge_cooldown"}, "Waiting after a security check on this site"},
		{"browser.queue_hold", map[string]any{"reason": "permission"}, "Waiting for browser permission to open this site"},
		{"browser.queue_hold", map[string]any{"reason": "control"}, "Waiting: papio has paused automatic work on this site"},
		{"browser.queue_hold", map[string]any{"reason": "engagement"}, "Waiting for you to open this paper from papio"},
		{"browser.queue_hold", map[string]any{"reason": "offer_missing"}, "Waiting for a new link to this paper"},
		{"browser.queue_hold", map[string]any{"reason": "session_evidence"}, "Waiting for proof that your library session works"},
		{"browser.queue_hold", map[string]any{"reason": "session_gate"}, "Waiting: the browser cannot open a library sign-in page now"},
		{"browser.queue_hold", map[string]any{"reason": "sign_in"}, "Waiting for a library sign-in that another paper started"},
		{"browser.queue_hold", map[string]any{"reason": "presence"}, "Waiting for you to return to the browser"},
		{"browser.queue_hold", map[string]any{"reason": "effect_lane"}, "Waiting for another browser action to finish"},
		{"browser.queue_hold", map[string]any{"reason": "pause"}, "Waiting: acquisition is paused"},
		// A reason this version does not know is never shown verbatim.
		{"browser.queue_hold", map[string]any{"reason": "https://publisher.example/x"}, "Waiting in the browser queue"},
		{"browser.queue_hold", nil, "Waiting in the browser queue"},
		{"browser.page_capture", nil, "Diagnostic page captured"},
		{"browser.provider_outcome", map[string]any{"outcome": "no_entitlement"}, "The provider reports no access to this paper through this route. Browser permissions cannot grant a subscription."},
		{"browser.no_entitlement_requeue", nil, "No entitlement here — requeued for other routes"},
		{"browser.oa_handoff_fallback", nil, "Trying the library after an open link failed"},
		{"browser.oa_route_spent", nil, "This open link did not deliver the paper"},
		{"job.oa_route_withheld", nil, "A new open link appeared after the search ended. Retry to use it."},
		{"browser.handoff_reoffered", nil, "Handoff re-offered (institution session live)"},
		{"browser.surface_closed", nil, "Access tab closed — this paper waits for another attempt"},
		{"drive.paced_open", map[string]any{"action": "openurl_handoff"}, "Opened by the paced drive"},
		{"drive.open_declined", map[string]any{"reason": "not_offerable"}, "Paced open not taken (not offerable)"},
		{"drive.paused", map[string]any{"reason": "sign_in_needed"}, "Paced drive paused — your library sign-in needs you"},
		{"drive.sign_in_stalled", map[string]any{"until": "2026-09-23T20:00:00Z"}, "Sign-in for this paper did not return — the paced drive moved on"},
		{"drive.paused", map[string]any{"reason": "operator"}, "Paced drive paused"},
		{"drive.resumed", nil, "Paced drive resumed"},
		{"system.paused", nil, "Acquisition paused"},
		{"system.paused", map[string]any{"reason": "exam week"}, "Acquisition paused (exam week)"},
		{"system.resumed", nil, "Acquisition resumed"},
		{"acquisition.component_added", map[string]any{"role": "supplement"}, "Added supplement component"},
		{"browser.supplement_grant", map[string]any{"found": 2}, "Fetching supplementary files"},
		{"browser.supplement_result", map[string]any{"outcome": "filed"}, "Supplementary file added"},
		{"browser.supplement_result", map[string]any{"outcome": "over_limit"}, "Supplementary file not added (over limit)"},
		{"browser.supplements_settled", map[string]any{"filed": 2, "not_filed": 0}, "Supplements: 2 added"},
		{"browser.supplements_settled", map[string]any{"filed": 2, "not_filed": 1}, "Supplements: 2 added, 1 not added"},
		{"zotio.auto_import", map[string]any{"status": "applied"}, "Imported into Zotero"},
		// A closed Zotero is a wait, not an attempt: "Zotero import attempted"
		// read as a failure while nothing had been tried.
		{"zotio.auto_import", map[string]any{"status": "waiting", "reason": "zotero_not_running"}, "Waiting for Zotero desktop"},
		// An open but stuck Zotero needs a restart, not "open Zotero".
		{"zotio.auto_import", map[string]any{"status": "waiting", "reason": "zotero_unresponsive"}, "Waiting for Zotero desktop to respond (restart Zotero)"},
		{"zotio.auto_import", map[string]any{"status": "waiting", "reason": "zotero_connector_off"}, "Waiting for Zotero's connector (turn it on in Zotero)"},
		// A busy Zotero, as a large sync makes it, needs neither opening nor
		// a restart.
		{"zotio.auto_import", map[string]any{"status": "waiting", "reason": "zotero_busy"}, "Waiting for Zotero desktop (Zotero is busy)"},
		// Zotero opened: the paper waits only for its turn in the paced pass.
		{"zotio.auto_import", map[string]any{"status": "queued", "reason": "zotero_ready"}, "Queued for Zotero (Zotero desktop is ready)"},
		{"zotio.auto_import", map[string]any{"status": "queued", "reason": "citation_metadata_unavailable", "retry_at": "2026-10-26T12:00:00.000000000Z"}, "Waiting for citation metadata (source unavailable); retry at 2026-10-26T12:00:00.000000000Z"},
		{"zotio.auto_import", map[string]any{"status": "queued", "reason": "citation_metadata_unavailable"}, "Waiting for citation metadata (source unavailable)"},
		{"zotio.collection_filing", map[string]any{"status": "applied"}, "Filed into Zotero collection"},
		// A failed follow-up read "Filed into Zotero collection" and "Zotero
		// metadata enriched" for job_cb931061… on 2026-09-24, while Zotero
		// held the paper in no collection and without the abstract.
		{"zotio.collection_filing", map[string]any{"status": "error"}, "Zotero collection filing failed"},
		{"zotio.tag_filing", map[string]any{"status": "applied"}, "Zotero tags added"},
		{"zotio.tag_filing", map[string]any{"status": "error"}, "Zotero tagging failed"},
		{"zotio.enrich", map[string]any{"status": "applied"}, "Zotero metadata enriched"},
		{"zotio.enrich", map[string]any{"status": "error"}, "Zotero metadata enrichment failed"},
		{"notify.attempted", map[string]any{"count": int64(2)}, "Notification attempted for 2 items"},
		{"notify.held", map[string]any{"reason": "quiet_hours"}, "Notification held (quiet hours)"},
		{"notify.digest", nil, "Notification digest queued"},
		// Unknown kinds fall through verbatim rather than erroring.
		{"future.kind", nil, "future.kind"},
	} {
		if got := ActivityText(tc.kind, tc.detail); got != tc.want {
			t.Errorf("ActivityText(%q, %v) = %q, want %q", tc.kind, tc.detail, got, tc.want)
		}
	}
}

// `papio activity` prints this text straight to a terminal, and a
// browser-reported download filename is attacker-influenced: the protocol's
// filenameRE forbids only the path separators, so ESC and every other C0 byte
// reach here. An unescaped ESC lets a provider page, a spoofed
// Content-Disposition, or a compromised browser session inject ANSI/OSC
// sequences into the operator's terminal on the next `papio activity` run.
// C1 controls (U+0080-U+009F) get the same treatment: a UTF-8 xterm decodes
// U+009B/U+009D as CSI/OSC introducers with no ESC byte in the input at all.
func TestActivityTextStripsTerminalControlBytes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		filename string
		want     string
	}{
		{"escape sequence", "a\x1b[31mred.pdf", "Download started (a[31mred.pdf)"},
		{"osc title set", "x\x1b]0;pwned\x07.pdf", "Download started (x]0;pwned.pdf)"},
		{"carriage return overwrite", "safe.pdf\rmalicious", "Download started (safe.pdfmalicious)"},
		{"newline row break", "one\ntwo.pdf", "Download started (onetwo.pdf)"},
		{"nul still stripped", "a\x00b.pdf", "Download started (ab.pdf)"},
		{"del", "a\x7fb.pdf", "Download started (ab.pdf)"},
		{"c1 csi", "a\u009b31mred.pdf", "Download started (a31mred.pdf)"},
		{"c1 osc", "x\u009d0;pwned.pdf", "Download started (x0;pwned.pdf)"},
		{"printable text survives intact", "Ünïcode paper (2026).pdf", "Download started (Ünïcode paper (2026).pdf)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ActivityText("browser.download_started", map[string]any{"filename": tc.filename})
			if got != tc.want {
				t.Errorf("ActivityText = %q, want %q", got, tc.want)
			}
			for _, r := range got {
				if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
					t.Errorf("control byte %#U survived in %q", r, got)
				}
			}
		})
	}
}

// StripTerminalControls is the single choke point every terminal-printed
// surface (clampActivityText, the CLI's compactActivitySummary, the browser
// bridge's activityTitle) routes through. Pin its contract directly: C0,
// DEL, and C1 all removed; ordinary printable text — including non-ASCII —
// passes through byte-for-byte untouched.
func TestStripTerminalControls(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		input string
		want  string
	}{
		{"c0 control", "a\x01\x1bb", "ab"},
		{"del", "a\x7fb", "ab"},
		{"c1 low", "a\u0080b", "ab"},
		// A bare 0x80 byte is not U+0080, it is invalid UTF-8. strings.Map
		// folds it to U+FFFD, which is inert on a terminal. JSON decoding
		// means the wire cannot deliver one anyway; pinned so a future
		// rewrite cannot start passing raw bytes through instead.
		{"invalid utf-8 byte folded, not passed through", "a\x80b", "a\uFFFDb"},
		{"c1 csi", "a\u009bb", "ab"},
		{"c1 osc", "a\u009db", "ab"},
		{"c1 high", "a\u009fb", "ab"},
		{"accented latin preserved", "Café Über Nïño", "Café Über Nïño"},
		{"cjk preserved", "日本語のタイトル", "日本語のタイトル"},
		{"mixed printable and control", "Title\u009b[31m: \x1bDanger\x07", "Title[31m: Danger"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := StripTerminalControls(tc.input)
			if got != tc.want {
				t.Errorf("StripTerminalControls(%q) = %q, want %q", tc.input, got, tc.want)
			}
			for _, r := range got {
				if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
					t.Errorf("control byte %#U survived in %q", r, got)
				}
			}
		})
	}
}

func TestFormatActivityAge(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		seconds int64
		want    string
	}{
		{45, "45s"},
		{240, "4m"},
		{8 * 3600, "8h"},
		{3 * 86400, "3d"},
	} {
		if got := formatActivityAge(tc.seconds); got != tc.want {
			t.Errorf("formatActivityAge(%d) = %q, want %q", tc.seconds, got, tc.want)
		}
	}
}
