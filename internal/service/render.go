// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package service

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"strings"
	"unicode/utf16"
)

// daemonArgs are the arguments after the executable. The config path is
// always named, so the service keeps serving the profile it was installed for.
func (s Spec) daemonArgs() []string {
	return []string{"--config", s.ConfigPath, "daemon", "--supervised", "--socket", s.Socket, "--service-data", s.DataDir}
}

// renderLaunchd writes a launchd agent. KeepAlive restarts only a daemon that
// failed: 'papio daemon stop' ends it with status 0 and it stays stopped.
func renderLaunchd(spec Spec) ([]byte, error) {
	record, err := spec.record()
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString(xml.Header)
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	fmt.Fprintf(&b, "<!-- %s -->\n", record)
	b.WriteString("<plist version=\"1.0\">\n<dict>\n")
	fmt.Fprintf(&b, "\t<key>Label</key>\n\t<string>%s</string>\n", Label)
	b.WriteString("\t<key>ProgramArguments</key>\n\t<array>\n")
	for _, arg := range append([]string{spec.Executable}, spec.daemonArgs()...) {
		fmt.Fprintf(&b, "\t\t<string>%s</string>\n", escapeXML(arg))
	}
	b.WriteString("\t</array>\n")
	if len(spec.Env) > 0 {
		b.WriteString("\t<key>EnvironmentVariables</key>\n\t<dict>\n")
		for _, env := range spec.Env {
			fmt.Fprintf(&b, "\t\t<key>%s</key>\n\t\t<string>%s</string>\n", escapeXML(env.Name), escapeXML(env.Value))
		}
		b.WriteString("\t</dict>\n")
	}
	b.WriteString("\t<key>RunAtLoad</key>\n\t<true/>\n")
	b.WriteString("\t<key>KeepAlive</key>\n\t<dict>\n\t\t<key>SuccessfulExit</key>\n\t\t<false/>\n\t</dict>\n")
	fmt.Fprintf(&b, "\t<key>ThrottleInterval</key>\n\t<integer>%d</integer>\n", retrySeconds)
	fmt.Fprintf(&b, "\t<key>ExitTimeOut</key>\n\t<integer>%d</integer>\n", stopSeconds)
	// The CLI and the browser wait for this daemon. launchd throttles the CPU
	// and disk of a Background job so far that a busy Mac made it miss a
	// 2-second status deadline and check its database for over 15 minutes.
	b.WriteString("\t<key>ProcessType</key>\n\t<string>Interactive</string>\n")
	for _, key := range []string{"StandardOutPath", "StandardErrorPath"} {
		fmt.Fprintf(&b, "\t<key>%s</key>\n\t<string>%s</string>\n", key, escapeXML(spec.LogPath))
	}
	b.WriteString("</dict>\n</plist>\n")
	return []byte(b.String()), nil
}

// renderSystemd writes a systemd user unit. KillMode=mixed asks only the
// daemon to stop, so a zotio import or a hook it is running is not
// interrupted before the daemon has finished with it.
func renderSystemd(spec Spec) ([]byte, error) {
	record, err := spec.record()
	if err != nil {
		return nil, err
	}
	words := []string{systemdQuote(spec.Executable)}
	for _, arg := range spec.daemonArgs() {
		// systemd expands $NAME in arguments, but not in the program's path.
		words = append(words, systemdQuote(strings.ReplaceAll(arg, "$", "$$")))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n", record)
	b.WriteString("[Unit]\nDescription=papio paper-acquisition daemon\nStartLimitIntervalSec=0\n\n")
	b.WriteString("[Service]\nType=simple\n")
	fmt.Fprintf(&b, "ExecStart=%s\n", strings.Join(words, " "))
	for _, env := range spec.Env {
		fmt.Fprintf(&b, "Environment=%s\n", systemdQuote(env.Name+"="+env.Value))
	}
	fmt.Fprintf(&b, "Restart=on-failure\nRestartSec=%d\nKillMode=mixed\nTimeoutStopSec=%d\n", retrySeconds, stopSeconds)
	log := strings.ReplaceAll(spec.LogPath, "%", "%%")
	fmt.Fprintf(&b, "StandardOutput=append:%s\nStandardError=append:%s\n", log, log)
	b.WriteString("\n[Install]\nWantedBy=default.target\n")
	return []byte(b.String()), nil
}

func systemdQuote(value string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%").Replace(value) + `"`
}

const taskDescription = "papio paper-acquisition daemon"

func (spec Spec) taskArgs() string {
	args := []string{"--config", spec.ConfigPath, "daemon", "supervise", "--socket", spec.Socket, "--service-data", spec.DataDir}
	for i, arg := range args {
		args[i] = windowsQuote(arg)
	}
	return strings.Join(args, " ")
}

// renderTask writes a Task Scheduler definition. The logon trigger and the
// principal name this user, which is what lets a user without administrator
// rights create it, and ExecutionTimeLimit turns off the three-day default
// after which Task Scheduler would end the daemon. The task runs
// 'papio daemon supervise', which hides the console window and restarts a
// daemon that failed.
func renderTask(spec Spec, username string) ([]byte, error) {
	if hasControl(username) {
		return nil, fmt.Errorf("the user name %q contains a control character", username)
	}
	record, err := spec.record()
	if err != nil {
		return nil, err
	}
	account := escapeXML(username)
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-16"?>` + "\n")
	fmt.Fprintf(&b, "<!-- %s -->\n", record)
	b.WriteString(`<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <Description>` + taskDescription + `</Description>
  </RegistrationInfo>
  <Triggers>
    <LogonTrigger>
      <UserId>` + account + `</UserId>
    </LogonTrigger>
  </Triggers>
  <Principals>
    <Principal id="Author">
      <UserId>` + account + `</UserId>
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>LeastPrivilege</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>` + escapeXML(spec.Executable) + `</Command>
      <Arguments>` + escapeXML(spec.taskArgs()) + `</Arguments>
    </Exec>
  </Actions>
</Task>
`)
	return encodeUTF16(b.String()), nil
}

// windowsQuote quotes one argument the way CommandLineToArgvW reads it: a run
// of backslashes doubles only before a quote.
func windowsQuote(arg string) string {
	var b strings.Builder
	b.WriteByte('"')
	slashes := 0
	for i := 0; i < len(arg); i++ {
		switch arg[i] {
		case '\\':
			slashes++
		case '"':
			b.WriteString(strings.Repeat(`\`, slashes+1))
			slashes = 0
		default:
			slashes = 0
		}
		b.WriteByte(arg[i])
	}
	b.WriteString(strings.Repeat(`\`, slashes))
	b.WriteByte('"')
	return b.String()
}

func escapeXML(value string) string {
	var b bytes.Buffer
	// Writing to a bytes.Buffer cannot fail.
	_ = xml.EscapeText(&b, []byte(value))
	return b.String()
}

// encodeUTF16 is the encoding schtasks reads: little-endian with a byte-order
// mark.
func encodeUTF16(text string) []byte {
	out := []byte{0xff, 0xfe}
	for _, unit := range utf16.Encode([]rune(text)) {
		out = binary.LittleEndian.AppendUint16(out, unit)
	}
	return out
}

func decodeUTF16(data []byte) string {
	if len(data) < 2 || data[0] != 0xff || data[1] != 0xfe {
		return string(data)
	}
	units := make([]uint16, 0, len(data)/2)
	for i := 2; i+1 < len(data); i += 2 {
		units = append(units, binary.LittleEndian.Uint16(data[i:]))
	}
	return string(utf16.Decode(units))
}
