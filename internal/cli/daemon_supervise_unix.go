// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

//go:build !windows

package cli

import "os/exec"

// hideConsole is Windows-only: no console window belongs to a Unix process.
func hideConsole() {}

func configureSupervisedDaemon(*exec.Cmd) {}
