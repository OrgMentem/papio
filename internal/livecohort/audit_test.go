// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package livecohort

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"papio/internal/bench"
)

const auditTitle = "Adaptive sampling for community detection in sparse networks"

func auditRequest() bench.Request {
	return bench.Request{
		DOI: "10.5555/synth.2024.001", Title: auditTitle,
		Authors: []string{"Vargas, Elena", "Kenji Tanaka"}, Year: 2024,
	}
}

// auditProse is readable text that names no requested title word or author.
func auditProse() string {
	var b strings.Builder
	b.WriteString("\nthe purpose of this study\n")
	for i := range 2 * auditProseWords {
		fmt.Fprintf(&b, "w%dx ", i)
	}
	return b.String()
}

func TestAuditJudgesCitation(t *testing.T) {
	doi := "doi:10.5555/synth.2024.001\n"
	heading := auditTitle + "\nElena Vargas1, Kenji Tanaka2\n"
	noID := auditRequest()
	noID.DOI = ""
	onlyDOI := bench.Request{DOI: "https://doi.org/10.5555/SYNTH.2024.001"}
	short := bench.Request{Title: "Deep learning", Authors: []string{"Yann LeCun"}}
	erratum := auditRequest()
	erratum.Title = "Erratum to: " + auditTitle

	for _, tc := range []struct {
		name        string
		request     bench.Request
		front, next string
		want        AuditIdentity
	}{
		{"title author and DOI", auditRequest(), heading + doi, "", AuditMatch},
		{"wrapped title and DOI", auditRequest(), "Adaptive samp-\nling for community detection\nin sparse networks\nElena Vargas\n10.5555/\nsynth.2024.001", "", AuditMatch},
		{"no identifier printed", auditRequest(), heading, "", AuditMatch},
		{"repository cover", auditRequest(), "University repository\ndoi:10.9999/repo.1\n", heading + doi, AuditMatch},
		{"section on page 2", auditRequest(), heading + doi, "Supplementary information\nis available online\n", AuditMatch},
		{"requested erratum", erratum, "Erratum to: " + heading + doi, "", AuditMatch},
		{"request names no identifier", noID, heading + "doi:10.9999/any.1", "", AuditMatch},

		{"other DOI on same title", auditRequest(), heading + "doi:10.9999/preprint.7\n", "", AuditInconclusive},
		{"requested DOI cited on page 2", auditRequest(), heading + "doi:10.9999/preprint.7\n", "see " + doi, AuditInconclusive},
		{"supplement DOI", auditRequest(), heading + "doi:10.5555/synth.2024.001.s001\n", "", AuditInconclusive},
		{"longer title", auditRequest(), "Update to adaptive sampling for community detection in sparse networks\nElena Vargas\n" + doi, "", AuditInconclusive},
		{"erratum", auditRequest(), "Erratum\n" + heading + doi, "", AuditInconclusive},
		{"supplement", auditRequest(), "Supporting Information for\n" + heading + doi, "", AuditInconclusive},
		{"other author", auditRequest(), auditTitle + "\nMaria Okafor\n" + doi, "", AuditInconclusive},
		{"author only cited", auditRequest(), auditTitle + "\nMaria Okafor\nafter Vargas et al. and Tanaka 2019\n" + doi, "", AuditInconclusive},
		{"short title", short, "Deep learning\nYann LeCun\n", "", AuditInconclusive},
		{"title differs only in typesetting", auditRequest(), "Adaptive sampling: detection of community structure for networks in sparse\ndoi:10.9999/x.1\n" + auditProse(), "", AuditInconclusive},
		{"unreadable text", auditRequest(), "doi:10.9999/x.1\n%% ## 77", "", AuditInconclusive},
		{"empty", auditRequest(), "", "", AuditInconclusive},

		{"near title with its own DOI", auditRequest(), "Adaptive sampling for link prediction in sparse networks\nElena Vargas\ndoi:10.5555/synth.2024.002\n" + auditProse(), "", AuditMismatch},
		{"unrelated paper", noID, "Soil chemistry\nMaria Okafor\n" + auditProse(), "", AuditMismatch},

		{"DOI only", onlyDOI, "Some paper\nhttps://doi.org/10.5555/synth.2024.001.\n", "", AuditMatch},
		{"DOI only with figure DOI", onlyDOI, doi + "10.5555/synth.2024.001.g001\n", "", AuditMatch},
		{"DOI only beside another", onlyDOI, doi + "doi:10.9999/x.1\n", "", AuditInconclusive},
		{"DOI only on page 2", onlyDOI, "Some paper\n", doi, AuditInconclusive},
		{"DOI only in reference list", onlyDOI, "Some paper\nReferences\nVargas E. Sampling. " + doi, "", AuditInconclusive},
		{"DOI only in numbered reference", onlyDOI, "Some paper\n\n[3] Vargas E, Tanaka K. Sampling.\nJ Synth 2024. " + doi, "", AuditInconclusive},
		{"DOI only in author-year footnote", onlyDOI, "Some paper\n\nVargas, E. (2024). Sampling.\nJ Synth. " + doi, "", AuditInconclusive},
		{"DOI only in its own citation", onlyDOI, "Some paper\n\nCitation: Vargas E,\nTanaka K, (2024) Sampling.\nJ Synth. " + doi, "", AuditMatch},
		{"DOI only cited and in masthead", onlyDOI, "J Synth 2024 " + doi + "\n1. Vargas E. Sampling. " + doi, "", AuditMatch},
		{"DOI only with longer DOI", onlyDOI, "doi:10.5555/synth.2024.0012\n" + auditProse(), "", AuditInconclusive},
		{"arXiv stamp", bench.Request{ArXiv: "2401.01234"}, "arXiv:2401.01234v3 [cs.LG]\ndoi:10.9999/x.1", "", AuditMatch},
		{"other arXiv version", bench.Request{ArXiv: "2401.01234v1"}, "arXiv:2401.01234v3 [cs.LG]\n", "", AuditInconclusive},
		{"longer PMID", bench.Request{PMID: "12345"}, "PMID: 123456\n", "", AuditInconclusive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, evidence := newCitation(tc.request).judge(tc.front, tc.next, false)
			if got != tc.want {
				t.Fatalf("got %s, want %s: %q", got, tc.want, evidence)
			}
		})
	}
}

