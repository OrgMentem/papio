package cli

import (
	"bytes"
	"fmt"

	"papio/internal/batch"
	"papio/internal/protocol"
	"papio/internal/typedid"
)

// listedIdentifier is one classified line of an identifier-list file.
type listedIdentifier struct {
	line int
	text string
	ids  *protocol.Identifiers
}

// isIdentifierList reports whether batch input that Detect left as JSONL is a
// plain identifier list: its first non-blank byte opens neither a JSON object
// nor a JSON array. Empty input stays on the JSONL path and its own error.
func isIdentifierList(data []byte) bool {
	trimmed := bytes.TrimLeft(data, " \t\r\n\ufeff")
	return len(trimmed) != 0 && trimmed[0] != '{' && trimmed[0] != '['
}

// parseIdentifierLines classifies one identifier per line by reusing the
// positional classifier of `papio acquire <arg>`. Blank and `#` lines are
// skipped. Any unclassifiable line refuses the whole file, naming its number.
func parseIdentifierLines(data []byte) ([]listedIdentifier, error) {
	var listed []listedIdentifier
	err := batch.ScanIdentifiers(bytes.NewReader(data), func(line int, text string) error {
		ids, err := typedid.Classify(text)
		if err != nil {
			return fmt.Errorf("identifier list line %d: %w", line, withSchemeFlags(err))
		}
		listed = append(listed, listedIdentifier{line: line, text: text, ids: ids})
		return nil
	})
	return listed, err
}
