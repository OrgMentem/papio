// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Page functions for agent actions v2 (dev/plans/agent-actions-v2/spec.md,
// sections 3.1, 5 and 6). `agentPage` is injected with
// `chrome.scripting.executeScript({ func: agentPage, args: [request] })` into
// the isolated world. Only its own source text reaches the page, so it uses no
// module-level value at run time; the types below are erased.

/** `ControlV2.role` (spec 3.1). */
export type ControlV2Role =
  | "button" | "link" | "menuitem" | "tab" | "textbox" | "combobox" | "select" | "checkbox" | "radio" | "option";

/** One control of an observation, exactly the spec 3.1 `ControlV2` table. */
export interface ControlV2 {
  id: string;
  role: ControlV2Role;
  label: string;
  disabled: boolean;
  checked?: boolean;
  expanded?: boolean;
  filled?: boolean;
  new_tab?: boolean;
  pdf?: boolean;
  href?: string;
  options?: string[];
}

/** Human gates the page function detects (spec section 6). */
export type AgentPageGate =
  | "credentials_required" | "challenge_required" | "consent_required" | "payment_required" | "human_action_required";

/** `ObservationV2.page` without `http_status`, which only the worker knows. */
export interface AgentPageLocation {
  host: string;
  path: string;
  title: string;
  content_type: string;
}

export type AgentPageRequest =
  /** `record`: the origin and path of a Primo record. The page is observed only
   * while it shows that one record with `doi`; otherwise the answer is `stale`. */
  | { op: "observe"; maxBytes?: number; doi?: string; record?: string }
  | { op: "click"; id: string; revision: string }
  | { op: "type"; id: string; revision: string; text: string; submit?: boolean }
  | { op: "select"; id: string; revision: string; option: number }
  | { op: "scroll"; direction: "down" | "up" }
  | { op: "link"; id: string; revision: string }
  | { op: "pdf_begin"; save: string; expiresAt: number; id?: string; revision?: string }
  | { op: "pdf_chunk"; save: string; index: number }
  | { op: "pdf_end"; save: string };

export interface AgentPageObservation {
  ok: true;
  page: AgentPageLocation;
  text: string[];
  /** Leading relationship lines without volatile ids, for local progress comparisons only. */
  hintKeys?: string[];
  controls: ControlV2[];
  revision: string;
  gate?: AgentPageGate;
  has_password: boolean;
  /** A visible username or email field in a form that is not a search,
   * newsletter or alert form: the first step of a username-first sign-in. */
  has_username: boolean;
  /** The page's only form is that one field plus a submit control. */
  username_only_form: boolean;
}

export interface AgentPagePDF {
  ok: true;
  is_pdf: boolean;
  status: number;
  content_type: string;
  bytes: number;
  chunks: number;
}

/** Refusals. `invalid`: the request has the wrong shape. `stale`: the
 * revision is not the current one, the id is not in it, or the page no longer
 * shows the confirmed record. */
export type AgentPageRefusal =
  | "invalid" | "stale" | "disabled" | "gate" | "password" | "not_text" | "not_select" | "option_range"
  | "not_link" | "too_large" | "fetch_failed" | "no_pdf";

export type AgentPageResult =
  | AgentPageObservation
  | { ok: true; effect: "clicked" }
  | { ok: true; effect: "new_tab"; url: string }
  /** An explicit PDF download anchor: the worker downloads `url` itself. */
  | { ok: true; effect: "download"; url: string }
  | { ok: true; chosen: string }
  | { ok: true; url: string; new_tab: boolean }
  | AgentPagePDF
  | { ok: true; base64: string }
  | { ok: true }
  | { ok: false; reason: "covered"; by: string }
  | { ok: false; reason: AgentPageRefusal }
  | { ok: false; reason: "error"; detail: string };

interface AgentPageState {
  node: Document;
  /** Random per document: a new document never reuses a revision. */
  document: string;
  ids: WeakMap<Element, string>;
  next: number;
  observed?: { revision: string; source: string; maxBytes: number; doi: string; record: string | undefined; targets: Map<string, Element> };
  pdf?: { save: string; expiresAt: number; controller: AbortController; chunks: Uint8Array[] };
}

/** Self-contained isolated-world page function. Every op returns a value and
 * never throws. Observations carry no query string, fragment, form value,
 * password-field content, cookie, storage or challenge-frame content. */
