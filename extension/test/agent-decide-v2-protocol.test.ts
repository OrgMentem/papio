// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
import { expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { agentGotoURLHost, parseBrowserMessage, parseBrowserMessageBytes, ProtocolError } from "../src/protocol";

// The same mutations internal/protocol/agent_decide_v2_test.go applies.
const root = join(import.meta.dir, "..", "..", "testdata", "protocol");
interface AgentV2Case {
  name: string;
  base: string;
  path: string[];
  value?: unknown;
  remove?: boolean;
  valid: boolean;
}
const cases: AgentV2Case[] = JSON.parse(readFileSync(join(root, "agent-decide-v2-cases.json"), "utf8"));

test("the v2 corpus covers every message and both verdicts", () => {
  const bases = new Set(cases.map((entry) => entry.base));
  for (const base of ["browser-agent-decide-request-v2", "browser-agent-decide-result-click-v2", "browser-agent-gate-v2", "browser-agent-gate-model-blocked-v2"])
    expect(bases.has(base)).toBe(true);
  expect(cases.some((entry) => entry.valid)).toBe(true);
  expect(cases.some((entry) => !entry.valid)).toBe(true);
});

for (const entry of cases) {
  test(`agent actions v2: ${entry.name}`, () => {
    const frame = JSON.parse(readFileSync(join(root, "valid", `${entry.base}.json`), "utf8"));
    let target = frame;
    for (const key of entry.path.slice(0, -1)) target = target[key];
    const key = entry.path.at(-1)!;
    if (entry.remove) delete target[key];
    // defineProperty preserves __proto__ as an own JSON field.
    else Object.defineProperty(target, key, { value: entry.value, enumerable: true, configurable: true, writable: true });
    const raw = JSON.stringify(frame);
    if (entry.valid) {
      expect(parseBrowserMessage(frame)).toEqual(frame);
      expect(parseBrowserMessageBytes(raw)).toEqual(frame);
    } else {
      expect(() => parseBrowserMessage(frame)).toThrow(ProtocolError);
      expect(() => parseBrowserMessageBytes(raw)).toThrow(ProtocolError);
    }
  });
}

test("agentGotoURLHost returns the host of a valid goto address only", () => {
  expect(agentGotoURLHost("https://Publisher.Example/a?b")).toBe("publisher.example");
  expect(agentGotoURLHost("https://[2001:db8::1]:8443/x")).toBe("[2001:db8::1]");
  expect(agentGotoURLHost("https://user@publisher.example/")).toBeNull();
  expect(agentGotoURLHost("http://publisher.example/")).toBeNull();
});
