// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package store

import (
	"fmt"
	"strings"
)

// ActivityText renders one event as a short human-readable summary. It is the
// single source for every operator surface — the CLI's `papio activity` line
// view and the browser bridge's activity_response `text` field — so humans and
// agents read the same story regardless of surface. Unknown kinds fall through
// verbatim rather than erroring: the feed is display-only and best-effort.
func ActivityText(kind string, detail map[string]any) string {
	filename := activityDetailString(detail, "filename")
	switch kind {
	case "browser.download_started":
		if filename != "" {
			return clampActivityText(fmt.Sprintf("Download started (%s)", filename))
		}
		return "Download started"
	case "browser.download_complete":
		if filename != "" {
			if size, ok := activityDetailInt64(detail, "size_bytes"); ok {
				return clampActivityText(fmt.Sprintf("Download complete (%s, %s)", filename, formatActivityBytes(size)))
			}
			return clampActivityText(fmt.Sprintf("Download complete (%s)", filename))
		}
		return "Download complete"
	case "browser.adoption_deferred":
		if filename != "" {
			return clampActivityText(fmt.Sprintf("Download needs attention (%s)", filename))
		}
		return "Download needs attention"
	case "browser.auth_pending":
		return "Institution login required"
	case "browser.auth_returned":
		return "Institution login returned"
	case "browser.session_evidence":
		return "Institution session verified — re-offering blocked work"
	case "browser.sign_in_shared":
		return "Opened on a sign-in another paper completed"
	case "browser.delivery_context":
		route := activityDetailString(detail, "route")
		evidence := strings.ReplaceAll(activityDetailString(detail, "session_evidence"), "_", " ")
		if route != "" && evidence != "" {
			return clampActivityText(fmt.Sprintf("Access route recorded (%s, %s session)", route, evidence))
		}
		return "Access route recorded"
	case "browser.handoff_offered":
		return "Institution access handoff offered"
	case "browser.handoff_failed":
		if outcome := activityDetailString(detail, "outcome"); outcome != "" {
			return clampActivityText(fmt.Sprintf("Institution handoff failed (%s)", outcome))
		}
		return "Institution handoff failed"
	case "browser.handoff_epochs_reset":
		return "Drive attempt count reset by repair"
	case "browser.job_accept":
		return "Job accepted"
	case "browser.queue_hold":
		return queueHoldText(activityDetailString(detail, "reason"))
	case "browser.job_reject":
		return "Job rejected"
	case "browser.oa_handoff_fallback":
		return "Trying the library after an open link failed"
	case "browser.oa_route_spent":
		return "This open link did not deliver the paper"
	case "job.oa_route_withheld":
		return "A new open link appeared after the search ended. Retry to use it."
	case "browser.error":
		if code := activityDetailString(detail, "code"); code != "" {
			switch code {
			case "provider_permission_missing":
				return "Browser permission missing. In papio Settings, enable All-sites access or allow this site under Provider access."
			case "provider_permission_lost":
				return "Browser permission lost. Restore site access in papio Settings in this browser profile."
			}
			return clampActivityText(fmt.Sprintf("Browser reported an error (%s)", code))
		}
		return "Browser reported an error"
	case "browser.page_capture":
		return "Diagnostic page captured"
	case "browser.provider_outcome":
		if outcome := activityDetailString(detail, "outcome"); outcome != "" {
			if outcome == "no_entitlement" {
				return "The provider reports no access to this paper through this route. Browser permissions cannot grant a subscription."
			}
			return clampActivityText(fmt.Sprintf("Provider outcome: %s", strings.ReplaceAll(outcome, "_", " ")))
		}
		return "Provider outcome reported"
	case "browser.no_entitlement_requeue":
		return "No entitlement here — requeued for other routes"
	case "browser.handoff_reoffered":
		return "Handoff re-offered (institution session live)"
	case "browser.surface_closed":
		return "Access tab closed — this paper waits for another attempt"
	case "drive.paced_open":
		return "Opened by the paced drive"
	case "drive.open_declined":
		if reason := strings.ReplaceAll(activityDetailString(detail, "reason"), "_", " "); reason != "" {
			return clampActivityText(fmt.Sprintf("Paced open not taken (%s)", reason))
		}
		return "Paced open not taken"
	case "drive.paused":
		if activityDetailString(detail, "reason") == "sign_in_needed" {
			return "Paced drive paused — your library sign-in needs you"
		}
		return "Paced drive paused"
	case "drive.resumed":
		return "Paced drive resumed"
	case "system.paused":
		if reason := activityDetailString(detail, "reason"); reason != "" {
			return clampActivityText(fmt.Sprintf("Acquisition paused (%s)", reason))
		}
		return "Acquisition paused"
	case "system.resumed":
		return "Acquisition resumed"
	case "drive.sign_in_stalled":
		return "Sign-in for this paper did not return — the paced drive moved on"
	case "campaign.chunk_submitted":
		chunk, _ := activityDetailInt64(detail, "chunk")
		total, _ := activityDetailInt64(detail, "chunks")
		return clampActivityText(fmt.Sprintf("%s: submitted chunk %d of %d", activityDetailString(detail, "campaign_id"), chunk, total))
	case "campaign.completed":
		return clampActivityText(fmt.Sprintf("%s: acquisition finished; check the campaign report for outcomes", activityDetailString(detail, "campaign_id")))
	case "job.transition":
		to := strings.ReplaceAll(activityDetailString(detail, "to"), "_", " ")
		if to == "" {
			return "Job state changed"
		}
		if reason := activityDetailString(detail, "reason"); reason != "" {
			return clampActivityText(fmt.Sprintf("Moved to %s (%s)", to, strings.ReplaceAll(reason, "_", " ")))
		}
		return clampActivityText("Moved to " + to)
	case "job.superseded":
		return "Superseded by a newer request"
	case "job.queue_class_raised":
		return "Moved up the queue"
	case "action.reminder":
		if age, ok := activityDetailInt64(detail, "age_seconds"); ok && age > 0 {
			return clampActivityText(fmt.Sprintf("Still waiting on you (open for %s)", formatActivityAge(age)))
		}
		return "Still waiting on you"
	case "acquisition.component_added":
		if role := activityDetailString(detail, "role"); role != "" {
			return clampActivityText(fmt.Sprintf("Added %s component", strings.ReplaceAll(role, "_", " ")))
		}
		return "Component added"
	case "browser.supplement_grant":
		return "Fetching supplementary files"
	case "browser.supplement_result":
		if outcome := activityDetailString(detail, "outcome"); outcome != "" && outcome != "filed" {
			return clampActivityText(fmt.Sprintf("Supplementary file not added (%s)", strings.ReplaceAll(outcome, "_", " ")))
		}
		return "Supplementary file added"
	case "browser.supplements_settled":
		filed, _ := activityDetailInt64(detail, "filed")
		notFiled, _ := activityDetailInt64(detail, "not_filed")
		if notFiled > 0 {
			return clampActivityText(fmt.Sprintf("Supplements: %d added, %d not added", filed, notFiled))
		}
		return clampActivityText(fmt.Sprintf("Supplements: %d added", filed))
	case "zotio.auto_import":
		switch activityDetailString(detail, "status") {
		case "applied":
			return "Imported into Zotero"
		case "skipped":
			return "Zotero import skipped"
		case "waiting":
			switch activityDetailString(detail, "reason") {
			case "zotero_unresponsive":
				return "Waiting for Zotero desktop to respond (restart Zotero)"
			case "zotero_connector_off":
				return "Waiting for Zotero's connector (turn it on in Zotero)"
			case "zotero_busy":
				return "Waiting for Zotero desktop (Zotero is busy)"
			}
			return "Waiting for Zotero desktop"
		case "queued":
			if activityDetailString(detail, "reason") == "citation_metadata_unavailable" {
				text := "Waiting for citation metadata (source unavailable)"
				if retryAt := activityDetailString(detail, "retry_at"); retryAt != "" {
					text += "; retry at " + retryAt
				}
				return clampActivityText(text)
			}
			return "Queued for Zotero (Zotero desktop is ready)"
		default:
			return "Zotero import attempted"
		}
	case "zotio.collection_filing":
		switch activityDetailString(detail, "status") {
		case "applied":
			return "Filed into Zotero collection"
		case "error":
			return "Zotero collection filing failed"
		case "deferred":
			return "Zotero collection filing deferred until after import"
		default:
			return "Zotero collection filing attempted"
		}
	case "zotio.tag_filing":
		switch activityDetailString(detail, "status") {
		case "applied":
			return "Zotero tags added"
		case "error":
			return "Zotero tagging failed"
		default:
			return "Zotero tagging attempted"
		}
	case "zotio.enrich":
		switch activityDetailString(detail, "status") {
		case "applied":
			return "Zotero metadata enriched"
		case "error":
			return "Zotero metadata enrichment failed"
		default:
			return "Zotero metadata enrichment attempted"
		}
	case "zotio.follow_ups":
		return "Zotero follow-ups checked"
	case "hook.on_ready_dispatched":
		return "On-ready hook attempt recorded"
	case "hook.on_ready":
		if status := activityDetailString(detail, "status"); status != "" {
			return clampActivityText(fmt.Sprintf("On-ready hook ran (%s)", status))
		}
		return "On-ready hook ran"
	case "notify.webhook_failed":
		return "Webhook notification failed"
	case "notify.attempted":
		if count, ok := activityDetailInt64(detail, "count"); ok && count > 1 {
			return clampActivityText(fmt.Sprintf("Notification attempted for %d items", count))
		}
		return "Notification attempted"
	case "notify.held":
		if reason := strings.ReplaceAll(activityDetailString(detail, "reason"), "_", " "); reason != "" {
			return clampActivityText(fmt.Sprintf("Notification held (%s)", reason))
		}
		return "Notification held"
	case "notify.digest":
		if count, ok := activityDetailInt64(detail, "count"); ok && count > 1 {
			return clampActivityText(fmt.Sprintf("Notification digest queued for %d items", count))
		}
		return "Notification digest queued"
	case "artifact.producer":
		producer := strings.ReplaceAll(activityDetailString(detail, "producer"), "_", " ")
		if producer == "" {
			return "Artifact producer recorded"
		}
		if producer == "adapter" && activityDetailString(detail, "basis") == "adapter_receipt" {
			id, version := activityDetailString(detail, "adapter_id"), activityDetailString(detail, "adapter_version")
			if id != "" && version != "" {
				return clampActivityText(fmt.Sprintf("Artifact produced by adapter %s %s", id, version))
			}
		}
		return clampActivityText(fmt.Sprintf("Artifact produced by %s", producer))
	default:
		return clampActivityText(kind)
	}
}

