// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"papio/internal/api"

	"papio/internal/config"
	"papio/internal/doctor"
	"papio/internal/ownershipsnapshot"
	"papio/internal/update"
	"papio/internal/zotio"
)

var errDoctorFailed = errors.New("doctor found failing checks")

type doctorReadinessRunner func(context.Context, config.Config) doctor.Report

func defaultDoctorDependencies(opt *options) doctor.IntegrationDependencies {
	return doctor.IntegrationDependencies{
		CLIVersion: api.Version,
		LoadConfig: opt.loadConfig,
		DaemonStatus: func(ctx context.Context, _ config.Config) (doctor.DaemonStatus, error) {
			var status doctor.DaemonStatus
			if err := opt.callExisting(ctx, "ping", struct{}{}, &status); err != nil {
				return doctor.DaemonStatus{}, err
			}
			return status, nil
		},
		ManifestDir: func(config.Config) (string, error) {
			return defaultManifestDir()
		},
		FirefoxDir: func(config.Config) (string, error) {
			return defaultFirefoxManifestDir()
		},
		ReadFile: os.ReadFile,
		// Follows the symlink; false when the host executable it points at is gone.
		HostExecutableResolves: func(execPath string) bool {
			_, err := os.Stat(execPath)
			return err == nil
		},
		// Runs the host binary the manifest names, so a symlink pointing at an
		// older copy is reported rather than assumed current. Bounded: doctor
		// must never hang on a wedged executable.
		HostExecutableVersion: func(ctx context.Context, execPath string) (string, error) {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			out, err := exec.CommandContext(ctx, execPath, "--version").Output()
			if err != nil {
				return "", err
			}
			return strings.TrimPrefix(strings.TrimSpace(string(out)), "papio "), nil
		},
		ZotioPreflight: func(ctx context.Context, cfg config.Config) (*zotio.PreflightResult, error) {
			return zotio.New(cfg.Zotio).Preflight(ctx)
		},
		CheckUpdates: func(ctx context.Context, cfg config.Config) *update.Info {
			return update.New(cfg.DataDir).Check(ctx)
		},
		CheckZotioUpdates: func(ctx context.Context, cfg config.Config) *update.Info {
			return update.NewZotio(cfg.DataDir).Check(ctx)
		},
		LibrarySources: probeLibrarySources,
		DaemonService: func(ctx context.Context, cfg config.Config) (doctor.DaemonServiceStatus, error) {
			return probeDaemonService(ctx, opt, cfg)
		},
	}
}

// probeLibrarySources reads each configured holdings source for diagnostics.
// It builds throwaway providers rather than asking the daemon, because the
// sources are local files and no existing RPC result can carry the answer
// without breaking an older CLI (see AGENTS.md on the fail-closed IPC layer).
// The cost is re-reading the exports, which is acceptable for a command a user
// runs deliberately.
func probeLibrarySources(ctx context.Context, cfg config.Config) ([]doctor.LibrarySourceStatus, error) {
	statuses := make([]doctor.LibrarySourceStatus, 0, len(cfg.Library.Sources))
	for _, source := range cfg.Library.Sources {
		provider, err := ownershipsnapshot.NewProviderWithDataDir(source, time.Now, cfg.DataDir)
		if err != nil {
			statuses = append(statuses, doctor.LibrarySourceStatus{Name: source.Name, FailureCode: "not_configured"})
			continue
		}
		// A lookup with no queries still refreshes the index and reports health,
		// which is exactly the diagnostic we want and costs no matching.
		_, health := provider.Lookup(ctx, nil)
		// The probe is throwaway: stop an exporter a timed-out lookup left running.
		if closer, ok := provider.(io.Closer); ok {
			_ = closer.Close()
		}
		statuses = append(statuses, doctor.LibrarySourceStatus{
			Name:        health.Name,
			Complete:    health.Complete,
			EntryCount:  health.EntryCount,
			LastSuccess: health.LastSuccess,
			FailureCode: health.FailureCode,
		})
	}
	return statuses, nil
}

func daemonReadinessDoctor(opt *options, daemonErr *error) doctorReadinessRunner {
	return func(ctx context.Context, _ config.Config) doctor.Report {
		// A reused command tree (the in-process MCP root) runs doctor many
		// times; a transient failure must not outlive its own run.
		*daemonErr = nil
		var report doctor.Report
		if err := opt.callExisting(ctx, "doctor.run", struct{}{}, &report); err != nil {
			// RunIntegration will render the daemon failure and its single
			// dependent-check skip. Do not add local checks that would obscure it.
			*daemonErr = err
			return doctor.Report{OK: true}
		}
		return report
	}
}

