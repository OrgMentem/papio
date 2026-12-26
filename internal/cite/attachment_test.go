// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cite

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestAttachmentGoldens pins the whole document with and without attachments:
// a record without a File must render exactly as it did before the field existed.
func TestAttachmentGoldens(t *testing.T) {
	absolute, relative := article(), article()
	absolute.File = "/home/reader/My Papers/a;b/3f2a.pdf"
	relative.File = "pdfs/3f2a.pdf"
	for name, tc := range map[string]struct {
		format  string
		records []Record
	}{
		"plain.ris":    {"ris", []Record{article()}},
		"plain.bib":    {"bibtex", []Record{article()}},
		"attached.ris": {"ris", []Record{absolute, relative}},
		"attached.bib": {"bibtex", []Record{absolute, relative}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Render(tc.format, tc.records)
			if err != nil {
				t.Fatal(err)
			}
			want, err := os.ReadFile(filepath.Join("testdata", name))
			if err != nil {
				t.Fatal(err)
			}
			// Git may check the goldens out with either line ending; RIS's CRLF
			// has its own test.
			if normalize := func(b []byte) []byte { return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")) }; !bytes.Equal(normalize(got), normalize(want)) {
				t.Fatalf("%s =\n%s\nwant\n%s", name, got, want)
			}
		})
	}
}

func TestAttachmentPathForms(t *testing.T) {
	for _, tc := range []struct{ path, ris, bib string }{
		{"/p/50% #1.pdf", "file:///p/50%25%20%231.pdf", ":/p/50% #1.pdf:application/pdf"},
		{"C:/Papers/a.pdf", "file:///C:/Papers/a.pdf", `:C\:/Papers/a.pdf:application/pdf`},
		{"//nas/share/a.pdf", "file://nas/share/a.pdf", "://nas/share/a.pdf:application/pdf"},
		{"two  spaces/a.pdf", "two  spaces/a.pdf", ":two  spaces/a.pdf:application/pdf"},
		{`odd\name/a.pdf`, `odd\name/a.pdf`, `:odd\\name/a.pdf:application/pdf`},
	} {
		record := Record{Title: "T", File: tc.path}
		if got := string(RIS([]Record{record})); !strings.Contains(got, "L1  - "+tc.ris+"\r\n") {
			t.Errorf("RIS(%q) = %q, want L1 %q", tc.path, got, tc.ris)
		}
		if got := string(BibTeX([]Record{record})); !strings.Contains(got, "  file = {"+tc.bib+"},\n") {
			t.Errorf("BibTeX(%q) = %q, want file %q", tc.path, got, tc.bib)
		}
	}
}

func TestCheckAttachmentPath(t *testing.T) {
	for path, ok := range map[string]bool{
		"/papers/a.pdf": true, "/pa{pe}rs/a.pdf": true,
		"/pa{pers/a.pdf": false, "/pa}pe{rs/a.pdf": false,
		"/pa\npers/a.pdf": false, "/pa\x1bpers/a.pdf": false,
	} {
		if err := CheckAttachmentPath(path); (err == nil) != ok {
			t.Errorf("CheckAttachmentPath(%q) = %v, want ok=%v", path, err, ok)
		}
	}
}

func TestCSLJSONCarriesNoAttachment(t *testing.T) {
	plain, attached := article(), article()
	attached.File = "/p/a.pdf"
	want, _ := CSLJSON([]Record{plain})
	if got, _ := CSLJSON([]Record{attached}); !bytes.Equal(got, want) {
		t.Fatalf("CSL-JSON = %s, want it unchanged by an attachment", got)
	}
}

func TestIdentifiesWork(t *testing.T) {
	for _, tc := range []struct {
		record Record
		want   bool
	}{
		{Record{DOI: "10.5555/a"}, true},
		{Record{PMID: "1"}, true},
		{Record{ArXiv: "2401.00001"}, true},
		{Record{PMCID: "PMC1"}, true},
		{Record{OpenAlex: "W1"}, true},
		{Record{ISBN: "9780306406157", Title: "A chapter"}, false},
		{Record{Title: "T", Authors: []string{"A"}, Year: 2020}, false},
	} {
		if got := tc.record.IdentifiesWork(); got != tc.want {
			t.Errorf("%+v: IdentifiesWork = %v, want %v", tc.record, got, tc.want)
		}
	}
}
