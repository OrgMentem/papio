// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package zotio

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// The connector reads the staged PDF, not ArtifactPath. Never restage it here:
// reconciliation must inspect the same input as the original create.
func (s *Service) verifyConnectorContent(plan *Plan) error {
	root := filepath.Join(s.DataDir, "zotio")
	name := plan.JobID + "-" + plan.ArtifactSHA256 + "-" + plan.ID + ".json"
	if filepath.Base(name) != name || plan.ManifestPath != filepath.Join(root, "manifests", name) {
		return fmt.Errorf("unexpected private manifest path for Zotio plan %s", plan.ID)
	}
	if err := s.checkConnectorFile(plan.ManifestPath); err != nil {
		return fmt.Errorf("checking connector manifest: %w", err)
	}
	if err := verifyPlanManifest(plan); err != nil {
		return err
	}
	manifest, err := s.loadManifestAt(plan.ManifestPath)
	if err != nil {
		return err
	}
	if len(manifest.Entries) != 1 {
		return fmt.Errorf("connector manifest has %d entries, want exactly one", len(manifest.Entries))
	}
	route, _, err := manifestRoute(manifest)
	if err != nil {
		return err
	}
	if route != "manifest_create" {
		return fmt.Errorf("connector manifest has route %q, want manifest_create", route)
	}
	staged := manifest.Entries[0].Path
	dir := filepath.Join(root, "staging", plan.JobID, plan.ArtifactSHA256, "import")
	if !filepath.IsAbs(staged) || filepath.Clean(staged) != staged || filepath.Dir(staged) != dir {
		return fmt.Errorf("connector PDF path is outside the planned import directory")
	}
	if err := s.checkConnectorFile(staged); err != nil {
		return fmt.Errorf("checking staged connector PDF: %w", err)
	}
	if err := verifyFileSHA256(staged, plan.ArtifactSHA256); err != nil {
		return fmt.Errorf("verifying staged connector PDF: %w", err)
	}
	return nil
}

// Reject links below the configured data directory, including a redirected
// staging directory. Windows does not expose Unix permission bits.
func (s *Service) checkConnectorFile(path string) error {
	parent := filepath.Dir(path)
	base := filepath.Clean(s.DataDir)
	for dir := parent; dir != base; dir = filepath.Dir(dir) {
		if dir == filepath.Dir(dir) {
			return fmt.Errorf("connector file outside data directory: %s", path)
		}
		info, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		forbidden := os.FileMode(0o022)
		if dir == parent {
			forbidden = 0o077
		}
		if !info.IsDir() || (runtime.GOOS != "windows" && info.Mode().Perm()&forbidden != 0) {
			return fmt.Errorf("not a private connector directory: %s", dir)
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0) {
		return fmt.Errorf("not a private regular file: %s", path)
	}
	return nil
}
