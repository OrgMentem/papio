// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package pdf

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"papio/internal/work"
)

// The pipeline's own contract is ORDER, not stage behaviour: every stage is
// tested directly in the sibling files. Filing the wrong PDF under a right
// citation is this project's worst outcome, and the pipeline-level ways that
// happens are all ordering faults — a stage that ran after a gate should have
// stopped it, an error a later stage overwrote, or a verdict produced by the
// identity matcher when the evidence said "review".
//
// So these tests assert what did NOT run as well as what came back. Every fake
// external tool records its own invocation in a marker file, which makes "text
// extraction never happened" an observation rather than an inference from an
// empty report field: a stage can also leave a zero report by succeeding on an
// empty document.

// pipelineTarget is the work each artifact below claims to be.
var pipelineTarget = work.Work{
	DOI:     "10.1234/abc.9",
	Title:   "Deterministic Validation of Scholarly Article Identity",
	Authors: []string{"Ada Lovelace"},
	Year:    2026,
}

// pipelinePacket is a minimal publisher XMP packet naming pipelineTarget's DOI
// in a field whose defined meaning is self-attribution, so a report that
// carries it proves the metadata stage ran and parsed (metadata.go).
const pipelinePacket = `<?xpacket begin='' id='W5M0MpCehiHzreSzNTczkc9d'?>
<x:xmpmeta xmlns:x="adobe:ns:meta/">
 <rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">
  <rdf:Description rdf:about="" xmlns:prism="http://prismstandard.org/namespaces/basic/2.1/">
   <prism:doi>10.1234/abc.9</prism:doi>
  </rdf:Description>
 </rdf:RDF>
</x:xmpmeta>
<?xpacket end='w'?>`

// markerTool builds a fake external tool that records its invocation before
// behaving as body says.
func markerTool(t *testing.T, body string) (binary, marker string) {
	t.Helper()
	marker = filepath.Join(t.TempDir(), "invoked")
	return fakeTool(t, "printf ran > '"+marker+"'\n"+body), marker
}

// toolRan reports whether the tool owning marker was invoked at all.
func toolRan(t *testing.T, marker string) bool {
	t.Helper()
	_, err := os.Stat(marker)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat %s: %v", marker, err)
	}
	return err == nil
}

// structuralTool fakes the re-exec'd worker, answering with the supplied report
// JSON after draining the request the parent writes to stdin.
func structuralTool(t *testing.T, report string) (binary, marker string) {
	t.Helper()
	return markerTool(t, "cat >/dev/null; printf '%s\\n' '"+report+"'")
}

// textTool fakes pdftotext by printing text verbatim.
func textTool(t *testing.T, text string) (binary, marker string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "text.txt")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return markerTool(t, "cat '"+path+"'")
}

// pipelineInfoTool fakes the one binary the pipeline drives in two unrelated
// roles: `pdfinfo path` for the structural page-count cross-check, and
// `pdfinfo -meta path` for the XMP packet. Each role gets its own marker, so a
// test can tell which of the two the pipeline actually asked for.
func pipelineInfoTool(t *testing.T, pages int, packet, metaBody string) (binary, crossMarker, metaMarker string) {
	t.Helper()
	dir := t.TempDir()
	crossMarker = filepath.Join(dir, "cross-check")
	metaMarker = filepath.Join(dir, "meta")
	packetPath := filepath.Join(dir, "packet.xmp")
	if err := os.WriteFile(packetPath, []byte(packet), 0o600); err != nil {
		t.Fatal(err)
	}
	if metaBody == "" {
		metaBody = "cat '" + packetPath + "'"
	}
	binary = fakeTool(t, "if [ \"$1\" = -meta ]; then printf ran > '"+metaMarker+"'\n"+metaBody+
		"\nelse printf ran > '"+crossMarker+"'; printf 'Pages: "+strconv.Itoa(pages)+"\\n'; fi")
	return binary, crossMarker, metaMarker
}

// pipelineDocument renders a document whose page one is front and whose body
// carries enough distinct text to clear MinChars, so the semantic stage
// succeeds without OCR and the identity rules still read exactly front.
func pipelineDocument(front string) string {
	var b strings.Builder
	b.WriteString(front)
	b.WriteString("\f")
	for i := range 60 {
		fmt.Fprintf(&b, "Body paragraph %02d develops measurement procedure %02d at length.\n", i, i)
	}
	return b.String()
}

// pipelineOptions bounds every stage tightly: the fakes answer instantly, so a
// generous default timeout only delays a hung-tool failure.
func pipelineOptions(threshold float64) ValidationOptions {
	return ValidationOptions{
		Structural:          StructuralOptions{Timeout: 20 * time.Second, MaxPages: 10},
		Semantic:            SemanticOptions{Timeout: 20 * time.Second},
		TitleMatchThreshold: threshold,
	}
}

