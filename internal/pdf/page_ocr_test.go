// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package pdf

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func pageOCRTools(t *testing.T, native string) Capability {
	t.Helper()
	return Capability{
		PDFToText: fakeTool(t, native),
		PDFToPPM: fakeTool(t, `
[ "$1" = -f ] && [ "$3" = -l ] && [ "$2" = "$4" ] && [ "$5" = -scale-to ] && [ "$6" = 2000 ] || exit 1
for prefix; do :; done
printf '%s' "$2" > "$prefix-$2.png"`),
		Tesseract: fakeTool(t, `printf 'scan %s: café\f' "$(cat "$1")"`),
	}
}

func TestExtractFrontOCR(t *testing.T) {
	tools := pageOCRTools(t, `exit 1`)
	path := writePDFWithPages(t, 2)
	opt := SemanticOptions{MinChars: 8, MaxExcerpt: 6}
	got, err := ExtractFrontOCR(t.Context(), path, tools, opt)
	if err != nil || !got.OCRUsed || got.NeedsReview || got.Excerpt != "scan 1" || got.Chars != 12 {
		t.Fatalf("first page = %+v, err=%v", got, err)
	}
	tools.Tesseract = fakeTool(t, `printf 'stamp\nstamp\nstamp\n'`)
	got, err = ExtractFrontOCR(t.Context(), path, tools, opt)
	if err != nil || !got.NeedsReview || !got.OCRUsed {
		t.Fatalf("repeated watermark = %+v, err=%v", got, err)
	}
	opt.OCRMaxOutput = 4
	if _, err := ExtractFrontOCR(t.Context(), path, tools, opt); err == nil || !strings.Contains(err.Error(), "output exceeds") {
		t.Fatalf("OCR cap: %v", err)
	}
}

func TestExtractPageTextOCRPreservesMixedPagesAndResumes(t *testing.T) {
	tools := pageOCRTools(t, `case "$2-$4" in
2-6) printf 'native two\f\fnative four\fmark\f\f' ;;
6-6) printf '\f' ;;
*) exit 1 ;;
esac`)
	opt := SemanticOptions{OCRPages: 2, MinChars: 8}
	path := writePDFWithPages(t, 9)
	req := PageTextRequest{FirstPage: 2, LastPage: 6, PagesTotal: 9}
	got, err := ExtractPageText(t.Context(), path, tools, opt, req)
	const want = "native two\fscan 3: café\fnative four\fscan 5: café\f"
	if err != nil || got.Text != want || !got.OCRUsed || !got.Truncated || got.FirstPage != 2 || got.LastPage != 6 || got.PagesTotal != 9 || got.Chars != int64(utf8.RuneCountInString(want)) {
		t.Fatalf("mixed read = %+v, err=%v", got, err)
	}
	req.FirstPage = got.LastPage
	got, err = ExtractPageText(t.Context(), path, tools, opt, req)
	if err != nil || !got.OCRUsed || got.Truncated || got.Text != "scan 6: café\f" || got.FirstPage != 6 || got.LastPage != 6 || got.PagesTotal != 9 {
		t.Fatalf("resume = %+v, err=%v", got, err)
	}
}

func TestExtractPageTextEmptyOCRPreservesNativeSpacing(t *testing.T) {
	tools := pageOCRTools(t, `printf ' \n\f'`)
	tools.Tesseract = fakeTool(t, `printf '\f'`)
	got, err := ExtractPageText(t.Context(), writePDFWithPages(t, 1), tools, SemanticOptions{}, PageTextRequest{PagesTotal: 1})
	if err != nil || got.OCRUsed || got.Text != " \n\f" {
		t.Fatalf("empty OCR replaced native page: %+v, err=%v", got, err)
	}
}

func TestExtractPageTextOCRStopsAtUnknownDocumentEnd(t *testing.T) {
	tools := pageOCRTools(t, `printf 'native one\f\f'`)
	got, err := ExtractPageText(t.Context(), writePDFWithPages(t, 2), tools,
		SemanticOptions{OCRPages: 1, MinChars: 8}, PageTextRequest{LastPage: 10})
	if err != nil || got.Text != "native one\fscan 2: café\f" || got.LastPage != 2 || got.PagesTotal != 2 || got.Truncated {
		t.Fatalf("read past EOF = %+v, err=%v", got, err)
	}
}

func TestExtractPageTextOCRBudgetsSpanAllPages(t *testing.T) {
	tools := pageOCRTools(t, `printf '\f\f'`)
	path := writePDFWithPages(t, 2)
	req := PageTextRequest{PagesTotal: 2}
	for _, tc := range []struct {
		opt  SemanticOptions
		want string
	}{
		{SemanticOptions{MaxRasterBytes: 1}, "raster output exceeds"},
		{SemanticOptions{OCRMaxOutput: 16}, "output exceeds"},
	} {
		got, err := ExtractPageText(t.Context(), path, tools, tc.opt, req)
		if err == nil || !strings.Contains(err.Error(), tc.want) || got.Text != "" {
			t.Fatalf("expected %q, got %+v, err=%v", tc.want, got, err)
		}
	}
	tools.Tesseract = fakeTool(t, `sleep 30`)
	if _, err := ExtractPageText(t.Context(), path, tools, SemanticOptions{OCRTimeout: 100 * time.Millisecond}, req); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("hung OCR = %v", err)
	}
}

func TestExtractPageTextOCRStopsAtExactByteBoundary(t *testing.T) {
	tools := pageOCRTools(t, `printf '\f\f'`)
	tools.Tesseract = fakeTool(t, `[ "$(cat "$1")" = 1 ] || exit 1; printf 'page one'`)
	got, err := ExtractPageText(t.Context(), writePDFWithPages(t, 2), tools, SemanticOptions{},
		PageTextRequest{PagesTotal: 2, MaxBytes: len("page one\f")})
	if err != nil || got.Text != "page one\f" || !got.Truncated || got.LastPage != 2 {
		t.Fatalf("read beyond the first page or lost the resume position: %+v, err=%v", got, err)
	}
}

func TestExtractPageTextOCRKeepsBetterNativeTextAndBoundsUTF8(t *testing.T) {
	path := writePDFWithPages(t, 2)
	tools := pageOCRTools(t, `printf 'A short complete title.\f\f'`)
	got, err := ExtractPageText(t.Context(), path, tools, SemanticOptions{}, PageTextRequest{PagesTotal: 2, MaxBytes: len("A short complete title.\fscan 2: caf") + 1})
	if err != nil || got.Text != "A short complete title.\fscan 2: caf" || !got.Truncated || got.LastPage != 2 || !got.OCRUsed {
		t.Fatalf("OCR byte cut = %+v, err=%v", got, err)
	}
}
