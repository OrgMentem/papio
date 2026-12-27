// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// ProQuest adapter spec against real captured fixtures (Example University-authenticated,
// sanitized; see fixtures/proquest/*.html). These tests run only when the
// fixtures exist, and the fixtures are committed, so in this repo they RUN.

import { expect, test } from "bun:test";

import { adapters } from "../src/adapters/types";
import { planExecution } from "../src/plan";
import { classifyFixture, fixtureExists, loadFixture } from "./harness";

const spec = adapters.find((a) => a.id === "proquest");
if (!spec) throw new Error("proquest spec missing from registry");

const LEE_SEE = { title: "Trust in Automation: Designing for Appropriate Reliance", year: 2004 };

test.skipIf(!fixtureExists("proquest", "success"))(
  "entitled article page with matching work classifies article and exposes the download selector",
  () => {
    const doc = loadFixture("proquest", "success");
    if (!doc) throw new Error("unreachable");
    const v = classifyFixture(doc, spec, LEE_SEE);
    expect(v.kind).toBe("article");
    expect(v.adapter_id).toBe("proquest");
    expect(doc.querySelector(spec.download?.selector ?? "")).not.toBeNull();
    // Evidence must be static labels only — never page text.
    for (const e of v.evidence) expect(e).not.toMatch(/trust in automation/i);
  },
);

test.skipIf(!fixtureExists("proquest", "success"))(
  "entitled article page for a DIFFERENT requested work classifies wrong_work",
  () => {
    const doc = loadFixture("proquest", "success");
    if (!doc) throw new Error("unreachable");
    const v = classifyFixture(doc, spec, {
      title: "Calibrating Reliance on Automated Advice in Simulated Submarine Control",
    });
    expect(v.kind).toBe("wrong_work");
  },
);

test.skipIf(!fixtureExists("proquest", "wrong-work"))(
  "citation-only docview page (no PDF link) fails closed to unknown",
  () => {
    const doc = loadFixture("proquest", "wrong-work");
    if (!doc) throw new Error("unreachable");
    const v = classifyFixture(doc, spec, LEE_SEE);
    expect(v.kind).toBe("unknown");
  },
);

test.skipIf(!fixtureExists("proquest", "drift"))(
  "renamed ProQuest control needs both the article filename and the media object endpoint",
  () => {
    const doc = loadFixture("proquest", "drift")!;
    doc.defaultView!.location.href = "https://www.proquest.com/docview/216440925";
    const link = doc.querySelector("a[download='ProQuestDocument.pdf']")!;
    const wall = loadFixture("proquest", "login-return")!.querySelector("form#institutionForm")!;
    const login = doc.body.appendChild(doc.importNode(wall, true));
    const plan = planExecution(doc, spec, LEE_SEE, { access_mode: "delegated" });
    expect(plan).toMatchObject({ verdict: { kind: "article" }, url: link.getAttribute("href") });
    expect(classifyFixture(doc, spec, { title: "A different paper on leadership" }).kind).toBe("wrong_work");
    login.remove();
    link.setAttribute("download", "Supplement.pdf");
    expect(classifyFixture(doc, spec, LEE_SEE).kind).toBe("unknown");
    link.setAttribute("download", "ProQuestDocument.pdf");
    link.setAttribute("href", "https://www.proquest.com/docview/216440925/fulltextPDF");
    expect(classifyFixture(doc, spec, LEE_SEE).kind).toBe("unknown");
  },
);
