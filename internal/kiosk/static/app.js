"use strict";

/* hauth kiosk: compact status list + focused sheet.
   The sheet shows one tool's account and actions; signing in turns it
   into a guided stepper fed by SSE events (url, code, prompt, state). */

const $ = (sel, el) => (el || document).querySelector(sel);

const listEl = $("#list");
const sheetEl = $("#sheet");
const sheetName = $("#sheet-name");
const sheetBody = $("#sheet-body");
const connEl = $("#conn");
const accountsEl = $("#accounts");

// What people call each tool, and what it is for.
const NAMES = { claude: "Claude", codex: "Codex", opencode: "opencode", gh: "GitHub", glab: "GitLab", agy: "Antigravity" };
const ABOUT = {
  claude: "Anthropic's coding agent",
  codex: "OpenAI's coding agent",
  opencode: "Coding agent for any model",
  gh: "Get and push code",
  glab: "Get and push code",
  agy: "Google's coding agent",
};
const nameOf = (name) => NAMES[name] || name;

// Sites hold repositories. The vendor's own needs no address; the others, run
// by companies and people, go by theirs.
const SITES = { gh: "github.com", glab: "gitlab.com" };
const siteHost = (cli, address) => (address || SITES[cli]).replace(/^https:\/\//, "").split("/")[0].toLowerCase();
const siteName = (host) => ({ "github.com": "GitHub", "gitlab.com": "GitLab" })[host] || host;

const state = {
  statuses: [],
  selected: null,
  // the remote whose sheet is open: an id, or "new"
  remote: null,
  remotes: { remotes: [], projects: [] },
  returnFocus: null,
  // per-harness login session as seen through events
  sessions: {},
  // harnesses with an auto-check in flight
  checking: {},
  // agents that were just told to try again
  doing: {}, // by agent, what it is going through
  // what a sign-in on the server took the place of
  goBack: null,
  term: null,
};

/* ---------- api ---------- */

// The access key changed: the page to open asks for the new one. Once in a
// while only, as a proxy may refuse these requests and still show the page.
function letIn(res) {
  if (res.status === 401 && Date.now() - Number(sessionStorage.getItem("hauth.reloaded")) > 10000) {
    sessionStorage.setItem("hauth.reloaded", String(Date.now()));
    location.reload();
  }
  return res;
}

let waiting = new AbortController(); // for what the page waits for

async function api(path, body) {
  let res;
  try {
    res = await fetch(path, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: body ? JSON.stringify(body) : null,
      signal: waiting.signal,
    });
  } catch {
    throw new Error("No answer from hauth. Check your connection."); // each browser has words of its own
  }
  letIn(res);
  if (!res.ok) {
    let said = {};
    try { said = await res.json(); } catch { /* not json */ }
    throw Object.assign(new Error(said.error || res.statusText), { canForce: !!said.can_force, id: said.id });
  }
  try { return await res.json(); } catch { return {}; }
}

let refreshTimer = null;
function refreshSoon() {
  clearTimeout(refreshTimer);
  refreshTimer = setTimeout(refreshStatus, 250);
}

async function refreshStatus() {
  try {
    const res = letIn(await fetch("/api/status", { signal: waiting.signal }));
    if (!res.ok) return;
    liveStatuses(await res.json());
  } catch { /* stream reconnect will retry */ }
}

// The last statuses persist locally so a reload paints the previous state
// instantly (marked refreshing) instead of a blank list until the stream
// snapshot lands.
const STATUS_CACHE_KEY = "hauth.statuses";

function loadCachedStatuses() {
  try {
    const cached = JSON.parse(localStorage.getItem(STATUS_CACHE_KEY) || "null");
    if (!Array.isArray(cached) || !cached.length) return;
    // Display only: session state is seeded from live data, never cache.
    state.statuses = cached.map((h) => ({ ...h, session_id: "", session_state: "" }));
    render();
  } catch { /* corrupt or blocked storage */ }
}

function liveStatuses(list) {
  state.statuses = list || [];
  try { localStorage.setItem(STATUS_CACHE_KEY, JSON.stringify(state.statuses)); } catch { /* full or blocked */ }
  seedSessions();
  render();
  checkStale();
}

// Bring every expensive-to-check harness's validity up to date instead of
// waiting for its sheet to be opened. Runs on every refresh: the per-
// harness backoff and the server-side result cache keep repeats cheap.
function checkStale() {
  for (const h of state.statuses) autoCheck(h);
}

function view(name) {
  return state.statuses.find((h) => h.name === name);
}

/* ---------- wording ---------- */

function sourceWording(h) {
  switch (h.source) {
    case "env": return `Signed in through the environment (${h.detail})`;
    case "file-external": return h.shared ? "Signed in here, not shared with your other machines" : "Signed in";
    case "store": return h.shared ? "Signed in, shared with your other machines" : "Signed in";
    default: return h.installed === false ? "Not installed" : "Not signed in";
  }
}

// shortState is a word or two, and how much it matters.
function shortState(h) {
  const s = state.sessions[h.name];
  if (s && s.state === "running" && s.tool !== "create") return [s.install || s.tool === "update" ? "Installing…" : s.tool ? "Connecting…" : "Signing in…", "busy"];
  if (h.source === "none") return h.installed === false ? ["Not installed", "off"] : ["Not signed in", "off"];
  if (h.validity === "invalid") return ["Sign in again", "bad"];
  if (h.source !== "env" && endsSoon(h)) return [`Sign in before ${shortDate(h.login_ends_at)}`, "wait"];
  if (state.checking[h.name]) return ["Checking…", "busy"];
  return ["Signed in", "ok"];
}

const DAY = 86400 * 1000;

function endsSoon(h) {
  return !!h.login_ends_at && new Date(h.login_ends_at) - Date.now() < 5 * DAY;
}

function shortDate(iso) {
  return new Date(iso).toLocaleDateString("en-GB", { weekday: "short", day: "numeric", month: "short" });
}

function relTime(iso) {
  const t = new Date(iso).getTime();
  if (!t) return "";
  const s = Math.max(0, (Date.now() - t) / 1000);
  if (s < 60) return "just now";
  if (s < 3600) return `${Math.floor(s / 60)} min ago`;
  if (s < 86400) return `${Math.floor(s / 3600)} h ago`;
  return `${Math.floor(s / 86400)} d ago`;
}

/* ---------- rendering: list ---------- */

const ICONS = {
  chevron: "M6 3.5 10.5 8 6 12.5",
  plus: "M8 3v10M3 8h10",
  copy: "M6 6h7v7H6zM10 6V3H3v7h3",
  check: "M3.5 8.5 6.5 11.5 12.5 4.5",
};

function icon(name) {
  const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
  svg.setAttribute("viewBox", "0 0 16 16");
  svg.setAttribute("class", "icon");
  svg.setAttribute("aria-hidden", "true");
  const path = document.createElementNS("http://www.w3.org/2000/svg", "path");
  path.setAttribute("d", ICONS[name]);
  svg.append(path);
  return svg;
}

function el(tag, cls, text) {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (text != null) e.textContent = text;
  return e;
}