func TestValidatePipelineNativeRecovery(t *testing.T) {
	const cover = "Repository cover sheet\n\f"
	front := pipelineTarget.Title + "\nAda Lovelace\n2026\ndoi:10.1234/abc.9\n"
	article := pipelineDocument(front)
	disordered := pipelineDocument("Scholarly validation deterministic identity article\n")
	column := strings.Repeat("Side column text\n", 150)
	shifted := column + article
	subtitle := strings.Replace(article, pipelineTarget.Title, pipelineTarget.Title+": A Replication", 1)
	wrapped := strings.Replace(subtitle, ": A Replication", ":\nA Replication", 1)
	reference := "Coastal erosion in summer\n" + column + "1  References\n" + front
	rawReference := "Coastal erosion in summer\n1  References\n" + front + column
	datedDOI := "10.1234/abc.2026"
	older := strings.Replace(strings.Replace(article, "2026", "2022", 1), pipelineTarget.DOI, datedDOI, 1)
	reordered := pipelineDocument(pipelineTarget.Title + "\nAda Lovelace\ndoi:" + datedDOI + "\n" + column + "2022\n")
	lateDate := pipelineDocument(pipelineTarget.Title + "\n" + column + "Ada Lovelace\ndoi:" + datedDOI + "\n2022\n")
	interleaved := pipelineDocument("Deterministic Validation sidebar\nof Scholarly Article Identity\nAda Lovelace\n2026\n")
	noID := strings.Replace(article, "doi:10.1234/abc.9", "", 1)
	conflict := strings.Replace(pipelinePacket, "10.1234/abc.9", "10.1234/other", 1)
	publisherPacket := func(link string) string {
		return strings.Replace(pipelinePacket, "<prism:doi>10.1234/abc.9</prism:doi>", "<prism:url>"+link+"</prism:url>", 1)
	}
	lateConflict := strings.Repeat("body text ", DefaultSemanticOptions().MaxExcerpt/10+1) + "\ndoi:10.1234/other\n\f"
	for _, tc := range []struct {
		name, native, layout, raw, packet, doi string
		ocr, recover, blocked, skipTools       bool
	}{
		{name: "cover", native: cover + article, recover: true},
		{name: "cover deposit date", native: "Cover sheet\nDeposited in 2027\n\f" + article, recover: true},
		{name: "second cover quotes citation", native: cover + "Document cover sheet\n" + article},
		{name: "layout reveals cover", native: disordered, layout: "Repository cover sheet\n" + article, blocked: true},
		{name: "broken glyphs", native: "\ufffd\ufffd\f" + article, recover: true},
		{name: "layout", native: disordered, layout: article, recover: true},
		{name: "late first column", native: shifted, layout: article, recover: true},
		{name: "raw after interleaved layout", native: shifted, layout: interleaved, raw: article, recover: true},
		{name: "raw manuscript with printed DOI", native: interleaved, raw: article, recover: true},
		{name: "raw manuscript with only XMP", native: interleaved, raw: noID, packet: pipelinePacket},
		{name: "raw manuscript without corroboration", native: interleaved, raw: noID},
		{name: "raw DOI only in later citation", native: interleaved, raw: noID + "\ndoi:10.1234/abc.9\n"},
		{name: "reference only in every order", native: column + "References\n" + article, layout: column + "References\n" + article, raw: "References\n" + article, skipTools: true},
		{name: "selected references before cited title", native: column + "Selected references\n" + front, raw: "Selected references\n" + front + column, skipTools: true},
		{name: "references with trailing qualifier", native: column + "References and Notes\n" + article, raw: "References and Notes\n" + article, skipTools: true},
		{name: "references after section label", native: column + "Section 6: References\n" + article, raw: "Section 6: References\n" + article, skipTools: true},
		{name: "punctuated works cited", native: shifted, raw: "Section 6：Works-Cited\n" + article, blocked: true},
		{name: "column gap in works cited", native: column + "Works  Cited\n" + article, raw: "Works  Cited\n" + article, skipTools: true},
		{name: "wrapped reference list", native: shifted, raw: "Reference\nList\n" + article, blocked: true},
		{name: "qualified bibliography overrides layout", native: shifted, layout: article, raw: "2. Annotated Bibliography and Further Reading:\n" + article, blocked: true},
		{name: "raw list of references", native: shifted, layout: article, raw: "List of references:\n" + article, blocked: true},
		{name: "numbered references after wide gap", native: pipelineDocument(reference), layout: pipelineDocument(reference), raw: pipelineDocument(rawReference), skipTools: true},
		{name: "raw numbered bibliography", native: disordered, raw: "2.1 Bibliography:\n" + article, blocked: true},
		{name: "raw references after running head", native: disordered, raw: "Journal name\tReferences  " + article, blocked: true},
		{name: "raw reference only", native: disordered, raw: "Bibliography\n" + article, blocked: true},
		{name: "raw DOI only under references", native: disordered, raw: strings.Replace(article, "doi:", "Works cited:\ndoi:", 1), blocked: true},
		{name: "raw author only under references", native: disordered, raw: pipelineDocument(pipelineTarget.Title + "\ndoi:" + pipelineTarget.DOI + "\nReferences\nAda Lovelace\n"), blocked: true},
		{name: "raw subtitle", native: shifted, raw: subtitle, blocked: true},
		{name: "subtitle wraps in every order", native: column + wrapped, layout: column + wrapped, raw: wrapped, skipTools: true},
		{name: "subtitle wraps after wide gap", native: shifted, raw: strings.Replace(wrapped, ":\n", ":  ", 1), blocked: true},
		{name: "separate subtitle delimiter", native: shifted, raw: strings.Replace(wrapped, ":\n", "\t:\t", 1), blocked: true},
		{name: "subtitle after wrapped title", native: shifted, raw: strings.Replace(strings.Replace(wrapped, "of Scholarly", "of\nScholarly", 1), ":\n", " —\n", 1), blocked: true},
		{name: "raw wraps layout subtitle", native: shifted, layout: subtitle, raw: wrapped, blocked: true},
		{name: "layout wraps raw subtitle", native: shifted, layout: wrapped, raw: subtitle, blocked: true},
		{name: "native displaced subtitle", native: column + subtitle, layout: article, skipTools: true},
		{name: "raw contradicts cover recovery", native: cover + article, raw: cover + subtitle, blocked: true},
		{name: "DOI suffix is not displaced year", native: column + older, raw: reordered, doi: datedDOI, skipTools: true},
		{name: "date displaced without title", native: lateDate, layout: lateDate, raw: reordered, doi: datedDOI, skipTools: true},
		{name: "DOI suffix is not layout year", native: disordered, layout: older, raw: reordered, doi: datedDOI, blocked: true},
		{name: "DOI suffix is not displaced raw year", native: disordered, layout: reordered, raw: column + older, doi: datedDOI, blocked: true},
		{name: "raw wrong author", native: shifted, raw: strings.Replace(article, "Lovelace", "Smith", 1)},
		{name: "raw cannot erase layout conflict", native: shifted, layout: "Erratum:\n" + article, raw: article, blocked: true},
		{name: "raw cannot erase contents", native: "Table of contents\n" + shifted, raw: article},
		{name: "raw cannot erase preprint date", native: "2022\n" + shifted, raw: article, skipTools: true},
		{name: "displaced preprint date", native: strings.Replace(shifted, "2026", "2022", 1), raw: article, skipTools: true},
		{name: "raw cannot erase article DOI", native: shifted[:strings.Index(shifted, "\f")] + "doi:10.1234/other\n\f", raw: article},
		{name: "raw cannot erase metadata", native: shifted, raw: article, packet: conflict},
		{name: "later article", native: "First article\f" + article, raw: article, skipTools: true},
		{name: "missing page boundary", native: strings.Replace(shifted, "\f", "\n", 1), raw: article},
		{name: "layout correction veto", native: disordered, layout: "Erratum:\n" + article, blocked: true},
		{name: "layout foreign veto", native: disordered, layout: "doi:10.1234/other\n" + article, blocked: true},
		{name: "clipped layout conflict", native: disordered, layout: front + lateConflict, blocked: true},
		{name: "clipped native conflict", native: cover + front + lateConflict, layout: cover + article},
		{name: "layout preprint year", native: disordered, layout: strings.Replace(article, "2026", "2022", 1), blocked: true},
		{name: "native year lost in layout", native: "2022\n" + disordered, layout: article},
		{name: "supplement behind running head", native: "1  Supplementary information\n" + disordered, layout: article},
		{name: "proceedings cover", native: "Cover sheet\nTable of contents\nSession one\n\f" + article},
		{name: "surname only in abstract", native: cover + strings.Replace(article, "Ada Lovelace", "Pat Jones\nAbstract\nWe extend the work of Ada Lovelace.", 1)},
		{name: "cited surname before title", native: cover + pipelineDocument("Lovelace 2026\n"+pipelineTarget.Title+"\nAbstract\ndoi:10.1234/abc.9\n")},
		{name: "different paper with subtitle", native: cover + strings.Replace(article, pipelineTarget.Title, pipelineTarget.Title+": A Replication", 1)},
		{name: "unrelated first paper", native: "Unrelated research on atmospheric dynamics\f" + article, layout: article},
		{name: "correction cover", native: "Cover sheet\nErratum: previous paper\f" + article},
		{name: "correction article", native: cover + "Correction to:\n" + article, layout: cover + article},
		{name: "correction layout", native: "Erratum:\n" + disordered, layout: article},
		{name: "foreign article DOI", native: cover + "doi:10.1234/other\n" + article, layout: cover + article},
		{name: "foreign XMP", native: cover + article, packet: conflict},
		{name: "foreign publisher path", native: cover + article, packet: publisherPacket("https://publisher.example/doi/10.1234/other?ref=10.1234/abc.9")},
		{name: "matching publisher path", native: cover + article, packet: publisherPacket("https://publisher.example/doi/full/10.1234%2Fabc.9?ref=10.1234/other"), recover: true},
		{name: "query is not a claim", native: cover + article, packet: publisherPacket("https://publisher.example/item?ref=/10.1234/other#10.1234/other"), recover: true},
		{name: "metadata only", native: cover + pipelineDocument(pipelineTarget.Title+"\nAda Lovelace\n"), packet: pipelinePacket},
		{name: "wrong byline", native: cover + strings.Replace(article, "Lovelace", "Smith", 1)},
		{name: "sparse", native: cover + front, layout: cover + article},
		{name: "sparse after cover", native: "Cover sheet\n" + strings.Repeat("a", 1200) + "\f" + front},
		{name: "OCR only", native: cover + article, ocr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			worker, _ := structuralTool(t, `{"Valid":true,"Pages":3}`)
			info, _, _ := pipelineInfoTool(t, 3, tc.packet, "")
			native, _ := textTool(t, tc.native)
			layout, layoutMarker := textTool(t, tc.layout)
			raw, rawMarker := textTool(t, tc.raw)
			tools := Capability{PDFInfo: info, PDFToText: fakeTool(t, `if [ "$1" = -layout ]; then exec "`+layout+`"; fi
if [ "$1" = -raw ]; then exec "`+raw+`"; fi
exec "`+native+`"`)}
			opt := pipelineOptions(0.6)
			if tc.ocr {
				tools = pageOCRTools(t, `printf '\f'`)
				tools.Tesseract = native
				opt.Semantic.OCRPages = 1
			}
			target := pipelineTarget
			if tc.doi != "" {
				target.DOI = tc.doi
			}
			got, err := Validate(t.Context(), ValidationInput{
				Path: writeTempPDF(t), WorkerBinary: worker, Capability: tools, Target: target,
			}, opt)
			if err != nil || got.Text.OCRUsed != tc.ocr {
				t.Fatalf("extraction = %+v, err=%v", got.Text, err)
			}
			if tc.skipTools && (toolRan(t, layoutMarker) || toolRan(t, rawMarker)) {
				t.Fatal("tried another reading order despite insufficient or conflicting native evidence")
			}
			if got.RecoveryBlocked() != tc.blocked {
				t.Fatalf("unexpected recovery guard: %v", got.Evidence)
			}
			if tc.ocr {
				evidence := ReviewEvidence(pipelineTarget, got, ConclusiveIdentity{})
				if !strings.Contains(evidence.Detail, "OCR") {
					t.Fatalf("missing OCR review advice: %+v", evidence)
				}
			}
			if tc.recover {
				if got.Text.NeedsReview || got.Text.Excerpt != article || got.Identity.Result != IdentityPass {
					t.Fatalf("expected native article: %+v", got)
				}
			} else if got.Identity.Result != IdentityReview || (!tc.ocr && got.Text.Excerpt != tc.native[:min(len(tc.native), DefaultSemanticOptions().MaxExcerpt)]) {
				t.Fatalf("lost original review: %+v", got)
			}
		})
	}
}