// queueHoldText says what a paper in the browser's queue waits for. The
// reasons are the closed set of protocol.IsQueueHoldReason; an unknown one is
// not shown.
func queueHoldText(reason string) string {
	switch reason {
	case "drive_slot":
		return "Waiting in the browser: other papers are open"
	case "provider_lease":
		return "Waiting for another paper from this publisher to finish"
	case "challenge_cooldown":
		return "Waiting after a security check on this site"
	case "permission":
		return "Waiting for browser permission to open this site"
	case "control":
		return "Waiting: papio has paused automatic work on this site"
	case "engagement":
		return "Waiting for you to open this paper from papio"
	case "offer_missing":
		return "Waiting for a new link to this paper"
	case "session_evidence":
		return "Waiting for proof that your library session works"
	case "session_gate":
		return "Waiting: the browser cannot open a library sign-in page now"
	case "sign_in":
		return "Waiting for a library sign-in that another paper started"
	case "presence":
		return "Waiting for you to return to the browser"
	case "effect_lane":
		return "Waiting for another browser action to finish"
	case "pause":
		return "Waiting: acquisition is paused"
	}
	return "Waiting in the browser queue"
}

func activityDetailString(detail map[string]any, key string) string {
	if detail == nil {
		return ""
	}
	value, ok := detail[key]
	if !ok {
		return ""
	}
	text, ok := value.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(text)
}