function renderList() {
  listEl.textContent = "";
  if (!state.statuses.length) {
    listEl.append(el("p", "empty", "Nothing to sign in to."));
    return;
  }
  for (const h of state.statuses) {
    const row = el("button", "row");
    row.type = "button";
    row.dataset.key = h.name;
    const name = el("span", "name", nameOf(h.name));
    name.append(el("span", "account", h.account || ABOUT[h.name] || ""));
    const [word, tone] = shortState(h);
    row.append(name, el("span", `status ${tone}`, word), icon("chevron"));
    row.addEventListener("click", () => openSheet(h.name, row));
    listEl.append(row);
  }
}

/* ---------- sheet ---------- */

function openSheet(name, focusOrigin) {
  state.remote = null;
  state.selected = name;
  state.returnFocus = focusOrigin || null;
  setSheetOpen(true);
  renderSheet();
  $("#sheet-close").focus({ preventScroll: true });
}

// On a wide screen the sheet stands beside the list, which stays in use.
const besideMedia = window.matchMedia("(min-width: 1200px)");
besideMedia.addEventListener("change", () => settle());

// settle has the keyboard and screen readers reach the sheet, and the list too
// where nothing covers it: neither the sheet nor a docked terminal.
function settle() {
  const { classList } = document.body;
  const open = classList.contains("sheet-open");
  const beside = open && besideMedia.matches && !classList.contains("term-docked");
  classList.toggle("beside", beside);
  $("main").inert = open && !beside;
  $("#sheet").inert = !open;
  $("#sheet").ariaModal = String(!beside);
  markOpen();
}

// markOpen shows which row the sheet beside the list is about.
function markOpen() {
  const beside = document.body.classList.contains("beside");
  const from = state.remote === "new" && state.returnFocus;
  for (const row of $("main").querySelectorAll(".row")) {
    const it = from ? saysOf(row) === saysOf(from)
      : row.dataset.key === (state.remote || state.selected) && row.parentElement.id === (state.remote ? "remote-list" : "list");
    if (beside && it) row.ariaCurrent = "true"; else row.removeAttribute("aria-current");
  }
}

// What the sheet is on has a number. stay tells whether that is still the same,
// for an answer that comes after the person may have opened something else.
let visit = 0;
function stay() {
  const from = visit;
  return () => visit === from;
}

// startForm empties the sheet for a form, which background refreshes leave as
// it is.
function startForm(title) {
  visit++;
  state.selected = null;
  state.remote = "new";
  sheetName.textContent = title;
  sheetBody.textContent = "";
}

// setSheetOpen shows or hides the sheet.
function setSheetOpen(on) {
  visit++;
  if (on) sheetBody.textContent = "";
  document.body.classList.toggle("sheet-open", on);
  settle();
  if (on && !history.state?.sheet) history.pushState({ sheet: true }, "");
  if (!on && history.state?.sheet && !leaving) { leaving = true; history.back(); }
}

// An open sheet is a page of its own in the history: Back closes it.
let leaving = false; // the sheet closed, and its page is about to be left
if (history.state?.sheet) { leaving = true; history.back(); } // the page was reloaded
addEventListener("popstate", () => {
  const open = document.body.classList.contains("sheet-open");
  if (!leaving && open && !history.state?.sheet) closeSheet();
  if (leaving && open) history.pushState({ sheet: true }, ""); // another one opened meanwhile
  leaving = false;
});

// leaveSheet is for what the sheet was on, before it closes or shows another.
function leaveSheet() {
  const s = state.sessions[state.remote || state.selected];
  if (s && s.state !== "running" && isTerminal(s)) dropSession(state.remote || state.selected); // it was read
  state.goBack = null;
}
$("main").addEventListener("click", (e) => {
  if (document.body.classList.contains("beside") && e.target.closest(".row, #new-agent")) leaveSheet();
}, true);

function closeSheet() {
  leaveSheet();
  setSheetOpen(false);
  state.selected = null;
  state.remote = null;
  closeTerm();
  setTimeout(makeWay, 400); // once it slid away
  const from = state.returnFocus;
  if (from) (from.isConnected ? from : alike(from, $("main")) || $("#new-agent")).focus({ preventScroll: true });
}

// A redraw removes what had the focus. It goes to the same control when there
// still is one, or else to the title of the sheet: the keyboard goes on from
// there, and a screen reader tells where it is.
// Controls that say the same but do not do the same carry a key.
const saysOf = (e) => e.id || e.dataset.key || (e.querySelector(".name, .title") || e).textContent;
const alike = (gone, root) => {
  const same = [...root.querySelectorAll("button, a, input, summary")]
    .filter((e) => !e.disabled && e.offsetParent && saysOf(e) === saysOf(gone));
  return same.length === 1 ? same[0] : null;
};
let held;
let heldIn; // the sheet or the list
document.addEventListener("focusin", (e) => { held = e.target; heldIn = held.closest("main, #sheet"); });
new MutationObserver(() => {
  markOpen();
  if (!held || held.isConnected || document.activeElement !== document.body) return;
  const open = document.body.classList.contains("sheet-open");
  const root = heldIn && !heldIn.inert ? heldIn : $(open ? "#sheet" : "main");
  const to = alike(held, root) || (root.id === "sheet" && sheetName);
  if (to) to.focus({ preventScroll: true });
}).observe(document.body, { childList: true, subtree: true });

$("#sheet-close").addEventListener("click", closeSheet);
$("#sheet").addEventListener("submit", () => { for (const n of errorsAt()) n.remove(); }, true);
$("#backdrop").addEventListener("click", closeSheet);

// On a phone, its top can be pulled down.
{
  const sheet = $("#sheet");
  let from = null;
  let by = 0;
  const pull = (px) => { by = px; sheet.style.transform = px ? `translateY(${px}px)` : ""; sheet.style.transition = px ? "none" : ""; };
  const end = () => { const far = by > 80; from = null; pull(0); if (far) closeSheet(); };
  $("#sheet-top").addEventListener("touchstart", (e) => { from = dockMedia.matches || e.touches.length > 1 ? null : e.touches[0].clientY; }, { passive: true });
  $("#sheet-top").addEventListener("touchmove", (e) => { if (from !== null) pull(Math.max(0, e.touches[0].clientY - from)); }, { passive: true });
  $("#sheet-top").addEventListener("touchend", end);
  $("#sheet-top").addEventListener("touchcancel", () => { by = 0; end(); });
}
document.addEventListener("keydown", (e) => {
  if (e.key === "Escape" && (state.selected || state.remote)) closeSheet();
});

// renderOpen redraws whichever sheet is open: a CLI or a remote. An error just
// shown stays.
function renderOpen() {
  const told = [...sheetBody.querySelectorAll(":scope > .note.error")];
  if (state.remote) renderRemoteSheet(); else renderSheet();
  sheetBody.prepend(...told.filter((n) => !n.isConnected));
}

function renderSheet() {
  const h = view(state.selected);
  if (!h) { closeSheet(); return; }
  const s = state.sessions[h.name];
  sheetName.textContent = s && !s.install && !s.tool ? `Sign in to ${s.site ? siteName(s.site) : nameOf(h.name)}` : nameOf(h.name);
  if (s) renderFlow(h, s); else renderDetail(h);
}