func TestPublisherPathReviewEvidence(t *testing.T) {
	for _, tc := range []struct{ path, hint string }{
		{"/doi/full/10.1234/abc.9?ref=/10.1234/other", "lists the requested DOI"},
		{"/doi/10.1234//abc.9#10.1234/abc.9", "lists a different DOI"},
		{"/paper?ref=/10.1234/abc.9", ""},
		{"/paper#/10.1234/other", ""},
	} {
		report := ValidationReport{Metadata: MetadataFields{{Field: "xmp/prism:url", Value: "https://publisher.example" + tc.path}}}
		got := ReviewEvidence(pipelineTarget, report, ConclusiveIdentity{})
		if strings.Contains(got.Text, "metadata") != (tc.hint != "") || !strings.Contains(got.Text, tc.hint) {
			t.Errorf("path %q: %s", tc.path, got.Text)
		}
	}
}

func TestValidatePipelinePayloadGateRunsBeforeEveryTool(t *testing.T) {
	worker, workerRan := structuralTool(t, `{"Valid":true,"Pages":1}`)
	text, textRan := textTool(t, pipelineDocument("Deterministic validation of scholarly article identity.\n"))
	info, crossRan, metaRan := pipelineInfoTool(t, 1, pipelinePacket, "")

	short := filepath.Join(t.TempDir(), "truncated.pdf")
	if err := os.WriteFile(short, []byte("%PDF-1.7\nnot enough bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	in := ValidationInput{
		Path:         short,
		DeclaredMIME: "application/pdf",
		WorkerBinary: worker,
		Capability:   Capability{PDFToText: text, PDFInfo: info},
		Target:       pipelineTarget,
	}
	report, err := Validate(context.Background(), in, pipelineOptions(0.6))
	if err != nil {
		t.Fatalf("a rejected payload is a verdict, not an error: %v", err)
	}
	if report.Payload.OK || report.Payload.Reason == "" {
		t.Fatalf("payload = %+v, want a reasoned rejection", report.Payload)
	}
	for name, marker := range map[string]string{"worker": workerRan, "pdftotext": textRan, "pdfinfo": crossRan, "pdfinfo -meta": metaRan} {
		if toolRan(t, marker) {
			t.Fatalf("%s ran on bytes the payload gate rejected", name)
		}
	}
	if report.Structural != (StructuralReport{}) || report.Text.Chars != 0 || report.Identity.Result != "" {
		t.Fatalf("report carries stages that never ran: %+v", report)
	}
}

func TestValidatePipelineUnreadableFileErrors(t *testing.T) {
	worker, workerRan := structuralTool(t, `{"Valid":true,"Pages":1}`)
	in := ValidationInput{
		Path:         filepath.Join(t.TempDir(), "absent.pdf"),
		WorkerBinary: worker,
		Target:       pipelineTarget,
	}
	report, err := Validate(context.Background(), in, pipelineOptions(0.6))
	if err == nil {
		t.Fatalf("a file the pipeline cannot read must be an error, got report %+v", report)
	}
	if toolRan(t, workerRan) {
		t.Fatal("the worker was handed a path the parent could not even stat")
	}
}

// A structural rejection is the quarantine boundary: nothing downstream may
// touch a file pdfcpu refused. Proving that needs the absence of the text
// tool's marker, because an unparsed PDF also yields an empty TextReport.
func TestValidatePipelineInvalidStructuralReportShortCircuits(t *testing.T) {
	worker, workerRan := structuralTool(t, `{"Valid":false,"Encrypted":true,"Reason":"encrypted PDF"}`)
	text, textRan := textTool(t, pipelineDocument("Deterministic validation of scholarly article identity.\n"))
	info, crossRan, metaRan := pipelineInfoTool(t, 1, pipelinePacket, "")

	in := ValidationInput{
		Path:         writeTempPDF(t),
		DeclaredMIME: "application/pdf",
		WorkerBinary: worker,
		Capability:   Capability{PDFToText: text, PDFInfo: info},
		Target:       pipelineTarget,
	}
	report, err := Validate(context.Background(), in, pipelineOptions(0.6))
	if err != nil {
		t.Fatalf("a structural rejection is a verdict, not an error: %v", err)
	}
	if !toolRan(t, workerRan) {
		t.Fatal("the structural worker never ran")
	}
	if !report.Payload.OK || report.Structural.Valid || !report.Structural.Encrypted {
		t.Fatalf("report = %+v, want a payload-valid, structurally rejected artifact", report)
	}
	if toolRan(t, textRan) {
		t.Fatal("text was extracted from a structurally rejected PDF")
	}
	if toolRan(t, metaRan) {
		t.Fatal("metadata was read from a structurally rejected PDF")
	}
	if toolRan(t, crossRan) {
		t.Fatal("the page-count cross-check ran against a report that was already invalid")
	}
	if report.Text.Chars != 0 || report.Text.NeedsReview || report.Metadata != nil || report.Identity.Result != "" {
		t.Fatalf("report carries stages that never ran: %+v", report)
	}
}

// A worker that cannot be run at all is not a rejection: nothing examined the
// file, so there is no verdict to record. The distinction matters because a
// rejection quarantines an artifact while an error must leave it pending.
func TestValidatePipelineStructuralErrorAborts(t *testing.T) {
	worker, workerRan := markerTool(t, `cat >/dev/null; printf 'worker: cannot open display' >&2; exit 3`)
	text, textRan := textTool(t, pipelineDocument("Deterministic validation of scholarly article identity.\n"))
	info, crossRan, metaRan := pipelineInfoTool(t, 1, pipelinePacket, "")

	report, err := Validate(context.Background(), ValidationInput{
		Path:         writeTempPDF(t),
		DeclaredMIME: "application/pdf",
		WorkerBinary: worker,
		Capability:   Capability{PDFToText: text, PDFInfo: info},
		Target:       pipelineTarget,
	}, pipelineOptions(0.6))
	if err == nil {
		t.Fatalf("a worker that failed to report must surface as an error, got %+v", report)
	}
	if !strings.Contains(err.Error(), "pdf worker failed") {
		t.Fatalf("err = %v, want the worker failure named", err)
	}
	if !toolRan(t, workerRan) {
		t.Fatal("the structural worker never ran")
	}
	if toolRan(t, textRan) || toolRan(t, metaRan) {
		t.Fatal("a semantic stage ran after the structural stage errored")
	}
	if toolRan(t, crossRan) {
		t.Fatal("the page-count cross-check ran against a worker that never reported")
	}
	if !report.Payload.OK {
		t.Fatalf("payload = %+v, want the gate that did pass preserved", report.Payload)
	}
	if report.Structural != (StructuralReport{}) || report.Identity.Result != "" {
		t.Fatalf("report = %+v, want no structural verdict and no identity decision", report)
	}
}

// ExtractText is total by design: a missing, failing or timed-out converter is
// an explicit review signal, never a pipeline error (semantic.go). The pipeline
// must therefore reach a REVIEW verdict, not abort — aborting would strand the
// artifact with no decision a human could act on.
func TestValidatePipelineTextToolFailureBecomesReview(t *testing.T) {
	cases := map[string]struct {
		body    string
		present bool
		// timeout must stay generous for the cases whose point is the
		// converter's OWN failure: a deadline short enough to kill a shell
		// before it starts turns every case into the timeout case, which is
		// exactly what the marker assertion below detects.
		timeout time.Duration
		// wantEvidence is the substring naming which failure produced the
		// review, so a case cannot pass on another case's reason.
		wantEvidence string
	}{
		"converter absent": {
			timeout:      20 * time.Second,
			wantEvidence: "capability: pdftotext unavailable",
		},
		"converter exits 1": {
			body:         `printf 'pdftotext: boom' >&2; exit 1`,
			present:      true,
			timeout:      20 * time.Second,
			wantEvidence: "pdftotext failed: pdftotext: boom",
		},
		"converter times out": {
			body:         `sleep 30`,
			present:      true,
			timeout:      100 * time.Millisecond,
			wantEvidence: "deadline",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			worker, workerRan := structuralTool(t, `{"Valid":true,"Pages":1}`)
			capability := Capability{}
			converterRan := ""
			if tc.present {
				binary, marker := markerTool(t, tc.body)
				capability.PDFToText, converterRan = binary, marker
			}
			opt := pipelineOptions(0.6)
			opt.Semantic.Timeout = tc.timeout
			report, err := Validate(context.Background(), ValidationInput{
				Path:         writeTempPDF(t),
				DeclaredMIME: "application/pdf",
				WorkerBinary: worker,
				Capability:   capability,
				Target:       pipelineTarget,
			}, opt)
			if err != nil {
				t.Fatalf("a failed converter must not abort the pipeline: %v", err)
			}
			if !toolRan(t, workerRan) {
				t.Fatal("the review verdict was reached without the structural stage running")
			}
			// The timed-out converter is killed on a deadline it may not
			// outlive long enough to record anything, so only the cases that
			// claim the converter's own exit status assert its marker.
			if converterRan != "" && tc.timeout > time.Second && !toolRan(t, converterRan) {
				t.Fatal("the converter was never invoked, so its failure is not what produced the review")
			}
			if !report.Structural.Valid || !report.Text.NeedsReview {
				t.Fatalf("report = %+v, want a valid structure needing review", report)
			}
			if !strings.Contains(strings.Join(report.Text.Evidence, " "), tc.wantEvidence) {
				t.Fatalf("evidence = %v, want the review attributed to %q", report.Text.Evidence, tc.wantEvidence)
			}
			if report.Identity.Result != IdentityReview {
				t.Fatalf("identity = %+v, want %q", report.Identity, IdentityReview)
			}
		})
	}
}

