// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package bootstrap

import (
	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/fetch"
	"papio/internal/resolvers/libkey"
)

// libKeyRouter builds the article lookup when an institution profile selects
// libkey_mode = "api" and the source is enabled; otherwise it returns nil and
// papio sends Third Iron nothing (ADR-0016).
func libKeyRouter(cfg config.Config, budgets *budget.Manager, policy fetch.Policy, credentials libkey.Credentials) (*libkey.Router, error) {
	source := credentials.SourcePolicy(config.SourceLibKey)
	inUse := false
	for _, name := range cfg.ResolverNames() {
		inst, _ := cfg.InstitutionFor(name)
		if inst.LibKeyMode == config.LibKeyModeAPI {
			inUse = true
			break
		}
	}
	if !inUse || !source.Enabled {
		return nil, nil
	}
	// Keep authenticated requests on the configured API origin.
	client, err := fetch.NewSecureHTTPClientNoRedirect(policy, nil, fetch.MetadataTransport(source.DisableKeepAlives()))
	if err != nil {
		return nil, err
	}
	return libkey.NewRouter(libkey.Options{Client: client, Budgets: budgets, Credentials: credentials}), nil
}