/* ---------- sheet: detail ---------- */

function act(b, fn) {
  b.type = "button";
  b.addEventListener("click", async () => {
    b.disabled = true;
    for (const n of errorsAt()) n.remove(); // they were about an earlier try
    try { await fn(); } catch (err) { toastError(err); }
    b.disabled = false;
  });
  return b;
}

function actionBtn(label, cls, fn) {
  return act(el("button", `btn ${cls || ""}`, label), fn);
}

// menuItem is a secondary action, with what it does in a few words.
function menuItem(title, about, fn, cls) {
  const b = el("button", `menu-item ${cls || ""}`);
  b.append(el("span", "title", title), el("span", "about", about));
  return act(b, fn);
}

// facts is a small table of [label, value, isCode].
function facts(rows) {
  const dl = el("dl", "facts");
  for (const [k, v, code] of rows) {
    if (v) dl.append(el("dt", null, k), el("dd", code ? "mono" : null, v));
  }
  return dl;
}

// waitNote says what the page waits for.
function waitNote(what, cls) {
  const w = el("div", `waiting ${cls || ""}`);
  w.append(el("span", "spinner"), el("span", null, what));
  return w;
}

// author puts who makes commits on a site, "name <address>", on two lines.
const author = (site) => (site.author || "").replace(/ <(.*)>$/, "\n$1");

// errorPlace is where one looks: the sheet, or else the page.
const errorPlace = () => (document.body.classList.contains("sheet-open") ? sheetBody : $("main"));
const errorsAt = () => [...errorPlace().querySelectorAll(":scope > .note.error")];

function toastError(err) {
  const n = el("div", "note error", String(err.message || err));
  n.setAttribute("role", "alert");
  for (const old of errorsAt()) if (old.textContent === n.textContent) old.remove();
  errorPlace().prepend(n);
  n.scrollIntoView({ block: "nearest" });
  setTimeout(() => n.remove(), 9000);
}

// follow opens the sheet of a command whose session started, unless the person
// went elsewhere meanwhile.
function follow(h) {
  const here = stay();
  return () => {
    if (!here()) { render(); return false; }
    state.remote = null;
    state.selected = h.name;
    renderSheet();
    return true;
  };
}

// instead asks for a sign-in that takes the place of the one a slot may have.
// hauth cancels that one before it answers, and the sheet waits for the next.
// It returns nothing when the person canceled meanwhile.
async function instead(slot, ask) {
  const s = state.sessions[slot] || {};
  s.replaced = true;
  let res;
  try {
    res = await ask();
  } catch (err) {
    s.replaced = false;
    render();
    if (!s.unwanted) throw err;
  }
  if (!s.unwanted) return res;
  await api(`/api/sessions/${res ? res.session_id : s.id}/cancel`);
}

function startLogin(h, methodID, host) {
  const show = follow(h);
  return instead(h.name, () => api(`/api/harness/${h.name}/login`, { method: methodID, host })).then((r) => {
    if (!r) return;
    putSession(h.name, {
      id: r.session_id, state: "running", input: methodInput(h, methodID),
      site: h.default_host && siteHost(h.name, host), method: methodID,
    });
    show();
    // Backfill from HarnessView in case early events raced the stream.
    setTimeout(refreshSoon, 900);
  });
}

function signInWithToken(h, s) {
  if (!state.remote) return startLogin(h, "token", s.site);
  const r = state.remotes.remotes.find((x) => x.id === h.name);
  return remoteSession(r, "site", { cli: s.cli, host: s.site, method: "token" });
}

// startAgain begins a sign-in that failed once more: its link was for one try.
function startAgain(h, s) {
  if (s.install) return install(h, s.then);
  if (!state.remote) return startLogin(h, s.method, s.site);
  const r = state.remotes.remotes.find((x) => x.id === h.name);
  return s.site ? remoteSession(r, "site", { cli: s.cli, host: s.site, method: s.method }) : remoteSession(r, "login");
}

function methodInput(h, id) {
  const m = (h.methods || []).find((m) => m.id === id) || (h.methods || [])[0];
  return m ? m.input : "none";
}

// install gets a command. then is the sign-in it is for, { host, method }.
function install(h, then) {
  const show = follow(h);
  return api(`/api/harness/${h.name}/install`).then((r) => {
    putSession(h.name, { id: r.session_id, state: "running", install: true, input: "none", then });
    if (show()) toggleTerm(true);
  });
}

// signInOnServer is the one tap that signs this server in to GitHub or GitLab,
// getting the command it needs first.
async function signInOnServer(cli) {
  const h = view(cli);
  openSheet(cli, state.returnFocus);
  if (!h || (h.hosts || []).some((x) => x.host === h.default_host)) return;
  const s = state.sessions[cli];
  if (s && s.state === "running" && (s.install || !s.site || s.site === h.default_host)) {
    if (s.install) s.then ||= {};
    return;
  }
  try {
    if (h.can_install || h.can_login) await signInAt(h, {});
  } catch (err) { toastError(err); }
}

// signInAt signs this server in to a site, { host, method }, getting the
// command it needs first.
function signInAt(h, to) {
  return h.can_install ? install(h, to) : startLogin(h, to.method || "", to.host);
}

// addressForm asks which server run by others to sign in to. clis are the
// kinds to choose from; start gets { cli, host, method }. shortcuts are sites
// that need no address, as [name, what a tap does].
function addressForm(clis, start, shortcuts = []) {
  closeTerm();
  startForm(shortcuts.length ? "Add a site" : clis.length > 1 ? "Your own server" : clis[0] === "gh" ? "GitHub Enterprise" : "GitLab Self-Managed");
  for (const [name, go] of shortcuts) sheetBody.append(actionBtn(name, "wide", go));
  if (shortcuts.length) sheetBody.append(el("p", "k", "Or your own server"));
  const to = { cli: clis[0], host: "", method: "" };
  const form = el("form", "remote-form");
  if (clis.length > 1) {
    form.append(choice("What does it run?", [["glab", "GitLab Self-Managed"], ["gh", "GitHub Enterprise"]], to.cli, (v) => { to.cli = v; }));
  }
  const address = textInput("site-address", "git.example.com");
  address.inputMode = "url";
  address.required = true;
  const go = el("button", "btn primary wide", "Sign in");
  go.type = "submit";
  const token = el("button", "linkish", "Use an access token");
  token.type = "submit";
  form.append(field("Its address", address), go, token);
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    go.disabled = token.disabled = true;
    try {
      await start({ ...to, host: address.value.trim(), method: e.submitter === token ? "token" : "" });
    } catch (err) { toastError(err); }
    go.disabled = token.disabled = false;
  });
  sheetBody.append(form);
  if (!shortcuts.length) address.focus({ preventScroll: true });
}

const autoChecked = {};