// A publisher can print no DOI on the opening pages. An identifier-only
// request then needs a citation from the cohort, and only the audit sees it.
func TestAuditExpectedCitation(t *testing.T) {
	page := "Synthetic Proceedings 2024 Downloaded from publisher.example\non 01/02/26.\n\n" +
		auditTitle + "\n\nElena Ruiz-Vargas, Kenji Tanaka† , and Maria Okafor\nDepartment of Examples\n" + auditProse()
	expected := func(author string, year int) *bench.ExpectedCitation {
		return &bench.ExpectedCitation{Title: auditTitle, Authors: []string{author}, Year: year}
	}
	other := expected("Priya Nair", 2024)
	other.Title = "Glacial sediment transport beneath coastal mountains"
	doi := "doi:10.5555/synth.2024.001\n"
	unrelated := "Soil chemistry\nMaria Okafor\n" + auditProse()
	entry := "Tanaka K, Vargas E. (2024)\n" + auditTitle + "\nJ Synth. " + doi

	for _, tc := range []struct {
		name     string
		expected *bench.ExpectedCitation
		page     string
		want     AuditIdentity
	}{
		{"identifier alone", nil, page, AuditInconclusive},
		{"title author and adjacent year", expected("Elena Ruiz-Vargas", 2024), page + "\n© 2023 The Authors.\n", AuditMatch},
		{"no year statement", expected("Kenji Tanaka", 2024), page, AuditMatch},
		{"prose about another year", expected("Kenji Tanaka", 2024), page + "\nthe survey published in 2015\n", AuditMatch},
		{"one of several years agrees", expected("Kenji Tanaka", 2024), page + "\nCopyright (c) 2019\nPublished online: 3 March 2024\n", AuditMatch},
		{"other edition by year", expected("Kenji Tanaka", 2024), page + "\n© The Author(s) 2019\n", AuditInconclusive},
		{"printed DOI outweighs year", expected("Kenji Tanaka", 2024), page + "\n© 2019\ndoi:10.5555/synth.2024.001\n", AuditMatch},
		{"other author", expected("Priya Nair", 2024), page, AuditInconclusive},
		{"other work", other, page, AuditMismatch},
		{"prose with a year and no preposition", expected("Kenji Tanaka", 2024), page + "\nwe published 2015 results separately\n", AuditMatch},
		{"wrapped prose with a year", expected("Kenji Tanaka", 2024), page + "\nin work that we\npublished 2015 results are separate\n", AuditMatch},
		{"other edition by publication date", expected("Kenji Tanaka", 2024), page + "\nReceived 2 May 2018; published 3 March 2019\n", AuditInconclusive},
		{"other edition by publisher", expected("Kenji Tanaka", 2024), page + "\nFirst published 2019 by Example Press\n", AuditInconclusive},

		{"title and DOI in reference list", expected("Kenji Tanaka", 2024), unrelated + "\nReferences\n\nKenji Tanaka and Elena Vargas\n" + auditTitle + "\n" + doi, AuditInconclusive},
		{"title and DOI in numbered reference", expected("Kenji Tanaka", 2024), unrelated + "\n\n[3] " + entry, AuditInconclusive},
		{"title and DOI in author-year reference", expected("Kenji Tanaka", 2024), unrelated + "\n\n" + entry, AuditInconclusive},
		{"title in reference without DOI", expected("Kenji Tanaka", 2024), unrelated + "\n\n[3] Tanaka K.\n" + auditTitle + "\nJ Synth 2024.\n", AuditInconclusive},
		{"title and DOI in its own citation", expected("Kenji Tanaka", 2024), "Example Journal\n\nCitation: " + entry, AuditMatch},
		{"own heading and cited DOI", expected("Kenji Tanaka", 2024), page + "\nReferences\n[3] " + entry, AuditMatch},
		{"cited DOI does not outweigh year", expected("Kenji Tanaka", 2024), page + "\n© 2019\nReferences\n[3] " + entry, AuditInconclusive},
		{"year in reference list", expected("Kenji Tanaka", 2024), page + "\nReferences\n[1] Okafor M. Soil atlas.\nCopyright 2015 Example Press.\n", AuditMatch},
		{"cited year does not hide other edition", expected("Kenji Tanaka", 2024), page + "\n© 2019\nReferences\n[1] Okafor M. Soil atlas.\nCopyright 2024 Example Press.\n", AuditInconclusive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := bench.Work{Key: "a", Request: bench.Request{DOI: "10.5555/synth.2024.001"}, ExpectedCitation: tc.expected}
			got, evidence := newCitation(work.Citation()).judge(tc.page, "", false)
			if got != tc.want {
				t.Fatalf("got %s, want %s: %q", got, tc.want, evidence)
			}
			if sent := workRequest(work, "run"); sent.Title != "" || len(sent.Authors) != 0 || sent.Year != 0 {
				t.Fatalf("submitted the expected citation: %+v", sent)
			}
		})
	}
}

