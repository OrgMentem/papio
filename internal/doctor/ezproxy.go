// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package doctor

import "papio/internal/config"

// Never visit a library login just to check configuration.
func checkEZproxy(cfg config.Config, add func(string, string, string, string)) {
	for _, name := range cfg.ResolverNames() {
		inst, _ := cfg.InstitutionFor(name)
		if inst.EZproxyPrefix == "" {
			continue
		}
		check := "ezproxy"
		if name != "default" {
			check += ":" + name
		}
		switch {
		case config.ValidateEZproxyPrefix(inst.EZproxyPrefix) != nil:
			add(check, Fail, "Invalid EZproxy prefix", "Set ezproxy_prefix to the HTTPS library login prefix ending in url= or qurl=.")
		case inst.OpenAthensDomain != "":
			add(check, Warn, "OpenAthens takes precedence over EZproxy", "Clear openathens_domain and restart the daemon to use EZproxy.")
		default:
			add(check, Pass, "EZproxy prefix is valid. This check does not test library access.", "")
		}
	}
}
