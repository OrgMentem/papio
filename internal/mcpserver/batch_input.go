// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package mcpserver

import (
	"encoding/json"
	"fmt"
	"strings"

	"papio/internal/batch"
)

// Keep the original works array and also accept a pasted identifier list.
func batchWorksSchema(property map[string]any) {
	delete(property, "type")
	property["oneOf"] = []map[string]any{
		{"type": "string", "description": "One identifier per line; blank and # lines are ignored."},
		{"type": "array", "minItems": 1, "maxItems": batch.MaxWorks,
			"items": map[string]any{"type": []string{"string", "object"}}},
	}
}

func parseBatchWorks(value any) (batch.Input, error) {
	if text, ok := value.(string); ok {
		if len(text) > 8<<20 {
			return batch.Input{}, fmt.Errorf("batch input exceeds 8 MiB")
		}
		return batch.ParseIdentifierList(strings.NewReader(text))
	}
	works, ok := value.([]any)
	if !ok || len(works) == 0 {
		return batch.Input{}, fmt.Errorf("works must contain 1 to %d entries", batch.MaxWorks)
	}
	if len(works) > batch.MaxWorks {
		return batch.Input{}, fmt.Errorf("batch exceeds maximum of %d works", batch.MaxWorks)
	}
	var input batch.Input
	for i, item := range works {
		if text, ok := item.(string); ok {
			if err := input.AddIdentifier(i+1, text); err != nil {
				return batch.Input{}, err
			}
			continue
		}
		raw, err := json.Marshal(item)
		if err != nil {
			return batch.Input{}, fmt.Errorf("encoding batch work %d: %w", i+1, err)
		}
		if err := input.AddWork(raw); err != nil {
			return batch.Input{}, fmt.Errorf("batch work %d: %w", i+1, err)
		}
	}
	return input, input.Validate()
}
