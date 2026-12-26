// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package accessgap

import (
	"bytes"
	"encoding/csv"
	"strconv"
	"strings"

	"papio/internal/store"
)

// CSV renders one row per journal and decade. It carries no job id, URL or
// session data: the file is meant to leave the user's hands.
func CSV(journals []Journal) ([]byte, error) {
	var b bytes.Buffer
	w := csv.NewWriter(&b)
	if err := w.Write([]string{"journal", "issn", "doi_prefix", "resolver", "year_from", "year_to",
		"papers", "library_refused", "library_not_asked", "document_delivery"}); err != nil {
		return nil, err
	}
	for _, j := range journals {
		for _, y := range j.Years {
			from, to := "", ""
			if y.From > 0 {
				from, to = strconv.Itoa(y.From), strconv.Itoa(y.To)
			}
			if err := w.Write([]string{csvText(j.Journal), j.ISSN, csvText(j.DOIPrefix), csvText(j.Resolver), from, to,
				strconv.Itoa(y.Papers), strconv.Itoa(y.LibraryRefused), strconv.Itoa(y.LibraryNotAsked), strconv.Itoa(y.DocumentDelivery)}); err != nil {
				return nil, err
			}
		}
	}
	w.Flush()
	return b.Bytes(), w.Error()
}

// csvText keeps a spreadsheet from running third-party text as a formula.
func csvText(value string) string {
	value = store.StripTerminalControls(strings.Join(strings.Fields(value), " "))
	if value != "" && strings.ContainsRune("=+-@", rune(value[0])) {
		return "'" + value
	}
	return value
}