export function agentPage(request: AgentPageRequest): AgentPageResult | Promise<AgentPageResult> {
  const failure = (error: unknown): AgentPageResult => ({
    ok: false, reason: "error",
    detail: Array.from(error instanceof Error ? `${error.name}: ${error.message}` : String(error)).slice(0, 200).join(""),
  });
  try {
    const req = request as unknown as Record<string, unknown>;
    if (typeof req !== "object" || req === null) return { ok: false, reason: "invalid" };
    const invalid: AgentPageResult = { ok: false, reason: "invalid" };
    const stale: AgentPageResult = { ok: false, reason: "stale" };
    const idShape = /^[A-Za-z0-9_-]{1,64}$/;
    const revisionShape = /^[0-9a-f]{64}$/;
    const index = (value: unknown): value is number => typeof value === "number" && Number.isSafeInteger(value) && value >= 0;
    const view = (document.defaultView ?? globalThis) as Window & typeof globalThis;
    const where = document.location;
    const host = globalThis as typeof globalThis & { papioAgentPage?: AgentPageState };
    let state = host.papioAgentPage;
    if (!state || state.node !== document) {
      state = { node: document, document: crypto.randomUUID(), ids: new WeakMap(), next: 0 };
      host.papioAgentPage = state;
    }
    const current = state;
    const MiB = 1 << 20;

    const cut = (value: string, limit: number) => {
      const head = value.length > limit * 2 ? value.slice(0, limit * 2) : value;
      return Array.from(head).slice(0, limit).join("");
    };
    // Page text is data. Strip the query and fragment of any address written
    // in it, and personal mail addresses; collapse whitespace.
    const clean = (value: string, limit: number) => cut(value.slice(0, 8000)
      .replace(/[\u0000-\u001f\u007f]/g, " ")
      .replace(/\b((?:[a-z][a-z\d+.-]*:\/\/|www\.)[^\s?#]*)[?#]\S*/gi, "$1")
      .replace(/[?&][^\s=&?#]+=\S*/g, "")
      .replace(/[^\s@<>()"']+@[^\s@<>()"']+\.[a-z]{2,}/gi, "[email]")
      .replace(/\s+/g, " ").trim(), limit);
    const ascii = (value: string, limit: number) => value.replace(/[^\x20-\x7e]/g, "").slice(0, limit);
    const proto = (node: object, name: string) => {
      for (let p = Object.getPrototypeOf(node); p; p = Object.getPrototypeOf(p)) {
        const descriptor = Object.getOwnPropertyDescriptor(p, name);
        if (descriptor) return descriptor;
      }
      return undefined;
    };
    const chromeDOM = (globalThis as { chrome?: { dom?: { openOrClosedShadowRoot?: (element: HTMLElement) => ShadowRoot | null } } }).chrome?.dom;
    const shadowOf = (element: Element): ShadowRoot | null => {
      try {
        if (typeof chromeDOM?.openOrClosedShadowRoot === "function") return chromeDOM.openOrClosedShadowRoot(element as HTMLElement) ?? null;
      } catch { /* not an element that can host a shadow root */ }
      return element.shadowRoot ?? null;
    };
    const composedParent = (node: Node): Element | null => {
      const parent = node.parentNode;
      if (!parent) return null;
      if (parent.nodeType === 11) return (parent as ShadowRoot).host ?? null;
      return parent.nodeType === 1 ? parent as Element : null;
    };
    const composedContains = (ancestor: Element, node: Node) => {
      for (let current: Node | null = node; current; current = composedParent(current)) if (current === ancestor) return true;
      return false;
    };
    // Rendered children: a shadow root replaces light children, a slot shows
    // what is assigned to it, a closed <details> shows only its summary.
    const composedChildren = (element: Element): Node[] => {
      const root = shadowOf(element);
      if (root) return Array.from(root.childNodes);
      if (element.localName === "slot") {
        const slot = element as HTMLSlotElement;
        const assigned = typeof slot.assignedNodes === "function" ? slot.assignedNodes() : [];
        if (assigned.length) return assigned;
      }
      if (element.localName === "details" && !element.hasAttribute("open")) {
        const summary = Array.from(element.children).find(child => child.localName === "summary");
        return summary ? [summary] : [];
      }
      return Array.from(element.childNodes);
    };
    const skipTags = new Set(["script", "style", "noscript", "template", "head", "title", "meta", "link", "base", "iframe", "frame", "object", "embed", "datalist"]);
    const fieldTags = new Set(["input", "textarea", "select"]);
    const sensitiveField = (node: Element) => fieldTags.has(node.localName) && (
      (node.getAttribute("type") ?? "").trim().toLowerCase() === "password" ||
      /password|passcode|credential|one-time-code|cc-number|cc-csc|cc-exp|credit.?card|card.?number|cvv|cvc/i.test(
        ["type", "name", "id", "autocomplete"].map(key => node.getAttribute(key) ?? "").join(" ")));
    const cardField = (node: Element) => /cc-number|cc-csc|cc-exp|credit.?card|card.?number|cvv|cvc/i.test(
      ["type", "name", "id", "autocomplete"].map(key => node.getAttribute(key) ?? "").join(" "));
    // The first step of a username-first sign-in: an account name or email
    // field, never a search box. Counted only inside a form that is not a
    // search, newsletter or alert form (see signInForm below).
    const usernameField = (node: Element) => {
      if (node.localName !== "input" || node.closest("[role=search]") !== null) return false;
      const type = (node.getAttribute("type") ?? "text").trim().toLowerCase();
      if (type !== "text" && type !== "email" && type !== "") return false;
      if (/(?:^|\s)username(?:\s|$)/i.test(node.getAttribute("autocomplete") ?? "") || type === "email") return true;
      return [node.getAttribute("name"), node.getAttribute("id")].some(value => /^(?:user|username|login|email)$/i.test((value ?? "").trim()));
    };
    const signInForm = (form: Element | null): form is HTMLFormElement => form !== null && form.localName === "form" &&
      form.getAttribute("role") !== "search" &&
      !/newsletter|alert|subscri|search/i.test([
        ...["id", "class", "name", "action", "aria-label"].map(key => form.getAttribute(key) ?? ""),
        (form.textContent ?? "").slice(0, 400),
      ].join(" "));
    // Port of the v1 challenge detection (agent-dom.ts): Turnstile, reCAPTCHA
    // and hCaptcha frames and their containers.
    const challengeElement = (element: Element) => {
      const tag = element.localName;
      if (element.hasAttribute("data-sitekey")) return true;
      if (/captcha|cf-turnstile/i.test(`${element.getAttribute("id") ?? ""} ${element.getAttribute("class") ?? ""}`)) return true;
      return (tag === "iframe" || tag === "frame") &&
        /captcha|turnstile|challenge/i.test(["src", "title", "id", "class", "name"].map(key => element.getAttribute(key) ?? "").join(" "));
    };
    // Dialog gates, read from the rendered text of a dialog that is in the
    // way. Only a credential or card field is a credentials or payment gate:
    // an access dialog that offers purchase, sign-in and institutional access
    // side by side is the route itself, not a gate. A document-delivery
    // notice is a gate only when the dialog offers no such route.
    const challengeWords = /\b(captcha|verification|verify (?:that )?you are (?:a )?human|are you a robot|not a robot|security check|challenge)\b/i;
    const consentWords = /\b(accept|agree|consent|acknowledge|permissions?|authorize|allow access|terms)\b/i;
    const acceptLabel = /^(?:i |yes,? i )?(?:accept|agree|consent|acknowledge)\b|\b(?:i agree|i accept)\b/i;
    const deliveryWords = /\b(document delivery|interlibrary|request (?:a |the )?(?:copy|document))\b/i;
    const routeLabel = /\b(institution\w*|sign[ -]?in|log[ -]?in|access|e?pdf|download|full[ -]?text|purchase|buy)\b/i;
    // A cookie or privacy banner is not a gate; its buttons are controls.
    const banner = (dialog: Element) => {
      const text = `${dialog.getAttribute("aria-label") ?? ""} ${dialog.textContent ?? ""}`;
      return (/\b(cookies?|privacy (?:notice|preferences|settings)|tracking)\b/i.test(text) ||
        /cookie|onetrust|cookiebot|didomi|usercentrics/i.test(`${dialog.getAttribute("id") ?? ""} ${dialog.getAttribute("class") ?? ""}`)) &&
        !/\b(terms|licen[cs]e|agreement|purchase|buy|subscribe|password|sign[ -]?in|log[ -]?in)\b/i.test(text);
    };
    const emptyClip = (style: CSSStyleDeclaration) => {
      const rect = /^(?:absolute|fixed)$/.test(style.position) && /^rect\(([^()]*)\)$/.exec(style.clip);
      if (rect) {
        const sides = rect[1]!.trim().split(/[,\s]+/).map(value => /^-?(?:\d*\.)?\d+(?:px)?$/.test(value) ? parseFloat(value) : NaN);
        if (sides.length === 4 && (sides[1]! <= sides[3]! || sides[2]! <= sides[0]!)) return true;
      }
      const inset = /^inset\(([^()]*)\)$/.exec(style.clipPath);
      if (!inset) return false;
      const values = inset[1]!.split(/\s+round\s+/)[0]!.trim().split(/\s+/);
      if (values.length < 1 || values.length > 4 || values.some(value => !/^-?(?:\d*\.)?\d+%$|^0(?:px)?$/.test(value))) return false;
      const [top, right = top, bottom = top, left = right] = values.map(parseFloat);
      return top! + bottom! >= 100 || right! + left! >= 100;
    };
    const roleMap: Record<string, ControlV2Role> = {
      button: "button", link: "link", menuitem: "menuitem", menuitemcheckbox: "menuitem", menuitemradio: "menuitem",
      tab: "tab", textbox: "textbox", searchbox: "textbox", combobox: "combobox", checkbox: "checkbox", switch: "checkbox",
      radio: "radio", option: "option",
    };
    const semantic = 'a[href],area[href],button,input,select,textarea,summary,[contenteditable],[role="button"],[role="link"],[role="menuitem"],[role="tab"],[role="checkbox"],[role="radio"],[role="option"],[role="textbox"],[role="combobox"]';
    const ariaRole = (element: Element) => (element.getAttribute("role") ?? "").trim().toLowerCase().split(/\s+/)[0] ?? "";
    const anchorOf = (element: Element) => element.closest<HTMLAnchorElement | HTMLAreaElement>("a[href],area[href]");
    const webURL = (anchor: HTMLAnchorElement | HTMLAreaElement) => {
      try { const url = new URL(anchor.href); return url.protocol === "https:" || url.protocol === "http:" ? url : undefined; }
      catch { return undefined; }
    };
    // Use only a download the publisher declares on the anchor itself.
    // Never turn a viewer into a file by adding a download parameter.
    const explicitDownload = (anchor: Element): boolean => {
      const raw = (anchor.getAttribute("href") ?? "").trim();
      if (raw === "" || raw.startsWith("#") || !/^(?:a|area)$/.test(anchor.localName)) return false;
      const url = webURL(anchor as HTMLAnchorElement);
      if (!url || url.protocol !== "https:" || url.username || url.password) return false;
      const name = `${anchor.getAttribute("aria-label") ?? ""} ${anchor.getAttribute("title") ?? ""} ${(anchor.textContent ?? "").slice(0, 400)}`;
      if (/\b(?:buy|purchase|subscribe|rent|checkout|pay|agree|accept|consent|licen[cs]e|terms)\b/i.test(name)) return false;
      const file = /\.pdf$/i.test((anchor.getAttribute("download") ?? "").trim()) ||
        /^application\/pdf\b/i.test(anchor.getAttribute("type") ?? "") || /(?:\.pdf|\/pdf)$/i.test(url.pathname);
      if (anchor.hasAttribute("download")) return file || /\bpdf\b/i.test(name);
      const flags = url.searchParams.getAll("download");
      return flags.length === 1 && /^(?:true|1)$/i.test(flags[0]!) &&
        (file || /\bdownload\s+(?:the\s+)?(?:article\s+|full[ -]?text\s+)?pdf\b/i.test(name) ||
          (/\/pdf(?:direct)?\//i.test(url.pathname) && /\bpdf\b/i.test(name)));
    };
    const opensNewContext = (anchor: HTMLAnchorElement | HTMLAreaElement) => {
      if (explicitDownload(anchor)) return false;
      const target = (anchor.getAttribute("target") || document.querySelector("base[target]")?.getAttribute("target") || "_self").trim().toLowerCase();
      if (target === "" || target === "_self" || target === "_top" || target === "_parent") return false;
      const url = webURL(anchor);
      return !(anchor.hasAttribute("download") && url !== undefined && url.origin === where.origin);
    };
    const textInput = (element: Element) => element.localName === "textarea" || (element.localName === "input" &&
      /^(text|search|email|url|tel|number|date|datetime-local|month|week|time)$/.test((element as HTMLInputElement).type));
    const editable = (element: Element) => /^(|true|plaintext-only)$/i.test(element.getAttribute("contenteditable") ?? "x");

    const textOf = (element: Element): string => {
      const parts: string[] = [];
      const visit = (node: Element) => {
        for (const child of composedChildren(node)) {
          if (parts.length > 400) return;
          if (child.nodeType === 3) { parts.push(child.textContent ?? ""); continue; }
          if (child.nodeType !== 1) continue;
          const item = child as Element;
          const tag = item.localName;
          if (skipTags.has(tag) || fieldTags.has(tag) || item.hasAttribute("hidden") || item.getAttribute("aria-hidden") === "true") continue;
          const style = view.getComputedStyle(item);
          if (style.display === "none" || /hidden|collapse/.test(style.visibility)) continue;
          if (tag === "img") { parts.push(` ${item.getAttribute("alt") ?? ""} `); continue; }
          if (tag === "svg") { parts.push(` ${item.getAttribute("aria-label") ?? item.querySelector("title")?.textContent ?? ""} `); continue; }
          const block = !/^(inline|contents)/.test(style.display);
          if (block) parts.push(" ");
          visit(item);
          if (block) parts.push(" ");
        }
      };
      visit(element);
      return parts.join("");
    };
    const labelOf = (element: Element, role: ControlV2Role) => {
      const tag = element.localName;
      const aria = clean(element.getAttribute("aria-label") ?? "", 240);
      if (aria) return aria;
      const labelledBy = (element.getAttribute("aria-labelledby") ?? "").trim();
      if (labelledBy) {
        const root = element.getRootNode() as Document | ShadowRoot;
        const text = clean(labelledBy.split(/\s+/).map(id => {
          const ref = root.getElementById(id);
          return ref ? textOf(ref) : "";
        }).join(" "), 240);
        if (text) return text;
      }
      const field = fieldTags.has(tag) && !(tag === "input" && /^(button|submit|reset|image)$/.test((element as HTMLInputElement).type));
      if (field) {
        const labels = new Set<Element>();
        const own = (element as HTMLInputElement).labels;
        if (own) for (const label of Array.from(own)) labels.add(label);
        const id = element.getAttribute("id");
        if (id) for (const label of Array.from((element.getRootNode() as Document | ShadowRoot).querySelectorAll("label[for]"))) {
          if (label.getAttribute("for") === id) labels.add(label);
        }
        const wrapping = element.closest("label");
        if (wrapping) labels.add(wrapping);
        const text = clean(Array.from(labels).map(textOf).join(" "), 240);
        if (text) return text;
        const placeholder = clean(element.getAttribute("placeholder") ?? "", 240);
        if (placeholder) return placeholder;
      }
      if (tag === "input" && !field) {
        const type = (element as HTMLInputElement).type;
        const shown = clean(type === "image" ? element.getAttribute("alt") || element.getAttribute("value") || "" : element.getAttribute("value") ?? "", 240);
        if (shown) return shown;
        if (type === "submit" || type === "image") return "Submit";
        if (type === "reset") return "Reset";
      }
      if (!field && role !== "textbox" && role !== "combobox" && role !== "select") {
        const text = clean(tag === "svg" ? element.querySelector("title")?.textContent ?? "" : textOf(element), 240);
        if (text) return text;
      }
      const title = clean(element.getAttribute("title") ?? "", 240);
      if (title) return title;
      return clean(element.getAttribute("alt") || element.getAttribute("data-tooltip") || element.getAttribute("data-original-title") || "", 240);
    };
    // An anchor the page marks as a file (a download attribute, a PDF type
    // or a PDF path) is a link whatever widget role it claims: its address
    // is what open and save_pdf use, and a "Download PDF" button built as
    // such an anchor was reported as a plain button with no pdf flag. A PDF
    // label alone marks no file: a tab or button merely labelled PDF (one
    // that switches to the site's own viewer) keeps its role. An empty or
    // fragment-only address leaves the claimed role alone.
    const fileLink = (anchor: Element) => {
      const raw = (anchor.getAttribute("href") ?? "").trim();
      const url = raw === "" || raw.startsWith("#") ? undefined : webURL(anchor as HTMLAnchorElement);
      return url !== undefined && (anchor.hasAttribute("download") || explicitDownload(anchor) || /pdf/i.test(anchor.getAttribute("type") ?? "") ||
        /(?:\.pdf|\/pdf)$/i.test(url.pathname));
    };
    const classify = (element: Element, style: CSSStyleDeclaration, parentCursor: string, inControl: boolean): ControlV2Role | undefined => {
      const tag = element.localName;
      const aria = ariaRole(element);
      if (Object.hasOwn(roleMap, aria)) {
        const claimed = roleMap[aria];
        return (claimed === "button" || claimed === "menuitem" || claimed === "tab") && (tag === "a" || tag === "area") &&
          element.hasAttribute("href") && fileLink(element) ? "link" : claimed;
      }
      if ((tag === "a" || tag === "area") && element.hasAttribute("href")) {
        // A disclosure with a dummy address needs a click, not open/save.
        if (/^(?:#|javascript:|$)/i.test((element.getAttribute("href") ?? "").trim()) &&
          (element.hasAttribute("aria-expanded") || element.hasAttribute("aria-haspopup") ||
            /\b(?:pdf|epub|download|formats?)\b/i.test(element.textContent ?? ""))) return "button";
        return "link";
      }
      if (tag === "button") return "button";
      if (tag === "input") {
        const type = (element as HTMLInputElement).type;
        if (/^(button|submit|reset|image)$/.test(type)) return "button";
        if (type === "checkbox") return "checkbox";
        if (type === "radio") return "radio";
        if (textInput(element)) return element.hasAttribute("list") ? "combobox" : "textbox";
        return undefined;
      }
      if (tag === "textarea") return "textbox";
      if (tag === "select") return "select";
      if (tag === "summary" && element.parentElement?.localName === "details" &&
        Array.from(element.parentElement.children).find(child => child.localName === "summary") === element) return "button";
      if (editable(element)) return "textbox";
      if (inControl || tag === "html" || tag === "body") return undefined;
      // Script-driven controls without semantics: a handler attribute, a tab
      // stop, a popup owner, a button class, or the start of a pointer cursor.
      const generic = element.hasAttribute("onclick") || element.hasAttribute("aria-haspopup") ||
        /^(?:0|[1-9]\d*)$/.test((element.getAttribute("tabindex") ?? "").trim()) ||
        /(?:^|\s)(?:btn|button)(?:\s|$)/i.test(element.getAttribute("class") ?? "") ||
        (style.cursor === "pointer" && parentCursor !== "pointer");
      return generic && !element.querySelector(semantic) && (element.textContent ?? "").length <= 200 ? "button" : undefined;
    };

    interface Snapshot {
      page: AgentPageLocation;
      text: string[];
      hintKeys: string[];
      controls: ControlV2[];
      gate?: AgentPageGate;
      hasPassword: boolean;
      /** A visible username or email field inside a sign-in-shaped form. */
      hasUsername: boolean;
      /** The page's only form is such a field plus a submit control. */
      usernameOnlyForm: boolean;
      source: string;
      targets: Map<string, Element>;
      /** Local only: the full address of a rendered PDF or PDF viewer. */
      media: Map<Element, { url: URL; file: boolean }>;
      /** Every listed control found, before the limits, in document order. */
      all: Map<Element, ControlV2>;
    }
    // Selection: controls and text lines compete for the caps by usefulness
    // for getting the article PDF. Lower tier first, then document order;
    // what is kept is returned in document order.
    const refAttr = /(?:^|[\s_-])(?:refs?|references?|reference-list|bibliograph(?:y|ies)|biblio|citations?|cited-?by|citedby|related|recommend(?:ed|ations?)?|similar|more-like-this|metrics|altmetrics?|share|sharing|social)(?:$|[\s_-])/i;
    const refHeading = /^(?:\d+\.?\s*)?(?:references?(?: and notes)?|bibliography|works cited|literature cited|cited (?:by|literature)|citing articles|citations?|notes|endnotes|footnotes|related (?:articles?|content|research|papers?|books?|chapters?)|recommended(?: articles?| content| reading)?|similar (?:articles?|content)|more (?:like this|from this journal|articles)|you may also like|people also (?:read|viewed)|readers also|further reading|metrics|share(?: this)?(?: article)?|trending|most (?:read|cited|viewed))\b/i;
    const citationService = /^(?:google scholar|crossref|cross ref|pub ?med(?: central)?|pmc|europe ?pmc|web of science|scopus|medline|semantic scholar|isi|cas|worldcat|chemport)$/i;
    const useful = /\b(e?pdf|download|full[ -]?text|fulltext|access|institution(?:al)?|sign[ -]?in|log[ -]?in|login|signin|sso|shibboleth|openathens|view|read|continue|accept|agree|next|openurl|sfx|resolver|linkresolver|available|get it|find it|go to|doi\.org)\b/i;
    const notice = /\b(access|subscri\w*|purchase|buy|institution\w*|sign[ -]?in|log[ -]?in|not (?:available|found|authori[sz]ed|entitled|subscribed)|unavailable|denied|error|expired|no longer|full[ -]?text|pdf|download|rights|permissions?)\b/i;
    type Box = { left: number; top: number; right: number; bottom: number };
    interface Context {
      inControl: boolean;
      heading: boolean;
      cursor: string;
      /** What can be seen of the page here, in viewport coordinates. */
      clip: Box;
      ref: boolean;
      chrome: boolean;
      main: boolean;
      overlay: boolean;
      alert: boolean;
      /** Inside `aria-hidden="true"`: still seen, so listed, but never a gate. */
      muted: boolean;
      /** The innermost shown dialog that is in the way: its rendered text. */
      way: { text: string[]; accept: boolean; route: boolean } | undefined;
    }
    const secondary = /(?:^|[\s/_.-])(?:supp(?:l|lement(?:al|ary|s)?)?|supporting(?:[-_ ]information)?|appendi(?:x|ces)|figures?|tables?|citation[-_ ]export|related[-_ ]articles?)(?:$|[\s/_.-]|\d)/i;
    const pdfPath = /(?:\.pdf|\/(?:e?pdf|pdfft|pdfdirect))(?:\/|$)/i;
    // A part of the work under the work's own DOI: still a control, never the
    // main file. background.ts keeps the same words.
    const partPath = /\/(?:(?:pdf[-_])?(?:previews?|samples?|excerpts?|abstracts?|summar(?:y|ies)|table[-_]?of[-_]?contents|toc|front[-_]?matter|fmatter|covers?)(?:[-_.]pdf)?|media[-_]?\d+(?:\.\w+)?|mediaobjects)(?:\/|$)/i;
    const partLabel = /\b(?:previews?|samples?|excerpts?|abstracts?|summar(?:y|ies)|table[\s_-]*of[\s_-]*contents|toc|front[\s_-]*matter|covers?)\b/i;
    const formatMenu = /\b(?:pdf|epub|download|formats?|full[ -]?text|viewer|more options)\b/i;
    const secondaryHeading = /^(?:supplement\w*|supporting information|appendix)\b/i;
    const secondaryRegion = (element: Element) => {
      const name = `${element.getAttribute("id") ?? ""} ${element.getAttribute("class") ?? ""} ${element.getAttribute("aria-label") ?? ""}`;
      if (refAttr.test(name) || secondary.test(name)) return true;
      for (let i = 0; i < 3; i++) {
        const child = element.children[i];
        if (!child) break;
        if (!/^h[1-6]$/.test(child.localName) && ariaRole(child) !== "heading") continue;
        const heading = (child.textContent ?? "").replace(/\s+/g, " ").trim();
        if (refHeading.test(heading) || secondaryHeading.test(heading)) return true;
      }
      return false;
    };
    const snapshot = (maxBytes: number, doi: string): Snapshot => {
      // Positive conflicts only. A resolver or viewer need not repeat the DOI.
      const otherDOI = (value: string) => {
        if (!doi) return false;
        const named = value.toLowerCase().trim().replace(/^(?:doi:\s*|https?:\/\/(?:dx\.)?doi\.org\/)/, "");
        return /^10\.\d{4,9}\/\S+$/.test(named) && named !== doi && named !== `${doi}.pdf`;
      };
      const otherArticle = Array.from(document.querySelectorAll('meta[name="citation_doi" i]'))
        .some(meta => otherDOI(meta.getAttribute("content") ?? ""));
      // The DOI an address names, and whether it is the work's own. Only
      // these may follow the DOI: a path, `~<title words>`, `.pdf`, `.full`
      // and a version `v2`. Any other suffix (`.pub3`, `.ch1`, `-fm`,
      // `.sa1`) names another work. `kind` is the path without the work's DOI
      // and title words, which say nothing about the file. background.ts
      // agentV2Address keeps the same rule.
      const workOf = (url: URL) => {
        let path = url.pathname;
        try { path = decodeURIComponent(path); } catch { /* compare as published */ }
        const named = /\/(10\.\d{4,9}\/.+)$/.exec(path)?.[1];
        const rest = doi && named?.toLowerCase().startsWith(doi) ? named.slice(doi.length) : undefined;
        const own = named !== undefined && rest !== undefined && /^(?:v\d+)?(?:\.full)?(?:\.pdf(?:\+html)?)?(?:$|[/~])/i.test(rest);
        return { named, own, kind: own ? path.slice(0, -named.length) + rest.replace(/^~[^/]*/, "") : path };
      };
      const wrongFile = (url: URL) => {
        const { named, own, kind } = workOf(url);
        return secondary.test(kind) || (named !== undefined && !own && otherDOI(named)) ||
          url.searchParams.getAll("doi").some(otherDOI) || /^(?:supplement\w*|supporting|appendix)$/i.test(url.searchParams.get("type") ?? "");
      };
      const media = new Map<Element, { url: URL; file: boolean }>();
      const rawLines: { text: string; tier: number; index: number }[] = [];
      // Only associate complete rendered lines. Never follow an ARIA reference
      // back into raw DOM text (hidden nodes, fields and challenge contents).
      const rendered = new Map<Element, string>();
      let owner: Element | undefined;
      let buffer = "";
      let bufferHeading = false;
      let bufferContext: Context | undefined;
      let contentLines = 0;
      const hasMain = document.querySelector('main,article,[role="main"],[role="article"]') !== null;
      const content = (context: Context) => !context.chrome && (!hasMain || context.main);
      const flush = () => {
        const text = clean(buffer, 240);
        const line = text ? cut(bufferHeading ? `# ${text}` : text, 240) : "";
        const context = bufferContext;
        const heading = bufferHeading;
        buffer = "";
        bufferHeading = false;
        bufferContext = undefined;
        if (line && owner && !context?.ref && !context?.muted && rendered.size < 4000 && !rendered.has(owner)) {
          rendered.set(owner, line);
        }
        owner = undefined;
        if (!line || !context || rawLines.length >= 4000 || rawLines[rawLines.length - 1]?.text === line) return;
        const tier = context.ref ? 5 : heading ? (context.chrome ? 2 : 0)
          : context.overlay || context.alert || (!context.chrome && notice.test(line)) ? 0
          : content(context) ? (contentLines++ < 30 ? 1 : 3) : 4;
        rawLines.push({ text: line, tier, index: rawLines.length });
      };
      // A reference entry carries links to citation services; a list with
      // three or more such entries is a reference list, entries without
      // those links included.
      const refMarked = new Set<Element>();
      const entries = new Map<Element, number>();
      for (const link of Array.from(document.querySelectorAll("a[href],button"))) {
        const name = (link.getAttribute("aria-label") || link.textContent || "").replace(/\s+/g, " ").trim();
        if (!citationService.test(name)) continue;
        let entry: Element | null = null;
        for (let node = link.parentElement; node && node.localName !== "body"; node = node.parentElement) {
          const length = (node.textContent ?? "").trim().length;
          if (length > 3000) break;
          if (length >= name.length + 30) { entry = node; break; }
        }
        if (!entry) continue;
        refMarked.add(entry);
        if (entry.parentElement) entries.set(entry.parentElement, (entries.get(entry.parentElement) ?? 0) + 1);
      }
      for (const [list, count] of entries) if (count >= 3) refMarked.add(list);
      const found: { element: Element; control: ControlV2; extra: unknown; tier: number; index: number }[] = [];
      // Prefer the article's declared file over label-only links and
      // viewer reloads, but keep those controls available for navigation.
      const viewerCandidates: ControlV2[] = [];
      let declaredPDF = false;
      const ways: { text: string[]; accept: boolean; route: boolean }[] = [];
      let password = false;
      let card = false;
      let challenge = false;
      const usernames: Element[] = [];
      const viewport: Box = { left: 0, top: 0, right: view.innerWidth || Infinity, bottom: view.innerHeight || Infinity };
      const scroller = document.scrollingElement ?? document.documentElement;
      const intersects = (a: Box, b: Box) => a.left < b.right && a.right > b.left && a.top < b.bottom && a.bottom > b.top;
      const walk = (element: Element, parent: Context) => {
        const tag = element.localName;
        const embedded = tag === "iframe" || tag === "object" || tag === "embed";
        if (skipTags.has(tag) && !embedded && !challengeElement(element)) return;
        if (element.hasAttribute("hidden") || (tag === "dialog" && !element.hasAttribute("open")) ||
          (tag === "input" && (element as HTMLInputElement).type === "hidden")) return;
        const style = view.getComputedStyle(element);
        if (style.display === "none" || emptyClip(style)) return;
        let boxed = false;
        let box: Box | undefined;
        let measured = true;
        for (const rect of Array.from(element.getClientRects())) {
          if (!(rect.width > 0 && rect.height > 0)) continue;
          boxed = true;
          if (![rect.left, rect.top, rect.right, rect.bottom].every(Number.isFinite)) { measured = false; continue; }
          box = box ? { left: Math.min(box.left, rect.left), top: Math.min(box.top, rect.top), right: Math.max(box.right, rect.right), bottom: Math.max(box.bottom, rect.bottom) }
            : { left: rect.left, top: rect.top, right: rect.right, bottom: rect.bottom };
        }
        if (!measured) box = undefined;
        const contents = style.display === "contents";
        const overflow = `${style.overflow} ${style.overflowX} ${style.overflowY}`;
        if (!boxed && !contents && /hidden|clip|auto|scroll/.test(overflow)) return;
        // Outside everything that can be seen: off-screen, or clipped away by
        // an ancestor that hides overflow. A fixed element sees the viewport.
        const fixed = style.position === "fixed";
        const seen = fixed ? viewport : parent.clip;
        if (box && !intersects(box, seen)) return;
        const shown = !/hidden|collapse/.test(style.visibility) && (boxed || contents);
        const muted = parent.muted || element.getAttribute("aria-hidden") === "true";
        const aria = ariaRole(element);
        const main = parent.main || tag === "main" || tag === "article" || aria === "main" || aria === "article";
        const chrome = parent.chrome || tag === "nav" || tag === "aside" ||
          aria === "banner" || aria === "navigation" || aria === "contentinfo" || aria === "complementary" ||
          ((tag === "header" || tag === "footer") && element.parentElement?.closest('article,aside,main,nav,section,[role="main"],[role="article"]') == null);
        const wrapper = tag === "html" || tag === "body" || tag === "main" || tag === "article" || aria === "main";
        const ref = parent.ref || refMarked.has(element) || /^doc-(?:bibliography|endnotes|biblioentry|biblioref|footnotes?)$/.test(aria) ||
          (!wrapper && secondaryRegion(element));
        const dialog = tag === "dialog" || aria === "dialog" || aria === "alertdialog" || element.getAttribute("aria-modal") === "true";
        let way = parent.way;
        let overlay = parent.overlay;
        if (shown && dialog && !muted) {
          overlay = true;
          let modal = false;
          try { modal = element.matches(":modal"); } catch { /* no :modal support */ }
          // In the way: a modal dialog, or one that covers the viewport
          // centre. Without coordinates (no layout) a shown dialog counts.
          const centreX = viewport.right / 2;
          const centreY = viewport.bottom / 2;
          if (!banner(element) && (modal || !measured || (box !== undefined && box.left <= centreX && box.right >= centreX && box.top <= centreY && box.bottom >= centreY))) {
            way = { text: [element.getAttribute("aria-label") ?? ""], accept: false, route: false };
            ways.push(way);
          }
        } else if (shown && (fixed || style.position === "sticky") && banner(element)) overlay = true;
        const context: Context = {
          inControl: parent.inControl, heading: parent.heading, cursor: parent.cursor, clip: parent.clip,
          ref, chrome, main, overlay, way, muted,
          alert: parent.alert || aria === "alert" || aria === "status" || /^(?:assertive|polite)$/.test(element.getAttribute("aria-live") ?? ""),
        };
        if (challengeElement(element)) {
          // A challenge stops the reader when it is in the way, or when it is
          // the page's own content rather than a widget guarding a form the
          // reader may fill in (contact, comment, newsletter).
          const form = element.closest("form");
          const guardsForm = form !== null && Array.from(form.querySelectorAll("input,textarea")).some(field =>
            textInput(field) && Array.from(field.getClientRects()).some(rect => rect.width > 0 && rect.height > 0));
          const invisible = element.closest(".grecaptcha-badge") !== null ||
            /size=invisible/i.test(element.getAttribute("src") ?? "") || /^invisible$/i.test(element.getAttribute("data-size") ?? "");
          if (shown && !muted && !invisible && (way || (!chrome && !guardsForm))) challenge = true;
          return;
        }
        if (embedded) {
          // Read the public source attribute, never a frame's document or a
          // viewer's private state. Opening an HTML viewer is not a download.
          if (!shown || muted || ref || otherArticle || document.contentType === "application/pdf" ||
            element.closest("[inert]") || element.hasAttribute("srcdoc")) return;
          const raw = element.getAttribute(tag === "object" ? "data" : "src")?.trim();
          if (!raw || raw.startsWith("#")) return;
          let url: URL;
          try { url = new URL(raw, document.baseURI); } catch { return; }
          const name = `${element.getAttribute("title") ?? ""} ${element.getAttribute("aria-label") ?? ""}`;
          if (url.protocol !== "https:" || url.username || url.password || wrongFile(url) || secondary.test(name)) return;
          // PDF.js resolves its file parameter against the viewer, not the
          // article. Only unwrap an unambiguous same-origin PDF. Keep other
          // viewers as navigations and apply the article checks to both URLs.
          const viewer = /\/viewer\.html$/i.test(url.pathname) && url.searchParams.has("file");
          if (viewer) {
            const files = url.searchParams.getAll("file");
            if (files.length !== 1 || !files[0]) return;
            let source: URL;
            try { source = new URL(files[0], url); } catch { return; }
            if (source.protocol !== "https:" || source.username || source.password || wrongFile(source)) return;
            if (source.origin === url.origin && /\.pdf$/i.test(source.pathname)) url = source;
          }
          const type = element.getAttribute("type")?.split(";", 1)[0]?.trim().toLowerCase();
          const file = (!viewer && (type === "application/pdf" || type === "application/x-pdf")) || /\.pdf$/i.test(url.pathname);
          if (!file && !/\b(?:pdf|epdf)\b/i.test(name) && !/\/(?:e?pdf|pdfviewer)(?:\/|$)/i.test(url.pathname)) return;
          let id = current.ids.get(element);
          if (!id) { id = `c${++current.next}`; current.ids.set(element, id); }
          media.set(element, { url, file });
          const control: ControlV2 = { id, role: "link", label: file ? "Download embedded PDF" : "Open PDF viewer",
            disabled: false, href: cut(`${url.hostname}${url.pathname}`, 300), ...(file ? { pdf: true } : {}) };
          found.push({ element, control, extra: url.href, tier: -2, index: found.length });
          if (file) declaredPDF = true;
          return;
        }
        if (sensitiveField(element)) {
          // A sign-in box in the page's header, navigation, sidebar or footer
          // does not ask for credentials; one in the content or a dialog does.
          if (shown && !muted && (way || !chrome)) { if (cardField(element)) card = true; else password = true; }
          return;
        }
        if (shown && !muted && usernameField(element)) usernames.push(element);
        if (tag === "br") { if (parent.heading) buffer += " "; else flush(); return; }
        const block = style.display !== "" && !/^(inline|contents|ruby)/.test(style.display);
        const isHeading = /^h[1-6]$/.test(tag) || aria === "heading";
        if ((block || isHeading) && !parent.heading) flush();
        if (isHeading && !parent.heading) bufferHeading = true;
        const role = shown ? classify(element, style, parent.cursor, parent.inControl) : undefined;
        let listed = false;
        if (role) {
          const label = labelOf(element, role);
          if (label || role === "textbox" || role === "combobox" || role === "select") {
            listed = true;
            let id = current.ids.get(element);
            if (!id) { id = `c${++current.next}`; current.ids.set(element, id); }
            const control: ControlV2 = { id, role, label, disabled: false };
            let formDisabled: boolean;
            try { formDisabled = element.matches(":disabled"); }
            catch { formDisabled = (element as HTMLButtonElement).disabled === true; }
            control.disabled = formDisabled || element.hasAttribute("disabled") || element.closest('[aria-disabled="true"],[inert]') !== null;
            let extra: unknown = null;
            const input = element as HTMLInputElement;
            if (tag === "input" && (input.type === "checkbox" || input.type === "radio")) control.checked = input.checked;
            else if (role === "option" && element.hasAttribute("aria-selected")) control.checked = element.getAttribute("aria-selected") === "true";
            else if (element.hasAttribute("aria-checked")) control.checked = element.getAttribute("aria-checked") === "true";
            if (element.hasAttribute("aria-expanded")) control.expanded = element.getAttribute("aria-expanded") === "true";
            else if (tag === "summary") control.expanded = element.parentElement?.hasAttribute("open") === true;
            if (role === "textbox" || role === "combobox") {
              const inner = textInput(element) ? element : element.querySelector("input,textarea");
              control.filled = inner && fieldTags.has(inner.localName)
                ? (inner as HTMLInputElement).value !== ""
                : (element.textContent ?? "").trim() !== "";
            }
            let address = "";
            const link = anchorOf(element);
            const destination = link && webURL(link);
            const anchor = role === "link" && link === element ? link : undefined;
            const declared = !!anchor && explicitDownload(anchor);
            if (anchor) {
              const url = destination;
              if (opensNewContext(anchor)) control.new_tab = true;
              if (url) {
                const file = (anchor.getAttribute("type") ?? "").toLowerCase().includes("pdf") || /(?:\.pdf|\/pdf)$/i.test(url.pathname);
                if (declared || file || /\bpdf\b/i.test(label)) {
                  control.pdf = true;
                  // A viewer can link to itself at a /pdf path. Keep the
                  // control, but prefer a distinct declared download over a reload.
                  if (!declared && (!file || (url.origin === where.origin && url.pathname === where.pathname && url.search === where.search))) {
                    viewerCandidates.push(control);
                  }
                }
                control.href = cut(`${url.hostname.toLowerCase()}${url.pathname}`, 300);
                address = `${url.hostname} ${url.pathname.replace(/[/._-]+/g, " ")}`;
              }
              extra = [anchor.href, declared];
            }
            if (tag === "select") {
              const select = element as HTMLSelectElement;
              control.options = Array.from(select.options).slice(0, 20).map(option => clean(option.label || option.text || "", 80));
              extra = select.selectedIndex;
            }
            if (way) {
              way.text.push(label);
              if (acceptLabel.test(label)) way.accept = true;
              if (routeLabel.test(label)) way.route = true;
            }
            const field = role === "textbox" || role === "combobox" || role === "select" || role === "checkbox" || role === "radio";
            const acquisition = !field && (control.pdf || formatMenu.test(label) || link?.hasAttribute("download") ||
              pdfPath.test(destination?.pathname ?? ""));
            const secondaryFile = acquisition && (secondary.test(label) || secondary.test(link?.getAttribute("download") ?? "") ||
              (destination && wrongFile(destination)));
            // The work's own PDF address is the main file wherever the page
            // puts it, also in a block named after sharing or metrics.
            const work = acquisition && destination ? workOf(destination) : undefined;
            const part = partLabel.test(label) || (work !== undefined && partPath.test(work.kind));
            const mainFile = work?.own === true && !secondaryFile && !part && pdfPath.test(destination!.pathname);
            const unrelated = secondaryFile || (acquisition && !mainFile && (ref ||
              (otherArticle && (!destination || !doi || !destination.pathname.toLowerCase().includes(doi)))));
            if (!unrelated) {
              // Below zero: what can lead to the file, the main PDF first, so
              // the cap never drops it for the controls before it.
              const tier = mainFile && !control.disabled ? -3 : ref && !overlay ? 5
                : acquisition ? (!control.disabled && !part && (control.pdf || /\be?pdf\b/i.test(label)) ? -2 : -1)
                : overlay || field || useful.test(`${label} ${address}`) ? 0
                : content(context) ? 1 : 2;
              if (!control.disabled && declared) declaredPDF = true;
              if (link && !anchor) extra = link.href;
              found.push({ element, control, extra, tier, index: found.length });
            }
          }
        }
        // Never read the content of a field or an editable region: it is a value.
        if (fieldTags.has(tag) || tag === "svg" || (role && editable(element))) {
          if (block && !parent.heading) flush();
          return;
        }
        let clip = seen;
        if (box && /hidden|clip/.test(style.overflowX)) clip = { ...clip, left: Math.max(clip.left, box.left), right: Math.min(clip.right, box.right) };
        if (box && /hidden|clip/.test(style.overflowY)) clip = { ...clip, top: Math.max(clip.top, box.top), bottom: Math.min(clip.bottom, box.bottom) };
        const child: Context = { ...context, inControl: parent.inControl || listed, heading: parent.heading || isHeading, cursor: style.cursor, clip };
        for (const node of composedChildren(element)) {
          if (node.nodeType === 3) {
            if (!shown) continue;
            const value = node.textContent ?? "";
            if (way && value.trim()) way.text.push(value);
            if ((!child.inControl || child.heading) && buffer.length < 4000) {
              if (value.trim()) {
                if (!bufferContext) { bufferContext = context; owner = element; }
                else if (owner !== element) owner = undefined;
              }
              buffer += value;
            }
          } else if (node.nodeType === 1) walk(node as Element, child);
        }
        if ((block || isHeading) && !parent.heading) flush();
      };
      if (document.documentElement) walk(document.documentElement, {
        inControl: false, heading: false, cursor: "", ref: false, chrome: false, main: false, overlay: false, alert: false, muted: false, way: undefined,
        clip: { left: -view.scrollX, top: -view.scrollY, right: Math.max(scroller?.scrollWidth ?? 0, view.innerWidth) - view.scrollX || Infinity, bottom: Infinity },
      });
      flush();
      // A collapsed format menu can depend on hover, which an injected
      // click need not produce. Offer its unambiguous, same-origin declared
      // PDF alongside the visible opener. Never scan arbitrary hidden links.
      for (const { element, control, tier } of found.slice()) {
        if (tier >= 0 || control.disabled || media.has(element) || !formatMenu.test(control.label) ||
          !/^(?:button|menuitem|tab|link)$/.test(control.role) || element.closest('[aria-hidden="true"]')) continue;
        const root = element.getRootNode() as Document | ShadowRoot;
        const target = element.getAttribute("aria-controls") || element.getAttribute("aria-owns") ||
          element.getAttribute("popovertarget") || (element.getAttribute("data-target") || element.getAttribute("href") || "").match(/^#(.+)$/)?.[1];
        const next = element.nextElementSibling;
        const menu = target ? root.getElementById(target) : element.localName === "summary" ? element.parentElement :
          next && (next.matches('[role="menu"],[role="listbox"],ul,[popover]') || /menu|dropdown|popover|flyout/i.test(next.className) ||
            /\bpdf\s*[/|&]\s*epub\b/i.test(control.label)) ? next : null;
        if (!menu || otherArticle || menu.matches("main,article,body,form,dialog") ||
          menu.querySelector("form,input,dialog,[role=dialog]") || secondaryRegion(menu)) continue;
        let choice: HTMLAnchorElement | undefined;
        const links = menu.matches("a[href]") ? [menu as HTMLAnchorElement] : menu.querySelectorAll<HTMLAnchorElement>("a[href]");
        candidates: for (const anchor of links) {
          if (!explicitDownload(anchor) || anchor.origin !== where.origin || wrongFile(new URL(anchor.href)) ||
            anchor.closest('[inert],[aria-disabled="true"],[disabled],dialog,[role=dialog]') ||
            secondary.test(`${anchor.getAttribute("download") ?? ""} ${anchor.getAttribute("title") ?? ""} ${anchor.textContent ?? ""}`)) continue;
          for (let node: Element | null = anchor; node && !/^(?:main|article|body)$/.test(node.localName); node = node.parentElement) {
            if (secondaryRegion(node)) continue candidates;
          }
          if (choice && anchor.href !== choice.href) { choice = undefined; break; }
          choice = anchor;
        }
        if (!choice || found.some(entry => entry.element === choice)) continue;
        let id = current.ids.get(choice);
        if (!id) { id = `c${++current.next}`; current.ids.set(choice, id); }
        const file: ControlV2 = { id, role: "link", label: "Download PDF", disabled: false, pdf: true,
          href: cut(`${choice.hostname}${choice.pathname}`, 300) };
        found.push({ element: choice, control: file, extra: [choice.href, control.id], tier: -3, index: found.length });
        declaredPDF = true;
      }
      if (declaredPDF) for (const control of viewerCandidates) delete control.pdf;
      let dialogGate: AgentPageGate | undefined;
      for (const way of ways) {
        const text = way.text.join(" ");
        if (challengeWords.test(text)) { dialogGate = "challenge_required"; break; }
        if (way.accept && consentWords.test(text)) { dialogGate = "consent_required"; break; }
        if (!way.route && deliveryWords.test(text)) { dialogGate = "human_action_required"; break; }
      }
      const gate: AgentPageGate | undefined = password ? "credentials_required" : card ? "payment_required"
        : challenge ? "challenge_required" : dialogGate;
      const page: AgentPageLocation = {
        host: ascii(where.hostname.toLowerCase(), 253),
        path: cut(where.pathname, 300),
        title: clean(document.title ?? "", 300),
        content_type: ascii(document.contentType ?? "", 100),
      };
      const rank = (a: { tier: number; index: number }, b: { tier: number; index: number }) => a.tier - b.tier || a.index - b.index;
      const keptControls = found.slice().sort(rank).slice(0, 120).sort((a, b) => a.index - b.index);
      const keptLines = rawLines.slice().sort(rank).slice(0, 120).sort((a, b) => a.index - b.index);
      const controls = keptControls.map(entry => entry.control);
      const encoder = new TextEncoder();
      const size = (value: unknown) => encoder.encode(JSON.stringify(value)).length;
      let total = size({ page, text: keptLines.map(line => line.text), controls });
      // Budget: whole options from the end of the longest lists, then whole
      // controls, then whole text lines, the least useful first.
      while (total > maxBytes) {
        let longest = -1;
        let length = 0;
        controls.forEach((control, position) => {
          const count = control.options?.length ?? 0;
          if (count > 0 && count >= length) { longest = position; length = count; }
        });
        if (longest < 0) break;
        const options = controls[longest]!.options!;
        const removed = options.pop()!;
        total -= size(removed) + (options.length > 0 ? 1 : 0);
      }
      for (const entry of keptControls.slice().sort((a, b) => rank(b, a))) {
        if (total <= maxBytes) break;
        keptControls.splice(keptControls.indexOf(entry), 1);
        total -= size(entry.control) + (keptControls.length > 0 ? 1 : 0);
      }
      for (const entry of keptLines.slice().sort((a, b) => rank(b, a))) {
        if (total <= maxBytes) break;
        keptLines.splice(keptLines.indexOf(entry), 1);
        total -= size(entry.text) + (keptLines.length > 0 ? 1 : 0);
      }
      const text = keptLines.map(line => line.text);
      controls.length = 0;
      const targets = new Map<string, Element>();
      const extras: unknown[] = [];
      for (const entry of keptControls) {
        controls.push(entry.control);
        targets.set(entry.control.id, entry.element);
        extras.push(entry.extra);
      }
      // The daemon can trim controls before presenting them to the model.
      // Name ids in hints, but compare positions across rerenders locally.
      const visible = keptControls.filter(({ control }) => control.role !== "select" || control.options?.length);
      const counts = new Map<string, number>();
      for (const { control } of visible) counts.set(control.label, (counts.get(control.label) ?? 0) + 1);
      const hints: string[] = [];
      const hintKeys: string[] = [];
      for (const [index, { element, control }] of visible.entries()) {
        if (hints.length >= 16) break;
        const root = element.getRootNode() as Document | ShadowRoot;
        const description = element.getAttribute("aria-describedby")?.trim().split(/\s+/, 4);
        const parts: string[] = [];
        for (const id of description ?? []) {
          const node = root.getElementById(id);
          const line = node && rendered.get(node);
          if (line && !parts.includes(line)) parts.push(line);
        }
        if (!parts.length && counts.get(control.label)! > 1) {
          const sibling = element.previousElementSibling;
          const line = sibling && rendered.get(sibling);
          if (line) parts.push(`near ${line}`);
        }
        const target = element.getAttribute("aria-controls") || element.getAttribute("popovertarget");
        const panel = target && root.getElementById(target);
        const related: number[] = [];
        if (panel) {
          for (const [i, entry] of visible.entries()) {
            if (i !== index && panel.contains(entry.element)) related.push(i);
            if (related.length === 8) break;
          }
        }
        if (!parts.length && !related.length) continue;
        const relation = related.length ? `controls ${related.map(i => visible[i]!.control.id).join(", ")}${parts.length ? "; " : ""}` : "";
        // An id gaining a digit on a rerender can shorten the displayed
        // description. Keep the local comparison independent of that width.
        const descriptionText = cut(parts.join("; "), 240);
        const hint = cut(`Control ${control.id}: ${relation}${descriptionText}`, 240);
        const cost = size(hint) + (text.length || hints.length ? 1 : 0);
        // Prefer relationships to late body prose, never to controls or notices.
        if (text.length + hints.length >= 120) {
          let last = keptLines.length - 1;
          while (last >= 0 && keptLines[last]!.tier < 3) last--;
          if (last < 0 || total + cost > maxBytes + size(text[last]) + 1) continue;
          total -= size(text[last]) + 1;
          keptLines.splice(last, 1);
          text.splice(last, 1);
        }
        if (total + cost > maxBytes) continue;
        hints.push(hint);
        hintKeys.push(`${index}:${related.join(",")}:${descriptionText}`);
        total += cost;
      }
      text.unshift(...hints);
      const source = JSON.stringify([current.document, where.href, document.baseURI, doi, gate ?? "", password, page, text, controls, extras]);
      const forms = Array.from(document.forms);
      const usernameForms = usernames.map(field => field.closest("form")).filter(signInForm);
      const only = forms.length === 1 ? forms[0]! : undefined;
      const usernameOnlyForm = only !== undefined && usernameForms.includes(only) &&
        Array.from(only.elements).filter(field => field.localName !== "button" && field.localName !== "fieldset" &&
          !/^(?:hidden|submit|button|image|reset)$/i.test(field.getAttribute("type") ?? "")).length === 1 &&
        Array.from(only.elements).some(field => (field.localName === "button" && !/^(?:button|reset)$/i.test(field.getAttribute("type") ?? "")) ||
          /^(?:submit|image)$/i.test(field.getAttribute("type") ?? ""));
      return {
        page, text, hintKeys, controls, hasPassword: password, hasUsername: usernameForms.length > 0, usernameOnlyForm, source, targets, media,
        all: new Map(found.map(entry => [entry.element, entry.control])),
        ...(gate ? { gate } : {}),
      };
    };
    // The same identity rule as `routeResolverService`: one DOI, the requested one.
    const showsRecord = (record: string, doi: string) => {
      const ids = Array.from(document.querySelectorAll("[data-qa='brief_result_identifier'] nde-highlight > span"))
        .map(node => (node.textContent ?? "").trim().toLowerCase()).filter(text => text.startsWith("doi:"));
      return `${where.origin}${where.pathname}` === record && ids.length === 1 && ids[0]!.slice(4).trim() === doi;
    };
    const resolve = (id: unknown, revision: unknown) => {
      if (typeof id !== "string" || !idShape.test(id) || typeof revision !== "string" || !revisionShape.test(revision)) return "invalid" as const;
      const observed = current.observed;
      if (!observed || observed.revision !== revision) return undefined;
      if (observed.record !== undefined && !showsRecord(observed.record, observed.doi)) return undefined;
      const fresh = snapshot(observed.maxBytes, observed.doi);
      if (fresh.source !== observed.source) return undefined;
      const element = fresh.targets.get(id);
      const control = fresh.controls.find(entry => entry.id === id);
      if (!element || !control || !element.isConnected) return undefined;
      return { fresh, element, control };
    };
    const event = (type: string, init: Record<string, unknown>, kind: "Event" | "MouseEvent" | "PointerEvent" | "KeyboardEvent" | "InputEvent") => {
      const Constructor = (typeof view[kind] === "function" ? view[kind] : kind === "PointerEvent" ? view.MouseEvent : view.Event) as typeof Event;
      return new Constructor(type, { bubbles: true, cancelable: true, composed: true, ...init } as EventInit);
    };
    const focus = (element: Element) => {
      const method = proto(element, "focus")?.value;
      if (typeof method === "function") (method as (this: Element, options?: FocusOptions) => void).call(element, { preventScroll: true });
    };

    switch (req.op) {
      case "observe": {
        const maxBytes = req.maxBytes === undefined ? 200000 : req.maxBytes;
        if (typeof maxBytes !== "number" || !Number.isSafeInteger(maxBytes) || maxBytes <= 0) return invalid;
        const doi = typeof req.doi === "string" ? req.doi : "";
        // Checked in the same turn as the snapshot, so no script of the page
        // can replace the record between the two.
        const record = typeof req.record === "string" ? req.record : undefined;
        if (record !== undefined && !showsRecord(record, doi)) return stale;
        const snap = snapshot(maxBytes, doi);
        return (async (): Promise<AgentPageResult> => {
          const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(snap.source));
          const revision = Array.from(new Uint8Array(digest)).map(byte => byte.toString(16).padStart(2, "0")).join("");
          current.observed = { revision, source: snap.source, maxBytes, doi, record, targets: snap.targets };
          return {
            ok: true, page: snap.page, text: snap.text, controls: snap.controls, revision,
            ...(snap.hintKeys.length ? { hintKeys: snap.hintKeys } : {}),
            ...(snap.gate ? { gate: snap.gate } : {}), has_password: snap.hasPassword,
            has_username: snap.hasUsername, username_only_form: snap.usernameOnlyForm,
          };
        })().catch(failure);
      }
      case "click": {
        const hit = resolve(req.id, req.revision);
        if (hit === "invalid") return invalid;
        if (!hit) return stale;
        if (hit.fresh.gate) return { ok: false, reason: "gate" };
        if (hit.control.disabled) return { ok: false, reason: "disabled" };
        const { element } = hit;
        const media = hit.fresh.media.get(element);
        if (media) return { ok: true, effect: media.file ? "download" : "new_tab", url: media.url.href };
        const anchor = anchorOf(element);
        // An explicit PDF download anchor is not clicked: the worker
        // downloads its live address.
        if (anchor && explicitDownload(anchor)) return { ok: true, effect: "download", url: anchor.href };
        // A popup from an untrusted click is blocked: the worker opens it.
        if (anchor && opensNewContext(anchor) && webURL(anchor)) return { ok: true, effect: "new_tab", url: anchor.href };
        if (typeof element.scrollIntoView === "function") element.scrollIntoView({ block: "center", inline: "center", behavior: "instant" });
        const rect = element.getBoundingClientRect();
        let x = rect.left + rect.width / 2;
        let y = rect.top + rect.height / 2;
        const hitAt = (x: number, y: number) => {
          let top = typeof document.elementFromPoint === "function" ? document.elementFromPoint(x, y) : null;
          for (let depth = 0; top && depth < 32; depth++) {
            const root = shadowOf(top);
            const inner = root && typeof root.elementFromPoint === "function" ? root.elementFromPoint(x, y) : null;
            if (!inner || inner === top) break;
            top = inner;
          }
          return top;
        };
        let top = hitAt(x, y);
        // A floating toolbar can cover the centre but leave a corner
        // exposed. Only use a point that actually hits this control.
        if (top && top !== element && !composedContains(element, top) && !composedContains(top, element) && rect.width > 0 && rect.height > 0) {
          corners: for (const dx of [0.2, 0.8]) {
            for (const dy of [0.2, 0.8]) {
              const left = rect.left + rect.width * dx;
              const upper = rect.top + rect.height * dy;
              const candidate = hitAt(left, upper);
              if (!candidate || (candidate !== element && !composedContains(element, candidate))) continue;
              x = left;
              y = upper;
              top = candidate;
              break corners;
            }
          }
        }
        if (top && top !== element && !composedContains(element, top) && !composedContains(top, element)) {
          let label: Element | null = null;
          for (let node: Element | null = top; node && !label; node = composedParent(node)) if (node.localName === "label") label = node;
          const labelled = label !== null && ((label as HTMLLabelElement).control === element ||
            Array.from((element as HTMLInputElement).labels ?? []).includes(label as HTMLLabelElement));
          if (!labelled) {
            let by = "";
            for (let node: Element | null = top; node && !by; node = composedParent(node)) {
              const control = hit.fresh.all.get(node);
              if (control) by = `${control.role} "${control.label}"`;
            }
            if (!by) {
              let branch = top;
              for (let parent = composedParent(branch); parent && !composedContains(parent, element); parent = composedParent(branch)) branch = parent;
              const role = ariaRole(branch);
              const name = clean(branch.getAttribute("aria-label") ?? "", 60);
              const inside = Array.from(hit.fresh.all).filter(([node]) => composedContains(branch, node)).slice(0, 3)
                .map(([, control]) => `${control.role} "${control.label}"`);
              by = [branch.localName, role ? `role=${role}` : "", name ? `"${name}"` : "", inside.length ? `with ${inside.join(", ")}` : ""]
                .filter(Boolean).join(" ");
            }
            return { ok: false, reason: "covered", by: cut(by, 200) };
          }
        }
        const pointer = { clientX: x, clientY: y, button: 0, pointerId: 1, pointerType: "mouse", isPrimary: true };
        element.dispatchEvent(event("pointerdown", { ...pointer, buttons: 1 }, "PointerEvent"));
        element.dispatchEvent(event("mousedown", { clientX: x, clientY: y, button: 0, buttons: 1 }, "MouseEvent"));
        focus(element);
        element.dispatchEvent(event("pointerup", { ...pointer, buttons: 0 }, "PointerEvent"));
        element.dispatchEvent(event("mouseup", { clientX: x, clientY: y, button: 0, buttons: 0 }, "MouseEvent"));
        const click = proto(element, "click")?.value;
        if (typeof click === "function") (click as (this: Element) => void).call(element);
        else element.dispatchEvent(event("click", { clientX: x, clientY: y, button: 0, detail: 1 }, "MouseEvent"));
        return { ok: true, effect: "clicked" };
      }
      case "type": {
        if (typeof req.text !== "string" || (req.submit !== undefined && typeof req.submit !== "boolean")) return invalid;
        if (typeof req.id === "string" && idShape.test(req.id)) {
          // The password refusal comes first: no revision makes it typeable.
          const observed = current.observed?.targets.get(req.id);
          if (observed && (sensitiveField(observed) || Array.from(observed.querySelectorAll("input,textarea")).some(sensitiveField))) return { ok: false, reason: "password" };
        }
        const hit = resolve(req.id, req.revision);
        if (hit === "invalid") return invalid;
        if (!hit) return stale;
        if (hit.control.disabled) return { ok: false, reason: "disabled" };
        const { element } = hit;
        const field = textInput(element) || editable(element) ? element
          : hit.control.role === "textbox" || hit.control.role === "combobox"
            ? Array.from(element.querySelectorAll("input,textarea,[contenteditable]")).find(node => textInput(node) || (!fieldTags.has(node.localName) && editable(node)))
            : undefined;
        if (!field) return { ok: false, reason: "not_text" };
        if ((field as HTMLInputElement).readOnly === true) return { ok: false, reason: "disabled" };
        const setter = fieldTags.has(field.localName) ? proto(field, "value")?.set : undefined;
        const write = (value: string) => { if (setter) setter.call(field, value); else field.textContent = value; };
        focus(field);
        write("");
        field.dispatchEvent(event("input", { inputType: "deleteContentBackward", cancelable: false }, "InputEvent"));
        let value = "";
        for (const character of Array.from(req.text)) {
          const code = character.codePointAt(0) ?? 0;
          field.dispatchEvent(event("keydown", { key: character }, "KeyboardEvent"));
          field.dispatchEvent(event("keypress", { key: character, charCode: code }, "KeyboardEvent"));
          value += character;
          write(value);
          field.dispatchEvent(event("input", { data: character, inputType: "insertText", cancelable: false }, "InputEvent"));
          field.dispatchEvent(event("keyup", { key: character }, "KeyboardEvent"));
        }
        field.dispatchEvent(event("change", { cancelable: false }, "Event"));
        if (req.submit === true) {
          const enter = { key: "Enter", code: "Enter", keyCode: 13, which: 13 };
          const down = field.dispatchEvent(event("keydown", enter, "KeyboardEvent"));
          const press = field.dispatchEvent(event("keypress", { ...enter, charCode: 13 }, "KeyboardEvent"));
          field.dispatchEvent(event("keyup", enter, "KeyboardEvent"));
          const form = (field as HTMLInputElement).form;
          if (down && press && form && typeof form.requestSubmit === "function") form.requestSubmit();
        }
        return { ok: true };
      }
      case "select": {
        if (!index(req.option)) return invalid;
        const hit = resolve(req.id, req.revision);
        if (hit === "invalid") return invalid;
        if (!hit) return stale;
        if (hit.control.disabled) return { ok: false, reason: "disabled" };
        if (hit.element.localName !== "select") return { ok: false, reason: "not_select" };
        const select = hit.element as HTMLSelectElement;
        const option = select.options[req.option];
        if (req.option >= (hit.control.options?.length ?? 0) || !option) return { ok: false, reason: "option_range" };
        if (option.disabled) return { ok: false, reason: "disabled" };
        focus(select);
        const setter = proto(select, "selectedIndex")?.set;
        if (setter) setter.call(select, req.option); else select.selectedIndex = req.option;
        select.dispatchEvent(event("input", { cancelable: false }, "Event"));
        select.dispatchEvent(event("change", { cancelable: false }, "Event"));
        return { ok: true, chosen: clean(option.label || option.text || "", 80) };
      }
      case "scroll": {
        if (req.direction !== "down" && req.direction !== "up") return invalid;
        const sign = req.direction === "down" ? 1 : -1;
        const before = view.scrollY;
        view.scrollBy(0, sign * (view.innerHeight || 600));
        if (view.scrollY === before) {
          // The document did not move: scroll the largest scrollable region.
          let best: Element | undefined;
          let area = 0;
          for (const element of Array.from(document.querySelectorAll("*"))) {
            if (element.scrollHeight <= element.clientHeight + 1 || element.clientHeight <= 0) continue;
            if (!/auto|scroll/.test(view.getComputedStyle(element).overflowY)) continue;
            const size = element.clientHeight * element.clientWidth;
            if (size > area) { area = size; best = element; }
          }
          if (best && typeof best.scrollBy === "function") best.scrollBy(0, sign * best.clientHeight);
        }
        return { ok: true };
      }
      case "link": {
        const hit = resolve(req.id, req.revision);
        if (hit === "invalid") return invalid;
        if (!hit) return stale;
        if (hit.fresh.gate) return { ok: false, reason: "gate" };
        if (hit.control.disabled) return { ok: false, reason: "disabled" };
        const media = hit.fresh.media.get(hit.element);
        if (media) return media.file ? { ok: true, effect: "download", url: media.url.href } : { ok: true, url: media.url.href, new_tab: false };
        const anchor = anchorOf(hit.element);
        if (!anchor || !webURL(anchor)) return { ok: false, reason: "not_link" };
        if (explicitDownload(anchor)) return { ok: true, effect: "download", url: anchor.href };
        return { ok: true, url: anchor.href, new_tab: opensNewContext(anchor) };
      }
      case "pdf_begin": {
        const { save, expiresAt } = req;
        if (typeof save !== "string" || !idShape.test(save) || !index(expiresAt)) return invalid;
        let url = where.href;
        if (req.id !== undefined || req.revision !== undefined) {
          const hit = resolve(req.id, req.revision);
          if (hit === "invalid") return invalid;
          if (!hit) return stale;
          if (hit.fresh.gate) return { ok: false, reason: "gate" };
          if (hit.control.disabled) return { ok: false, reason: "disabled" };
          const media = hit.fresh.media.get(hit.element);
          if (media) return media.file ? { ok: true, effect: "download", url: media.url.href } : { ok: false, reason: "no_pdf" };
          const anchor = anchorOf(hit.element);
          if (!anchor || !webURL(anchor)) return { ok: false, reason: "not_link" };
          // Ovid returns HTML to a fresh browser download but serves the
          // same-origin PDF from the article page (dev/live-cohort.md).
          // Keep cross-origin files on the browser download path.
          if (explicitDownload(anchor) && (anchor.origin !== where.origin || !/(?:^|\.)ovid\.com$/i.test(where.hostname))) {
            return { ok: true, effect: "download", url: anchor.href };
          }
          url = anchor.href;
        }
        // The worker can give up on executeScript before this call even
        // starts. A late start must not displace the next save.
        const remaining = expiresAt - Date.now();
        if (remaining <= 0) return stale;
        current.pdf?.controller.abort();
        const controller = new AbortController();
        const { signal } = controller;
        const chunks: Uint8Array[] = [];
        const pending = { save, expiresAt, controller, chunks };
        current.pdf = pending;
        let reader: ReadableStreamDefaultReader<Uint8Array> | undefined;
        const failed: AgentPageResult = { ok: false, reason: "fetch_failed" };
        // Abort the network request and release the injection even if the
        // reader never settles. A dead worker leaves no permanent buffer.
        const { promise: aborted, resolve: abortRead } = Promise.withResolvers<AgentPageResult>();
        const timer = view.setTimeout(() => controller.abort(), remaining);
        signal.addEventListener("abort", () => {
          view.clearTimeout(timer);
          if (current.pdf === pending) delete current.pdf;
          void reader?.cancel().catch(() => undefined);
          abortRead(failed);
        }, { once: true });
        const limit = 100 * MiB;
        type Fetched = { kind: "error" } | { kind: "too_large" } |
          { kind: "response"; status: number; ok: boolean; contentType: string; body: Uint8Array; pdf: boolean };
        const once = async (cache: RequestCache): Promise<Fetched> => {
          let response: Response;
          try { response = await fetch(url, { credentials: "include", cache, signal }); }
          catch { return { kind: "error" }; }
          try {
            if (signal.aborted || Date.now() >= expiresAt) {
              void response.body?.cancel().catch(() => undefined);
              return { kind: "error" };
            }
            const contentType = ascii(response.headers.get("content-type") ?? "", 100);
            const declared = Number(response.headers.get("content-length") ?? "");
            if (Number.isFinite(declared) && declared > limit) {
              void response.body?.cancel().catch(() => undefined);
              return { kind: "too_large" };
            }
            const parts: Uint8Array[] = [];
            let total = 0;
            reader = response.body?.getReader();
            if (reader) for (;;) {
              const next = await reader.read();
              if (signal.aborted || Date.now() >= expiresAt) return { kind: "error" };
              if (next.done) break;
              total += next.value.byteLength;
              if (total > limit) return { kind: "too_large" };
              parts.push(next.value);
            }
            const body = new Uint8Array(total);
            let offset = 0;
            for (const part of parts) { body.set(part, offset); offset += part.byteLength; }
            const pdf = body.length >= 5 && body[0] === 0x25 && body[1] === 0x50 && body[2] === 0x44 && body[3] === 0x46 && body[4] === 0x2d;
            return { kind: "response", status: response.status, ok: response.ok, contentType, body, pdf };
          } catch { return { kind: "error" }; }
        };
        const read = async (): Promise<AgentPageResult> => {
          const first = await once("force-cache");
          if (signal.aborted || Date.now() >= expiresAt) return failed;
          if (first.kind === "too_large") return { ok: false, reason: "too_large" };
          let result: Fetched = first;
          if (first.kind === "error" || !first.ok || !first.pdf) {
            const second = await once("default");
            if (second.kind === "too_large") return { ok: false, reason: "too_large" };
            if (second.kind === "response" && (second.pdf || !(first.kind === "response" && first.pdf))) result = second;
          }
          if (signal.aborted || Date.now() >= expiresAt || result.kind !== "response") return failed;
          reader = undefined;
          if (result.pdf) {
            for (let offset = 0; offset < result.body.length; offset += MiB) chunks.push(result.body.subarray(offset, offset + MiB));
          }
          return { ok: true, is_pdf: result.pdf, status: result.status, content_type: result.contentType, bytes: result.body.length, chunks: chunks.length };
        };
        return Promise.race([read(), aborted]).catch(failure).finally(() => {
          if (!chunks.length) controller.abort();
        });
      }
      case "pdf_chunk": {
        if (!index(req.index)) return invalid;
        const pdf = current.pdf;
        if (!pdf || pdf.save !== req.save || !pdf.chunks.length || Date.now() >= pdf.expiresAt) return { ok: false, reason: "no_pdf" };
        const chunk = pdf.chunks[req.index];
        if (!chunk) return invalid;
        let binary = "";
        for (let offset = 0; offset < chunk.length; offset += 0x8000) binary += String.fromCharCode(...chunk.subarray(offset, offset + 0x8000));
        return { ok: true, base64: btoa(binary) };
      }
      case "pdf_end":
        if (current.pdf && current.pdf.save === req.save) current.pdf.controller.abort();
        return { ok: true };
      default:
        return invalid;
    }
  } catch (error) {
    return failure(error);
  }
}
