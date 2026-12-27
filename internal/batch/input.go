// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package batch

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"papio/internal/protocol"
	"papio/internal/typedid"
)

const MaxWorks = 50

// Input keeps source information that a daemon WorkRequest cannot carry.
// Only work-request/1 supplies a caller ID. A generated ID can have exactly
// the same spelling, so never infer its origin from the string.
type Input struct {
	Requests   []protocol.WorkRequest
	callerIDs  map[int]bool
	lineErrors []LineError
}

// LineError names a physical file line or a one-based MCP array entry.
type LineError struct {
	Line    int    `json:"line"`
	Message string `json:"error"`
	// position excludes blank and comment lines, unlike Line.
	position int
}

func (e LineError) Error() string {
	return fmt.Sprintf("identifier list line %d: %s", e.Line, e.Message)
}

// AddWork decodes a structured record. Malformed documents fail the entire
// batch, including when they appear next to identifier strings over MCP.
func (in *Input) AddWork(data json.RawMessage) error {
	request, callerID, err := parseWork(data)
	if err != nil {
		return err
	}
	if callerID {
		if in.callerIDs == nil {
			in.callerIDs = make(map[int]bool)
		}
		in.callerIDs[len(in.Requests)] = true
	}
	in.Requests = append(in.Requests, request)
	return in.checkSize()
}

// ScanIdentifiers counts physical lines even when it skips a comment or blank.
// Campaigns require every row to parse; ad hoc batches keep the good rows.
func ScanIdentifiers(r io.Reader, visit func(int, string) error) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 4<<10), 1<<20)
	for line := 1; scanner.Scan(); line++ {
		text := scanner.Text()
		if line == 1 {
			text = strings.TrimPrefix(text, "\ufeff")
		}
		text = strings.TrimSpace(text)
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		if err := visit(line, text); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("reading identifier list: %w", err)
	}
	return nil
}

// ParseIdentifierList reads one plain identifier per line from a file or MCP.
func ParseIdentifierList(r io.Reader) (Input, error) {
	var in Input
	if err := ScanIdentifiers(r, in.AddIdentifier); err != nil {
		return Input{}, err
	}
	return in, in.Validate()
}

// AddIdentifier uses the positional classifier, then validates the normalized
// identifier just like a flat work. An unreadable line still occupies a slot.
func (in *Input) AddIdentifier(line int, text string) error {
	ids, err := typedid.Classify(text)
	if err == nil {
		request := protocol.WorkRequest{
			SchemaVersion: protocol.WorkRequestSchemaVersion,
			RequestID:     batchRequestID(ids, "", nil, 0),
			Identifiers:   ids, DesiredVersion: "any",
		}
		if err = request.Validate(); err == nil {
			in.Requests = append(in.Requests, request)
			return in.checkSize()
		}
	}
	message := batchSubmitError(err)
	var unknown *typedid.UnknownSchemeError
	if errors.As(err, &unknown) {
		message += "; specify the scheme, for example PMID: or ISBN: for ten digits"
	}
	in.lineErrors = append(in.lineErrors, LineError{
		Line: line, Message: message, position: len(in.Requests) + len(in.lineErrors),
	})
	return in.checkSize()
}

func (in Input) checkSize() error {
	if len(in.Requests)+len(in.lineErrors) > MaxWorks {
		return fmt.Errorf("batch exceeds maximum of %d works", MaxWorks)
	}
	return nil
}

func (in Input) identifierErrors() error {
	var errs []error
	for _, failure := range in.lineErrors {
		errs = append(errs, failure)
	}
	return errors.Join(errs...)
}

// Validate rejects an empty or oversized batch before a daemon starts.
func (in Input) Validate() error {
	if len(in.Requests) == 0 {
		if len(in.lineErrors) != 0 {
			return in.identifierErrors()
		}
		return errors.New("batch contains no works")
	}
	return in.checkSize()
}

// position maps a valid request back to its zero-based manifest position.
func (in Input) position(index int) int {
	for _, failure := range in.lineErrors {
		if failure.position > index {
			break
		}
		index++
	}
	return index
}
