// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"encoding/json"

	"papio/internal/app"
	"papio/internal/bootstrap"
	"papio/internal/ipc"
	"papio/internal/job"
	"papio/internal/protocol"
)

// JobDiagnosisV3 adds the job's place in the scheduler's queue. The v1 and v2
// results stay as they are for strict older clients.
type JobDiagnosisV3 struct {
	job.DiagnosisV2
	// Queue is absent for a job that waits on a person or has ended.
	Queue *job.QueueStatus `json:"queue,omitempty"`
}

func diagnoseJobV3(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	return diagnoseJobWithProjection(ctx, raw, system, 3)
}

// QueueSummaryResult is the jobs.queue_v1 result: every class, first served
// first.
type QueueSummaryResult struct {
	Classes []job.QueueClassSummary `json:"classes"`
}

func queueSummary(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	if err := ipc.DecodeParams(raw, &struct{}{}); err != nil {
		return badParams(err)
	}
	classes, err := system.Jobs.QueueSummary(ctx)
	if err != nil {
		return failure(err)
	}
	return marshal(QueueSummaryResult{Classes: classes})
}

// acquireSubmitBatchParams carries one work of a batch. The method name, not a
// param, tells the daemon that the work is part of a batch: the ratified
// single-work methods are frozen, and a caller must not choose its own class
// (ADR-0032).
type acquireSubmitBatchParams struct {
	Request    protocol.WorkRequest `json:"request"`
	AutoImport *bool                `json:"auto_import,omitempty"`
	Consumer   string               `json:"consumer,omitempty"`
}

func submitBatchMember(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params acquireSubmitBatchParams
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	return submitted(ctx, system, params.Request, app.SubmitOptions{
		AutoImport: params.AutoImport,
		Consumer:   params.Consumer,
		QueueClass: job.QueueNormal,
	})
}
