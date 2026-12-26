// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package doctor

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/resolvers/libkey"
)

// libKeyProfiles names every institution profile that selects LibKey, the
// default first.
func libKeyProfiles(cfg config.Config) []string {
	var names []string
	for _, name := range append([]string{"default"}, slices.Sorted(maps.Keys(cfg.Browser.Resolvers))...) {
		inst, _ := cfg.InstitutionFor(name)
		if inst.LibKeyMode != "" && inst.LibKeyMode != config.LibKeyModeOff {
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

func checkLibKey(ctx context.Context, cfg config.Config, budgets *budget.Manager, add func(string, string, string, string), credentials ...CredentialView) {
	view := doctorCredentials(cfg, credentials)
	_, offline := view.(offlineCredentials)
	source := view.SourcePolicy(config.SourceLibKey)
	if libKeyInURLField(cfg, strings.TrimSpace(source.APIKey)) {
		add("libkey", Fail, "the shared LibKey key appears in a URL setting", "remove the key from the URL setting")
		return
	}
	for _, name := range libKeyProfiles(cfg) {
		check := "libkey"
		if name != "default" {
			check += ":" + name
		}
		inst, _ := view.InstitutionFor(name)
		if inst.LibKeyMode != config.LibKeyModeAPI && inst.LibKeyMode != config.LibKeyModeLink {
			add(check, Fail, "invalid libkey_mode", "use off, link or api")
			continue
		}
		if libKeyInURLField(cfg, strings.TrimSpace(inst.LibKeyAPIKey)) {
			add(check, Fail, "the LibKey key appears in a URL setting", "remove the key from the URL setting")
			continue
		}
		if inst.LibKeyLibraryID <= 0 {
			add(check, Fail, "LibKey is on without a library id", "set libkey_library_id to the number in the institution's BrowZine/LibKey.io URL")
			continue
		}
		if inst.LibKeyMode == config.LibKeyModeLink {
			detail := "URL not tested"
			if budgets != nil && source.Enabled {
				if outcome, _ := libkey.Probe(ctx, cfg, budgets, source, inst); outcome == libkey.OutcomeResolved {
					detail = "URL responds"
				} else {
					detail = "URL check: " + string(outcome)
				}
			}
			add(check, Warn, fmt.Sprintf("LibKey.io library %d: %s; this check cannot verify library identity", inst.LibKeyLibraryID, detail), "")
			continue
		}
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
		case budgets == nil:
			add(check, Skip, "no source budget for the LibKey check", "run daemon-backed papio doctor")
		default:
			outcome, library := libkey.Probe(ctx, cfg, budgets, source, inst)
			label := fmt.Sprintf("LibKey library %d", inst.LibKeyLibraryID)
			switch outcome {
			case libkey.OutcomeResolved:
				if library != "" {
					add(check, Pass, label+" is in the active library list: "+library, "")
				} else {
					add(check, Pass, label+": article lookup succeeded", "")
				}
			case libkey.OutcomeCredentialRejected:
				add(check, Fail, label+": Third Iron rejected the key", "check the key for "+target+" and restart the daemon")
			case libkey.OutcomeNotFound:
				if target == "sources."+config.SourceLibKey {
					add(check, Fail, label+" is not in the active library list", "check libkey_library_id and the library subscription")
				} else {
					add(check, Warn, label+": Third Iron did not find the probe article", "check libkey_library_id")
				}
			default:
				add(check, Warn, label+": "+string(outcome), "try papio doctor again later")
			}
		}
	}
}

func libKeyInURLField(cfg config.Config, key string) bool {
	if key == "" {
		return false
	}
	contains := func(raw string) bool {
		decoded, _ := url.QueryUnescape(raw)
		return strings.Contains(raw, key) || strings.Contains(decoded, key)
	}
	if contains(cfg.Notify.WebhookURL) || contains(cfg.Updates.ControlURL) || (cfg.Agent != nil && contains(cfg.Agent.BaseURL)) || slices.ContainsFunc(cfg.OpenBooks.DSpaceServers, contains) {
		return true
	}
	for _, source := range cfg.Sources {
		if contains(source.BaseURLForDev) {
			return true
		}
	}
	for _, name := range append([]string{"default"}, slices.Collect(maps.Keys(cfg.Browser.Resolvers))...) {
		inst, _ := cfg.InstitutionFor(name)
		fields := []string{inst.OpenURLBase, inst.ShibbolethEntityID, inst.EZproxyPrefix}
		if inst.DocumentDelivery != nil {
			fields = append(fields, inst.DocumentDelivery.BaseURL, inst.DocumentDelivery.PatronWebBaseURL)
		}
		if slices.ContainsFunc(fields, contains) {
			return true
		}
	}
	return false
}