func activityDetailInt64(detail map[string]any, key string) (int64, bool) {
	if detail == nil {
		return 0, false
	}
	value, ok := detail[key]
	if !ok {
		return 0, false
	}
	switch number := value.(type) {
	case int:
		return int64(number), true
	case int64:
		return number, true
	case float64:
		if number >= 0 && number <= float64(^uint64(0)>>1) && number == float64(int64(number)) {
			return int64(number), true
		}
	}
	return 0, false
}

func formatActivityBytes(size int64) string {
	if size < 0 {
		return ""
	}
	const unit = 1024
	value := float64(size)
	units := []string{"B", "KB", "MB", "GB", "TB"}
	index := 0
	for value >= unit && index < len(units)-1 {
		value /= unit
		index++
	}
	if index == 0 {
		return fmt.Sprintf("%d B", size)
	}
	return fmt.Sprintf("%.1f %s", value, units[index])
}

// formatActivityAge renders a duration in seconds as a coarse human unit.
func formatActivityAge(seconds int64) string {
	switch {
	case seconds < 90:
		return fmt.Sprintf("%ds", seconds)
	case seconds < 90*60:
		return fmt.Sprintf("%dm", (seconds+30)/60)
	case seconds < 36*3600:
		return fmt.Sprintf("%dh", (seconds+1800)/3600)
	default:
		return fmt.Sprintf("%dd", (seconds+43200)/86400)
	}
}

