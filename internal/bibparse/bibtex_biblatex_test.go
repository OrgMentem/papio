package bibparse

import "testing"

// BibLaTeX names the publication date `date`; `year` is the legacy field.
func TestParseBibTeXReadsBibLaTeXDate(t *testing.T) {
	for _, tt := range []struct {
		name, fields string
		want         int
	}{
		{"full date", "date = {2021-03-04}", 2021},
		{"range", "date = {2019-12/2020-01}", 2019},
		{"year wins before date", "year = {2018}, date = {2021}", 2018},
		{"year wins after date", "date = {2021}, year = {2018}", 2018},
		{"unreadable year falls back to date", "year = {in press}, date = {2021}", 2021},
		{"year out of range is not taken from date", "date = {0900}", 0},
		{"url date is not the publication date", "urldate = {2024-01-01}", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			records, err := parseBibTeX([]byte("@article{a, title = {T}, " + tt.fields + "}"))
			if err != nil {
				t.Fatal(err)
			}
			if got := records[0].Year; got != tt.want {
				t.Fatalf("year = %d, want %d", got, tt.want)
			}
		})
	}
}