func newDoctorCommand(opt *options) *cobra.Command {
	deps := defaultDoctorDependencies(opt)
	diagnose := deps.DaemonStatus
	var readinessErr error
	deps.DaemonStatus = func(ctx context.Context, cfg config.Config) (doctor.DaemonStatus, error) {
		if readinessErr != nil {
			return doctor.DaemonStatus{}, readinessErr
		}
		return diagnose(ctx, cfg)
	}
	return newDoctorCommandWithDependencies(opt, deps, daemonReadinessDoctor(opt, &readinessErr))
}

func newDoctorCommandWithDependencies(opt *options, deps doctor.IntegrationDependencies, readiness doctorReadinessRunner) *cobra.Command {
	var unattended bool
	command := &cobra.Command{
		Use:         "doctor",
		Short:       "Check acquisition readiness and local integrations",
		Annotations: map[string]string{"mcp:read-only": "true"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			report := runDoctor(cmd.Context(), deps, readiness)
			if unattended {
				checkUnattended(cmd.Context(), opt, &report)
			}
			if opt.jsonOutput {
				if err := opt.printJSON(report); err != nil {
					return err
				}
			} else if err := renderDoctorReport(opt.out, report); err != nil {
				return err
			}
			if !report.OK {
				return errDoctorFailed
			}
			return nil
		},
	}
	command.Flags().BoolVar(&unattended, "unattended", false, "also check the drive, library sign-in, site access and automatic Zotero delivery")
	return command
}

func checkUnattended(ctx context.Context, opt *options, report *doctor.Report) {
	for _, check := range report.Checks {
		if (check.Name == "daemon" || check.Name == "config") && check.Status == doctor.Fail {
			return // The integration report already explains why the daemon is unavailable.
		}
	}
	const method = "doctor.unattended_v1"
	var extra doctor.Report
	if err := opt.callExisting(ctx, method, struct{}{}, &extra); err != nil {
		fix := "check the daemon log and retry 'papio doctor --unattended'"
		if isUnknownMethod(err) {
			fix = daemonUpgradeRequired(method).Error()
		}
		extra = doctor.Report{Checks: []doctor.Check{{
			Name: "unattended", Status: doctor.Fail, Detail: "cannot check unattended acquisition", Remediation: fix,
		}}}
	}
	report.OK = report.OK && extra.OK
	report.Checks = append(report.Checks, extra.Checks...)
}

func runDoctor(ctx context.Context, deps doctor.IntegrationDependencies, readiness doctorReadinessRunner) doctor.Report {
	readinessReport := doctor.Report{OK: true}
	if deps.LoadConfig != nil && readiness != nil {
		cfg, err := deps.LoadConfig()
		if err == nil {
			readinessReport = readiness(ctx, cfg)
		}
	}
	integrationReport := doctor.RunIntegration(ctx, deps)
	for i := range integrationReport.Checks {
		check := &integrationReport.Checks[i]
		if check.Name == "daemon" && check.Status == doctor.Fail &&
			strings.Contains(check.Detail, "not running or unreachable") {
			check.Remediation = "run 'papio jobs list' to start the daemon automatically, then retry 'papio doctor'"
		}
	}
	return doctor.Report{
		OK:     readinessReport.OK && integrationReport.OK,
		Checks: append(readinessReport.Checks, integrationReport.Checks...),
	}
}

const browserProfileHint = "Run 'papio browser sessions' to check the active profile. To switch, run 'papio browser use <id>'."

func renderDoctorReport(out io.Writer, report doctor.Report) error {
	for _, check := range report.Checks {
		if _, err := fmt.Fprintf(out, "%-4s  %-24s %s\n", strings.ToUpper(check.Status), check.Name, check.Detail); err != nil {
			return err
		}
		if check.Name == "extension" && check.Status == doctor.Pass && check.Remediation != "" {
			if _, err := fmt.Fprintln(out, "      tip:", browserProfileHint); err != nil {
				return err
			}
		} else if check.Remediation != "" {
			if _, err := fmt.Fprintf(out, "      fix: %s\n", check.Remediation); err != nil {
				return err
			}
		}
	}
	return nil
}