// ExtractMetadata returns a hard error when the context is done, and the
// pipeline must not paper over it: a cancelled run has no verdict, and turning
// one into a report would let a caller act on stages that never completed. The
// cancellation is triggered by the metadata tool itself, so this asserts
// ordering rather than racing a wall-clock deadline.
func TestValidatePipelineMetadataContextErrorPropagates(t *testing.T) {
	worker, workerRan := structuralTool(t, `{"Valid":true,"Pages":1}`)
	text, textRan := textTool(t, pipelineDocument("Deterministic validation of scholarly article identity.\n"))
	info, crossRan, metaRan := pipelineInfoTool(t, 1, pipelinePacket, "exec sleep 30")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for range 1000 {
			if _, err := os.Stat(metaRan); err == nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()

	report, err := Validate(ctx, ValidationInput{
		Path:         writeTempPDF(t),
		DeclaredMIME: "application/pdf",
		WorkerBinary: worker,
		Capability:   Capability{PDFToText: text, PDFInfo: info},
		Target:       pipelineTarget,
	}, pipelineOptions(0.6))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the cancelled metadata read to surface", err)
	}
	if !toolRan(t, workerRan) || !toolRan(t, crossRan) || !toolRan(t, textRan) || !toolRan(t, metaRan) {
		t.Fatalf("cancellation did not happen at the metadata stage: worker=%v cross=%v text=%v meta=%v",
			toolRan(t, workerRan), toolRan(t, crossRan), toolRan(t, textRan), toolRan(t, metaRan))
	}
	if !report.Structural.Valid || report.Text.Chars == 0 {
		t.Fatalf("report = %+v, want the stages before metadata preserved", report)
	}
	if report.Metadata != nil || report.Identity.Result != "" {
		t.Fatalf("report = %+v, want no metadata and no verdict after a cancelled run", report)
	}
}

