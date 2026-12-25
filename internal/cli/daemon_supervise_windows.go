// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

//go:build windows

package cli

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// hideConsole closes the console window that Windows opens for a console
// program started by a logon task. The supervisor writes only to the daemon
// log, so it needs none.
func hideConsole() {
	_, _, _ = windows.NewLazySystemDLL("kernel32.dll").NewProc("FreeConsole").Call()
}

// configureSupervisedDaemon gives the daemon a console without a window. The
// programs it runs, such as pdftotext and zotio, inherit that console; a
// daemon with no console at all would open a window for each of them.
func configureSupervisedDaemon(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
}
