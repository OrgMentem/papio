// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package protocol

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// BundleComponent describes one role in a v3 bundle, not a new identity or
// rights claim. The main artifact retains those claims at the document root.
type BundleComponent struct {
	Role      string `json:"role"`
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
	MIME      string `json:"mime"`
	PageCount int    `json:"page_count"`
	Path      string `json:"path"`
}

func (b *AcquisitionBundle) validateComponents() error {
	if len(b.Components) < 2 {
		return fmt.Errorf("components must include the main PDF and at least one additional PDF")
	}
	a := b.Artifact
	if b.Components[0] != (BundleComponent{"main", a.SHA256, a.SizeBytes, a.MIME, a.PageCount, a.Path}) {
		return fmt.Errorf("components[0] must match the main artifact")
	}
	// The receipt orders additional roles by role then digest. Multiple roles
	// can name one file, but cannot disagree about its contents.
	seen := make(map[string]int, len(b.Components))
	for i, c := range b.Components {
		if i > 0 && c.Role != "supplement" && c.Role != "appendix" {
			return fmt.Errorf("components[%d]: invalid role %q", i, c.Role)
		}
		if i > 1 {
			prev := b.Components[i-1]
			if c.Role < prev.Role || (c.Role == prev.Role && c.SHA256 <= prev.SHA256) {
				return fmt.Errorf("components[%d]: expected unique entries in role and SHA-256 order", i)
			}
		}
		if !sha256RE.MatchString(c.SHA256) || c.Path != "artifacts/"+c.SHA256+".pdf" {
			return fmt.Errorf("components[%d]: invalid content address", i)
		}
		if c.MIME != "application/pdf" || c.SizeBytes < 1 || c.PageCount < 1 {
			return fmt.Errorf("components[%d]: invalid PDF metadata", i)
		}
		if j, ok := seen[c.SHA256]; ok {
			prev := b.Components[j]
			if c.SizeBytes != prev.SizeBytes || c.PageCount != prev.PageCount {
				return fmt.Errorf("components[%d]: metadata disagrees with components[%d]", i, j)
			}
		}
		seen[c.SHA256] = i
	}
	return nil
}

// ComputeProvenanceDigest uses the original bundle encoding (ADR-0011). A
// value receiver leaves the caller's document intact while blanking the digest.
func (b AcquisitionBundle) ComputeProvenanceDigest() (string, error) {
	b.ProvenanceDigest = ""
	encoded, err := json.Marshal(b)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}