// A reference list can start on page 1 and print the requested work on page 2.
func TestAuditContinuedReferences(t *testing.T) {
	front := "Soil chemistry\nMaria Okafor\n" + auditProse() + "\nReferences\n"
	next := auditTitle + "\nElena Vargas and Kenji Tanaka\ndoi:10.5555/synth.2024.001\n"
	if got, evidence := newCitation(auditRequest()).judge(front, next, false); got != AuditInconclusive {
		t.Fatalf("got %s: %q", got, evidence)
	}

	// A year in the continued list says nothing about the paper on page 1.
	front = auditTitle + "\nElena Vargas\n" + auditProse() + "\nReferences\n"
	next = "[2] Okafor M. Soil atlas.\nCopyright 2015 Example Press.\n"
	if got, evidence := newCitation(auditRequest()).judge(front, next, false); got != AuditMatch {
		t.Fatalf("cited year on page 2: got %s: %q", got, evidence)
	}
}

// Recognition errors remove words, so scanned text must not accuse a PDF.
func TestAuditScannedTextNeverMismatches(t *testing.T) {
	text := "Soil chemistry\ndoi:10.9999/x.1\n" + auditProse()
	if got, _ := newCitation(auditRequest()).judge(text, "", false); got != AuditMismatch {
		t.Fatalf("native text: got %s", got)
	}
	if got, _ := newCitation(auditRequest()).judge(text, "", true); got != AuditInconclusive {
		t.Fatalf("scanned text: got %s", got)
	}
}

func TestAuditRetainedBytes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell script converter")
	}
	tools := t.TempDir()
	t.Setenv("PATH", tools)
	// Page 1 prints the retained file. This one-page PDF has no page 2.
	script := "#!/bin/sh\n[ \"$2\" = 1 ] || exit 99\nfor last; do file=$path; path=$last; done\n/bin/cat \"$file\"\n"
	for name, body := range map[string]string{"pdftotext": script, "pdftoppm": "#!/bin/sh\nexit 1\n", "tesseract": "#!/bin/sh\nexit 1\n"} {
		if err := os.WriteFile(filepath.Join(tools, name), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	root := filepath.Join(dir, "artifacts")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	inspector := &StoreInspector{path: filepath.Join(dir, "papio.db")}
	body := []byte(auditTitle + "\nElena Vargas\ndoi:10.5555/synth.2024.001\n")
	sha := fmt.Sprintf("%x", sha256.Sum256(body))
	path := filepath.Join(root, sha+".pdf")
	check := func(digest string, bytes AuditBytes, identity AuditIdentity) {
		t.Helper()
		got := inspector.AuditRetained(t.Context(), digest, auditRequest())
		if got.Bytes != bytes || got.Identity != identity {
			t.Fatalf("got %+v, want %s and %s", got, bytes, identity)
		}
	}

	check(sha, AuditUnreadable, AuditInconclusive)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	check(sha, AuditIntact, AuditMatch)
	check("../artifacts/"+sha, AuditUnreadable, AuditInconclusive)

	// The text still names the paper, but these are not the accepted bytes.
	if err := os.WriteFile(path, append(body, ' '), 0o600); err != nil {
		t.Fatal(err)
	}
	check(sha, AuditCorrupt, AuditInconclusive)

	if err := os.Rename(path, filepath.Join(dir, "elsewhere.pdf")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "elsewhere.pdf"), path); err != nil {
		t.Fatal(err)
	}
	check(sha, AuditUnreadable, AuditInconclusive)
}
