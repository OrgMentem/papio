// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package api

import (
	"context"
	"fmt"
	"slices"
	"time"

	"papio/internal/bootstrap"
	"papio/internal/browser"
	"papio/internal/config"
	"papio/internal/doctor"
	"papio/internal/drive"
	"papio/internal/job"
	"papio/internal/store"
)

// This opt-in report tests unattended institutional access, not OA-only setup.
// Never open a tab, change a pause, request access or attempt a library write.
func unattendedReport(ctx context.Context, system *bootstrap.System) doctor.Report {
	cfg := system.RunningConfig()
	report := doctor.Report{OK: true}
	add := func(name, status, detail, fix string) {
		report.Checks = append(report.Checks, doctor.Check{Name: name, Status: status, Detail: detail, Remediation: fix})
		if status == doctor.Fail {
			report.OK = false
		}
	}
	if cfg.AccessMode != config.ModeDelegated {
		add("delegation", doctor.Fail, "the default access mode does not authorize unattended library access", "review delegated access before changing access_mode in config.toml")
	} else {
		add("delegation", doctor.Declared, "delegated access is the default for new jobs", "")
	}
	status, err := system.Drive.Status(ctx)
	if err != nil {
		add("drive", doctor.Fail, "cannot read the drive state", "run 'papio drive status'")
	} else {
		if slices.Contains(status.Blockers, drive.BlockSystemPaused) {
			add("acquisition", doctor.Fail, "acquisition is paused", "review 'papio status' before running 'papio resume'")
		}
		switch {
		case !status.Enabled:
			add("drive", doctor.Fail, "automatic browser opens are off", "to opt in, set drive.enabled = true and run 'papio config reload'")
		case status.PausedReason == drive.PauseSignIn || (!status.Paused && slices.Contains(status.Blockers, drive.BlockPaused)):
			add("drive", doctor.Fail, "the drive needs a library sign-in", "sign in through the library tab and check 'papio drive status'")
		case status.Paused:
			add("drive", doctor.Fail, "paced opens are paused", "review 'papio drive status' before running 'papio drive resume'")
		case slices.Contains(status.Blockers, drive.BlockSignInPending):
			add("drive", doctor.Fail, "a sign-in is in progress", "finish signing in through the library tab")
		case slices.Contains(status.Blockers, drive.BlockQuietHours), slices.Contains(status.Blockers, drive.BlockRateLimit):
			add("drive", doctor.Warn, "the drive is waiting for quiet hours or its hourly limit to end", "run 'papio drive status' for the current limit")
		default:
			add("drive", doctor.Pass, "paced opens are enabled and not paused", "")
		}
	}

	names := cfg.ResolverNames()
	verified := false
	for _, name := range names {
		route, err := system.Browser.ResolverReadiness(ctx, name)
		level, detail, fix := signInCheck(route, err)
		add("library ("+name+")", level, detail, fix)
		verified = verified || level == doctor.Pass
	}
	if len(names) == 0 {
		add("library access", doctor.Fail, "no library resolver configured", "run 'papio init' and enter your library's resolver URL")
	} else if !verified {
		add("library access", doctor.Fail, "no route has a recent sign-in confirmation in the active browser", "check 'papio browser sessions' and test one library paper in the intended browser")
	}

	// A recorded permission error is not evidence of the browser's current grants.
	var affected int
	err = system.Store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs j
		WHERE j.state = 'awaiting_human' AND j.acquisition_disposition = 'active'
		AND (SELECT json_extract(e.detail_json, '$.code') FROM events e
		     WHERE e.job_id = j.id AND e.kind = 'browser.error' AND e.at >= ?
		     ORDER BY e.seq DESC LIMIT 1) IN ('provider_permission_missing','provider_permission_lost')`,
		store.FormatTime(time.Now().Add(-24*time.Hour))).Scan(&affected)
	switch {
	case err != nil:
		add("site access", doctor.Warn, "cannot read recent permission errors", "check the extension's site access settings")
	case affected > 0:
		add("site access", doctor.Warn, fmt.Sprintf("%d waiting paper(s) reported missing or lost site access in the last day", affected), "open the papio extension and allow or restore only the sites you need")
	default:
		add("site access", doctor.Skip, "no recent permission errors on waiting papers; only the browser can confirm access", "")
	}
	switch {
	case !cfg.Zotio.AutoImport:
		add("automatic delivery", doctor.Skip, "automatic Zotero import is off for new jobs", "")
	case cfg.Zotio.AutoImportPaused:
		add("automatic delivery", doctor.Fail, "automatic Zotero import is paused", "when ready, clear zotio.auto_import_paused and restart the daemon")
	default:
		// Test the daemon's configured client, which can differ from the CLI after edits.
		checked, err := system.Zotio.CLI.Preflight(ctx)
		if err != nil {
			add("automatic delivery", doctor.Fail, "the daemon cannot verify zotio", "run 'papio zotio preflight --delivery'")
			break
		}
		switch connector := system.Zotio.CheckDelivery(ctx, checked).Connector; connector {
		case "ready":
			add("automatic delivery", doctor.Pass, "the Zotero connector answers; no write attempted", "")
		case "not_required":
			add("automatic delivery", doctor.Skip, "linked files do not need a connector; Web API access was not tested", "")
		default:
			add("automatic delivery", doctor.Fail, "Zotero connector: "+connector, "run 'papio zotio preflight --delivery' for the next step")
		}
	}
	return report
}

func signInCheck(r browser.ResolverReadiness, err error) (status, detail, fix string) {
	switch {
	case err != nil:
		return doctor.Warn, "cannot read sign-in evidence", "check the daemon log"
	case r.Route == "":
		return doctor.Warn, "no compatible browser connected", "open the intended browser and check 'papio browser sessions' and browser.profile_resolvers"
	case r.Mismatch:
		return doctor.Warn, "the manually selected browser does not match this library", "check 'papio browser sessions' before switching with 'papio browser use'"
	case !r.Holder:
		return doctor.Warn, r.Route + " browser waiting; sign-in unknown", "check 'papio browser sessions' before testing this library"
	case r.Evidence == job.ProfileEvidenceSignedOut:
		return doctor.Warn, r.Route + " browser reported signed out", "sign in through this library in the active browser"
	case r.Evidence == job.ProfileEvidenceWarmVerified:
		return doctor.Pass, r.Route + " browser recently saw a signed-in library page; paper access can differ", ""
	case r.Shared == job.SignInSharedByEntitledLanding:
		return doctor.Pass, r.Route + " browser has evidence of access to a library paper", ""
	case r.Shared == job.SignInSharedBySessionConfirmed:
		return doctor.Pass, r.Route + " browser confirmed the library sign-in after return", ""
	case r.Evidence == job.ProfileEvidenceAuthReturned:
		return doctor.Warn, r.Route + " browser returned from sign-in; papio has no independent confirmation", "check the signed-in status on the library page in this browser"
	default:
		return doctor.Warn, r.Route + " browser connected; no recent sign-in confirmation", "open the library in this browser and check your sign-in"
	}
}
