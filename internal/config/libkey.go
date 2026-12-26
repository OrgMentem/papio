// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package config

import (
	"fmt"
	"strings"

	"papio/internal/credential"
)

// LibKey routing modes (ADR-0016 Decision 2). Empty means off.
const (
	LibKeyModeOff  = "off"
	LibKeyModeLink = "link"
	LibKeyModeAPI  = "api"
)

// LibKeyKeyFor returns the Third Iron key one institution profile uses: its
// own key, else the key on sources.libkey. A profile that names its own
// credential never borrows the shared one, even when its credential does not
// resolve: the two keys are different identities (ADR-0016 Decision 5). Callers
// pass a resolved institution and source policy, and must not log the result.
func LibKeyKeyFor(inst Institution, source Source) string {
	if inst.LibKeyAPIKey != "" || inst.LibKeyCredentialRef != "" {
		return strings.TrimSpace(inst.LibKeyAPIKey)
	}
	return strings.TrimSpace(source.APIKey)
}

// validateLibKey rejects unusable LibKey routing config instead of letting it
// sit silently dead (the [sources.unpaywal] lesson: config that parses cleanly
// and does nothing). The %w chains under a "browser." or
// "browser.resolvers.<name>." prefix, so messages start with the field name.
func validateLibKey(inst Institution, source Source) error {
	ownKey := inst.LibKeyAPIKey != "" || inst.LibKeyCredentialRef != ""
	switch inst.LibKeyMode {
	case "", LibKeyModeOff:
		if inst.LibKeyLibraryID != 0 {
			return fmt.Errorf("libkey_library_id is set but libkey_mode is not \"link\" or \"api\"")
		}
		if ownKey {
			return fmt.Errorf("libkey_api_key or libkey_credential_ref is set but libkey_mode is not \"api\"")
		}
		return nil
	case LibKeyModeLink, LibKeyModeAPI:
		if inst.LibKeyLibraryID <= 0 {
			return fmt.Errorf("libkey_mode %q requires a positive libkey_library_id (the number in the institution's BrowZine/LibKey.io URL)", inst.LibKeyMode)
		}
	default:
		return fmt.Errorf("libkey_mode must be \"off\", \"link\" or \"api\"")
	}
	if inst.LibKeyAPIKey != "" {
		record := credential.Record{Kind: credential.KindLibKey, APIKey: inst.LibKeyAPIKey}
		if record.Validate() != nil {
			return fmt.Errorf("libkey_api_key must contain a valid Third Iron key")
		}
	}
	// A key beside "link" is accepted: `papio config credentials set` binds a
	// profile's key before the profile switches to "api".
	if inst.LibKeyMode == LibKeyModeAPI && !ownKey && strings.TrimSpace(source.APIKey) == "" && source.CredentialRef == "" {
		return fmt.Errorf("libkey_mode \"api\" needs a Third Iron key: run papio config credentials set sources.libkey, or set libkey_api_key on this profile; use \"link\" without a key")
	}
	return nil
}
