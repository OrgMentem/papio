// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package runtimecredential

import (
	"context"
	"testing"

	"papio/internal/config"
	"papio/internal/credential"
)

func TestRuntimeResolvesLibKeyKeysPerProfile(t *testing.T) {
	cfg := config.Default()
	bindSource(&cfg, config.SourceLibKey, testRef(1))
	cfg.Browser.OpenURLBase = "https://resolver.example.edu/openurl"
	cfg.Browser.LibKeyMode, cfg.Browser.LibKeyLibraryID = config.LibKeyModeAPI, 1
	campus := config.Institution{OpenURLBase: "https://campus.example.edu/openurl", LibKeyMode: config.LibKeyModeAPI, LibKeyLibraryID: 2, LibKeyCredentialRef: testRef(2)}
	missing := campus
	missing.LibKeyCredentialRef = testRef(3)
	cfg.Browser.Resolvers = map[string]config.Institution{"campus": campus, "missing": missing}
	r := Resolve(context.Background(), cfg, readerFunc(func(_ context.Context, ref string) (credential.Record, error) {
		switch ref {
		case testRef(1):
			return credential.Record{Kind: credential.KindLibKey, APIKey: "shared"}, nil
		case testRef(2):
			return credential.Record{Kind: credential.KindLibKey, APIKey: "campus"}, nil
		}
		return credential.Record{}, credential.ErrNotFound
	}), nil, noEnvironment)
	for profile, want := range map[string]string{"": "shared", "campus": "campus", "missing": ""} {
		inst, ok := r.InstitutionFor(profile)
		if got := config.LibKeyKeyFor(inst, r.SourcePolicy(config.SourceLibKey)); !ok || got != want {
			t.Errorf("profile %q key = %q, want %q", profile, got, want)
		}
	}
	if s := statusFor(t, r, "browser.resolvers.missing.libkey"); s.State != "missing" {
		t.Fatalf("status = %+v", s)
	}
}
