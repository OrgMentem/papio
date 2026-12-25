// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package watch

import (
	"encoding/json"

	"papio/internal/protocol"
)

// TaggedCreateInput is CreateInput plus the watch's tags.
type TaggedCreateInput struct {
	CreateInput
	Tags []string `json:"tags,omitempty"`
}

// Input returns the store input.
func (in TaggedCreateInput) Input() CreateInput {
	in.CreateInput.Tags = in.Tags
	return in.CreateInput
}

// TaggedEditInput is EditInput plus a replacement tag list. A nil Tags keeps
// the watch's tags and an empty list clears them.
type TaggedEditInput struct {
	EditInput
	Tags *[]string `json:"tags,omitempty"`
}

// Input returns the store input.
func (in TaggedEditInput) Input() EditInput {
	in.EditInput.Tags = in.Tags
	return in.EditInput
}

func encodeTags(tags []string) (string, error) {
	if len(tags) == 0 {
		return "[]", nil
	}
	data, err := json.Marshal(tags)
	return string(data), err
}

// withTags returns a copy of the works carrying the watch's tags.
func withTags(works []protocol.WorkRequest, tags []string) []protocol.WorkRequest {
	out := make([]protocol.WorkRequest, len(works))
	for i, request := range works {
		request.Tags = protocol.NormalizeTags(tags, request.Tags)
		out[i] = request
	}
	return out
}
