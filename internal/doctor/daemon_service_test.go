// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package doctor

import (
	"context"
	"errors"
	"strings"
	"testing"

	"papio/internal/config"
)

func TestDaemonServiceCheck(t *testing.T) {
	healthy := DaemonServiceStatus{Kind: "launchd agent", Installed: true, Registered: true, DataDir: "/data",
		Executable: "/bin/papio", ExecutableExists: true, DaemonRunning: true, DaemonSupervised: true}
	with := func(change func(*DaemonServiceStatus)) DaemonServiceStatus {
		status := healthy
		change(&status)
		return status
	}
	for _, test := range []struct {
		name         string
		status       DaemonServiceStatus
		err          error
		want, detail string
		fix          bool
	}{
		{name: "healthy", status: healthy, want: Pass, detail: "running as a launchd agent"},
		{name: "not installed", want: Skip, detail: "optional"},
		{name: "unsupported", err: errors.New("no manager"), want: Skip, detail: "no manager"},
		{name: "other profile", status: with(func(s *DaemonServiceStatus) { s.DataDir = "/other"; s.ConfigPath = "/other.toml" }), want: Skip, detail: "/other.toml"},
		{name: "executable gone", status: with(func(s *DaemonServiceStatus) { s.ExecutableExists = false }), want: Warn, detail: "/bin/papio", fix: true},
		{name: "not registered", status: with(func(s *DaemonServiceStatus) { s.Registered = false }), want: Warn, detail: "not registered", fix: true},
		{name: "daemon outside", status: with(func(s *DaemonServiceStatus) { s.DaemonSupervised = false }), want: Pass, detail: "outside", fix: true},
		{name: "daemon down", status: with(func(s *DaemonServiceStatus) { s.DaemonRunning, s.DaemonSupervised = false, false }), want: Pass, detail: "no daemon is running"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var got []Check
			deps := IntegrationDependencies{DaemonService: func(context.Context, config.Config) (DaemonServiceStatus, error) {
				return test.status, test.err
			}}
			runDaemonServiceCheck(context.Background(), config.Config{DataDir: "/data"}, deps, func(name, status, detail, fix string) {
				got = append(got, Check{Name: name, Status: status, Detail: detail, Remediation: fix})
			})
			if len(got) != 1 || got[0].Name != "daemon_service" || got[0].Status != test.want ||
				!strings.Contains(got[0].Detail, test.detail) || (got[0].Remediation != "") != test.fix {
				t.Fatalf("checks = %+v", got)
			}
		})
	}
}
