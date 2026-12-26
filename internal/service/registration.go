// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package service

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"strings"
)

// A matching filename alone says nothing about the job the manager would
// stop by name. Check its source even when no local definition exists.
func (m *Manager) registration(ctx context.Context, spec Spec, exists bool) (bool, error) {
	foreign := fmt.Errorf("registered %s %w", m.Kind(), ErrForeignDefinition)
	switch m.GOOS {
	case "darwin":
		out, err := m.Run(ctx, "launchctl", "print", m.launchdTarget())
		if err != nil {
			if strings.Contains(out, "Could not find service") {
				return false, nil
			}
			return false, commandError("launchctl print", out, err)
		}
		for line := range strings.SplitSeq(out, "\n") {
			if path, ok := strings.CutPrefix(strings.TrimSpace(line), "path = "); ok {
				if exists && path == m.DefinitionPath() {
					return true, nil
				}
				break
			}
		}
		return false, foreign
	case "windows":
		out, err := m.Run(ctx, "schtasks", "/query", "/tn", m.taskName(), "/xml")
		if err != nil {
			if strings.Contains(out, "The system cannot find the file specified") {
				return false, nil
			}
			return false, commandError("schtasks /query", out, err)
		}
		if !exists || !matchesTask(decodeUTF16([]byte(out)), spec) {
			return false, foreign
		}
		return true, nil
	default:
		out, err := m.Run(ctx, "systemctl", "--user", "show", "-p", "FragmentPath,DropInPaths,UnitFileState,LoadState", systemdUnit)
		if err != nil {
			return false, commandError("systemctl --user show", out, err)
		}
		props := map[string]string{}
		for line := range strings.SplitSeq(out, "\n") {
			key, value, _ := strings.Cut(line, "=")
			props[key] = value
		}
		if props["LoadState"] == "not-found" && props["FragmentPath"] == "" && props["DropInPaths"] == "" {
			return false, nil
		}
		if !exists || props["FragmentPath"] != m.DefinitionPath() || props["DropInPaths"] != "" {
			return false, foreign
		}
		return props["UnitFileState"] == "enabled", nil
	}
}

// Task Scheduler strips comments and normalizes the XML on registration.
// Compare the action and the persistent description, not the source bytes.
func matchesTask(text string, spec Spec) bool {
	var task struct {
		Description string `xml:"RegistrationInfo>Description"`
		Actions     []struct {
			XMLName   xml.Name
			Command   string
			Arguments string
		} `xml:"Actions>Exec"`
	}
	dec := xml.NewDecoder(strings.NewReader(text))
	dec.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	if dec.Decode(&task) != nil || len(task.Actions) != 1 {
		return false
	}
	action := task.Actions[0]
	return task.Description == taskDescription && action.Command == spec.Executable && action.Arguments == spec.taskArgs()
}

func (m *Manager) unregister(ctx context.Context) error {
	switch m.GOOS {
	case "darwin":
		return m.bootout(ctx)
	case "windows":
		_, _ = m.Run(ctx, "schtasks", "/end", "/tn", m.taskName())
		if out, err := m.Run(ctx, "schtasks", "/delete", "/f", "/tn", m.taskName()); err != nil {
			return commandError("schtasks /delete", out, err)
		}
	default:
		if out, err := m.Run(ctx, "systemctl", "--user", "disable", "--now", systemdUnit); err != nil {
			return commandError("systemctl --user disable --now "+systemdUnit, out, err)
		}
	}
	return nil
}
