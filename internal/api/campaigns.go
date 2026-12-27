// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"papio/internal/bootstrap"
	"papio/internal/campaign"
	"papio/internal/config"
	"papio/internal/daemon"
	"papio/internal/ipc"
	"papio/internal/job"
)

// CampaignParams names one staged campaign.
type CampaignParams struct {
	CampaignID string `json:"campaign_id"`
}

// campaignCaller sends a campaign's own calls through the same handlers a
// manual run reaches over the socket, under the same default principal.
type campaignCaller struct{ router ipc.Router }

func (c campaignCaller) Call(ctx context.Context, method string, params, result any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	response, rpcErr := c.router.Handle(ctx, ipc.Request{Method: method, Params: raw})
	if rpcErr != nil {
		return rpcErr
	}
	return json.Unmarshal(response, result)
}

func newCampaignService(system *bootstrap.System) *campaign.Service {
	service := &campaign.Service{Caller: campaignCaller{Router(system)}, Config: system.Config, Store: system.Store}
	if path := system.Config.Path; path != "" {
		service.LoadConfig = func() (config.Config, error) { return config.Load(path) }
	}
	return service
}

// AttachCampaignAdvancer makes the system's scheduler submit the remaining
// chunks of started campaigns. The daemon command calls it before the
// scheduler runs; a system embedded in another command (init) runs no scheduler
// and so never advances one. It lives here, not in bootstrap, because a chunk
// is submitted through this package's handlers.
func AttachCampaignAdvancer(system *bootstrap.System) {
	runners, ok := system.Scheduler.Config.Maintenance.(daemon.MaintenanceRunners)
	if !ok && system.Scheduler.Config.Maintenance != nil {
		runners = daemon.MaintenanceRunners{system.Scheduler.Config.Maintenance}
	}
	service := newCampaignService(system)
	service.Paused = system.Pause.Paused
	system.Scheduler.Config.Maintenance = append(runners, service)
}

// jobStates reads the states of one bounded page of jobs, for a campaign whose
// works are too many to fetch one by one.
func jobStates(ctx context.Context, raw json.RawMessage, system *bootstrap.System) ([]byte, *ipc.RPCError) {
	var params struct {
		JobIDs []string `json:"job_ids"`
	}
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if len(params.JobIDs) > job.StatesLimit {
		return badParams(fmt.Errorf("job_ids holds at most %d ids", job.StatesLimit))
	}
	states, err := system.Jobs.States(ctx, params.JobIDs)
	if err != nil {
		return failure(err)
	}
	return marshal(struct {
		States map[string]string `json:"states"`
	}{states})
}

func campaignCall(ctx context.Context, raw json.RawMessage, system *bootstrap.System, call func(*campaign.Service, context.Context, string) (*campaign.Status, error)) ([]byte, *ipc.RPCError) {
	var params CampaignParams
	if err := ipc.DecodeParams(raw, &params); err != nil {
		return badParams(err)
	}
	if system == nil {
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: "campaigns are not configured"}
	}
	status, err := call(newCampaignService(system), ctx, params.CampaignID)
	switch {
	case err == nil:
		return marshal(status)
	case errors.Is(err, campaign.ErrInvalidID):
		return badParams(err)
	case errors.Is(err, campaign.ErrNotFound):
		return nil, &ipc.RPCError{Code: "not_found", Message: err.Error()}
	case errors.Is(err, campaign.ErrPolicyChanged):
		return nil, &ipc.RPCError{Code: "precondition_failed", Message: err.Error()}
	case errors.Is(err, campaign.ErrBusy):
		return nil, &ipc.RPCError{Code: "conflict", Message: err.Error()}
	default:
		return failure(err)
	}
}
