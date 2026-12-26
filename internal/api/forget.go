// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"papio/internal/bootstrap"
	"papio/internal/ipc"
	"papio/internal/job"
)

func forgetJob(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		JobID     string `json:"job_id"`
		Confirmed bool   `json:"confirmed"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	params.JobID = strings.TrimSpace(params.JobID)
	switch {
	case params.JobID == "":
		return badParams(errors.New("job_id is required"))
	case !params.Confirmed:
		return badParams(errors.New("forget requires confirmed=true; it cannot be undone"))

	}
	if system == nil || system.App == nil || system.Jobs == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "job store is not configured"}
	}
	result, err := system.App.ForgetJob(ctx, params.JobID, job.ForgetOptions{})
	if err != nil {
		return jobFailure(err, params.JobID)
	}
	releaseCaptureLeaseAfterCommit(ctx, system, params.JobID)
	return marshal(result)
}
