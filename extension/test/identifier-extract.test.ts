import { describe, expect, test } from "bun:test";
import { identifierFromLink, identifierFromSelection } from "../src/identifier-extract";

describe("identifierFromLink", () => {
  const named: [string, string, string][] = [
    ["https://doi.org/10.1000/example.42", "doi", "10.1000/example.42"],
    ["https://dx.doi.org/10.1000%2Fexample.42", "doi", "10.1000/example.42"],
    ["https://publisher.example.org/doi/10.1000/example.42", "doi", "10.1000/example.42"],
    ["https://publisher.example.org/doi/pdf/10.1000/example.42?token=SECRET", "doi", "10.1000/example.42"],
    ["https://search.example.org/url?url=https%3A%2F%2Fdoi.org%2F10.1000%2Fexample.42", "doi", "10.1000/example.42"],
    ["https://doi.org/10.48612//monograph-2025-2", "doi", "10.48612//monograph-2025-2"],
    ["https://arxiv.org/abs/2401.00001v2", "arxiv", "2401.00001v2"],
    ["https://arxiv.org/pdf/2401.00001.pdf", "arxiv", "2401.00001"],
    ["https://export.arxiv.org/abs/hep-th/9901001", "arxiv", "hep-th/9901001"],
    ["https://pubmed.ncbi.nlm.nih.gov/12345678/", "pmid", "12345678"],
    ["https://pmc.ncbi.nlm.nih.gov/articles/PMC8053968/", "pmcid", "PMC8053968"],
    ["https://www.ncbi.nlm.nih.gov/pmc/articles/PMC8053968/", "pmcid", "PMC8053968"],
    ["https://europepmc.org/article/PMC/8053968", "pmcid", "PMC8053968"],
  ];
  for (const [href, kind, value] of named) {
    test(`reads ${kind} from ${href}`, () => {
      expect(identifierFromLink(href)).toEqual({ kind, value } as never);
    });
  }

  for (const href of [
    // The article's DOI is in the path, but the link names its supplement.
    "https://publisher.example.org/doi/suppl/10.1000/example.42/suppl_file/s1.pdf",
    "https://publisher.example.org/doi/figure/10.1000/example.42",
    "https://publisher.example.org/articles/12345678",
    "https://arxiv.org/list/cs.CL/recent",
    "https://pubmed.ncbi.nlm.nih.gov/?term=12345678",
    "https://pubmed.ncbi.nlm.nih.gov/12345678901/",
    "https://pmc.ncbi.nlm.nih.gov/articles/PMC8053968/bin/supplement.pdf",
    "mailto:10.1000/example.42",
    "javascript:void('10.1000/example.42')",
    "",
  ]) {
    test(`refuses ${href || "an empty link"}`, () => {
      expect(identifierFromLink(href)).toBeUndefined();
    });
  }
});

describe("identifierFromSelection", () => {
  const named: [string, string, string][] = [
    ["arXiv:2401.00001", "arxiv", "2401.00001"],
    ["arXiv: 2401.00001v3 [cs.CL]", "arxiv", "2401.00001v3"],
    ["arXiv:2401.00001.", "arxiv", "2401.00001"],
    ["arXiv:math.GT/0309136", "arxiv", "math.GT/0309136"],
    ["PMID: 12345678.", "pmid", "12345678"],
    ["PMCID: PMC8053968.", "pmcid", "PMC8053968"],
    ["(pmc8053968)", "pmcid", "PMC8053968"],
    ["PMID: 12345678; PMCID: PMC8053968", "pmid", "12345678"],
    ["10.1000/example.42", "doi", "10.1000/example.42"],
    ["(doi: 10.1000/example.42).", "doi", "10.1000/example.42"],
    ["10.1016/S0140-6736(05)12345-6", "doi", "10.1016/S0140-6736(05)12345-6"],
    ["(see 10.1016/0022-2836(82)90123(4))", "doi", "10.1016/0022-2836(82)90123(4)"],
    ["10.1000/foo.bar/baz", "doi", "10.1000/foo.bar/baz"],
    ["10.1000%2Fexample.42", "doi", "10.1000/example.42"],
    ["Read https://doi.org/10.1000/example.42, then reply", "doi", "10.1000/example.42"],
    ["publisher.example.org/doi/full/10.1000/example.42", "doi", "10.1000/example.42"],
    ["https://publisher.example.org/a?doi=10.1000/example.42&token=SECRET", "doi", "10.1000/example.42"],
    // One citation that states the same paper three ways.
    ["doi:10.1000/Example.42 https://doi.org/10.1000/example.42 PMID: 12345678", "doi", "10.1000/example.42"],
  ];
  for (const [text, kind, value] of named) {
    test(`reads ${kind} from ${JSON.stringify(text)}`, () => {
      expect(identifierFromSelection(text)).toEqual({ ok: true, identifier: { kind, value } } as never);
    });
  }

  for (const text of [
    "12345678",
    "0123456789",
    "2401.00001",
    "PMID: 12345678901",
    "PMID: 0",
    "PMCID: 1234567",
    "PMC1234567.2",
    "arXiv:2401.000012",
    "An ordinary sentence about papers.",
    "https://publisher.example.org/doi/suppl/10.1000/example.42/suppl_file/s1.pdf",
    "publisher.example.org/doi/suppl/10.1000/example.42/suppl_file/s1.pdf",
    // Cut DOIs: each prefix is itself a well-formed, different DOI.
    "10.1002/(SICI)1097-0258(19980815)17:15<1661::AID-SIM968>3.0.CO;2-2",
    "10.1000/example-\n42",
    "10.1000/a=b",
    "10.1000/a&b",
    "10.1000/example#42",
    "10.1000/example...",
    "10.1000/example\u2026",
    `10.1000/example.42 ${"x".repeat(4_000)}`,
    "",
  ]) {
    test(`refuses ${JSON.stringify(text.slice(0, 80))}`, () => {
      expect(identifierFromSelection(text)).toEqual({ ok: false, reason: "none" });
    });
  }

  test("refuses to choose between two papers", () => {
    for (const text of [
      "10.1000/example.42 and 10.1000/example.43",
      "arXiv:2401.00001, arXiv:2401.00002",
      "10.1000/example.42 PMID: 1234567 PMID: 7654321",
    ]) {
      expect(identifierFromSelection(text)).toEqual({ ok: false, reason: "several" });
    }
  });
});