function autoCheck(h) {
  // Opening a harness is intent enough to verify it: run the expensive
  // probe once, in the background, instead of waiting for a tap.
  if (!h.check_is_expensive || h.validity !== "unknown") return;
  if (state.checking[h.name]) return;
  // A probe that still comes back unknown must not re-trigger on every
  // render; back off for the server's own cache window.
  if (Date.now() - (autoChecked[h.name] || 0) < 5 * 60 * 1000) return;
  state.checking[h.name] = true;
  api(`/api/harness/${h.name}/check`)
    .catch(() => {})
    .finally(async () => {
      autoChecked[h.name] = Date.now();
      delete state.checking[h.name];
      await refreshStatus();
    });
}

function renderDetail(h) {
  closeTerm();
  sheetBody.textContent = "";
  autoCheck(h);

  const head = el("div", "state-head");
  head.append(el("span", `status ${shortState(h)[1]}`, h.validity === "invalid" ? "Signed out, or no longer valid" : sourceWording(h)));
  sheetBody.append(head);

  if (!accountsEl.classList.contains("alone") && !state.remotes.one_place) sheetBody.append(el("p", "hint", "For your terminal, and for agents that see the whole server. Your other agents have their own accounts."));
  if (endsSoon(h) && h.source !== "none") sheetBody.append(el("p", "hint", "Sign in again before the date below, or the agents that use this account stop."));
  if (h.login_reason && !h.can_login && h.installed !== false) sheetBody.append(el("p", "note", h.login_reason));
  if (h.logout_reason && !h.can_logout) sheetBody.append(el("p", "note", h.logout_reason));

  const methods = h.can_login && h.installed !== false ? h.methods || [] : [];
  const hosts = h.hosts || [];
  // Without an address, a sign-in goes to the vendor's own site.
  const expired = hosts.find((x) => x.validity === "invalid");
  const again = expired ? expired.host : hosts.length ? hosts[0].host : "";
  const good = h.source !== "none" && h.validity !== "invalid" && !endsSoon(h);
  if (h.can_install) {
    sheetBody.append(actionBtn(`Install ${nameOf(h.name)}`, "primary wide", () => install(h)));
  } else if (methods.length && !good) {
    sheetBody.append(actionBtn(expired ? `Sign in to ${siteName(expired.host)}` : "Sign in", "primary wide", () => startLogin(h, methods[0].id, again)));
  }

  sheetBody.append(facts([
    ...(hosts.length > 1 ? hosts.flatMap((x) => [[siteName(x.host), x.validity === "invalid" ? "Signed out" : x.account || "Signed in"], ["Commits as", author(x)]])
      : [["Account", h.account], ["Server", hosts.length && hosts[0].host !== h.default_host ? hosts[0].host : ""], ["Commits as", hosts.length && author(hosts[0])]]),
    ["Valid until", h.login_ends_at ? new Date(h.login_ends_at).toLocaleString("en-GB", { dateStyle: "medium", timeStyle: "short" }) : ""],
    ["Checked", h.source === "none" ? "" : state.checking[h.name] ? "now…" : relTime(h.checked_at)],
  ]));

  const menu = el("div", "menu");
  if (methods.length && good && hosts.length < 2) menu.append(menuItem("Sign in again", "Or with another account", () => startLogin(h, methods[0].id, again)));
  if (methods.length && hosts.length && !hosts.some((x) => x.host === h.default_host)) {
    menu.append(menuItem(`Sign in to ${nameOf(h.name)}`, h.default_host, () => startLogin(h, methods[0].id)));
  }
  for (const m of hosts.length < 2 ? methods.slice(1) : []) menu.append(menuItem(m.title, h.name === "claude" ? "Does not sign your agents in" : "Another way to sign in", () => startLogin(h, m.id, again)));
  if ((methods.length || h.can_install) && h.default_host) {
    menu.append(menuItem(h.name === "gh" ? "GitHub Enterprise" : "GitLab Self-Managed", "Sign in to another server", async () => {
      const cli = state.selected;
      addressForm([cli], (to) => signInAt(h, to));
    }));
  }
  if (h.check_is_expensive && !state.checking[h.name] && h.source !== "none") {
    menu.append(menuItem("Check now", "Ask the provider whether this account still works", async () => {
      await api(`/api/harness/${h.name}/check?force=1`);
      await refreshStatus();
    }));
  }
  if (h.can_adopt && h.shared) {
    menu.append(menuItem("Share with my other machines", "They will use this sign-in", async () => {
      if (!confirm(`Share the ${nameOf(h.name)} sign-in of this server? Your other machines will use it.`)) return;
      await api(`/api/harness/${h.name}/adopt`);
      delete autoChecked[h.name];
      await refreshStatus();
    }));
  }
  const everywhere = h.shared && h.source === "store";
  if (h.can_logout && hosts.length > 1) {
    for (const x of hosts) {
      menu.append(menuItem(`Sign out of ${siteName(x.host)}`, x.account || "Removes the account from here", async () => {
        if (!confirm(`Sign out of ${siteName(x.host)}${everywhere ? " on all your machines" : ""}?`)) return;
        await api(`/api/harness/${h.name}/hosts/${encodeURIComponent(x.host)}/logout`);
        await refreshStatus();
      }, "danger"));
    }
  } else if (h.can_logout) {
    menu.append(menuItem("Sign out", "Removes the account from here", async () => {
      const users = state.remotes.remotes.filter((r) => r.harness === h.name && loginOf(r) === h.name).map(nameOfAgent);
      const extra = (h.source === "file-external" ? " You did not sign in through hauth." : "") + (users.length ? `\n\nThese agents stop working: ${users.join(", ")}.` : "");
      if (!confirm(`Sign out of ${nameOf(h.name)}${everywhere ? " here, and stop sharing it with your other machines" : ""}?${extra}`)) return;
      await api(`/api/harness/${h.name}/logout`);
      await refreshStatus();
    }, "danger"));
  }
  if (menu.childElementCount) sheetBody.append(menu);
}

/* ---------- sheet: login flow ---------- */

function step(n, title, cls) {
  const li = el("li", `step ${cls}`);
  li.dataset.n = String(n);
  li.append(el("h3", null, title));
  return li;
}

// copyText puts text in the clipboard, and gives the focus back.
async function copyText(text) {
  try {
    await navigator.clipboard.writeText(text);
  } catch { // a page on http:// has no such clipboard
    const had = document.activeElement;
    const ta = el("textarea");
    ta.value = text;
    document.body.append(ta);
    ta.select();
    document.execCommand("copy");
    ta.remove();
    had?.focus({ preventScroll: true });
  }
}

function copyButton(text, cls, label) {
  const b = el("button", `copy ${cls || ""}`);
  b.type = "button";
  const span = el("span", null, label || text);
  if (!label) b.setAttribute("aria-label", `Copy ${text}`);
  b.append(span, icon("copy"));
  b.addEventListener("click", async () => {
    await copyText(text);
    b.classList.add("copied");
    b.lastChild.replaceWith(icon("check"));
    setTimeout(() => { b.classList.remove("copied"); b.lastChild.replaceWith(icon("copy")); }, 1600);
  });
  return b;
}

