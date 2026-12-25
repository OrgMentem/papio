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
	for _, name := range append([]string{"default"}, cfg.ResolverNames()...) {
		inst, _ := cfg.InstitutionFor(name)
		inUse = inUse || inst.LibKeyMode == config.LibKeyModeAPI
	}
	if !inUse || !source.Enabled {
		return nil, nil
	}
	// The access token is in the request URL. Following a redirect would hand
	// that URL to another host, so this client returns redirects unfollowed.
	client, err := fetch.NewSecureHTTPClientNoRedirect(policy, nil, fetch.MetadataTransport(source.DisableKeepAlives()))
	if err != nil {
		return nil, err
	}
	return libkey.NewRouter(libkey.Options{Client: client, Budgets: budgets, Credentials: credentials}), nil
}
