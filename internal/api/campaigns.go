// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"encoding/json"
	"errors"

	"papio/internal/bootstrap"
	"papio/internal/campaign"
	"papio/internal/config"
	"papio/internal/daemon"
	"papio/internal/ipc"
)

// CampaignParams names one staged campaign.
type CampaignParams struct {
	CampaignID string `json:"campaign_id"`
}

// campaignCaller sends a campaign's own calls through the same handlers a
// manual run reaches over the socket.
type campaignCaller func(context.Context, string, any, any) error

func (c campaignCaller) Call(ctx context.Context, method string, params, result any) error {
	return c(ctx, method, params, result)
}

func newCampaignService(system *bootstrap.System) *campaign.Service {
	service := &campaign.Service{Caller: campaignCaller(InProcessCaller(system)), Config: system.Config}
	if path := system.Config.Path; path != "" {
		service.LoadConfig = func() (config.Config, error) { return config.Load(path) }
	}
	return service
}

// AttachCampaignAdvancer makes the system's scheduler submit the remaining
// chunks of started campaigns. The daemon command calls it before the
// scheduler runs; an embedded system (the MCP server, init) runs no scheduler
// and so never advances one. It lives here, not in bootstrap, because a chunk
// is submitted through this package's handlers.
func AttachCampaignAdvancer(system *bootstrap.System) {
	runners, ok := system.Scheduler.Config.Maintenance.(daemon.MaintenanceRunners)
	if !ok && system.Scheduler.Config.Maintenance != nil {
		runners = daemon.MaintenanceRunners{system.Scheduler.Config.Maintenance}
	}
	system.Scheduler.Config.Maintenance = append(runners, newCampaignService(system))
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