const TOOL_HINTS = {
  create: "Setting up your agent. The very first one takes a few minutes. You can close this page.",
  connect: "Follow what the terminal says, then close it.",
  shell: `${matchMedia("(hover: none)").matches ? "Tap it to type" : "This is where the agent works"}. What you install here stays.`,
  update: "Getting the latest version. It takes a minute.",
};

// over tells a session that ended with nothing left to read. A pairing code
// or an error may be the last thing "connect" printed, and a terminal that
// closes at once says why.
function over(s) {
  if (s.state === "running") return false;
  if (s.tool === "connect") return s.state === "canceled";
  if (s.tool === "update") return s.state !== "failed";
  if (s.tool === "shell") return s.state !== "failed" || (s.endedAt ||= Date.now()) - s.shownAt > 5000;
  return s.state === "succeeded";
}

const isTerminal = (s) => s.tool === "connect" || s.tool === "shell";

// goBack shows what the sheet was on before a sign-in, or else what is open.
function goBack(done) {
  const to = state.goBack;
  state.goBack = null;
  if (to) to(done); else renderOpen();
}

// What the sheet shows of a session. The page redraws with each event, whatever
// it is about: only a change here redraws the sheet, so that the focus, the
// scroll and an error stay.
let drawn;

function renderFlow(h, s) {
  s.shownAt ||= Date.now();
  // The sheet may open on a session that is about to leave it.
  const wait = () => { if (!sheetBody.querySelector(":scope > :not(.error)")) sheetBody.append(waitNote("Loading…", "late")); };
  if (s.state === "canceled" && !s.tool) {
    if (s.replaced) { wait(); return; }
    // Back to where the sign-in started.
    dropSession(h.name);
    closeTerm();
    goBack();
    return;
  }
  if (over(s)) {
    // Success needs no page of its own: go back to what it was for.
    if (!s.leaving) {
      s.leaving = true;
      const here = stay();
      (async () => {
        await (state.remote ? refreshRemotes() : refreshStatus());
        if (state.sessions[h.name] === s) dropSession(h.name);
        if (!here()) { render(); return; }
        closeTerm();
        s.install ? renderOpen() : goBack(!s.tool);
      })();
    }
    wait();
    return;
  }
  const terminal = isTerminal(s);
  if (terminal) state.termOpen = true; // it is all there is to see
  const shows = JSON.stringify([h.name, { ...s, typed: "", replaced: undefined }, state.termOpen, dockMedia.matches]);
  if (drawn && drawn.shows === shows && drawn.mark.isConnected) return;
  const typing = state.term && state.term.el.contains(document.activeElement);
  sheetBody.textContent = "";
  const finished = s.state !== "running";

  if (s.tool) {
    if (!finished) sheetBody.append(el("p", "hint", TOOL_HINTS[s.tool]));
  } else if (s.install) {
    const w = el("div", "waiting");
    if (!finished) w.append(el("span", "spinner"));
    w.append(el("span", null, finished ? "" : `Installing ${nameOf(h.name)}…`));
    sheetBody.append(w);
  } else if (!finished) {
    const steps = el("ol", "steps");
    const wantsInput = s.input && s.input !== "none";

    // 1: the sign-in link
    const makesToken = s.site && s.input === "token";
    const st1 = step(1, makesToken ? "Create a token there" : "Open the sign-in page", "on");
    if (s.url) {
      let host = "";
      try { host = new URL(s.url).host; } catch { /* shown without its host */ }
      const a = el("a", "btn primary", host ? `Open ${host}` : "Open the page");
      a.href = s.url;
      a.target = "_blank";
      a.rel = "noopener noreferrer";
      const links = el("div", "links");
      links.append(a, copyButton(s.url, "", "Copy the link"));
      st1.append(links);
    } else {
      st1.append(waitNote("Getting the link…"), el("p", "hint", "Nothing comes? \"Show details\" says why."));
    }
    steps.append(st1);

    // 2: the one-time code shown by the CLI, if the flow has one
    let n = 2;
    if (s.code) {
      const st2 = step(n++, "Enter this code there", s.prompt ? "done" : "on");
      st2.append(copyButton(s.code, "code"));
      steps.append(st2);
    }

    // 3: paste back into the CLI, when the method takes input
    if (wantsInput) {
      const st3 = step(n++, s.input === "token" ? "Paste your token here" : "Paste the code it gives you", s.prompt ? "on" : "pending");
      const form = el("form", "input-row");
      const input = document.createElement("input");
      input.setAttribute("aria-label", s.input === "token" ? "Token" : "Code");
      if (s.input === "token") input.type = "password";
      input.autocomplete = "off";
      input.autocapitalize = "off";
      input.spellcheck = false;
      const send = el("button", "btn primary", "Send");
      send.type = "submit";
      // Sent before it is asked for, a token would show in the terminal.
      send.disabled = s.input === "token" && !s.prompt;
      form.append(input, send);
      form.addEventListener("submit", async (e) => {
        e.preventDefault();
        if (!input.value) return;
        // The CLI can refuse it before this request ends.
        const text = input.value;
        Object.assign(s, { refused: "", sent: true, typed: "" });
        try {
          await api(`/api/sessions/${s.id}/input`, { text });
          input.value = "";
          renderOpen();
        } catch (err) { Object.assign(s, { sent: false, typed: text }); toastError(err); }
      });
      st3.append(form);
      if (s.refused) st3.append(el("p", "note error", s.refused));
      input.value = s.typed || "";
      input.addEventListener("input", () => { s.typed = input.value; });
      if (s.prompt) setTimeout(() => input.focus({ preventScroll: true }), 50);
      steps.append(st3);
    }

    // last: the CLI confirms
    const last = step(n, "Done", "pending");
    if (s.url) last.append(waitNote(s.sent ? "Checking…" : "This page updates by itself."));
    steps.append(last);
    sheetBody.append(steps);
  }

  if (finished) {
    const what = terminal ? "It stopped with an error." : s.tool === "update" ? "Could not update." : s.tool ? "Setup failed." : s.install ? "Could not install." : "Could not sign in.";
    if (s.state === "succeeded") sheetBody.append(el("p", "hint", "Finished. Go back once you have read it."));
    else sheetBody.append(el("div", "outcome bad", s.error ? `${what.replace(/\.$/, "")}: ${s.error}` : state.termOpen ? what : `${what} Show details to see why.`));
    const done = el("div", "actions");
    // A server run by others may not offer the sign-in with a code.
    const canToken = s.site && s.method !== "token" && s.state === "failed";
    const again = s.tool === "create" && s.state === "failed" && !s.lost;
    // It never became an agent: nothing else can take it away.
    const stillborn = again && !state.remotes.remotes.some((r) => r.id === h.name);
    const retry = async () => {
      const here = stay();
      const res = await api(`/api/remotes/${h.name}/session/retry`);
      putSession(h.name, { id: res.session_id, state: "running", tool: "create", input: "none", title: s.title, from: s.from });
      if (!here()) { render(); return; }
      closeTerm();
      renderOpen();
    };
    if (again) {
      // hauth names the site that needs a first sign-in, or another one.
      const [, site, why] = /sign in to (\S+) (if it is private|again)/.exec(s.error || "") || [];
      const has = (x) => (x.hosts || []).some((v) => v.host === site);
      const cli = why === "again" ? state.statuses.find(has)?.name
        : Object.keys(SITES).find((k) => SITES[k] === site && !has(view(k) || {}));
      if (cli) {
        done.append(actionBtn(`Sign in to ${siteName(site)}`, "primary wide", async () => {
          if (why !== "again" && has(view(cli))) return retry(); // signed in meanwhile
          state.goBack = (signedIn) => { openRemote(h.name); if (signedIn) retry().catch(toastError); };
          if (why !== "again") return signInOnServer(cli);
          openSheet(cli, state.returnFocus);
          return startLogin(view(cli), "", site);
        }));
      }
      done.append(actionBtn("Try again", cli ? "wide" : "primary wide", retry));
    }
    if (canToken) done.append(actionBtn("Use an access token", "primary wide", () => signInWithToken(h, s)));
    const once = !s.tool && s.state === "failed";
    if (once) done.append(actionBtn("Try again", canToken ? "wide" : "primary wide", () => startAgain(h, s)));
    if (stillborn) done.append(actionBtn(s.from ? "Change the link" : "Remove", "wide", async () => {
      const here = stay();
      await api(`/api/remotes/${h.name}/remove`, {});
      dropSession(h.name);
      if (here() && s.from) { closeTerm(); renderRemoteForm(s.from); } else if (here()) closeSheet();
      await refreshRemotes();
    }));
    else done.append(actionBtn("Back", once || again ? "wide" : "primary wide", async () => {
      if (s.tool === "create" || s.tool === "update") markRead(s.id);
      dropSession(h.name);
      closeTerm();
      const here = stay();
      if (state.remote) await refreshRemotes(); else await refreshStatus();
      if (here()) goBack();
    }));
    sheetBody.append(done);
  }

  const tools = el("div", "session-tools");
  if (!terminal) {
    const termBtn = el("button", "linkish", state.termOpen ? "Hide details" : "Show details");
    termBtn.addEventListener("click", () => toggleTerm());
    tools.append(termBtn);
  }
  // A token can have fewer rights than its owner.
  if (s.site && s.method !== "token" && !finished) {
    tools.append(act(el("button", "linkish", "Use an access token"), () => signInWithToken(h, s)));
  }
  if (s.tool === "shell" && !finished) {
    const leave = el("button", "linkish", "Back");
    leave.addEventListener("click", () => { s.aside = true; renderOpen(); });
    tools.append(leave);
  }
  if (!finished) {
    const label = s.tool === "shell" ? "End this terminal" : terminal ? "Close" : "Cancel";
    tools.append(act(el("button", "linkish", label), () => {
      if (!s.replaced) return api(`/api/sessions/${s.id}/cancel`);
      s.unwanted = true; // hauth is ending it already: the next one is what to cancel
      dropSession(h.name);
      closeTerm();
      return goBack();
    }));
  }
  sheetBody.append(tools);

  // On wide screens the terminal docks into the empty main area instead
  // of the narrow sheet: TUIs get real columns (the pty is resized to the
  // attached terminal), and the sheet keeps the steps.
  const docked = state.termOpen && dockMedia.matches;
  document.body.classList.toggle("term-docked", docked);
  document.body.classList.toggle("term-sheet", terminal && !docked);
  settle();
  termPanel.hidden = !docked;
  const termHost = el("div", "term");
  termHost.id = "term-host";
  termHost.hidden = !state.termOpen || docked;
  sheetBody.append(termHost);
  drawn = { shows, mark: termHost };
  if (docked) {
    termPanel.textContent = "";
    const host = el("div", "term");
    termPanel.append(host);
    mountTerm(s, host);
  } else if (state.termOpen) {
    if (!finished) sheetBody.append(keybar());
    mountTerm(s, termHost);
  }
  if (typing && state.term && !finished) state.term.term.focus();
}

