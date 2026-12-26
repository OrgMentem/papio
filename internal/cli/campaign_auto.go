// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"papio/internal/api"
	"papio/internal/campaign"
	"papio/internal/ipc"
	"papio/internal/store"

	"github.com/spf13/cobra"
)

// campaignCommandPath resolves a campaign argument to an existing manifest.
func campaignCommandPath(opt *options, id string) (string, error) {
	cfg, err := opt.loadConfig()
	if err != nil {
		return "", err
	}
	path, err := campaignPath(cfg.DataDir, id)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("campaign %q not found in %s; ids look like campaign_… (run `papio campaign list` to see them)", id, filepath.Dir(path))
	}
	return path, nil
}

// campaignDaemonCall asks the daemon, which is the one that would submit. An
// older daemon never advances a campaign, so there is no fallback.
func campaignDaemonCall(ctx context.Context, opt *options, method, id string) (*campaign.Status, error) {
	var status campaign.Status
	if err := opt.call(ctx, method, api.CampaignParams{CampaignID: id}, &status); err != nil {
		return nil, outdatedDaemon(err)
	}
	return &status, nil
}

// outdatedDaemon says what to do when the running daemon predates a method.
func outdatedDaemon(err error) error {
	var remote *ipc.RemoteError
	if errors.As(err, &remote) && remote.Code == "unknown_method" {
		return errors.New("the running daemon cannot advance campaigns; run 'papio daemon stop', then repeat this command")
	}
	return err
}

// startCampaign records the approval that lets the daemon submit campaign id. A
// command reading another library's configuration must not approve it, even
// when its daemon's socket is shared.
func startCampaign(ctx context.Context, opt *options, id string) (*campaign.Status, error) {
	path, err := campaignCommandPath(opt, id)
	if err != nil {
		return nil, err
	}
	cfg, err := opt.loadConfig()
	if err != nil {
		return nil, err
	}
	manifest, err := campaign.Load(path, id)
	if err != nil {
		return nil, err
	}
	if manifest.NextChunk() >= 0 {
		if err := campaign.PolicyMatches(cfg, manifest); err != nil {
			return nil, err
		}
	}
	return campaignDaemonCall(ctx, opt, "campaigns.start_v1", id)
}

func printCampaignStatus(opt *options, status *campaign.Status) error {
	mode := "manual"
	if status.AutoAdvance {
		mode = "started"
	}
	prose := fmt.Sprintf("Campaign %s (%s): %s. %d/%d chunks submitted; %d of %d jobs finished, %d active, %d waiting for you.\n%s.",
		status.CampaignID, mode, status.State, status.Submission.ChunksAcknowledged, status.Submission.Chunks,
		status.Acquisition.Finished, status.Acquisition.Jobs, status.Acquisition.Active, status.Acquisition.Waiting, status.Detail)
	if status.LastError != "" {
		prose += fmt.Sprintf("\nLast error: %s (next attempt %s)", store.StripTerminalControls(status.LastError), status.NextAttemptAt)
	}
	return opt.printResult(status, "%s", prose)
}

func newCampaignStartCommand(opt *options) *cobra.Command {
	return &cobra.Command{
		Use:   "start <id>",
		Short: "Approve the campaign once: the daemon submits its remaining chunks as the 50-active-work window frees",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			status, err := startCampaign(cmd.Context(), opt, args[0])
			if err != nil {
				return err
			}
			return printCampaignStatus(opt, status)
		},
	}
}

func newCampaignStatusCommand(opt *options) *cobra.Command {
	return &cobra.Command{
		Use:         "status <id>",
		Short:       "Show whether the campaign is ready, waiting for capacity, paused, retrying, blocked by changed configuration, or all submitted",
		Args:        cobra.ExactArgs(1),
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := campaignCommandPath(opt, args[0]); err != nil {
				return err
			}
			status, err := campaignDaemonCall(cmd.Context(), opt, "campaigns.status_v1", args[0])
			if err != nil {
				return err
			}
			return printCampaignStatus(opt, status)
		},
	}
}

func newCampaignStopCommand(opt *options) *cobra.Command {
	return &cobra.Command{
		Use:   "stop <id>",
		Short: "Withdraw the start approval; submitted jobs continue and manual runs stay available",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path, err := campaignCommandPath(opt, args[0])
			if err != nil {
				return err
			}
			// Like pause, this needs no daemon, so it works while one is down.
			unlock, err := lockPendingCredentials(path + ".lock")
			if err != nil {
				return err
			}
			defer unlock()
			manifest, err := campaign.Load(path, args[0])
			if err != nil {
				return err
			}
			manifest.AutoAdvance = nil
			if err := campaign.Write(filepath.Dir(filepath.Dir(path)), manifest); err != nil {
				return err
			}
			return opt.printResult(manifest, "Campaign %s stopped: the daemon submits no further chunks.", manifest.ID)
		},
	}
}
