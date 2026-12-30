// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package app

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"papio/internal/config"
	"papio/internal/fetch"
	"papio/internal/pdf"
	"papio/internal/work"
)

// The columns split the native title and push the author below the byline
// window. The DOI sits in the page-one footer, not the blind DOI window.
func browserIdentityFixture(t *testing.T) (work.Work, pdf.ValidationReport, string) {
	t.Helper()
	target := work.Work{DOI: "10.1002/example", Title: "Methods for Measuring Scholarly Communication", Authors: []string{"Helen Carter"}, Year: 2024}
	body := strings.Repeat("Research groups compare the results of several independent observations. ", 32)
	native := "Scholarly Communication\nMethods for Measuring\n" + body + "\nHelen Carter\nDOI: " + target.DOI + "\n\f"
	image := target.Title + "\nHelen Carter\n2024\nDOI: " + target.DOI + "\nAbstract\n" + body
	report := pdf.ValidationReport{
		Payload:    pdf.PayloadReport{OK: true},
		Structural: pdf.StructuralReport{Valid: true, Pages: 8},
		Text:       pdf.TextReport{Chars: int64(len(native)), Excerpt: native},
		Identity:   pdf.MatchIdentity(native, target),
	}
	if report.Identity.Result != pdf.IdentityReview {
		t.Fatalf("native identity = %+v, want review", report.Identity)
	}
	return target, report, image
}

// Use the production bounded page reader, without requiring installed tools
// or letting a fixture touch the developer's Downloads folder.
func browserIdentityTools(t *testing.T, image string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fixture converters require /bin/sh")
	}
	dir := t.TempDir()
	for name, script := range map[string]string{
		"pdftoppm": `[ "$1" = -f ] && [ "$2" = 1 ] && [ "$3" = -l ] && [ "$4" = 1 ] || exit 1
for prefix; do :; done
printf 'raster' > "$prefix-1.png"`,
		"tesseract": `printf '%s' "$PAPIO_TEST_PAGE_ONE"`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	t.Setenv("PAPIO_TEST_PAGE_ONE", image)
}

func TestRecoverBrowserIdentityRequiresIndependentAgreement(t *testing.T) {
	target, native, image := browserIdentityFixture(t)
	browserIdentityTools(t, image)
	path := filepath.Join(t.TempDir(), "paper.pdf")
	if err := os.WriteFile(path, pdfBytes("mixed layout"), 0o600); err != nil {
		t.Fatal(err)
	}
	digest, err := fileSHA256(path)
	if err != nil {
		t.Fatal(err)
	}
	result := fetch.Result{TempPath: path, SHA256: digest}
	svc := &Service{Config: config.Default()}
	if recovered := svc.recoverBrowserIdentity(t.Context(), result, target, &native); recovered == nil || !recovered.Text.OCRUsed || recovered.Identity.Result != pdf.IdentityPass {
		t.Fatalf("matching image did not recover the byline: %+v", recovered)
	}
	for _, tc := range []struct {
		name string
		edit func(*pdf.ValidationReport)
	}{
		{"native OCR already spent", func(r *pdf.ValidationReport) { r.Text.OCRUsed = true }},
		{"native text inconclusive", func(r *pdf.ValidationReport) { r.Text.NeedsReview = true }},
		{"unsafe file", func(r *pdf.ValidationReport) { r.Structural.HasEmbeddedFiles = true }},
		{"original correction", func(r *pdf.ValidationReport) { r.Text.Excerpt = "Correction to:\n" + r.Text.Excerpt }},
		{"original year lost by OCR", func(r *pdf.ValidationReport) { r.Text.Excerpt = "2021\n" + r.Text.Excerpt }},
		{"OCR reads cover instead of foreign article", func(r *pdf.ValidationReport) {
			r.Text.Excerpt = "Repository cover sheet\n" + r.Text.Excerpt + "Unrelated study\nDOI: 10.9999/other\n\f"
		}},
		{"only OCR supplies the surname", func(r *pdf.ValidationReport) {
			r.Text.Excerpt = strings.Replace(r.Text.Excerpt, "Helen Carter", "Helen Carters", 1)
		}},
		{"original supplement", func(r *pdf.ValidationReport) {
			r.Text.Excerpt = "Journal  Supplementary material\n" + r.Text.Excerpt
		}},
		{"mixed front DOIs", func(r *pdf.ValidationReport) { r.Text.Excerpt = "10.9999/correction\n" + r.Text.Excerpt }},
		{"foreign preprint", func(r *pdf.ValidationReport) {
			r.Text.Excerpt = strings.ReplaceAll(r.Text.Excerpt, target.DOI, "10.9999/preprint")
		}},
		{"identifier on next leaf", func(r *pdf.ValidationReport) { r.Text.Excerpt = strings.ReplaceAll(r.Text.Excerpt, "DOI:", "\fDOI:") }},
		{"no native title words", func(r *pdf.ValidationReport) {
			r.Text.Excerpt = "Unrelated optics\nDOI: " + target.DOI + "\f" + target.Title
		}},
		{"mixed metadata", func(r *pdf.ValidationReport) {
			r.Metadata = pdf.MetadataFields{{Field: "xmp/prism:doi", Value: target.DOI}, {Field: "xmp/prism:url", Value: "https://doi.org/10.9999/other"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := native
			tc.edit(&report)
			if got := svc.recoverBrowserIdentity(t.Context(), result, target, &report); got != nil {
				t.Fatalf("image overruled native evidence: %+v", got.Identity)
			}
		})
	}
	for name, alternate := range map[string]string{
		"sparse":              image[:120],
		"correction":          "Correction to:\n" + image,
		"OCR break":           "Header\fCorrection to:\n" + image,
		"cover citation":      "Repository cover sheet\n" + image,
		"foreign DOI":         strings.ReplaceAll(image, target.DOI, "10.9999/preprint"),
		"multiple DOIs":       "10.9999/other\n" + image,
		"missing DOI":         strings.ReplaceAll(image, target.DOI, ""),
		"wrong author":        strings.ReplaceAll(image, "Helen Carter", "Pat Jones"),
		"cited author":        "Carter 2024\n" + strings.Replace(image, "Helen Carter\n2024", "Abstract", 1),
		"wrong year":          strings.ReplaceAll(image, "2024", "2025"),
		"title is a citation": strings.ReplaceAll(image, target.Title, "Update to "+target.Title),
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("PAPIO_TEST_PAGE_ONE", alternate)
			if got := svc.recoverBrowserIdentity(t.Context(), result, target, &native); got != nil {
				t.Fatalf("accepted conflicting image: %+v", got.Identity)
			}
		})
	}
	svc.Config.PDF.OCREnabled = false
	if got := svc.recoverBrowserIdentity(t.Context(), result, target, &native); got != nil {
		t.Fatal("recovered despite disabled OCR")
	}
	svc.Config.PDF.OCREnabled = true
	if err := os.WriteFile(path, pdfBytes("changed after validation"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := svc.recoverBrowserIdentity(t.Context(), result, target, &native); got != nil {
		t.Fatal("recovered a different file under the original digest")
	}
}
