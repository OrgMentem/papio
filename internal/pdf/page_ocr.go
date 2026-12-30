// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package pdf

import (
	"context"
	"strings"
)

// ExtractFrontOCR reads just the first page image, even if a dense text
// layer obscures the byline. The result is not independent proof of identity.
func ExtractFrontOCR(ctx context.Context, path string, cap Capability, opt SemanticOptions) (TextReport, error) {
	if err := ctx.Err(); err != nil {
		return TextReport{}, err
	}
	if !cap.OCR() {
		return TextReport{}, ErrToolUnavailable
	}
	opt = normalizedSemanticOptions(opt)
	var budget ocrBudget
	raw, err := budget.extractOCR(ctx, path, cap, opt, 1, 1)
	if err != nil {
		return TextReport{}, err
	}
	// A trailing form feed ends the raster. Preserve internal breaks:
	// gluing a heading to the preceding run can hide a correction.
	raw = strings.ReplaceAll(strings.TrimRight(raw, "\f"), "\f", "\n")
	report := textReport(raw, true, opt)
	report.Evidence = []string{"OCR of page 1"}
	if report.Chars < int64(opt.MinChars) || uniqueTextChars(raw) < int64(opt.MinChars) {
		report.NeedsReview = true
		report.Evidence = append(report.Evidence, "too little distinct text on page 1")
	}
	return report, nil
}

// fillSparsePages keeps the text layer of a mixed PDF. Render only sparse
// pages, at their absolute page numbers, under one deadline and budget. A
// form feed belongs to Poppler's page layout, not to the OCR engine.
func (r *PageText) fillSparsePages(parent context.Context, path string, cap Capability, opt SemanticOptions, maxBytes int) error {
	ctx, cancel := context.WithTimeout(parent, opt.OCRTimeout)
	defer cancel()
	var budget ocrBudget
	var out strings.Builder
	rest := r.Text
	for page := r.FirstPage; ; page++ {
		native, tail, separator := strings.Cut(rest, "\f")
		signal := int64(opt.MinChars)
		if len(native) <= MaxTextBytes {
			signal = uniqueTextChars(native)
		}
		if signal < int64(opt.MinChars) {
			if budget.pages == opt.OCRPages {
				r.LastPage, r.Truncated = page, true
				break
			}
			ocr, err := budget.extractOCR(ctx, path, cap, opt, page, page)
			if err != nil {
				return err
			}
			ocr = strings.ReplaceAll(ocr, "\f", "")
			// A short native page may be perfectly readable. Do not
			// replace it with less text or an empty recognition result.
			if uniqueTextChars(ocr) > signal {
				native = ocr
				r.OCRUsed = true
			}
		}
		if !r.OCRUsed {
			// Avoid copying any text in the common native-only case.
			if page == r.LastPage || len(r.Text)-len(tail) >= maxBytes {
				return nil
			}
		} else {
			if out.Len() == 0 {
				out.WriteString(r.Text[:len(r.Text)-len(rest)])
			}
			// One byte beyond the cap is enough for LimitedTo to find
			// the UTF-8 cut without copying a multi-megabyte page.
			out.WriteString(native[:min(len(native), maxBytes+1-out.Len())])
			if separator || page < r.LastPage {
				out.WriteByte('\f')
			}
			if page == r.LastPage || out.Len() >= maxBytes {
				if page < r.LastPage && out.Len() == maxBytes {
					r.LastPage, r.Truncated = page+1, true
				}
				break
			}
		}
		rest = tail
	}
	if r.OCRUsed {
		r.Text = out.String()
	} else {
		r.Text = r.Text[:len(r.Text)-len(rest)]
	}
	return nil
}