// StripTerminalControls removes every code point that a terminal emulator
// could interpret as part of a control sequence rather than display text:
// C0 controls (r < 0x20), DEL (0x7f), and the C1 block (0x80-0x9f). C1 matters
// because a UTF-8 xterm decodes U+009B and U+009D as CSI and OSC introducers
// respectively — the same escape-injection primitive as ESC, just reachable
// without an ESC byte in the input. This is the one choke point for any
// string that reaches an operator's terminal or another untrusted-input
// surface; route new callers through it rather than writing a second filter.
func StripTerminalControls(value string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
			return -1
		}
		return r
	}, value)
}

// clampActivityText bounds one summary line; the browser protocol carries it
// inside a frame with a hard size cap and the CLI prints it on one row.
//
// It runs every value through StripTerminalControls before truncating.
// `papio activity` writes this string straight to the operator's terminal,
// and the one attacker-influenced field that reaches it — a browser-reported
// download filename, whose protocol regex forbids only the path separators —
// could otherwise carry ESC (or a raw C1 byte) and inject ANSI/OSC escape
// sequences into that terminal. Stripping at this single choke point also
// keeps any detail field that becomes untrusted later safe by default,
// rather than re-opening the hole silently.
//
// The --json path deliberately does NOT go through this function: it is the
// machine-readable, authoritative form and must preserve the filename byte
// for byte, including any control bytes, so a consumer can recover the exact
// on-disk name. It is terminal-safe by a different mechanism — the CLI's
// printJSON escapes DEL and the C1 block as \uXXXX, which every conformant
// JSON parser decodes back to the original code point, so the value survives
// losslessly while the bytes reaching a terminal cannot introduce a CSI or
// OSC sequence. Do not route --json through StripTerminalControls to close
// that gap: escaping preserves the filename, stripping corrupts it.
func clampActivityText(value string) string {
	value = StripTerminalControls(value)
	runes := []rune(value)
	if len(runes) <= 160 {
		return value
	}
	return string(runes[:157]) + "..."
}
