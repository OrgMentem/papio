// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"slices"

	"papio/internal/protocol"
)

func adapterReceiptNegotiated(version string, features []string) bool {
	return compareVersion(version, WideHelloAckMinExtensionVersion) >= 0 &&
		slices.Contains(features, effectPermitFeature) && slices.Contains(features, protocol.AdapterDownloadReceiptFeature)
}

// The caller holds b.mu. Recheck the host too: a feature in the extension's
// hello alone does not establish that the session negotiated the new shape.
func (b *Bridge) adapterReceiptCapable(sessionID string) bool {
	holder := b.arbitration.holderSession()
	return holder != nil && holder.ID == sessionID && !holder.Outdated && !b.materializationGenerationUnavailable.Load() &&
		adapterReceiptNegotiated(holder.ExtensionVersion, holder.Features) &&
		slices.Contains(b.hostDeclared[sessionID].features, protocol.AdapterDownloadReceiptFeature)
}

type verifiedAdapterReceipt struct {
	receipt       *protocol.AdapterDownloadReceipt
	attempt       int64
	completionSeq int64
}

// verifyAdapterReceipt checks observation evidence only. An offered epoch
// scopes a packaged plan to the current handoff. It never starts a drive,
// settles a permit or changes whether adoption can proceed. The caller holds
// b.mu and has just appended the ordinary download_complete event.
func (b *Bridge) verifyAdapterReceipt(ctx context.Context, sessionID, jobID string, p *protocol.DownloadCompletePayload) *verifiedAdapterReceipt {
	r := p.AdapterReceipt
	if r == nil || p.Producer != nil || !b.adapterReceiptCapable(sessionID) ||
		r.BrowserHolderGeneration != b.arbitration.generation() ||
		b.arbitration.holderSession().AdapterVersions[r.AdapterID] != r.AdapterVersion ||
		downloadGUID.MatchString(p.Filename) != (b.hostDeclared[sessionID].spool != nil) {
		return nil
	}
	events, err := b.jobs.Events(ctx, jobID)
	if err != nil {
		return nil
	}
	attempt, start := int64(1), 0
	for i, event := range events {
		if event["kind"] == "job.retry_requested" {
			attempt++
			start = i + 1
		}
	}
	window := events[start:]
	tuple := providerDriveEpochKey(r.DriveAttemptID, r.Ordinal, "generic", r.Revision)
	current, started, applied, superseded, domain := providerDriveEpochState(window, tuple)
	if current != tuple || started || applied || superseded || domain == "" ||
		b.controlSuppression(domain, r.AdapterID+"@"+r.AdapterVersion, nil) != "" {
		return nil
	}
	if ok, err := b.providerDriveEpochAuthorized(ctx, jobID, domain); err != nil || !ok {
		return nil
	}
	// One start and one completion, in order, under the same offer and
	// holder. Neither the download ID nor the unique basename may be reused.
	var seenStart bool
	var seq int64
	for _, event := range window {
		switch event["kind"] {
		case "browser.provider_drive_epoch_offered":
			if seenStart {
				return nil
			}
		case "browser.download_started", "browser.download_complete":
			d, _ := event["detail"].(map[string]any)
			sameID := int64(intDetail(d, "download_id")) == p.DownloadID
			sameName := stringDetail(d, "filename") == p.Filename
			if !sameID && !sameName {
				continue
			}
			if !sameID || !sameName || seq != 0 {
				return nil
			}
			if event["kind"] == "browser.download_started" {
				if seenStart || int64(intDetail(d, "browser_holder_generation")) != r.BrowserHolderGeneration {
					return nil
				}
				seenStart = true
			} else {
				if !seenStart || int64(intDetail(d, "size_bytes")) != p.SizeBytes {
					return nil
				}
				seq, _ = event["seq"].(int64)
			}
		}
	}
	if seq == 0 {
		return nil
	}
	return &verifiedAdapterReceipt{receipt: r, attempt: attempt, completionSeq: seq}
}