func TestValidatePipelineMetadataTimeoutStillAcceptsValidPDF(t *testing.T) {
	document := pipelineDocument("Deterministic validation of scholarly article identity.\nAda Lovelace\n2026\ndoi:10.1234/abc.9\n")
	worker, _ := structuralTool(t, `{"Valid":true,"Pages":2}`)
	text, _ := textTool(t, document)
	info, _, metaRan := pipelineInfoTool(t, 2, pipelinePacket, "exec sleep 30")
	opt := pipelineOptions(0.6)
	opt.Semantic.Timeout = time.Second

	report, err := Validate(context.Background(), ValidationInput{
		Path:         writeTempPDF(t),
		DeclaredMIME: "application/pdf",
		WorkerBinary: worker,
		Capability:   Capability{PDFToText: text, PDFInfo: info},
		Target:       pipelineTarget,
	}, opt)
	if err != nil {
		t.Fatalf("metadata-only timeout must not fail validation: %v", err)
	}
	if !toolRan(t, metaRan) {
		t.Fatal("metadata stage never started")
	}
	if !report.Payload.OK || !report.Structural.Valid || report.Text.NeedsReview {
		t.Fatalf("report = %+v, want valid payload, structure, and text", report)
	}
	if !report.RecoveryBlocked() {
		t.Fatal("metadata timeout must block alternate extraction, not ordinary validation")
	}
	if len(report.Metadata) != 0 || report.Identity.Result != IdentityPass {
		t.Fatalf("metadata=%+v identity=%+v, want acceptance on text alone", report.Metadata, report.Identity)
	}
}

