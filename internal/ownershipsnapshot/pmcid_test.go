// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package ownershipsnapshot

import (
	"context"
	"testing"
	"time"

	"papio/internal/config"
	"papio/internal/ownership"
)

func TestHoldingsExportPMCIDSuppressesReacquisition(t *testing.T) {
	for format, data := range map[string]string{
		"nbib":   "PMID- 1\nTI  - A study\nPMC - PMC8053968\n",
		"bibtex": "@article{a, title={A study}, pmcid={PMC8053968}}\n",
	} {
		t.Run(format, func(t *testing.T) {
			provider, err := NewProvider(config.LibrarySource{
				Name: "library", Kind: config.LibraryKindFile, Format: format,
				Path: writeFile(t, t.TempDir(), "refs", data), Claim: config.LibraryClaimPDFPresent,
			}, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			query := ownership.QueryFor("", "", "", ownership.VersionAny, "").WithPMCID("PMC8053968")
			claims, health := provider.Lookup(context.Background(), []ownership.Query{query})
			if !health.Complete || !ownership.Decide(query, ownership.WorkResult{Claims: claims[0]}).Suppress {
				t.Fatalf("claims = %+v, health = %+v; want suppression", claims, health)
			}
		})
	}
}
