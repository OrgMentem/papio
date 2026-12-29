import { expect, test } from "bun:test";
import { checkSignInReissue } from "../src/signin-reissue";

const fence = { opened_at: 1, last_navigation_at: 2, activity_at: 3 };
const lifecycle = { operatorPresent: async () => true, reissueFenceHolds: async () => true };

test("a transient tab read failure keeps the stale sign-in decision for recovery", async () => {
  const tabs = { get: async () => { throw new Error("unavailable"); } };
  expect(await checkSignInReissue(lifecycle, { tabs }, () => undefined, "job", 1, fence)).toBe("retry");
});

test("unknown window focus protects a selected sign-in form even with an unchanged fence", async () => {
  const tabs = { get: async () => ({ id: 1, active: true, windowId: 2, url: "https://login.microsoftonline.com/login" }) };
  const windows = { get: async () => { throw new Error("unavailable"); } };
  expect(await checkSignInReissue(lifecycle, { tabs, windows }, () => undefined, "job", 1, fence)).toBe("cancel");
  expect(await checkSignInReissue(lifecycle, { tabs, windows: { get: async () => ({ id: 2, focused: false }) } },
    () => undefined, "job", 1, fence)).toBe("unchanged");
});
