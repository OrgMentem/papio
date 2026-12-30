// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package app

import (
	"papio/internal/job"
	"papio/internal/resolver"
)

// The downloader uses the exact live URL and headers. Never fold credentials,
// file-specific identity evidence or a previous operator decision into another
// source's review. Source metadata stays on each candidate and its own seed.
type reviewRequest struct {
	url, mime string
}

func publicReviewRequest(stored *job.Candidate, c resolver.Candidate) (reviewRequest, bool) {
	if c.AccessBasis != resolver.AccessOpen || len(c.RequestHeaders) != 0 ||
		c.ISBNBinding != nil || stored.ReviewOverride || c.CostUSD != 0 || stored.CostUSD != 0 {
		return reviewRequest{}, false
	}
	// The source's version label affects rank and filing, not the HTTP
	// request or validation target. Never copy that label between sources.
	return reviewRequest{c.URL, c.ExpectedMIME}, true
}

// A URL can serve different PDFs even seconds apart. Only elide a third
// equivalent request after two independent validations agree. Any disagreement
// leaves all remaining sources eligible for the rest of the pass.
type reviewObservation struct {
	digest    string
	uncertain bool
	repeated  bool
	varied    bool
}

func (o reviewObservation) observe(digest string, review *candidateIdentityReview) reviewObservation {
	// A rejection or a review of rewritten bytes cannot establish that
	// every download produced the same file and the same review.
	if o.varied || review == nil || digest == "" || digest != review.binding.QuarantineSHA256 {
		return reviewObservation{varied: true}
	}
	if o.digest == "" {
		return reviewObservation{digest: digest, uncertain: review.uncertain}
	}
	o.repeated = o.digest == digest && o.uncertain == review.uncertain
	o.varied = !o.repeated
	return o
}
