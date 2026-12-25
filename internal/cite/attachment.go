// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cite

import (
	"errors"
	"net/url"
	"strings"

	"papio/internal/store"
)

// CheckAttachmentPath reports whether every attachment-carrying projection can
// name path exactly. The text projections drop control bytes and BibTeX counts
// even escaped braces, so a path with either would import as a different file.
func CheckAttachmentPath(path string) error {
	if store.StripTerminalControls(path) != path {
		return errors.New("the path contains control characters")
	}
	if !balancedBraces(path) {
		return errors.New("the path contains unbalanced braces")
	}
	return nil
}

// balancedBraces reports whether BibTeX can hold path in a braced value.
func balancedBraces(path string) bool {
	depth := 0
	for _, r := range path {
		switch r {
		case '{':
			depth++
		case '}':
			depth--
			if depth < 0 {
				return false
			}
		}
	}
	return depth == 0
}

// risAttachment renders the L1 value: a file URI for an absolute path, and the
// plain path for one relative to the export file, which is the form reference
// managers write beside their own exports.
func risAttachment(path string) string {
	switch {
	case strings.HasPrefix(path, "//"): // UNC share: //server/share/file.pdf
		host, rest, _ := strings.Cut(path[2:], "/")
		return (&url.URL{Scheme: "file", Host: host, Path: "/" + rest}).String()
	case strings.HasPrefix(path, "/"):
		return (&url.URL{Scheme: "file", Path: path}).String()
	case hasDriveLetter(path):
		return (&url.URL{Scheme: "file", Path: "/" + path}).String()
	default:
		return path
	}
}

func hasDriveLetter(path string) bool {
	return len(path) > 2 && path[1] == ':' && path[2] == '/' &&
		(path[0] >= 'a' && path[0] <= 'z' || path[0] >= 'A' && path[0] <= 'Z')
}

// The file field separates description, path and type with ':' and entries with
// ';', and escapes a literal separator with a backslash.
var bibtexFileEscaper = strings.NewReplacer("\\", "\\\\", ":", "\\:", ";", "\\;")

// bibTeXAttachment renders the JabRef file-field form with an empty description.
func bibTeXAttachment(path string) string {
	return ":" + bibtexFileEscaper.Replace(path) + ":application/pdf"
}
