// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package openalex

import (
	"context"
	"strings"

	"papio/internal/resolver"
	"papio/internal/work"
)

// venueSource is the part of an OpenAlex source object that names a serial.
type venueSource struct {
	DisplayName string   `json:"display_name"`
	ISSNL       string   `json:"issn_l"`
	ISSN        []string `json:"issn"`
	Type        string   `json:"type"`
}

// reportVenue reports the record's primary source. A repository hosts a copy;
// it is not the journal a library would subscribe to.
func reportVenue(ctx context.Context, record workRecord) {
	if record.PrimaryLocation == nil || record.PrimaryLocation.Source == nil {
		return
	}
	source := record.PrimaryLocation.Source
	if strings.EqualFold(source.Type, "repository") {
		return
	}
	resolver.ReportVenue(ctx, work.NewVenue(source.DisplayName, append([]string{source.ISSNL}, source.ISSN...)...))
}
