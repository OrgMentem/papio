// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package api

import (
	"context"
	"encoding/json"

	"papio/internal/accessgap"
	"papio/internal/bootstrap"
	"papio/internal/ipc"
)

// AccessGapsPage is the bounded access_gaps.list_v1 read model.
type AccessGapsPage struct {
	Journals  []accessgap.Journal `json:"journals"`
	Truncated bool                `json:"truncated"`
}

// AccessGapWorksPage is one page of access_gaps.works_v1. Total counts every
// matching work, so a caller that pages can prove it read them all.
type AccessGapWorksPage struct {
	Works []accessgap.Gap `json:"works"`
	Total int             `json:"total"`
}

func listAccessGaps(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		Limit       int  `json:"limit,omitempty"`
		RefusedOnly bool `json:"refused_only,omitempty"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	gaps, rpcErr := accessGapWorks(ctx, system, params.RefusedOnly)
	if rpcErr != nil {
		return nil, rpcErr
	}
	journals := accessgap.Journals(gaps)
	limit := accessgap.EffectiveJournalLimit(params.Limit)
	truncated := len(journals) > limit
	if truncated {
		journals = journals[:limit]
	}
	return marshal(AccessGapsPage{Journals: journals, Truncated: truncated})
}

func listAccessGapWorks(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		Offset      int  `json:"offset,omitempty"`
		RefusedOnly bool `json:"refused_only,omitempty"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	gaps, rpcErr := accessGapWorks(ctx, system, params.RefusedOnly)
	if rpcErr != nil {
		return nil, rpcErr
	}
	start := min(max(params.Offset, 0), len(gaps))
	end := min(start+accessgap.WorksPageMax, len(gaps))
	return marshal(AccessGapWorksPage{Works: gaps[start:end], Total: len(gaps)})
}

func accessGapWorks(ctx context.Context, system *bootstrap.System, refusedOnly bool) ([]accessgap.Gap, *ipc.RPCError) {
	if system == nil || system.Store == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "store is not configured"}
	}
	gaps, err := accessgap.Works(ctx, system.Store, refusedOnly)
	if err != nil {
		_, rpcErr := failure(err)
		return nil, rpcErr
	}
	return gaps, nil
}