// A review signal from text extraction must produce the REVIEW verdict from the
// text's own evidence, never the matcher's verdict. The claim here is about the
// VERDICT, not about the call: the matcher is a pure function, so a pipeline
// that consulted it and then returned review anyway is observationally
// identical and no test can separate the two without an invocation seam that
// production has no other reason to carry. What this pins is that the reported
// verdict is the text stage's review, and that it is NOT what the matcher says
// about the same excerpt.
func TestValidatePipelineReviewVerdictComesFromTextNotTheMatcher(t *testing.T) {
	// Sparse text (below MinChars) with no OCR tools is the review path, and
	// unlike a failed converter it still leaves a non-empty excerpt for the
	// matcher, which is what makes the two verdicts distinguishable.
	excerpt := "Unrelated preprint\ndoi:10.9999/nope\n"
	matcher := MatchIdentityWithThreshold(excerpt, pipelineTarget, 0.6)
	if matcher.Result == IdentityReview {
		t.Fatalf("fixture no longer discriminates: the matcher itself returns review (%+v)", matcher)
	}

	worker, workerRan := structuralTool(t, `{"Valid":true,"Pages":1}`)
	text, textRan := textTool(t, excerpt)
	info, crossRan, metaRan := pipelineInfoTool(t, 1, pipelinePacket, "")

	report, err := Validate(context.Background(), ValidationInput{
		Path:         writeTempPDF(t),
		DeclaredMIME: "application/pdf",
		WorkerBinary: worker,
		Capability:   Capability{PDFToText: text, PDFInfo: info},
		Target:       pipelineTarget,
	}, pipelineOptions(0.6))
	if err != nil {
		t.Fatal(err)
	}
	if !toolRan(t, workerRan) || !toolRan(t, crossRan) || !toolRan(t, textRan) || !toolRan(t, metaRan) {
		t.Fatalf("the review path skipped a stage that runs before the identity decision: worker=%v cross=%v text=%v meta=%v",
			toolRan(t, workerRan), toolRan(t, crossRan), toolRan(t, textRan), toolRan(t, metaRan))
	}
	if !report.Text.NeedsReview || report.Text.Excerpt != excerpt {
		t.Fatalf("text = %+v, want the sparse excerpt flagged for review", report.Text)
	}
	if report.Identity.Result != IdentityReview {
		t.Fatalf("identity = %+v, want %q, not the matcher's %q", report.Identity, IdentityReview, matcher.Result)
	}
	if !reflect.DeepEqual(report.Identity.Evidence, report.Text.Evidence) {
		t.Fatalf("review evidence = %v, want the text stage's evidence %v", report.Identity.Evidence, report.Text.Evidence)
	}
	if reflect.DeepEqual(report.Identity, matcher) {
		t.Fatalf("verdict is indistinguishable from the matcher's: %+v", report.Identity)
	}
	// Metadata is read for every structurally valid PDF, before the identity
	// decision, so a reviewed artifact still carries it (pipeline.go).
	if report.Metadata.NamesWork(pipelineTarget) == "" {
		t.Fatalf("metadata = %+v, want the packet's self-attributed DOI", report.Metadata)
	}
}

