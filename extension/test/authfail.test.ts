// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// IdP failure-page heuristics: the host gate must dominate — publisher pages
// never classify no matter what their URL or title says.

import { expect, test } from "bun:test";

import { detectAuthFailure } from "../src/authfail";

test("OpenAthens stale assertion page classifies stale_sso", () => {
  expect(
    detectAuthFailure(
      "https://login.openathens.net/saml/2/sso/error",
      "OpenAthens — stale request",
    ),
  ).toBe("stale_sso");
});

test("Shibboleth SSO path with expired marker classifies stale_sso", () => {
  expect(
    detectAuthFailure("https://sso.example.edu/Shibboleth.sso/SAML2/POST", "Assertion expired"),
  ).toBe("stale_sso");
});

test("IdP profile error page without stale marker classifies auth_error", () => {
  expect(
    detectAuthFailure("https://idp.example.edu/idp/profile/SAML2/Redirect/SSO", "Access denied"),
  ).toBe("auth_error");
});

test("stale marker wins over generic error marker", () => {
  expect(
    detectAuthFailure(
      "https://login.openathens.net/error",
      "Error — your session has expired",
    ),
  ).toBe("stale_sso");
});

test("provider paywall page never classifies", () => {
  expect(
    detectAuthFailure("https://journals.sagepub.com/doi/10.1177/000", "Access denied"),
  ).toBeUndefined();
});

test("publisher URL containing the word error never classifies", () => {
  expect(
    detectAuthFailure("https://www.tandfonline.com/error/expired-session", "Error"),
  ).toBeUndefined();
});

test("IdP page with no failure markers stays undefined", () => {
  expect(
    detectAuthFailure("https://login.openathens.net/auth", "Sign in"),
  ).toBeUndefined();
});

test("Elsevier terminal authorization resume page classifies auth_error", () => {
  const resume =
    "https://id.elsevier.com/as/session-token/resume/as/authorization.ping?client_id=SDFE-v4";
  expect(detectAuthFailure(resume, "Sorry")).toBe("auth_error");
  // The same endpoint is the live OAuth continuation before Elsevier renders
  // the terminal page. URL shape alone must never abort that continuation.
  expect(detectAuthFailure(resume, undefined)).toBeUndefined();
  expect(detectAuthFailure(resume, "ScienceDirect")).toBeUndefined();
  // A publisher page with the same generic title is not identity machinery.
  expect(
    detectAuthFailure(
      "https://www.sciencedirect.com/science/article/pii/S0747563216303168",
      "Sorry",
    ),
  ).toBeUndefined();
});

test("malformed URL stays undefined", () => {
  expect(detectAuthFailure("not a url", "stale")).toBeUndefined();
});

// The reported real-world dead end. Its URL is byte-for-byte the URL of the
// WORKING login form — only the title distinguishes them — so a URL-only
// heuristic here would either miss every stale page or navigate the user away
// from a login form they are typing into. Both directions are pinned.
test("Shibboleth stale request is classified from the title alone", () => {
  const staleURL = "https://idp.example.edu/idp/profile/SAML2/Redirect/SSO?execution=e1s2";
  expect(
    detectAuthFailure(staleURL, "Example University Login Service - Stale Request"),
  ).toBe("stale_sso");
  // Same URL, live login form: must never classify, or the recovery re-drive
  // would reload the page out from under a half-typed password.
  expect(detectAuthFailure(staleURL, "Example University Login Service")).toBeUndefined();
  // No title yet (the update that races `complete`): stay silent, wait for it.
  expect(detectAuthFailure(staleURL, undefined)).toBeUndefined();
});

// A sign-in URL carries the page the person returns to. Words in that address
// describe the paper, not this page: an article slug such as
// "measurement-error-models" must not turn a working chooser or login form
// into a failure that papio then navigates away from.
test("a return target's words never classify a working sign-in page", () => {
  const target = "https%3A%2F%2Fwww.example.org%2Farticle%2Fmeasurement-error-models-expired";
  for (const url of [
    `https://wayfinder.openathens.net/?entityID=https%3A%2F%2Fsp.example.org%2Fentity&return=${target}`,
    `https://sso.example.edu/Shibboleth.sso/Login?SAMLDS=1&target=${encodeURIComponent(target)}`,
    "https://login.openathens.net/auth/example.edu?t=%2Fsaml%2Fmeasurement-error",
  ]) {
    expect(detectAuthFailure(url, "Find your organisation")).toBeUndefined();
    // The page's own title still decides.
    expect(detectAuthFailure(url, "Access denied")).toBe("auth_error");
  }
  // The identity provider's own error parameter still counts.
  expect(detectAuthFailure("https://login.openathens.net/auth?error=access_denied", "OpenAthens")).toBe("auth_error");
});

test("a service provider's exception page classifies by its title alone, on any https host", () => {
  // The address of a page that also works, with words that would read as stale.
  const page = "https://connect.publisher.example.test/ShibAuth/deliverInstCredentials?assertion=expired";
  for (const title of [
    "shibsp::ConfigurationException",
    " shibsp::ListenerException\n",
    "opensaml::FatalProfileException",
    "opensaml::SecurityPolicyException",
    "opensaml::saml2md::MetadataException",
    "xmltooling::IOException",
  ]) expect(detectAuthFailure(page, title), title).toBe("auth_error");
  expect(detectAuthFailure("https://sso.example.test/Shibboleth.sso/SAML2/POST", "opensaml::BindingException")).toBe("auth_error");
  for (const title of [
    "Handling shibsp::ConfigurationException in practice",
    "shibsp::ConfigurationException | Example Journal",
    "shibsp::ConfigurationException: a case study",
    "std::ConfigurationException",
    "ConfigurationException",
    "shibsp::Configuration",
  ]) expect(detectAuthFailure(page, title), title).toBeUndefined();
  expect(detectAuthFailure(page, undefined)).toBeUndefined();
  expect(detectAuthFailure(page.replace("https:", "http:"), "shibsp::ConfigurationException")).toBeUndefined();
});
