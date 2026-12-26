// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package api

import (
	"context"
	"fmt"
	"testing"

	"papio/internal/accessgap"
	"papio/internal/job"
	"papio/internal/work"
)

func TestAccessGapHandlersPageEveryWork(t *testing.T) {
	system := testSystem(t)
	ctx := context.Background()
	const total = accessgap.WorksPageMax + 1
	for i := range total {
		request := fmt.Sprintf("wr_gap_%03d", i)
		created, err := system.Jobs.CreateRequestForWork(ctx, request, work.Work{DOI: fmt.Sprintf("10.%d/x", 1000+i), Year: 2001}, "", "",
			job.Policy{DesiredVersion: "any"}, nil, job.Attribution{Principal: "test"}, false)
		if err != nil {
			t.Fatal(err)
		}
		reason := job.TerminalReasonNoEntitlement
		if i == 0 {
			reason = job.TerminalReasonNoLegalCandidates
		}
		if _, err := system.Store.DB().ExecContext(ctx, `UPDATE jobs SET state = 'unavailable', terminal_reason = ? WHERE id = ?`, string(reason), created.JobID); err != nil {
			t.Fatal(err)
		}
	}
	router := Router(system)
	seen := map[string]bool{}
	for _, offset := range []int{0, accessgap.WorksPageMax, total + 5, -1} {
		var page AccessGapWorksPage
		if rpcErr := callMethod(t, router, "access_gaps.works_v1", map[string]any{"offset": offset}, &page); rpcErr != nil {
			t.Fatal(rpcErr)
		}
		if page.Total != total || page.Works == nil {
			t.Fatalf("offset %d: total = %d, works = %v", offset, page.Total, page.Works)
		}
		if offset > total && len(page.Works) != 0 {
			t.Fatalf("offset past the end returned %d works", len(page.Works))
		}
		for _, gap := range page.Works {
			seen[gap.JobID] = true
		}
	}
	if len(seen) != total {
		t.Fatalf("pages covered %d works, want %d", len(seen), total)
	}
	var list AccessGapsPage
	if rpcErr := callMethod(t, router, "access_gaps.list_v1", map[string]any{"limit": 3}, &list); rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if len(list.Journals) != 3 || !list.Truncated {
		t.Fatalf("list = %d journals, truncated %v; want 3, true", len(list.Journals), list.Truncated)
	}
	var refused AccessGapWorksPage
	if rpcErr := callMethod(t, router, "access_gaps.works_v1", map[string]any{"refused_only": true}, &refused); rpcErr != nil || refused.Total != total-1 {
		t.Fatalf("refused only = %d, %v; want %d", refused.Total, rpcErr, total-1)
	}
	for _, method := range []string{"access_gaps.list_v1", "access_gaps.works_v1"} {
		if rpcErr := callMethod(t, router, method, map[string]any{"unknown": 1}, nil); rpcErr == nil {
			t.Fatalf("%s accepted an unknown parameter", method)
		}
	}
	detachStore(t, system)
	for _, method := range []string{"access_gaps.list_v1", "access_gaps.works_v1"} {
		if rpcErr := callMethod(t, router, method, map[string]any{}, nil); rpcErr == nil || rpcErr.Code != "precondition_failed" {
			t.Fatalf("%s without a store = %+v", method, rpcErr)
		}
	}
}