// The happy path's contract is that the reported verdict IS the matcher's, on
// the excerpt the semantic stage produced, at the configured threshold.
func TestValidatePipelineHappyPathReturnsTheMatcherVerdict(t *testing.T) {
	document := pipelineDocument("Deterministic validation of scholarly article identity.\nAda Lovelace\n2026\ndoi:10.1234/abc.9\n")
	worker, workerRan := structuralTool(t, `{"Valid":true,"Pages":2}`)
	text, textRan := textTool(t, document)
	info, crossRan, metaRan := pipelineInfoTool(t, 2, pipelinePacket, "")

	opt := pipelineOptions(0.6)
	// PDFInfoPath is deliberately left empty: the pipeline fills it from the
	// detected capability, which is what enables the independent page-count
	// cross-check at all.
	report, err := Validate(context.Background(), ValidationInput{
		Path:         writeTempPDF(t),
		DeclaredMIME: "application/pdf",
		WorkerBinary: worker,
		Capability:   Capability{PDFToText: text, PDFInfo: info},
		Target:       pipelineTarget,
	}, opt)
	if err != nil {
		t.Fatal(err)
	}
	if !toolRan(t, workerRan) || !toolRan(t, textRan) || !toolRan(t, metaRan) {
		t.Fatal("a stage of the happy path never ran")
	}
	if !toolRan(t, crossRan) {
		t.Fatal("Capability.PDFInfo did not reach StructuralOptions.PDFInfoPath, so nothing cross-checked the page count")
	}
	if !report.Payload.OK || !report.Structural.Valid || report.Structural.Pages != 2 {
		t.Fatalf("report = %+v, want a payload-valid two-page PDF", report)
	}
	if report.Text.NeedsReview || report.Text.OCRUsed || report.Text.Excerpt != document {
		t.Fatalf("text = %+v, want the extracted document without review", report.Text)
	}
	if report.Metadata.NamesWork(pipelineTarget) == "" {
		t.Fatalf("metadata = %+v, want the packet's self-attributed DOI", report.Metadata)
	}
	want := MatchIdentityWithThreshold(report.Text.Excerpt, pipelineTarget, opt.TitleMatchThreshold)
	if want.Result != IdentityPass {
		t.Fatalf("fixture no longer describes the requested work: %+v", want)
	}
	if !reflect.DeepEqual(report.Identity, want) {
		t.Fatalf("identity = %+v, want the matcher's verdict %+v", report.Identity, want)
	}
}

