// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package zotio

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestVerifyConnectorContent(t *testing.T) {
	for _, scenario := range []string{
		"original", "manifest changed", "missing binding", "other manifest", "empty", "multiple",
		"unresolved", "attach", "relative", "outside", "missing PDF", "changed PDF", "linked PDF",
		"linked directory", "public manifest", "public directory",
	} {
		t.Run(scenario, func(t *testing.T) {
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			s := &Service{DataDir: t.TempDir()}
			pdf := []byte("%PDF-1.7\noriginal")
			plan := &Plan{ID: "zplan_1", JobID: "job_1", Route: "manifest_create", ArtifactSHA256: fmt.Sprintf("%x", sha256.Sum256(pdf))}
			dir := filepath.Join(s.DataDir, "zotio", "staging", plan.JobID, plan.ArtifactSHA256, "import")
			must(os.MkdirAll(dir, 0o700))
			staged := filepath.Join(dir, "10.1002%2Fexample.pdf")
			must(os.WriteFile(staged, pdf, 0o600))
			plan.ArtifactPath = filepath.Join(s.DataDir, "original.pdf")
			must(os.WriteFile(plan.ArtifactPath, pdf, 0o600))
			entry := map[string]string{"path": staged, "status": "resolved", "action": "create", "classification": "new"}
			entries := []map[string]string{entry}
			switch scenario {
			case "empty":
				entries = nil
			case "multiple":
				entries = append(entries, entry)
			case "unresolved":
				entry["status"] = "unresolved"
			case "attach":
				entry["action"], entry["classification"], entry["matched_key"] = "attach", "attach_candidate", "PA12RE34"
			case "relative":
				entry["path"] = filepath.Base(staged)
			case "outside":
				entry["path"] = plan.ArtifactPath
			case "missing PDF":
				must(os.Remove(staged))
			case "changed PDF":
				must(os.WriteFile(staged, []byte("%PDF-1.7\nreplaced"), 0o600))
			case "linked PDF", "linked directory", "public manifest", "public directory":
				if runtime.GOOS == "windows" {
					t.Skip("requires Unix permissions or symlinks")
				}
				switch scenario {
				case "linked PDF":
					must(os.Remove(staged))
					must(os.Symlink(plan.ArtifactPath, staged))
				case "linked directory":
					must(os.Rename(dir, dir+"-moved"))
					must(os.Symlink(dir+"-moved", dir))
				case "public directory":
					must(os.Chmod(dir, 0o755))
				}
			}
			data, err := json.Marshal(map[string]any{"schema_version": 2, "dir": dir, "entries": entries})
			must(err)
			plan.ManifestPath, plan.ManifestSHA256, err = s.writeManifest(plan, data)
			must(err)
			switch scenario {
			case "manifest changed":
				must(os.WriteFile(plan.ManifestPath, data, 0o600)) // same entry, different bytes (no newline)
			case "missing binding":
				plan.ManifestSHA256 = ""
			case "other manifest":
				must(os.Rename(plan.ManifestPath, plan.ManifestPath+".other"))
				plan.ManifestPath += ".other"
			case "public manifest":
				must(os.Chmod(plan.ManifestPath, 0o644))
			}
			err = s.verifyConnectorContent(plan)
			if scenario == "original" {
				must(err)
			} else if err == nil {
				t.Fatal("accepted invalid connector content")
			}
		})
	}
}
