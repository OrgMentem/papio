// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package job

import "encoding/json"

// storedPolicy is the jobs.policy_json document. It carries the import tags
// that Policy keeps off the wire: Row is the row of the ratified jobs.list_v2
// result and of jobs.get, and clients decode both with DisallowUnknownFields,
// so a new policy key there would make an older papio reject the response
// (ADR-0009). An older binary ignores the extra key when it reads the store.
type storedPolicy struct {
	Policy
	ImportTags      []string `json:"import_tags,omitempty"`
	ResolverChoices []string `json:"resolver_choices,omitempty"`
}

func encodePolicy(pol Policy) ([]byte, error) {
	return json.Marshal(storedPolicy{Policy: pol, ImportTags: pol.ImportTags, ResolverChoices: pol.ResolverChoices})
}

func decodePolicy(raw string, pol *Policy) error {
	stored := storedPolicy{Policy: *pol}
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return err
	}
	*pol = stored.Policy
	pol.ImportTags = stored.ImportTags
	pol.ResolverChoices = stored.ResolverChoices
	return nil
}