const termPanel = $("#term-panel");
const dockMedia = window.matchMedia("(min-width: 1000px)");
dockMedia.addEventListener("change", () => render());

/* ---------- terminal ---------- */

// On-screen keys for TUIs on phones: arrows, Enter, Esc are unreachable
// from mobile keyboards. Each sends the raw sequence to the pty.
const TERM_KEYS = [
  ["esc", "\x1b"],
  ["tab", "\t"],
  ["^C", "\x03"],
  ["◀", "\x1b[D"],
  ["▼", "\x1b[B"],
  ["▲", "\x1b[A"],
  ["▶", "\x1b[C"],
  ["⏎", "\r"],
];

function keybar() {
  const bar = el("div", "keybar");
  for (const [label, seq] of TERM_KEYS) {
    const b = el("button", "key", label);
    b.type = "button";
    // pointerdown + preventDefault keeps focus (and the soft keyboard)
    // where it is instead of jumping to the button.
    b.addEventListener("pointerdown", (e) => {
      e.preventDefault();
      const t = state.term;
      if (t && t.ws.readyState === 1) t.ws.send(new TextEncoder().encode(seq));
    });
    bar.append(b);
  }
  const copy = el("button", "key word", "copy");
  copy.addEventListener("click", async () => {
    if (!state.term) return;
    await copyText(shownIn(state.term.term));
    copy.textContent = "copied";
    setTimeout(() => { copy.textContent = "copy"; }, 1600);
  });
  const paste = el("button", "key word", "paste");
  paste.addEventListener("click", async () => {
    let text;
    try { text = await navigator.clipboard.readText(); } catch { pasteBox(bar); return; }
    state.term?.term.paste(text);
  });
  for (const b of [copy, paste]) {
    b.type = "button";
    b.addEventListener("pointerdown", (e) => e.preventDefault()); // the soft keyboard stays
    bar.append(b);
  }
  return bar;
}

// shownIn is the text that a terminal shows, or what is selected there.
function shownIn(term) {
  if (term.hasSelection()) return term.getSelection();
  const { active } = term.buffer;
  let from = active.viewportY;
  while (from > 0 && active.getLine(from).isWrapped) from--;
  let text = "";
  for (let y = from; y < active.viewportY + term.rows; y++) {
    const line = active.getLine(y);
    if (!line) break;
    const next = active.getLine(y + 1);
    const goesOn = next?.isWrapped;
    // A wide character that did not fit left the last column empty.
    const short = goesOn && next.getCell(0).getWidth() === 2 && !line.getCell(term.cols - 1).getChars();
    text += line.translateToString(!goesOn, 0, term.cols - (short ? 1 : 0)) + (goesOn ? "" : "\n");
  }
  return text.trimEnd();
}

// pasteBox takes the place of the keys until something is pasted in it, where
// the page may not read the clipboard: on http://, or when it was refused.
function pasteBox(bar) {
  const box = el("textarea", "paste-box");
  box.placeholder = "Hold here, then Paste";
  box.setAttribute("aria-label", "Paste here what goes to the terminal");
  box.rows = 1;
  box.addEventListener("blur", () => box.replaceWith(bar), { once: true });
  box.addEventListener("input", () => {
    if (!state.term) return;
    state.term.term.focus(); // which puts the keys back
    state.term.term.paste(box.value);
  });
  bar.replaceWith(box);
  box.focus();
}

