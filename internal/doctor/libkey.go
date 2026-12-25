// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package doctor

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"papio/internal/config"
)

// libKeyProfiles names every institution profile that selects LibKey, the
// default first.
func libKeyProfiles(cfg config.Config) []string {
	var names []string
	for _, name := range append([]string{"default"}, slices.Sorted(maps.Keys(cfg.Browser.Resolvers))...) {
		inst, _ := cfg.InstitutionFor(name)
		if inst.LibKeyMode == config.LibKeyModeLink || inst.LibKeyMode == config.LibKeyModeAPI {
			names = append(names, name)
		}
	}
	return names
}

// addLibKeyCredentialTargets lists the LibKey keys. None is required: without
// a key the job continues with the institution's OpenURL route.
func addLibKeyCredentialTargets(cfg config.Config, targets map[string]doctorCredentialTarget) {
	source := cfg.Sources[config.SourceLibKey]
	shared := false
	for _, name := range libKeyProfiles(cfg) {
		inst, _ := cfg.InstitutionFor(name)
		inUse := inst.LibKeyMode == config.LibKeyModeAPI && source.Enabled
		if inst.LibKeyCredentialRef != "" || inst.LibKeyAPIKey != "" {
			targets[config.LibKeyCredentialTarget(name)] = doctorCredentialTarget{reference: inst.LibKeyCredentialRef, enabled: inUse}
		} else {
			shared = shared || inUse
		}
	}
	targets["sources."+config.SourceLibKey] = doctorCredentialTarget{reference: source.CredentialRef, enabled: shared}
}

func isLibKeyCredentialTarget(target string) bool {
	return target == "sources."+config.SourceLibKey || target == "browser.libkey" ||
		(strings.HasPrefix(target, "browser.resolvers.") && strings.HasSuffix(target, ".libkey"))
}

// checkLibKey reports each profile's LibKey routing from local state only
// (ADR-0016 Decision 7). It sends nothing to Third Iron, so a pass does not
// claim that the library id or the key is accepted.
func checkLibKey(cfg config.Config, add func(string, string, string, string), credentials ...CredentialView) {
	view := doctorCredentials(cfg, credentials)
	_, offline := view.(offlineCredentials)
	for _, name := range libKeyProfiles(cfg) {
		check := "libkey"
		if name != "default" {
			check += ":" + name
		}
		inst, _ := view.InstitutionFor(name)
		if inst.LibKeyLibraryID <= 0 {
			add(check, Fail, "LibKey is on without a library id", "set libkey_library_id to the number in the institution's BrowZine/LibKey.io URL")
			continue
		}
		if inst.LibKeyMode == config.LibKeyModeLink {
			add(check, Pass, fmt.Sprintf("keyless LibKey.io links for library %d; the library id is not verified", inst.LibKeyLibraryID), "")
			continue
		}
		source := view.SourcePolicy(config.SourceLibKey)
		key := config.LibKeyKeyFor(inst, source)
		reference := inst.LibKeyCredentialRef
		target := config.LibKeyCredentialTarget(name)
		if reference == "" && inst.LibKeyAPIKey == "" {
			reference, target = cfg.Sources[config.SourceLibKey].CredentialRef, "sources."+config.SourceLibKey
		}
		switch {
		case !source.Enabled:
			add(check, Warn, "libkey_mode is \"api\" but sources.libkey is disabled; papio uses the institution's OpenURL route", "set sources.libkey enabled = true, or change libkey_mode")
		case key == "" && offline && reference != "":
			add(check, Skip, "the LibKey credential reference has not been checked", "run papio config credentials status or daemon-backed papio doctor")
		case key == "":
			add(check, Fail, "libkey_mode is \"api\" without a usable key; papio uses the institution's OpenURL route", "run papio config credentials set "+target+", then restart the daemon")
		case libKeyInURLField(cfg, key):
			add(check, Fail, "the LibKey key appears in a URL setting, where papio would send it to that site", "remove the key from the institution's URL settings")
		default:
			add(check, Pass, fmt.Sprintf("LibKey article lookup for library %d has a key; neither the key nor the library id is tested against Third Iron", inst.LibKeyLibraryID), "")
		}
	}
}

func libKeyInURLField(cfg config.Config, key string) bool {
	for _, name := range append([]string{"default"}, slices.Collect(maps.Keys(cfg.Browser.Resolvers))...) {
		inst, _ := cfg.InstitutionFor(name)
		fields := []string{inst.OpenURLBase, inst.ShibbolethEntityID}
		if inst.DocumentDelivery != nil {
			fields = append(fields, inst.DocumentDelivery.BaseURL, inst.DocumentDelivery.PatronWebBaseURL)
		}
		for _, field := range fields {
			if strings.Contains(field, key) {
				return true
			}
		}
	}
	return false
}
