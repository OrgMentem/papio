// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"unicode/utf8"

	"papio/internal/app"
	"papio/internal/job"
	"papio/internal/protocol"
	"papio/internal/typedid"
	"papio/internal/work"
)

// workAcquireFeature gates work_acquire: a work the user named by typing or
// pasting an identifier in the browser, not the page in front of them. It
// follows the 32nd feature, so only wide peers receive it.
const workAcquireFeature = protocol.WorkAcquireFeature

// maxWorkIdentifierRunes is the protocol's bound on one named identifier.
const maxWorkIdentifierRunes = 512

// workAcquire queues one user-named work. Every refusal is an error ack: a
// mistyped identifier must not end the browser session.
func (b *Bridge) workAcquire(ctx context.Context, payload *protocol.WorkAcquirePayload) ([]json.RawMessage, error) {
	ack := protocol.WorkAcquireAckPayload{RequestID: payload.RequestID}
	request, kind, value, err := workAcquireRequest(payload)
	if err == nil {
		ack.JobID, ack.Outcome, err = b.submitBrowserWork(ctx, request, kind, value, app.SubmitOptions{AutoImport: payload.AutoImport})
	}
	if err != nil {
		ack.JobID, ack.Outcome = "", ""
		// JSON encoding replaces a rune cut by the byte bound.
		ack.Error = truncate(err.Error(), 1000)
	} else {
		ack.Duplicate = ack.Outcome != "submitted"
		if kind != "" {
			ack.Work = kind + ":" + value
		}
	}
	frame, err := b.frame(protocol.MsgWorkAcquireAck, "", ack)
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

// workAcquireRequest builds the ordinary work request, and names the canonical
// identifier that duplicate detection keys on. Both are empty for a work named
// only by its title, which matches no other job (liveJobForCanonicalWork).
func workAcquireRequest(payload *protocol.WorkAcquirePayload) (request protocol.WorkRequest, kind, value string, err error) {
	ids := payload.Identifiers
	if payload.Input != "" {
		ids, err = typedid.Classify(payload.Input)
		var unknown *typedid.UnknownSchemeError
		if errors.As(err, &unknown) {
			err = errors.New("papio cannot tell which kind of identifier this is. Put doi:, pmid:, pmcid:, arxiv:, isbn: or openalex: in front of it")
		}
		if err != nil {
			return request, "", "", err
		}
	}
	title := strings.TrimSpace(payload.Title)
	// With an identifier the title is optional, and one a WorkRequest would
	// refuse is left out, as for page_acquire.
	if ids != nil {
		title = usableTitle(title)
	}
	request = protocol.WorkRequest{
		SchemaVersion:  protocol.WorkRequestSchemaVersion,
		DesiredVersion: "any",
		Title:          title,
		Authors:        payload.Authors,
		Year:           payload.Year,
		Collection:     cmp.Or(strings.TrimSpace(payload.Collection), strings.TrimSpace(payload.Label)),
	}
	if ids != nil {
		normalized, err := normalizeIdentifierSet(*ids)
		if err != nil {
			return request, "", "", err
		}
		request.Identifiers = &normalized
		canonical := work.Work{
			DOI: normalized.DOI, PMID: normalized.PMID, PMCID: normalized.PMCID, ArXiv: normalized.ArXiv,
			ISBN: normalized.ISBN, OpenAlex: normalized.OpenAlex,
		}
		// The same key liveJobForCanonicalWork uses.
		kind, value, _ = strings.Cut(canonical.Describe(), ":")
		// Refuse before the job exists what work_acquire_ack.work cannot name:
		// an invalid outbound frame ends the browser session.
		if utf8.RuneCountInString(value) > maxWorkIdentifierRunes {
			return request, "", "", fmt.Errorf("this %s identifier is longer than %d characters", kind, maxWorkIdentifierRunes)
		}
	}
	// The whole request is the convergence key: a title-only work has no
	// canonical identifier, so this is what makes a repeated Enter one job.
	identity, err := json.Marshal(struct {
		Request    protocol.WorkRequest
		AutoImport *bool
	}{request, payload.AutoImport})
	if err != nil {
		return request, "", "", err
	}
	sum := sha256.Sum256(identity)
	request.RequestID = "work_acquire_" + hex.EncodeToString(sum[:])
	return request, kind, value, nil
}

func normalizeIdentifierSet(ids protocol.Identifiers) (protocol.Identifiers, error) {
	for _, item := range []struct {
		field     *string
		normalize func(string) (string, error)
	}{
		{&ids.DOI, work.NormalizeDOI},
		{&ids.PMID, work.NormalizePMID},
		{&ids.PMCID, work.NormalizePMCID},
		{&ids.ArXiv, work.NormalizeArXiv},
		{&ids.ISBN, work.NormalizeISBN},
		{&ids.OpenAlex, work.NormalizeOpenAlex},
	} {
		if *item.field == "" {
			continue
		}
		normalized, err := item.normalize(*item.field)
		if err != nil {
			return ids, err
		}
		*item.field = normalized
	}
	return ids, nil
}

// submitBrowserWork is the one submission path for a work a person requested in
// the browser, from the current page or by identifier. kind and value name the
// canonical identifier for duplicate detection; an empty kind skips it.
func (b *Bridge) submitBrowserWork(ctx context.Context, request protocol.WorkRequest, kind, value string, options app.SubmitOptions) (jobID, outcome string, err error) {
	if kind != "" {
		liveJobID, validatedJobID, _, err := b.canonicalJobStatus(ctx, kind, value)
		if err != nil {
			return "", "", err
		}
		if liveJobID != "" {
			// The reader asked for this paper now, whatever queued it first.
			if err := b.jobs.RaiseQueueClass(ctx, liveJobID, job.QueueInteractive); err != nil {
				log.Printf("papio: raise queue class for job %s: %v", liveJobID, err)
			}
			return liveJobID, "already_queued", nil
		}
		if validatedJobID != "" {
			return validatedJobID, "already_validated", nil
		}
	}
	// The browser session ID is in-memory transport state, not durable user
	// identity. Persist the explicit unknown principal until a durable,
	// non-secret multi-user identity is available at this boundary.
	// One paper a person asked for now; joining a live job raises its class.
	options.QueueClass = job.QueueInteractive
	result, err := b.svc.SubmitWithOptionsAs(b.routingContext(ctx), job.PrincipalUnknown, request, options)
	if err != nil {
		return "", "", err
	}
	if result.Existing {
		return result.JobID, "already_queued", nil
	}
	// The preflight cannot close the window between itself and the submit: another
	// route can reach ready/imported in between, and canonical dedupe skips
	// terminal states so `Existing` never reports it. Recheck rather than claim a
	// bare "submitted" about a paper papio has already validated.
	//
	// The newly created job is still returned and still legitimate — papio
	// supports re-acquisition, and `liveJobForCanonicalWork` skipping terminals
	// is what makes that possible. Only the OUTCOME is corrected, so the
	// researcher learns papio already holds a validated copy.
	if kind != "" {
		if _, revalidated, _, statusErr := b.canonicalJobStatus(ctx, kind, value); statusErr == nil && revalidated != "" {
			return result.JobID, "already_validated", nil
		}
	}
	return result.JobID, "submitted", nil
}