function toggleTerm(force) {
  state.termOpen = force !== undefined ? force : !state.termOpen;
  if (!state.termOpen) teardownTerm();
  renderOpen();
}

// The terminal's code weighs more than the rest of the page: it is fetched when
// a terminal first opens.
let termCode;
function loadTermCode() {
  const load = (src) => new Promise((resolve, reject) => {
    const script = el("script");
    script.src = src;
    script.onload = resolve;
    script.onerror = () => { script.remove(); reject(new Error("Could not load the terminal. Close it and open it again.")); };
    document.head.append(script);
  });
  termCode ||= load("vendor/xterm.js").then(() => load("vendor/addon-fit.js")).catch((err) => { termCode = null; throw err; });
  return termCode;
}

async function mountTerm(s, host) {
  if (!window.FitAddon) {
    try { await loadTermCode(); } catch (err) { toastError(err); return; }
    if (!host.isConnected || !state.termOpen) return; // the page was redrawn meanwhile
  }
  if (state.term && state.term.sid === s.id) {
    host.append(state.term.el);
    state.term.ro.disconnect();
    state.term.ro.observe(host);
    state.term.fit.fit();
    return;
  }
  teardownTerm();
  const holder = el("div");
  host.append(holder);
  const term = new Terminal({
    fontSize: 12,
    fontFamily: "ui-monospace, SF Mono, Menlo, monospace",
    theme: { background: "#0a0d12" },
    convertEol: false,
    cursorBlink: false,
    disableStdin: false,
    rows: 18,
    // Open OSC 8 hyperlinks directly instead of xterm's confirm dialog.
    linkHandler: {
      activate: (e, uri) => {
        if (/^https?:\/\//.test(uri)) window.open(uri, "_blank", "noopener");
      },
    },
  });
  const fit = new FitAddon.FitAddon();
  term.loadAddon(fit);
  term.open(holder);
  fit.fit();
  // Every other key is for the program, Tab and Escape included, while it runs.
  term.attachCustomKeyEventHandler((e) => {
    if (s.state !== "running") return false;
    if (e.key !== "F6" || !e.shiftKey) return true;
    if (e.type === "keydown") { e.preventDefault(); sheetName.focus(); }
    return false;
  });
  term.textarea.setAttribute("aria-label", "Terminal. Shift and F6 leave it.");
  // On a phone, the focus would bring the keyboard over what it shows.
  if (isTerminal(s) && s.state === "running" && matchMedia("(hover: hover)").matches) term.focus();
  const ro = new ResizeObserver(() => fit.fit());
  ro.observe(host);
  const t = state.term = { sid: s.id, term, fit, ro, el: holder, refused: 0 };
  term.onData((d) => { if (t.ws.readyState === 1) t.ws.send(new TextEncoder().encode(d)); });
  term.onResize(() => sendSize(t));
  dial(t);
}

function sendSize({ ws, term }) {
  if (ws.readyState === 1) ws.send(JSON.stringify({ type: "resize", rows: term.rows, cols: term.cols }));
}

// dial connects a terminal to its session, and again each time the connection
// drops: a phone that slept, another network, a proxy that restarts.
function dial(t) {
  const proto = location.protocol === "https:" ? "wss" : "ws";
  const ws = t.ws = new WebSocket(`${proto}://${location.host}/ws/sessions/${t.sid}`);
  ws.binaryType = "arraybuffer";
  ws.onmessage = (e) => t.term.write(new Uint8Array(e.data));
  ws.onopen = () => {
    t.refused = 0;
    t.term.reset(); // hauth sends what the terminal showed
    sendSize(t);
  };
  ws.onclose = (e) => {
    const running = Object.values(state.sessions).some((s) => s.id === t.sid && s.state === "running");
    if (state.term !== t || t.ws !== ws || !running || e.reason === "session ended") return;
    if (++t.refused === 3 && !connEl.textContent) {
      t.term.write("\r\nThe terminal does not connect. A proxy in front of hauth has to pass WebSockets on.\r\n");
    }
    setTimeout(() => { if (state.term === t && t.ws === ws) dial(t); }, 1000);
  };
}

// teardownTerm disposes the xterm instance only; it must not touch
// state.termOpen. mountTerm tears down a previous instance while the panel
// stays open, and clearing the flag there made the terminal hide itself on
// the next render. Callers that mean "the panel is closed" use closeTerm.
function teardownTerm() {
  if (!state.term) return;
  try { state.term.ws.close(); } catch { /* already closed */ }
  state.term.ro.disconnect();
  state.term.term.dispose();
  state.term = null;
}

function closeTerm() {
  teardownTerm();
  state.termOpen = false;
  drawn = null; // what the sheet shows has lost its terminal
  document.body.classList.remove("term-docked", "term-sheet");
  settle();
  termPanel.hidden = true;
  termPanel.textContent = "";
}

/* ---------- events ---------- */

// Sessions that this page is done with, or that another one took the place of:
// what still arrives from them must not touch the current one.
const past = new Set();

function dropSession(slot) {
  const s = state.sessions[slot];
  if (s && s.id) past.add(s.id);
  delete state.sessions[slot];
}

// putSession makes s the session of a slot, a command or an agent. What events
// already said about it stays.
function putSession(slot, s) {
  const old = state.sessions[slot];
  if (old && old.id === s.id) return Object.assign(old, s, { state: old.state });
  if (old && old.id) past.add(old.id);
  return (state.sessions[slot] = s);
}

// endedElsewhere is for a session that began and ended without this page: the
// one it still shows as running, if any, was over before.
function endedElsewhere(slot, id) {
  const s = state.sessions[slot];
  if (s && s.state === "running") dropSession(slot);
  past.add(id);
}

// session is the one an event is about, or nothing when that one is past. For
// one this page has not seen, started on another page or just over, the next
// refresh says what it is.
function session(ev) {
  if (past.has(ev.session_id)) return undefined;
  const s = state.sessions[ev.harness];
  if (s && s.id === ev.session_id) return s;
  refreshSoon();
  refreshRemotes();
  if (s && s.state === "running") return undefined;
  return putSession(ev.harness, { id: ev.session_id, state: "running", input: "none" });
}

let stream;
let heard = 0; // when the stream last said something

// The sessions that ran when the stream broke, or null while it holds.
let ranBefore = null;

function streamLost() {
  connEl.className = "conn lost";
  connEl.textContent = "Offline, reconnecting…";
  ranBefore = new Set(Object.values(state.sessions).filter((s) => s.state === "running").map((s) => s.id));
}

// catchUp follows a break: no event said what changed meanwhile. hauth may have
// restarted, and the sessions of the old one ended with it.
async function catchUp() {
  const ran = ranBefore;
  ranBefore = null;
  if (!ran) return;
  await refreshRemotes();
  const known = new Set([...state.statuses.map((h) => h.session_id), ...Object.values(state.remotes.sessions || {}).map((v) => v.id)]);
  for (const s of Object.values(state.sessions)) {
    if (s.state === "running" && ran.has(s.id) && !known.has(s.id)) Object.assign(s, { state: "failed", error: "hauth restarted", lost: true });
  }
  render();
}

// hauth says something at once, then every 25 seconds. A phone that slept or
// changed network may hold connections that are dead, and nothing tells it. The
// next tries may get other dead ones, of the six a browser keeps for a site:
// the first tries are short, the others leave time to a slow network.
let tries = 0;

function checkStream() {
  if (document.hidden || Date.now() - heard < (tries === 0 ? 40000 : tries < 7 ? 4000 : 20000)) return;
  tries++;
  waiting.abort();
  waiting = new AbortController();
  streamLost();
  connect();
  const t = state.term;
  if (!t) return;
  const dead = t.ws;
  dial(t);
  dead.close();
}

// A browser keeps six connections for a site, and each page holds one. A page
// out of sight where nothing runs gives its own back, or a seventh would not load.
let turned = Date.now(); // to the page, or away from it

function rest() {
  if (!stream || !document.hidden || Date.now() - turned < 10000 || Object.values(state.sessions).some((s) => s.state === "running")) return;
  stream.close();
  stream = null;
}

setInterval(() => { checkStream(); makeWay(); rest(); }, 5000);
document.addEventListener("visibilitychange", () => {
  turned = Date.now();
  if (!document.hidden && !stream) connect(); else checkStream();
});

// An updated hauth serves another page. This one makes way for it once a reload
// loses nothing: no form or session open, no error on it, no failed setup to
// read. Once for each build, in case something on the way keeps old copies.
let newBuild = "";

function makeWay() {
  if (!newBuild || newBuild === document.documentElement.dataset.build) return;
  const agent = state.remotes.remotes.some((r) => r.id === state.remote) && !state.sessions[state.remote] ? state.remote : "";
  if ((document.body.classList.contains("sheet-open") && !agent) || errorsAt().length || Object.keys(state.doing).length
    || pendingAgents().some((p) => p.failed)) return;
  try {
    if (sessionStorage.getItem("hauth.build") === newBuild) return;
    sessionStorage.setItem("hauth.build", newBuild);
    sessionStorage.setItem("hauth.agent", agent); // to open again
  } catch { return; } // blocked: nothing would stop it
  location.reload();
}

function connect() {
  if (stream) stream.close();
  heard = Date.now();
  const es = stream = new EventSource("/events");
  es.onopen = () => { connEl.className = "conn"; connEl.textContent = ""; };
  es.onerror = async () => {
    streamLost();
    // A proxy that answers for hauth while it restarts ends the stream for good.
    if (es.readyState === EventSource.CLOSED) setTimeout(() => { if (es === stream) connect(); }, 3000);
    try { letIn(await fetch("/api/status")); } catch { /* offline */ }
  };
  es.onmessage = (e) => {
    heard = Date.now();
    tries = 0;
    let ev;
    try { ev = JSON.parse(e.data); } catch { return; }
    switch (ev.type) {
      case "snapshot":
        liveStatuses(ev.statuses);
        newBuild = ev.build;
        catchUp().then(makeWay);
        break;
      case "status_changed":
        refreshSoon();
        break;
      case "remotes_changed":
        refreshRemotes();
        break;
      case "session_url": {
        const s = session(ev);
        if (!s) break;
        // TUIs may print a truncated display URL while the full one comes
        // from the escape sequence or the browser shim: prefer the longer
        // of two URLs when one extends the other.
        if (!s.url || !s.url.startsWith(ev.url)) s.url = ev.url;
        render();
        break;
      }
      case "session_code": {
        const s = session(ev);
        if (!s) break;
        s.code = ev.code;
        render();
        break;
      }
      case "session_prompt": {
        const s = session(ev);
        if (!s) break;
        s.prompt = ev.prompt || true;
        render();
        break;
      }
      case "session_refused": {
        const s = session(ev);
        if (!s) break;
        Object.assign(s, { refused: ev.prompt, sent: false });
        render();
        break;
      }
      case "session_state": {
        const s = session(ev);
        if (!s) break;
        s.state = ev.state;
        const h = view(ev.harness);
        // The sign-in it was for goes on, unless the person went elsewhere.
        if (ev.state === "succeeded" && s.then && h && state.selected === ev.harness) {
          startLogin(h, s.then.method || "", s.then.host).catch(async (err) => {
            dropSession(ev.harness);
            closeTerm();
            await refreshStatus();
            toastError(err);
          });
          break;
        }
        // Fresh credentials outdate any earlier probe: let the next
        // refresh re-verify validity instead of sitting on the backoff.
        if (ev.state === "succeeded") delete autoChecked[ev.harness];
        render();
        break;
      }
    }
  };
}

// Rebuild or backfill session records from server state: live events are
// not replayed, so a reload mid-login (or an event that raced the stream
// connect) recovers from the artifacts carried in HarnessView.
function seedSessions() {
  for (const h of state.statuses) {
    if (!h.session_id) continue;
    const s = state.sessions[h.name];
    if (past.has(h.session_id)) continue;
    if ((!s || s.id !== h.session_id) && h.session_state === "running") {
      putSession(h.name, {
        id: h.session_id,
        state: h.session_state,
        tool: TOOL_OF_METHOD[h.session_method],
        input: h.session_input || "none",
        site: h.session_site,
        method: h.session_method,
        install: h.session_method === "install",
        url: h.session_url,
        code: h.session_code,
        prompt: h.session_prompt,
      });
    } else if (s && s.id === h.session_id) {
      s.error = h.session_error;
      s.tool = TOOL_OF_METHOD[h.session_method];
      s.site = h.session_site || s.site;
      s.input = h.session_input || s.input;
      s.method = h.session_method || s.method;
      s.install = h.session_method === "install";
      s.url ||= h.session_url;
      s.code ||= h.session_code;
      s.prompt ||= h.session_prompt;
      if (s.state === "running" && h.session_state) {
        s.state = h.session_state;
        if (s.state === "succeeded") delete autoChecked[h.name];
      }
    } else {
      endedElsewhere(h.name, h.session_id);
    }
  }
}

function render() {
  renderList();
  renderRemotes();
  // The form of a new remote must survive background refreshes.
  if (state.selected || (state.remote && state.remote !== "new")) renderOpen();
}

// Keep the sheet clear of the soft keyboard. Android shrinks the layout
// viewport (interactive-widget=resizes-content); iOS only shrinks the
// visual viewport, so mirror the difference into --kb and keep the
// focused field visible.
if (window.visualViewport) {
  const vv = window.visualViewport;
  const applyInset = () => {
    const zoomed = vv.scale > 1.01; // what is left out is not under a keyboard
    const kb = zoomed ? 0 : Math.max(0, window.innerHeight - vv.height - vv.offsetTop);
    if (!zoomed) document.body.classList.toggle("short", vv.height < 600);
    document.documentElement.style.setProperty("--kb", `${kb}px`);
    if (kb > 0 && document.activeElement && document.activeElement.tagName === "INPUT") {
      document.activeElement.scrollIntoView({ block: "nearest" });
    }
  };
  vv.addEventListener("resize", applyInset);
  vv.addEventListener("scroll", applyInset);
  applyInset();
}

