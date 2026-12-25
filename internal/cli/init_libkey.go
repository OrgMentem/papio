// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"errors"
	"os"
	"strings"

	"papio/internal/config"
	"papio/internal/credential"
)

// libKeyEnvironmentKey gives `papio init` a Third Iron key. There is no flag
// for it on purpose: a flag value stays in shell history and process listings
// (ADR-0016 Decision 7).
const libKeyEnvironmentKey = "PAPIO_LIBKEY_API_KEY"

// takeLibKeyEnvironmentKey reads the key and removes it from the environment,
// so the helpers init starts later do not inherit it.
func takeLibKeyEnvironmentKey() string {
	key := os.Getenv(libKeyEnvironmentKey)
	_ = os.Unsetenv(libKeyEnvironmentKey)
	return key
}

// applyLibKeyEnvironmentKey stores the key from the environment as the shared
// LibKey key and turns on the keyed lookup for the default institution. It
// returns the line init prints, which never holds the key.
func applyLibKeyEnvironmentKey(cfg *config.Config, key string) (string, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return "", nil
	}
	if cfg.Browser.LibKeyLibraryID <= 0 {
		return "", errors.New(libKeyEnvironmentKey + " is set but no LibKey library id is configured; pass --libkey-library-id or unset the variable")
	}
	if (credential.Record{Kind: credential.KindLibKey, APIKey: key}).Validate() != nil {
		return "", errors.New(libKeyEnvironmentKey + " does not hold a usable key")
	}
	source, ok := cfg.Sources[config.SourceLibKey]
	if !ok {
		source = config.Default().Sources[config.SourceLibKey]
	}
	if source.CredentialRef != "" {
		return "", errors.New("sources.libkey already uses a stored credential; unset " + libKeyEnvironmentKey + ", or change the key with papio config credentials set sources.libkey")
	}
	source.APIKey = key
	if cfg.Sources == nil {
		cfg.Sources = map[string]config.Source{}
	}
	cfg.Sources[config.SourceLibKey] = source
	cfg.Browser.LibKeyMode = config.LibKeyModeAPI
	return "article lookup enabled with the key from " + libKeyEnvironmentKey + "; papio config credentials migrate moves it into the OS credential store", nil
}
