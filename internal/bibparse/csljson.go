package bibparse

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

type cslJSONItem struct {
	ID     json.RawMessage `json:"id"`
	DOI    string          `json:"DOI"`
	PMID   json.RawMessage `json:"PMID"`
	PMCID  json.RawMessage `json:"PMCID"`
	Title  string          `json:"title"`
	Author []cslJSONAuthor `json:"author"`
	Issued json.RawMessage `json:"issued"`
}

type cslJSONAuthor struct {
	Literal     string `json:"literal"`
	Given       string `json:"given"`
	Dropping    string `json:"dropping-particle"`
	NonDropping string `json:"non-dropping-particle"`
	Family      string `json:"family"`
}

type cslJSONIssued struct {
	DateParts []json.RawMessage `json:"date-parts"`
}

func parseCSLJSON(data []byte) ([]Record, error) {
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && trimmed[0] != '[' {
		return nil, fmt.Errorf("csl-json: expected a top-level array of items")
	}

	var rawItems []json.RawMessage
	if err := json.Unmarshal(data, &rawItems); err != nil {
		return nil, fmt.Errorf("csl-json: decode: %w", err)
	}
	if len(rawItems) == 0 {
		return nil, noEntries("csl-json: no items found")
	}

	items := make([]cslJSONItem, len(rawItems))
	for i, rawItem := range rawItems {
		rawItem = bytes.TrimSpace(rawItem)
		if len(rawItem) == 0 || rawItem[0] != '{' {
			return nil, fmt.Errorf("csl-json: item %d: expected an object", i)
		}
		if err := json.Unmarshal(rawItem, &items[i]); err != nil {
			return nil, fmt.Errorf("csl-json: item %d: decode: %w", i, err)
		}
	}

	records := make([]Record, 0, len(items))
	for _, item := range items {
		record := Record{
			SourceKey: cslJSONValue(item.ID),
			DOI:       strings.TrimPrefix(item.DOI, "https://doi.org/"),
			PMID:      cslJSONValue(item.PMID),
			PMCID:     pmcidValue(cslJSONValue(item.PMCID)),
			Title:     item.Title,
			Authors:   cslJSONAuthors(item.Author),
			Year:      cslJSONYear(item.Issued),
		}
		records = append(records, record)
	}
	return records, nil
}

// joinParticle puts a name particle before rest. An elided or hyphenated
// particle ("d'", "al-") is written against the name.
func joinParticle(particle, rest string) string {
	if particle == "" || strings.HasSuffix(particle, "'") || strings.HasSuffix(particle, "’") || strings.HasSuffix(particle, "-") {
		return particle + rest
	}
	return particle + " " + rest
}

func cslJSONAuthors(authors []cslJSONAuthor) []string {
	result := make([]string, 0, len(authors))
	for _, author := range authors {
		if author.Literal != "" {
			result = append(result, author.Literal)
			continue
		}
		family := strings.TrimSpace(author.Family)
		for _, particle := range []string{author.NonDropping, author.Dropping} {
			family = joinParticle(strings.TrimSpace(particle), family)
		}
		// Joining Fields drops the gaps that absent parts would leave.
		name := strings.Join(strings.Fields(author.Given+" "+family), " ")
		if name != "" {
			result = append(result, name)
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

func cslJSONYear(raw json.RawMessage) int {
	var date string
	if err := json.Unmarshal(raw, &date); err == nil {
		// CSL also permits EDTF strings, including uncertain dates and
		// intervals. Recover only a complete leading four-digit year.
		if len(date) < 4 {
			return 0
		}
		for i := range 4 {
			if date[i] < '0' || date[i] > '9' {
				return 0
			}
		}
		year, _ := strconv.Atoi(date[:4])
		return year
	}

	var issued cslJSONIssued
	if err := json.Unmarshal(raw, &issued); err != nil || len(issued.DateParts) == 0 {
		return 0
	}

	var firstPart []json.RawMessage
	if err := json.Unmarshal(issued.DateParts[0], &firstPart); err != nil || len(firstPart) == 0 {
		return 0
	}

	year, err := strconv.Atoi(cslJSONValue(firstPart[0]))
	if err != nil {
		return 0
	}
	return year
}

func cslJSONValue(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}

	var value string
	if err := json.Unmarshal(raw, &value); err == nil {
		return value
	}

	var number json.Number
	if err := json.Unmarshal(raw, &number); err == nil {
		return number.String()
	}
	return ""
}
