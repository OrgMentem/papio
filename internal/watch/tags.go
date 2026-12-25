// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package watch

import (
	"encoding/json"

	"papio/internal/protocol"
)

// TaggedWatch is a watch with the Zotero tags it puts on the papers it queues.
// Watch itself keeps them off the wire: older clients decode the watch.add,
// watch.edit_v1 and watch.list results strictly, so only the methods that came
// with the tags carry them.
type TaggedWatch struct {
	Watch
	Tags []string `json:"tags,omitempty"`
}

// Tagged returns the wire shape that names the watch's tags.
func (w Watch) Tagged() TaggedWatch { return TaggedWatch{Watch: w, Tags: w.Tags} }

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