// TitleMatchThreshold is the caller's reject floor. If the pipeline dropped it
// the matcher would silently apply its 60% default, which is exactly the
// unordered-membership leniency the corpus punished, so the plumbing is
// asserted on a document where the two thresholds disagree.
func TestValidatePipelineThresholdReachesTheMatcher(t *testing.T) {
	// Four of the five significant title tokens are printed and the target's
	// DOI appears nowhere, so the verdict rests on the title ratio alone.
	document := pipelineDocument("Deterministic validation of scholarly identity\nAda Lovelace\n2026\n")
	lenient := MatchIdentityWithThreshold(document, pipelineTarget, 0.6)
	strict := MatchIdentityWithThreshold(document, pipelineTarget, 0.99)
	if reflect.DeepEqual(lenient, strict) {
		t.Fatalf("fixture no longer discriminates between thresholds: %+v", lenient)
	}

	for _, tc := range []struct {
		name      string
		threshold float64
		want      IdentityDecision
	}{
		{"lenient floor", 0.6, lenient},
		{"strict floor", 0.99, strict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Each subtest builds its own temp files and fake tool processes and
			// mutates no shared state, so the four subprocess launches per case
			// need not run serially: four seconds of the package's race runtime
			// was this pair waiting on each other.
			t.Parallel()
			worker, workerRan := structuralTool(t, `{"Valid":true,"Pages":1}`)
			text, textRan := textTool(t, document)
			info, crossRan, metaRan := pipelineInfoTool(t, 1, pipelinePacket, "")
			report, err := Validate(context.Background(), ValidationInput{
				Path:         writeTempPDF(t),
				DeclaredMIME: "application/pdf",
				WorkerBinary: worker,
				Capability:   Capability{PDFToText: text, PDFInfo: info},
				Target:       pipelineTarget,
			}, pipelineOptions(tc.threshold))
			if err != nil {
				t.Fatal(err)
			}
			if !toolRan(t, workerRan) || !toolRan(t, crossRan) || !toolRan(t, textRan) || !toolRan(t, metaRan) {
				t.Fatalf("a stage before the identity decision never ran: worker=%v cross=%v text=%v meta=%v",
					toolRan(t, workerRan), toolRan(t, crossRan), toolRan(t, textRan), toolRan(t, metaRan))
			}
			if report.Text.NeedsReview {
				t.Fatalf("text = %+v, want extraction to succeed so the threshold decides", report.Text)
			}
			if !reflect.DeepEqual(report.Identity, tc.want) {
				t.Fatalf("identity at threshold %v = %+v, want %+v", tc.threshold, report.Identity, tc.want)
			}
		})
	}
}

// ValidateFile refuses to run without a worker binary rather than reaching the
// structural stage and failing there; with one it must enter the same pipeline,
// payload gate first.
func TestValidatePipelineValidateFileRequiresAWorker(t *testing.T) {
	truncated := filepath.Join(t.TempDir(), "truncated.pdf")
	if err := os.WriteFile(truncated, []byte("%PDF-1.7\nnot enough bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("no worker", func(t *testing.T) {
		report, err := ValidateFile(context.Background(), ValidationInput{
			Path:         truncated,
			DeclaredMIME: "application/pdf",
			Target:       pipelineTarget,
		}, pipelineOptions(0.6))
		if err == nil || !strings.Contains(err.Error(), "worker binary is required") {
			t.Fatalf("err = %v, want a refusal naming the missing worker", err)
		}
		if !reflect.DeepEqual(report, ValidationReport{}) {
			t.Fatalf("report = %+v, want nothing decided", report)
		}
	})

	t.Run("worker present reaches the payload gate", func(t *testing.T) {
		worker, workerRan := structuralTool(t, `{"Valid":true,"Pages":1}`)
		report, err := ValidateFile(context.Background(), ValidationInput{
			Path:         truncated,
			DeclaredMIME: "application/pdf",
			WorkerBinary: worker,
			Target:       pipelineTarget,
		}, pipelineOptions(0.6))
		if err != nil {
			t.Fatalf("a rejected payload is a verdict, not an error: %v", err)
		}
		if report.Payload.OK || report.Payload.Reason == "" || report.Payload.SizeBytes == 0 {
			t.Fatalf("payload = %+v, want the gate's reasoned rejection", report.Payload)
		}
		if toolRan(t, workerRan) {
			t.Fatal("ValidateFile parsed bytes the payload gate rejects")
		}
	})

	t.Run("worker present reaches the full pipeline", func(t *testing.T) {
		document := pipelineDocument("Deterministic validation of scholarly article identity.\nAda Lovelace\n2026\ndoi:10.1234/abc.9\n")
		worker, workerRan := structuralTool(t, `{"Valid":true,"Pages":1}`)
		text, textRan := textTool(t, document)
		report, err := ValidateFile(context.Background(), ValidationInput{
			Path:         writeTempPDF(t),
			DeclaredMIME: "application/pdf",
			WorkerBinary: worker,
			Capability:   Capability{PDFToText: text},
			Target:       pipelineTarget,
		}, pipelineOptions(0.6))
		if err != nil {
			t.Fatal(err)
		}
		if !toolRan(t, workerRan) || !toolRan(t, textRan) {
			t.Fatal("ValidateFile did not drive the pipeline's stages")
		}
		if report.Identity.Result != IdentityPass {
			t.Fatalf("identity = %+v, want %q", report.Identity, IdentityPass)
		}
	})
}
