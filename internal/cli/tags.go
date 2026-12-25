// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"strings"

	"papio/internal/protocol"

	"github.com/spf13/cobra"
)

const tagFlagUsage = "Zotero tag to add to the imported item (repeatable; commas are part of the name)"

// addTagFlag registers the repeatable --tag flag. It is a StringArray because
// a Zotero tag name may contain a comma.
func addTagFlag(command *cobra.Command, tags *[]string, usage string) {
	command.Flags().StringArrayVar(tags, "tag", nil, usage)
}

// parseTagFlag checks the --tag values before anything is submitted.
func parseTagFlag(tags []string) ([]string, error) {
	if err := protocol.ValidateTags("--tag", tags); err != nil {
		return nil, &usageError{err: err}
	}
	return protocol.NormalizeTags(tags), nil
}

// parseTagEdit reads --tag on an edit, where one empty value clears the list.
func parseTagEdit(tags []string) ([]string, error) {
	if len(tags) == 1 && strings.TrimSpace(tags[0]) == "" {
		return []string{}, nil
	}
	return parseTagFlag(tags)
}
