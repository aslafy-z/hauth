"use strict";

/* Agents: the list, one agent's sheet, and starting new ones. Uses the helpers
   of app.js, loaded before it. */

const remotesEl = $("#remotes");
const remoteListEl = $("#remote-list");
const nextStepEl = $("#next-step");
const sharedEl = $("#shared");
const sharedListEl = $("#shared-list");

let startingTimer;

// within gives up after a time. iOS 15 has no AbortSignal.timeout.
function within(ms) {
  const c = new AbortController();
  setTimeout(() => c.abort(), ms);
  return c.signal;
}

let asked = 0, answered = 0; // how many times the list was, and which one shows

async function refreshRemotes() {
  const turn = ++asked;
  let news;
  try {
    const res = letIn(await fetch("/api/remotes", { signal: within(30000) }));
    if (res.status === 401) return;
    if (res.ok) news = await res.json();
  } catch { /* the network */ }
  if (turn < answered) return; // a later answer came first
  clearTimeout(startingTimer);
  if (!news) { startingTimer = setTimeout(refreshRemotes, 3000); return; }
  answered = turn;
  state.remotes = news;
  seedRemoteSessions();
  render();
  if (state.remotes.remotes.some((r) => r.starting || r.stopping)) startingTimer = setTimeout(refreshRemotes, 1500);
}

function signedOut(harness) {
  const h = view(harness);
  return !!h && (h.source === "none" || h.validity === "invalid");
}

// Codex and opencode have one agent each: it goes by their name.
const nameOfAgent = (r) => (r.harness === "claude" ? r.name : NAMES[r.harness]);

const isolated = (r) => r.place !== "host" && !!r.place;
// Isolated agents of this server have one login in common.
const sharesLogin = (r) => ["container", "microvm", "fence"].includes(r.place);

function needsLogin(r) {
  if (isolated(r)) return !!r.needs_login;
  return r.harness !== "opencode" && signedOut(r.harness);
}

// Without its login, an agent runs only for the moment it takes to give up. One
// of the server that keeps running proves that a login said invalid works.
const waitsForLogin = (r) => r.state !== "stopped" && needsLogin(r)
  && (isolated(r) || r.state !== "running" || view(r.harness).source === "none");

// Sessions of agents: which kind each server-side method is.
const TOOL_OF_METHOD = { create: "create", remote: "connect", shell: "shell", update: "update" };

// Failed setups that were read on this device, by session, so that they leave
// the list.
const READ_KEY = "hauth.read";
let readHere = []; // for browsers that keep nothing
const readFailures = () => { try { return [...readHere, ...(JSON.parse(localStorage.getItem(READ_KEY)) || [])]; } catch { return readHere; } };
function markRead(id) {
  readHere = [...readHere, id].slice(-20);
  try { localStorage.setItem(READ_KEY, JSON.stringify([...new Set(readFailures())].slice(-20))); } catch { /* private mode */ }
}

function seedRemoteSessions() {
  for (const [id, v] of Object.entries(state.remotes.sessions || {})) {
    const s = state.sessions[id];
    const tool = TOOL_OF_METHOD[v.method];
    // One that could not be prepared stays listed until it is read: nothing
    // else says why it is missing. Nor what became of an update.
    const failed = v.state === "failed" && !readFailures().includes(v.id)
      && (tool === "update" || tool === "create" && !state.remotes.remotes.some((r) => r.id === id));
    if (past.has(v.id)) continue;
    if ((!s || s.id !== v.id) && (v.state === "running" || failed)) {
      putSession(id, {
        id: v.id, state: v.state, tool, title: v.title, site: v.site, cli: v.cli, method: v.method, input: v.input,
        url: v.url, code: v.code, prompt: v.prompt, error: v.error,
      });
    } else if (s && s.id === v.id) {
      s.tool = tool; // started elsewhere: its first event does not say what it is
      s.site = v.site || s.site;
      s.cli ||= v.cli;
      s.title ||= v.title;
      s.method ||= v.method;
      if (!tool) s.input = v.input;
      s.url ||= v.url;
      s.code ||= v.code;
      s.prompt ||= v.prompt;
      s.error = v.error;
      if (s.state === "running") s.state = v.state;
    } else {
      endedElsewhere(id, v.id);
    }
  }
  // A setup that ended leaves the list, unless it is the last word of its
  // agent, and a failure at that, or is on screen.
  for (const [id, s] of Object.entries(state.sessions)) {
    const v = state.remotes.sessions?.[id];
    if (s.tool === "create" && s.state !== "running" && state.remote !== id && (!v || v.id !== s.id || v.state === "succeeded")) delete state.sessions[id];
  }
}

/* ---------- wording ---------- */

// One name per idea, the same on every screen.
const SEES = {
  host: "the whole server",
  container: "only its project",
  microvm: "only its project",
  fence: "only its project",
  kubernetes: "only its project",
};

const sees = (place) => SEES[place] || SEES.host;
const asks = (access) => (access === "full" ? "never asks" : "asks first");
const capital = (t) => t[0].toUpperCase() + t.slice(1);
// onlyPlace: hauth has one place to run agents in, so naming it says nothing.
const onlyPlace = (r) => state.remotes.one_place && !isolated(r);

const noCLI = (r) => `${NAMES[r.harness]} is missing or damaged`;

const DOING = { start: "Starting…", restart: "Restarting…", stop: "Stopping…", remove: "Removing…" };
const doingOf = (r) => state.doing[r.id] || (r.stopping ? DOING.stop : "");

// remoteStatus is the one word that matters, and how much it matters.
function remoteStatus(r) {
  const s = state.sessions[r.id];
  if (s && s.state === "running" && s.tool === "create") return ["Setting up…", "busy"];
  if (s && s.state === "running" && !s.tool) return ["Signing in…", "busy"];
  if (s && s.state === "running" && s.tool === "update") return ["Updating…", "busy"];
  if (doingOf(r)) return [doingOf(r), "busy"];
  if (r.state === "stopped") return ["Stopped", "off"];
  if (waitsForLogin(r)) return ["Needs sign-in", "wait"];
  if (r.asks_consent) return ["Needs your OK", "wait"];
  if (r.starting) return ["Starting…", "busy"];
  if (r.offline) return ["Reconnecting…", "busy"];
  if (r.state === "running") return endsSoon(r) ? [`Sign in before ${shortDate(r.login_ends_at)}`, "wait"] : ["Ready", "ok"];
  return ["Failing", "bad"];
}

/* ---------- home ---------- */

const loginOf = (r) => (sharesLogin(r) ? "shared" : isolated(r) ? r.id : r.harness);

// waitingGroups are the sign-ins agents wait for. Several agents often wait for
// the same one.
function waitingGroups() {
  const groups = new Map();
  for (const r of state.remotes.remotes) {
    if (!waitsForLogin(r)) continue;
    const key = loginOf(r);
    if (!groups.has(key)) groups.set(key, []);
    groups.get(key).push(r);
  }
  return [...groups.values()];
}

function signInTo(r) {
  if (!isolated(r)) {
    state.goBack = () => openRemote(r.id);
    return signInOnServer(r.harness);
  }
  if (state.remote !== r.id) openRemote(r.id);
  return state.sessions[r.id] && state.sessions[r.id].state === "running" ? undefined : remoteSession(r, "login");
}

// forWhom names the agents that wait for a sign-in.
function forWhom(group) {
  if (group[0].harness !== "claude") return "Your agent is waiting for it.";
  const names = group.map((r) => r.name);
  return `For ${names.length > 3 ? `${names.slice(0, 2).join(", ")} and ${names.length - 2} more` : names.join(", ")}`;
}

// whichLogin tells two sign-ins to the same vendor apart.
function whichLogin(group) {
  if (group[0].place === "kubernetes") return "In a cluster";
  if (!isolated(group[0])) return group.length > 1 ? "See the whole server" : "Sees the whole server";
  return group.length > 1 ? "See only their project" : "Sees only its project";
}

function renderNextStep() {
  nextStepEl.textContent = "";
  const groups = waitingGroups();
  for (const group of groups) {
    const who = NAMES[group[0].harness];
    const twice = groups.filter((g) => g[0].harness === group[0].harness).length > 1;
    const box = el("div", "callout");
    const text = el("div");
    text.append(el("h2", null, `Sign in to ${who}`),
      el("p", null, forWhom(group)));
    if (twice) text.append(el("p", null, whichLogin(group)));
    const started = group.find((r) => state.sessions[r.id] && state.sessions[r.id].state === "running" && !state.sessions[r.id].tool);
    const go = actionBtn(started ? "Continue" : "Sign in", "primary", () => signInTo(started || group[0]));
    go.dataset.key = `sign-in ${loginOf(group[0])}`;
    box.append(text, go);
    nextStepEl.append(box);
  }
  const asking = state.remotes.remotes.filter((r) => r.asks_consent && !waitsForLogin(r));
  if (asking.length) {
    const box = el("div", "callout");
    const text = el("div");
    text.append(el("h2", null, "Allow Remote Control"), el("p", null, CONSENT));
    box.append(text, actionBtn("Allow", "primary", () => allow(asking)));
    nextStepEl.append(box);
  }
  if (!state.remotes.remotes.length && !pendingAgents().length) {
    const box = el("div", "welcome");
    const steps = el("ol", "plain-steps");
    steps.append(el("li", null, "Pick a project on this server, GitHub or GitLab."),
      el("li", null, "Sign in to Claude once."),
      el("li", null, "Talk to your agent from the Claude app, wherever you are."));
    box.append(el("h2", null, "Put an agent to work on a project"), steps);
    nextStepEl.append(box);
  }
}

const CONSENT = "Claude asks once. It lets you use your agents from claude.ai and the Claude app.";

// allow answers for each login that Claude asks about.
async function allow(agents) {
  const logins = new Map(agents.map((r) => [sharesLogin(r) ? "shared" : r.place === "kubernetes" ? r.id : "server", r]));
  for (const r of logins.values()) await api(`/api/remotes/${r.id}/allow`);
  await refreshRemotes();
}

// pendingAgents are being set up, and not on record yet.
function pendingAgents() {
  return Object.entries(state.sessions)
    .filter(([id, s]) => s.tool === "create" && s.state !== "canceled" && !state.remotes.remotes.some((r) => r.id === id))
    .map(([id, s]) => ({ id, name: NAMES[id] || s.title || id.replace(/^claude-|-[0-9a-f]+$/g, ""), failed: s.state === "failed", why: s.error, ready: s.state === "succeeded" }));
}

// parentName is the agent that started this one, if one did.
function parentName(r) {
  if (!r.parent) return "";
  const p = state.remotes.remotes.find((x) => x.id === r.parent);
  return p ? p.name : "an agent since removed";
}

function agentRow(id, name, about, [word, tone]) {
  const row = el("button", "row");
  row.type = "button";
  row.dataset.key = id;
  const label = el("span", "name", name);
  if (about) label.append(el("span", "account", about));
  row.append(label, el("span", `status ${tone}`, word), icon("chevron"));
  row.addEventListener("click", () => openRemote(id, row));
  return row;
}

function renderRemotes() {
  if (!state.remotes.sessions) return; // not loaded yet
  const { unavailable, one_place: onePlace } = state.remotes;
  const available = !unavailable;
  $("#loading").hidden = true;
  accountsEl.hidden = false;
  remotesEl.hidden = !available;
  $("#no-agents").hidden = available;
  $("#no-agents").textContent = available ? "" : `No agents here: ${unavailable}.`;
  accountsEl.classList.toggle("alone", !available);
  $("#accounts-title").textContent = onePlace ? "Accounts" : "Other accounts on the server";
  $("#accounts-about").textContent = onePlace ? "For your agents and your terminal" : "For your terminal, and for agents that see the whole server";
  const host = (available && state.remotes.host) || "";
  $("#where").textContent = host === "hauth" ? "" : host;
  const newer = state.remotes.newer;
  $("#newer").hidden = !newer;
  if (newer) {
    $("#newer").textContent = `${newer} is out`;
    $("#newer").href = `https://github.com/aslafy-z/hauth/releases/tag/v${newer}`;
  }
  const { unkept } = state.remotes;
  $("#unkept").hidden = !unkept;
  $("#unkept-volume").textContent = `-v hauth:${unkept}`;
  nextStepEl.textContent = "";
  sharedEl.hidden = true;
  if (!available) { accountsEl.open = true; return; }
  renderNextStep();

  remoteListEl.textContent = "";
  // What needs its owner comes first, what was stopped last.
  const rank = { wait: 0, bad: 0, off: 2 };
  const agents = state.remotes.remotes.map((r) => ({ r, status: remoteStatus(r) }))
    .sort((a, b) => (rank[a.status[1]] ?? 1) - (rank[b.status[1]] ?? 1) || a.r.name.localeCompare(b.r.name, undefined, { numeric: true }));
  const setups = pendingAgents();
  for (const p of setups) {
    remoteListEl.append(agentRow(p.id, p.name, p.failed && p.why && capital(p.why), p.failed ? ["Setup failed", "bad"] : ["Setting up…", "busy"]));
  }
  const waiting = agents.filter(({ status }) => rank[status[1]] === 0).length + setups.filter((p) => p.failed).length;
  const total = agents.length + setups.length;
  $("#remotes-count").textContent = total > 1 ? `${total}${waiting ? ` · ${waiting} need${waiting > 1 ? "" : "s"} you` : ""}` : "";
  for (const { r, status } of agents) {
    // What limits it goes without saying; what does not is worth a word. A
    // broken agent says why.
    let about = r.harness === "claude" ? capital(`${isolated(r) || onlyPlace(r) ? "" : "sees the whole server, "}${asks(r.access)}`) : "All projects of this server";
    if (r.parent) about += `, started by ${parentName(r)}`;
    if (status[1] === "bad" && r.why) about = r.needs_cli ? noCLI(r) : r.why;
    remoteListEl.append(agentRow(r.id, nameOfAgent(r), about, status));
  }
  const none = !remoteListEl.childElementCount;
  remoteListEl.hidden = none;
  $("#remotes-title").hidden = none;
  $("#new-agent").classList.toggle("primary", none);

  const alerts = $("#alerts");
  alerts.hidden = !state.remotes.remotes.length;
  alerts.textContent = "";
  const phone = el("button", "row");
  phone.type = "button";
  const label = el("span", "name", "Alerts on your phone");
  label.append(el("span", "account", "When an agent needs you"));
  phone.append(label, el("span", `status ${state.remotes.alerts ? "ok" : "off"}`, state.remotes.alerts ? "On" : "Off"), icon("chevron"));
  phone.addEventListener("click", () => openAlerts(phone));
  alerts.append(phone);

  // Any of them can sign in for all: the one that already does, or else one
  // that nobody is busy with.
  const taken = ({ id }) => { const s = state.sessions[id]; return !s || s.state !== "running" ? 1 : s.tool ? 2 : 0; };
  const first = state.remotes.remotes.filter(sharesLogin).sort((a, b) => taken(a) - taken(b))[0];
  if (!first) return;
  sharedEl.hidden = false;
  sharedListEl.textContent = "";
  const shared = state.remotes.shared || {};
  // to is the site of the account, nothing for Claude.
  const account = (name, about, on, soon, to, off = "Not signed in") => {
    const start = async () => {
      if (to && !mayPush(first, to)) return;
      // Nobody asked for the sheet of that agent: a page of its own, then back
      // to the list.
      showSheet("new", row);
      sheetName.textContent = `Sign in to ${name}`;
      const wait = waitNote("Getting the link…");
      sheetBody.replaceChildren(wait);
      state.goBack = closeSheet;
      const here = stay();
      let failed;
      try { await remoteSession(first, to ? "site" : "login", to); } catch (err) { failed = err; }
      if (here() && wait.isConnected) closeSheet();
      if (failed) toastError(failed);
    };
    const row = el("button", "row");
    row.type = "button";
    const label = el("span", "name", name);
    label.append(el("span", "account", about));
    row.append(label, el("span", `status ${soon ? "wait" : on ? "ok" : "off"}`, soon || (on ? "Signed in" : off)), icon("chevron"));
    row.addEventListener("click", () => (on ? openAccount(first, name, to, start, row) : start()));
    sharedListEl.append(row);
  };
  account("Claude", "One sign-in for all of them", shared.claude, endsSoon({ login_ends_at: shared.claude_ends_at }) && shared.claude ? `Before ${shortDate(shared.claude_ends_at)}` : "");
  const sites = shared.sites || [];
  for (const [cli, host] of Object.entries(SITES)) {
    const on = sites.find((s) => s.host === host);
    account(NAMES[cli], on ? on.account || "Signed in" : "Optional, so that they can push", !!on, "", { cli, host }, "Off");
  }
  for (const s of sites) {
    if (!Object.values(SITES).includes(s.host)) account(s.host, s.account || NAMES[s.cli], true, "", { cli: s.cli, host: s.host });
  }
  const more = el("button", "row more");
  more.type = "button";
  const site = el("span", "name", ADD_SITE);
  site.append(el("span", "account", OWN_SITES));
  more.append(site, el("span"), icon("chevron"));
  more.addEventListener("click", () => ownSite(first, more, closeSheet));
  sharedListEl.append(more);
}

// openAccount is the sheet of an account that agents share, reached through r.
function openAccount(r, name, to, signIn, focusOrigin) {
  showSheet("new", focusOrigin); // not redrawn: it has no news to show
  sheetName.textContent = name;
  sheetBody.textContent = "";
  const { shared } = state.remotes;
  const ends = to ? "" : shared.claude_ends_at;
  const head = el("div", "state-head");
  head.append(el("span", `status ${ends && endsSoon({ login_ends_at: ends }) ? "wait" : "ok"}`, "Signed in"));
  const users = state.remotes.remotes.filter(sharesLogin).map(nameOfAgent).join(", ");
  const menu = el("div", "menu");
  menu.append(menuItem("Sign in again", "Or with another account. Agents at work use it once restarted.", signIn),
    menuItem("Sign out", to ? "Your agents can no longer push there" : "Your agents stop", async () => {
      if (!confirm(`Sign out of ${name}?\n\n${to ? "These agents can no longer push there" : "These agents stop working"}: ${users}.`)) return;
      const here = stay();
      await api(`/api/remotes/${r.id}/logout`, to || {});
      if (here()) closeSheet();
      await refreshRemotes();
    }, "danger"));
  sheetBody.append(head, el("p", "hint", "For your agents that see only their project."),
    facts([["Account", to && shared.sites.find((s) => s.host === to.host)?.account],
      ["Valid until", ends && new Date(ends).toLocaleString("en-GB", { dateStyle: "medium", timeStyle: "short" })]]), menu);
}

const ADD_SITE = "Add a site";
const OWN_SITES = "GitLab Self-Managed or GitHub Enterprise";

// mayPush asks before the agents that share r's login get one more account.
function mayPush(r, to) {
  const host = siteHost(to.cli, to.host);
  const known = (state.remotes.shared?.sites || []).some((s) => s.host === host);
  return known && sharesLogin(r) || confirm(`Your agents will be able to do anything you can on ${siteName(host)}.\n\nTo limit them, sign in with an access token that has fewer rights.`);
}

async function signInToSite(r, to) {
  if (mayPush(r, to)) await remoteSession(r, "site", to);
}

function ownSite(r, focusOrigin, goBack = null) {
  showSheet("new", focusOrigin);
  addressForm(["glab", "gh"], (to) => { state.goBack = goBack; return signInToSite(r, to); });
}

// topicOf reads the address of an ntfy topic, null for anything else.
function topicOf(address) {
  let u;
  try { u = new URL(address); } catch { return null; }
  const name = u.pathname.slice(1);
  if (!/^https?:$/.test(u.protocol) || !/^[-_A-Za-z0-9]{1,64}$/.test(name)) return null;
  return { host: u.host, name, secure: u.protocol === "https:" };
}

// openAlerts sets where hauth writes when an agent needs its owner. Saving
// sends a first alert, which proves the address.
async function openAlerts(focusOrigin) {
  showSheet("new", focusOrigin); // "new" keeps background refreshes from redrawing the form
  sheetName.textContent = "Alerts on your phone";
  const wait = waitNote("Loading…", "late");
  sheetBody.replaceChildren(wait);
  let now;
  try {
    const res = letIn(await fetch("/api/alerts", { signal: within(30000) }));
    if (res.ok) now = (await res.json()).address;
  } catch { /* the network */ }
  if (!wait.isConnected || state.remote !== "new") return;
  if (now === undefined) {
    // An empty form would replace the address without showing it.
    closeSheet();
    toastError("Could not read the address of your alerts. Try again.");
    return;
  }
  wait.remove();
  const form = el("form", "remote-form");
  form.append(el("p", "hint", "When an agent needs you, keeps failing, or ends a long setup. Alerts name the agent, never what it does."));
  const steps = el("ol", "how-to");
  const subscribe = el("li");
  steps.append(el("li", null, "Install the ntfy app on your phone."), subscribe, el("li", null, now ? "Save here: a test alert arrives." : "Turn alerts on here: a first one arrives."));
  const address = textInput("alerts-address", "https://ntfy.sh/my-topic");
  address.inputMode = "url";
  address.required = true;
  // Installing the app takes a while: the topic subscribed to there must still
  // be the one proposed here after a reload.
  const kept = "hauth.topic";
  let topic;
  try { topic = localStorage.getItem(kept); } catch { /* private mode */ }
  if (!topic) {
    topic = `https://ntfy.sh/hauth-${[...crypto.getRandomValues(new Uint8Array(12))].map((b) => (b % 36).toString(36)).join("")}`;
    try { localStorage.setItem(kept, topic); } catch { /* private mode */ }
  }
  address.value = now || topic;
  // The app takes the name of a topic, not its address.
  const drawTopic = () => {
    const at = topicOf(address.value.trim());
    subscribe.textContent = at ? `In the app, subscribe to this topic${at.host === "ntfy.sh" ? "" : ` on ${at.host}`}:` : "In the app, subscribe to the topic below.";
    if (!at) return;
    if (/Android/.test(navigator.userAgent)) {
      const open = el("a", "btn wide", "Open in the ntfy app");
      open.href = `ntfy://${at.host}/${at.name}${at.secure ? "" : "?secure=false"}`;
      subscribe.append(open);
    }
    subscribe.append(copyButton(at.name));
  };
  address.addEventListener("input", drawTopic);
  drawTopic();
  const go = el("button", "btn primary wide", now ? "Save and send a test" : "Turn on");
  go.type = "submit";
  form.append(steps, field("Address of the topic", address, "Anyone who knows it can read your alerts. Your own ntfy server works too."), go);
  const set = async (to) => {
    const here = stay();
    try {
      await api("/api/alerts", { address: to });
      await refreshRemotes();
      if (here()) closeSheet();
    } catch (err) { toastError(err); }
  };
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    go.disabled = true;
    await set(address.value.trim());
    go.disabled = false;
  });
  if (now) form.append(actionBtn("Turn off", "wide", () => set("")));
  sheetBody.append(form);
}

$("#new-agent").addEventListener("click", (e) => openRemote("new", e.currentTarget));

function showSheet(id, focusOrigin) {
  closeTerm();
  state.selected = null;
  state.remote = id;
  if (focusOrigin) state.returnFocus = focusOrigin;
  setSheetOpen(true);
  $("#sheet-close").focus({ preventScroll: true });
}

function openRemote(id, focusOrigin) {
  showSheet(id, focusOrigin);
  // A terminal goes on when the sheet closes. It is one of the things to do
  // with an agent, not in the way of the others.
  const s = state.sessions[id];
  if (s?.tool === "shell" && s.state === "running") s.aside = true;
  if (id === "new") renderRemoteForm(); else renderRemoteSheet();
}

/* ---------- one agent ---------- */

function renderRemoteSheet() {
  const id = state.remote;
  const r = state.remotes.remotes.find((x) => x.id === id);
  if (state.sessions[id]?.aside && state.sessions[id].state !== "running") dropSession(id);
  const open = state.sessions[id];
  const s = open?.aside ? undefined : open; // what takes the sheet
  if (!r && !s) { closeSheet(); return; }
  const name = r ? nameOfAgent(r) : s.title || "New agent";
  sheetName.textContent = s && !s.tool ? `Sign in to ${s.site ? siteName(s.site) : r ? NAMES[r.harness] : "Claude"}` : name;
  if (s) { renderFlow({ name: id, synced: false }, s); return; }
  closeTerm();
  sheetBody.textContent = "";

  const [word, tone] = remoteStatus(r);
  const doing = doingOf(r);
  const waiting = !doing && waitsForLogin(r);
  const head = el("div", "state-head");
  head.append(el("span", `status ${tone}`, waiting ? "Waiting for you to sign in" : word));
  sheetBody.append(head);

  if (doing) {
    sheetBody.append(el("p", "hint", doing === DOING.start ? "It takes a few seconds." : "It can take half a minute."));
  } else if (waiting) {
    sheetBody.append(el("p", "hint", sharesLogin(r)
      ? "One sign-in is enough for all agents that see only their project."
      : isolated(r) ? "An agent in a cluster has its own sign-in." : `It uses the ${NAMES[r.harness]} account of the server.`),
      actionBtn(`Sign in to ${NAMES[r.harness]}`, "primary wide", () => signInTo(r)));
  } else if (r.asks_consent) {
    sheetBody.append(el("p", "hint", CONSENT),
      actionBtn("Allow Remote Control", "primary wide", () => allow([r])));
  } else if (r.starting) {
    sheetBody.append(el("p", "hint", Date.now() - new Date(r.since) > 30000 ? "This can take a few minutes." : "It takes a few seconds."));
  } else if (r.state === "running") {
    if (endsSoon(r)) {
      sheetBody.append(el("p", "hint", "After that date, your agents stop until you sign in again."),
        actionBtn("Sign in again", "primary wide", () => remoteSession(r, "login")));
    }
    if (r.offline) sheetBody.append(el("p", "hint", "It lost its connection to Claude, and tries again by itself."));
    talk(r);
  } else if (r.state === "stopped") {
    sheetBody.append(actionBtn("Start", "primary wide", () => turn(r, "start")));
  } else if (r.needs_cli) {
    sheetBody.append(el("p", "hint", `${noCLI(r)} on this server.`),
      actionBtn(`Install ${NAMES[r.harness]} again`, "primary wide", () => remoteSession(r, "update")));
  } else {
    const log = folded(r.log || []).join("\n");
    if (r.why) sheetBody.append(el("p", "why", capital(r.why)));
    sheetBody.append(actionBtn("Try now", "primary wide", () => during(r, DOING.start, async () => {
        await api(`/api/remotes/${r.id}/restart`);
        // One that fails at once would seem to have done nothing.
        await new Promise((done) => setTimeout(done, 1200));
      })), el("p", "help", "It also starts again by itself."));
    if (log) {
      const shown = state.logOf === r.id;
      const toggle = el("button", "linkish", shown ? "Hide details" : "Show details");
      toggle.type = "button";
      toggle.dataset.key = "log";
      toggle.ariaExpanded = String(shown);
      toggle.addEventListener("click", () => { state.logOf = shown ? "" : r.id; renderOpen(); });
      sheetBody.append(toggle);
      if (shown) {
        const said = el("pre", "log", log);
        sheetBody.append(said);
        said.scrollTop = said.scrollHeight;
      }
    }
  }

  if (r.harness === "claude") {
    sheetBody.append(facts([
      ["Project", r.dir, true],
      ["Read-only", r.read_only && `To let it write: ${r.read_only}`],
      ...(onlyPlace(r) ? [] : [["Sees", capital(sees(r.place))]]),
      ["Runs in", r.cluster ? `Cluster ${r.cluster}` : r.place === "microvm" ? "Its own virtual machine" : ""],
      ["Asks you", r.access === "full" ? "Never" : "Before sensitive actions"],
      ["Starts others", r.starts_agents ? "Yes" : ""],
      ["Started by", parentName(r)],
      ["Claude", r.behind ? `${r.version} at its next start` : r.version || ""],
    ]));
  }

  if (doing) return;
  const menu = el("div", "menu");
  if (r.harness === "claude" && r.place !== "kubernetes") {
    menu.append(menuItem("Change its settings", onlyPlace(r) ? "Name, whether it asks you first" : "Name, what it sees, whether it asks you first", async () => renderChangeForm(r)));
  }
  if (r.url) menu.append(menuItem("Change its address", r.url, async () => renderAddress(r)));
  if (isolated(r)) {
    if (open) menu.append(menuItem("Back to the terminal", "Still open", async () => { open.aside = false; toggleTerm(true); }));
    else menu.append(menuItem("Open a terminal", "Look around or install tools where the agent works", () => remoteSession(r, "shell")));
    if (!sharesLogin(r)) {
      for (const [cli, host] of Object.entries(SITES)) {
        menu.append(menuItem(`Sign in to ${NAMES[cli]}`, "Lets it push code", () => signInToSite(r, { cli, host })));
      }
      menu.append(menuItem(ADD_SITE, OWN_SITES, async () => ownSite(r, state.returnFocus)));
    }
    if (!waiting && r.state !== "running") menu.append(menuItem("Sign in again", "If Claude says the account is not valid", () => remoteSession(r, "login")));
  }
  if (r.version && !r.needs_cli) {
    menu.append(menuItem("Update Claude", r.state === "stopped" ? "For its next start" : r.behind ? "The new version is there: restarts this agent" : r.state === "running" ? "Restarts this agent if there is a newer one" : "Then tries this agent again", () => remoteSession(r, "update")));
  }
  if (r.state === "retrying" || r.state === "failed") {
    if (r.harness === "claude" && !waiting && !r.needs_cli) menu.append(menuItem("Start it in a terminal", "Shows what Claude says, or asks", () => remoteSession(r, "connect")));
  } else if (r.state !== "stopped" && !waiting) {
    menu.append(menuItem("Restart", "Stops what it is doing", () => interrupt(r, "restart")));
  }
  if (r.state !== "stopped") menu.append(menuItem("Stop", "Until you start it again", () => interrupt(r, "stop")));
  const stays = r.harness === "claude" ? "Your project stays" : "Your projects stay";
  menu.append(menuItem("Remove this agent", r.cluster ? "Deletes its copy of the project" : stays, async () => {
    const { claude, sites = [] } = state.remotes.shared || {};
    const kept = sharesLogin(r) && state.remotes.remotes.filter(sharesLogin).length === 1
      ? [...(claude ? ["Claude"] : []), ...sites.map((x) => siteName(x.host))] : [];
    const lost = r.cluster ? "Its copy of the project and its sign-in are deleted from the cluster. Anything not pushed is lost."
      : isolated(r) && r.place !== "fence" ? `${stays}. Tools installed for this agent are lost.` : `${stays}.`;
    const accounts = kept.length ? `\n\nStill signed in, for your next agent: ${kept.join(", ")}. To sign out, do it first.` : "";
    if (!confirm(`Remove ${name}?\n\n${lost}${accounts}`)) return;
    const remove = (how) => during(r, DOING.remove, () => api(`/api/remotes/${r.id}/remove`, how));
    try {
      await remove({});
    } catch (err) {
      if (!err.canForce) throw err;
      if (!confirm(`${err.message}\n\nForget ${name} here all the same? What is left of it stays where it is.`)) return;
      await remove({ force: true });
    }
  }, "danger"));
  sheetBody.append(menu);
}

// folded has each line once, with how many times it came in a row.
function folded(lines) {
  const out = [];
  for (const line of lines) {
    const last = out[out.length - 1];
    if (last && last.line === line) last.n++; else out.push({ line, n: 1 });
  }
  return out.map(({ line, n }) => (n > 1 ? `${line} (${n} times)` : line));
}

// interrupt asks before it ends the work of an agent.
async function interrupt(r, verb) {
  if (r.state === "running" && !confirm(`${capital(verb)} ${nameOfAgent(r)}?\n\nWhat it is doing now is cut short.`)) return;
  await turn(r, verb);
}

// turn starts, stops or restarts an agent.
const turn = (r, verb) => during(r, DOING[verb], () => api(`/api/remotes/${r.id}/${verb}`));

// during runs an action on an agent, and shows it once it lasts long enough to
// be noticed.
async function during(r, word, action) {
  const shown = setTimeout(() => { state.doing[r.id] = word; render(); }, 300);
  try {
    await action();
    await refreshRemotes();
  } catch (err) {
    if (state.remote !== r.id) err.message = `${nameOfAgent(r)}: ${err.message}`; // it shows elsewhere
    throw err;
  } finally {
    clearTimeout(shown);
    delete state.doing[r.id];
    render();
  }
}

// talk says how to reach an agent that runs.
function talk(r) {
  const steps = el("ol", "plain-steps");
  const add = (...lines) => { for (const t of lines) steps.append(el("li", null, t)); };
  if (r.link) {
    const a = el("a", "btn primary wide", "Open in Claude");
    a.href = r.link;
    a.target = "_blank";
    a.rel = "noopener noreferrer";
    sheetBody.append(a, el("p", "help", `Or in the Claude app: Code, then "${r.name}".`));
  } else if (r.harness === "claude") {
    add("Open the Claude app.", "Tap Code.", `Pick "${r.name}".`);
    const a = el("a", "btn wide", "Or open claude.ai/code");
    a.href = "https://claude.ai/code";
    a.target = "_blank";
    a.rel = "noopener noreferrer";
    sheetBody.append(el("h3", null, "Talk to it from your phone"), steps, a);
  } else if (r.harness === "codex") {
    add("Tap the button below to get a pairing code.", "Open the ChatGPT app, then Codex.", "Enter the code.");
    sheetBody.append(el("h3", null, "Talk to it"), steps, actionBtn("Get a pairing code", "primary wide", () => remoteSession(r, "connect")));
  } else if (r.url) {
    sheetBody.append(el("p", "hint", `Open at ${r.url}.`), actionBtn("Pair a phone", "primary wide", () => remoteSession(r, "connect")));
  } else {
    sheetBody.append(el("p", "hint", "Your phone cannot reach it yet."), actionBtn("Set its address", "primary wide", async () => renderAddress(r)));
  }
}

// remoteSession opens a session of an agent; to is the site of a "site" one.
async function remoteSession(r, kind, to = {}) {
  const open = state.sessions[r.id];
  if (open?.tool === "shell" && open.state === "running" && !confirm(`This closes the terminal of ${nameOfAgent(r)}, and ends what runs in it. Go on?`)) return;
  const here = stay();
  const res = await instead(r.id, () => api(`/api/remotes/${r.id}/session/${kind}`, kind === "site" ? to : undefined));
  if (!res) return;
  const tool = kind === "login" || kind === "site" ? undefined : kind;
  putSession(r.id, {
    id: res.session_id, state: "running", tool, cli: to.cli, method: to.method, site: to.cli && siteHost(to.cli, to.host),
    input: kind === "login" ? "code" : to.method === "token" ? "token" : "none",
  });
  setTimeout(refreshRemotes, 900);
  if (!here()) { render(); return; }
  state.remote = r.id;
  if (tool && tool !== "update") toggleTerm(true); else renderOpen();
}

/* ---------- new agents ---------- */

function field(label, control, help) {
  const f = el("div", "field");
  const l = el("label", "k", label);
  if (control.id) l.htmlFor = control.id;
  f.append(l, control);
  if (help) f.append(el("span", "help", help));
  return f;
}

function textInput(id, placeholder) {
  const i = document.createElement("input");
  i.id = id;
  i.placeholder = placeholder;
  i.autocomplete = "off";
  i.autocapitalize = "off";
  i.spellcheck = false;
  return i;
}

// choice is a radio group; options are [value, title, description, off].
function choice(label, options, value, onChange) {
  const g = el("div", "field");
  g.setAttribute("role", "radiogroup");
  g.setAttribute("aria-label", label);
  g.append(el("span", "k", label));
  const all = [];
  for (const [v, title, about, off] of options) {
    const b = el("button", "choice");
    b.type = "button";
    b.setAttribute("role", "radio");
    b.setAttribute("aria-checked", String(v === value));
    b.disabled = !!off;
    const text = el("span");
    text.append(el("span", "title", title), el("span", "about", about));
    b.append(el("span", "radio"), text);
    b.addEventListener("click", () => {
      for (const x of all) x.setAttribute("aria-checked", String(x === b));
      onChange(v);
    });
    all.push(b);
    g.append(b);
  }
  g.addEventListener("keydown", (e) => {
    const step = { ArrowDown: 1, ArrowRight: 1, ArrowUp: -1, ArrowLeft: -1 }[e.key];
    if (!step || e.altKey || e.ctrlKey || e.metaKey) return; // Alt+Left goes back
    e.preventDefault();
    const on = all.filter((b) => !b.disabled);
    const next = on[(on.indexOf(document.activeElement) + step + on.length) % on.length];
    next.focus();
    next.click();
  });
  return g;
}

const projectKey = (p) => p.repo || p.dir;

// repoLink is the address of a repository in one of the ways people copy it:
// the link of any of its pages, or the one for ssh.
function repoLink(text) {
  const ssh = /^(?:ssh:\/\/)?git@([^:/\s]+)(?::\d+\/|[:/])(\S+)$/.exec(text);
  const [, host, path] = /^https:\/\/([^/\s?#]+)\/([^\s?#]+)/.exec(ssh ? `https://${ssh[1]}/${ssh[2]}` : text) || [];
  if (!path) return "";
  const parts = path.split("/-/")[0].split("/").filter(Boolean);
  return `https://${host}/${parts.slice(0, host.toLowerCase() === SITES.gh ? 2 : undefined).join("/")}`;
}

// projectPicker lists what agents could work on; several can be ticked. Its
// search field also takes an address, a folder or the name of a new one. leave
// is called with its text when a sign-in takes its place.
function projectPicker(picked, onChange, text, leave) {
  const box = el("div", "picker");
  const search = textInput("project-search", "Name, folder or link");
  search.type = "search";
  search.value = text;
  const label = el("label", "k", "Which project?");
  label.htmlFor = search.id;
  const list = el("div", "list");
  list.setAttribute("role", "group");
  list.setAttribute("aria-label", "Projects");
  const note = el("p", "help");
  const busyTitle = el("p", "k", "Already have an agent");
  const busyList = el("div", "list");
  box.append(label, search, note, list, busyTitle, busyList);
  let data = null;
  let guess = null;

  const row = (p, about) => {
    const on = picked.has(projectKey(p));
    const b = el("button", "row project");
    b.type = "button";
    b.setAttribute("role", "checkbox");
    b.setAttribute("aria-checked", String(on));
    const name = el("span", "name", p.name);
    name.append(el("span", "account", about));
    b.append(el("span", "tick"), name, el("span", "when", p.updated ? relTime(p.updated) : ""));
    b.addEventListener("click", () => {
      if (picked.has(projectKey(p))) picked.delete(projectKey(p));
      else picked.set(projectKey(p), { ...p, about });
      // A typed project moves to the top of the list, and the field is free for
      // the next one.
      if (p.typed) search.value = "";
      guess = null;
      onChange(null);
      draw();
    });
    return b;
  };
  const busyRow = (p, r) => {
    const b = el("button", "row");
    b.type = "button";
    b.append(el("span", "name", p.name), el("span"), icon("chevron"));
    b.addEventListener("click", () => openRemote(r.id));
    return b;
  };

  // "projects/shop" reads as shop, in ~/projects.
  const local = (p) => {
    const cut = p.name.lastIndexOf("/");
    return { ...p, name: p.name.slice(cut + 1), about: `${p.read_only ? "Read-only" : "On this server"}, in ~${cut > 0 ? `/${p.name.slice(0, cut)}` : ""}` };
  };

  const draw = () => {
    const top = list.scrollTop;
    list.textContent = "";
    const text = search.value.trim();
    const words = text.toLowerCase().split(/\s+/).filter(Boolean);
    const match = (p) => words.every((w) => p.name.toLowerCase().includes(w));
    const seen = new Map();
    const put = (p, about) => {
      if (seen.has(projectKey(p))) return;
      seen.set(projectKey(p), p);
      list.append(row(p, about));
    };
    const agentOf = (p) => state.remotes.remotes.find((x) => x.harness === "claude" && x.dir === p.dir);
    // A plain name is a folder of ~/projects; a path is taken as it is.
    const path = text.replace(/\/+$/, "");
    const dir = !path || path === "~" ? "" : /^(~\/|\/)/.test(path) ? path : path.includes("/") ? `~/${path}` : `~/projects/${path}`;
    const is = (test) => (p) => test(p.dir) || test(`~/${p.name}`);
    const typed = is((d) => d === dir);
    const here = data ? data.folders.filter((p) => match(p) || typed(p)) : [];
    const busy = here.filter(agentOf);
    // What is typed leads to one project only: no need to tick it. A new name
    // may be the beginning of one that has an agent.
    const guessed = () => {
      let only = text && !picked.size && seen.size === 1 && data && !data.partial ? [...seen.values()][0] : null;
      if (only && only.typed && !only.repo && busy.length) only = null;
      if ((only && projectKey(only)) === (guess && projectKey(guess))) return;
      guess = only;
      onChange(guess);
    };
    for (const p of picked.values()) if (p.typed) put(p, p.about);
    const link = repoLink(text);
    if (link) put({ name: link.split("/").pop().replace(/\.git$/, ""), repo: link, typed: true }, "Will be downloaded from this link");
    if (!data) { note.textContent = "Looking for your projects…"; guessed(); return; }
    for (const p of here.filter((p) => !agentOf(p)).map(local)) put(p, p.about);
    for (const p of data.online.filter(match)) put(p, `On ${siteName(p.host)}${p.private ? ", private" : ""}`);
    if (dir && !link && !/:\/\//.test(text) && !data.folders.some(typed)) {
      const cut = dir.lastIndexOf("/");
      const holds = data.folders.filter(is((d) => d.startsWith(`${dir}/`))).length;
      const where = dir.slice(0, cut) || "/";
      put({ name: dir.slice(cut + 1), dir, typed: true }, holds ? `One agent for the ${holds > 1 ? `${holds} projects` : "project"} in it`
        : path.includes("/") ? `In ${where}, created if missing` : `New project in ${where}`);
    }
    guessed();
    busyList.replaceChildren(...busy.map((p) => busyRow(local(p), agentOf(p))));
    busyTitle.hidden = busyList.hidden = !busy.length;
    note.textContent = data.error || (data.partial ? "Looking for your online projects…" : text || list.childElementCount || busy.length ? "Pick one or more, or type a new name to create a project." : "No project here yet. Type a name to create one.");
    // One tap each until there is one; then a single line for the others.
    const back = (go) => () => { leave(text); state.goBack = () => openRemote("new"); return go(); };
    const own = (to) => signInAt(view(to.cli), to);
    const connect = (title, about, go) => {
      const b = el("button", "row project");
      b.type = "button";
      const name = el("span", "name", title);
      name.append(el("span", "account", about));
      b.append(el("span"), name, icon("chevron"));
      b.addEventListener("click", go);
      list.append(b);
    };
    if (data.sites && !text) {
      const missing = Object.entries(SITES).filter(([, host]) => !data.sites.some((s) => s.host === host)).map(([cli]) => cli);
      if (data.sites.length) {
        connect(ADD_SITE, missing.length ? `${missing.map((cli) => NAMES[cli]).join(", ")} or your own server` : OWN_SITES,
          back(() => addressForm(["glab", "gh"], own, missing.map((cli) => [NAMES[cli], () => signInOnServer(cli)]))));
      } else {
        for (const cli of missing) connect(`Show my ${NAMES[cli]} projects`, view(cli)?.can_install ? `Installs ${cli} on the server, then signs in` : `Sign in to ${NAMES[cli]} on the server`, back(() => signInOnServer(cli)));
        connect(ADD_SITE, OWN_SITES, back(() => addressForm(["glab", "gh"], own)));
      }
    }
    list.hidden = !list.childElementCount;
    list.classList.toggle("unticked", !list.querySelector(".tick"));
    list.scrollTop = top;
  };
  search.addEventListener("input", draw);
  search.addEventListener("keydown", (e) => {
    if (e.key !== "Enter") return;
    e.preventDefault();
    const first = list.querySelector('[aria-checked="false"]');
    if (first && search.value.trim()) first.click();
  });
  draw();
  const read = (address) => fetch(address).then(letIn).then((res) => {
    if (!res.ok) throw new Error(res.statusText);
    return res.json();
  });
  // The folders of the server do not wait for the sites.
  read("/api/projects?only=folders").then((v) => { if (!data) { data = { ...v, partial: v.sites.length > 0 }; draw(); } }).catch(() => {});
  read("/api/projects").then((v) => { data = v; state.clusters = v.clusters || []; draw(); }).catch(() => {
    data = { folders: data?.folders || [], online: [], error: "Could not list your projects. Paste a link, or type a folder starting with ~/." };
    draw();
  });
  return box;
}

// settingsFields edits what an agent sees and may do, in req.
function settingsFields(req, clusters, onChange, canParent = true) {
  const box = el("div");
  let wish = req.access; // what was chosen, whatever the place allows
  const { no_container: noContainer, no_microvm: noMicroVM, fence } = state.remotes;
  const places = [
    fence || req.place === "fence"
      ? ["fence", "Only its project", fence ? "Recommended. The rest of the server is out of reach, and so is sudo." : "Not available any more: `hauth doctor` says why.", !fence]
      : ["container", "Only its project", noContainer ? `Not available: ${noContainer}` : "Recommended. The rest of the server is out of reach.", noContainer],
    ["host", "The whole server", `All your files, tools and accounts.${signedOut("claude") ? " Needs a sign-in of its own." : ""}`],
  ];
  if (!noMicroVM || req.place === "microvm") places.push(["microvm", "Only its project, better protected", "Inside its own small virtual machine. Experimental.", false]);
  if (clusters.length) places.push(["kubernetes", "Only its project, in a Kubernetes cluster", "Goes on when this server is off. Online projects only. Experimental.", false]);
  const parentBox = check("Can start other agents", "On any of your projects, here or online. Five at most, no more rights than it has.", req.starts_agents, (on) => { req.starts_agents = on; });
  const drawParent = () => {
    parentBox.hidden = req.place !== "container";
    if (parentBox.hidden) parentBox.querySelector("input").checked = req.starts_agents = false;
  };
  drawParent();
  const accessBox = el("div");
  const clusterBox = el("div");
  const drawAccess = () => accessBox.replaceChildren(choice("Does it ask you first?", [
    ["full", "Never asks", isolated(req) ? "It can delete this project's files, or push, without asking." : "Risky here: it can delete anything without asking."],
    ["ask", "Asks first", "You approve sensitive actions on your phone."],
  ], req.access, (v) => { req.access = wish = v; onChange(); }));
  const drawCluster = () => {
    clusterBox.textContent = "";
    if (req.place !== "kubernetes") return;
    const cluster = document.createElement("select");
    cluster.id = "remote-cluster";
    cluster.append(...clusters.map((c) => new Option(c, c)));
    req.context = cluster.value = req.context || clusters[0];
    cluster.addEventListener("change", () => { req.context = cluster.value; });
    const namespace = textInput("remote-namespace", "default");
    namespace.value = req.namespace;
    namespace.addEventListener("input", () => { req.namespace = namespace.value.trim(); });
    clusterBox.append(field("Cluster", cluster), field("Namespace", namespace));
  };
  if (!onlyPlace(req)) {
    box.append(choice("What can it see?", places, req.place, (v) => {
      req.place = v;
      // Never asking is not carried over to the whole server.
      req.access = isolated(req) ? wish : "ask";
      drawAccess(); drawCluster(); drawParent(); onChange();
    }), clusterBox);
  }
  box.append(accessBox);
  drawAccess(); drawCluster();
  if (canParent) box.append(parentBox);
  return box;
}

// check is a box to tick, with what it means below.
function check(title, about, on, onChange) {
  const l = el("label", "check");
  const input = document.createElement("input");
  input.type = "checkbox";
  input.checked = !!on;
  input.addEventListener("change", () => onChange(input.checked));
  const text = el("span");
  text.append(el("span", "title", title), el("span", "about", about));
  l.append(input, text);
  return l;
}

// riskBox asks for an explicit yes before an agent gets everything.
function riskBox() {
  const l = el("label", "check");
  const input = document.createElement("input");
  input.type = "checkbox";
  l.append(input, el("span", null, "I accept that it can read, change and delete everything I can on this server, without asking."));
  return { row: l, ok: () => input.checked };
}

const risky = (req) => req.place === "host" && req.access === "full";
const RISK_ERROR = "Tick the box first: this agent could change anything on the server.";

// renderChangeForm changes an agent that exists.
function renderChangeForm(r) {
  startForm(r.name);
  const req = { place: r.place || "host", access: r.access || "ask", starts_agents: !!r.starts_agents };
  const form = el("form", "remote-form");
  const name = textInput("remote-name", r.name);
  name.value = r.name;
  const foot = el("div", "sheet-foot");
  const risk = riskBox();
  const stopped = r.state === "stopped";
  const go = el("button", "btn primary wide", stopped ? "Save" : "Save and restart");
  go.type = "submit";
  const draw = () => foot.replaceChildren(...(risky(req) ? [risk.row] : []), go, el("p", "help", [stopped ? "It stays stopped." : "It stops what it is doing.", isolated(r) && r.place !== "fence" && "What it installed with apt goes; its project and home stay."].filter(Boolean).join(" ")));
  form.append(field("Name", name), settingsFields(req, [], draw, !r.parent), foot);
  draw();
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    if (risky(req) && !risk.ok()) { toastError(RISK_ERROR); return; }
    go.disabled = true;
    const here = stay();
    try {
      const res = await api("/api/remotes", { change: true, harness: "claude", dir: r.dir, name: name.value.trim(), place: req.place, access: req.access, starts_agents: req.starts_agents, trust_folder: true });
      if (res.session_id) putSession(res.id, { id: res.session_id, state: "running", tool: "create", input: "none", title: r.name });
      if (here()) state.remote = res.id;
      await refreshRemotes();
    } catch (err) { toastError(err); }
    go.disabled = false;
  });
  sheetBody.append(form);
}

// addressField is where a phone reaches opencode.
function addressField(value = "") {
  const url = textInput("remote-url", "https://my-server.my-tailnet.ts.net:8443");
  url.type = "url";
  url.value = value;
  return { url, row: field("Address for your phone", url, "Where you make port 4096 of the server reachable, for example with `tailscale serve`.") };
}

// renderAddress sets the address of an opencode that exists.
function renderAddress(r) {
  startForm(nameOfAgent(r));
  const form = el("form", "remote-form");
  const { url, row } = addressField(r.url);
  url.required = true;
  const go = el("button", "btn primary wide", r.state === "stopped" ? "Save" : "Save and restart");
  go.type = "submit";
  form.append(row, go);
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    go.disabled = true;
    const here = stay();
    try {
      const res = await api("/api/remotes", { change: true, harness: r.harness, url: url.value.trim() });
      if (here()) state.remote = res.id;
      await refreshRemotes();
    } catch (err) { toastError(err); }
    go.disabled = false;
  });
  sheetBody.append(form);
  url.focus({ preventScroll: true });
}

// lastSettings are those of the agent added or changed last, on any device.
function lastSettings() {
  const last = state.remotes.remotes.filter((r) => r.harness === "claude" && r.place !== "kubernetes")
    .sort((a, b) => new Date(b.changed_at || 0) - new Date(a.changed_at || 0))[0];
  const { fence, no_container: noContainer, no_microvm: noMicroVM } = state.remotes;
  const off = { container: noContainer, microvm: noMicroVM, fence: !fence };
  if (last && !off[last.place]) return { place: last.place || "host", access: last.access || "ask" };
  if (off.container && off.fence) return { place: "host", access: "ask" };
  return { place: off.container ? "fence" : "container", access: "full" };
}

// draft is a form that a sign-in took the place of, for the next time it opens:
// { picked, req, text }.
let draft = null;

function renderRemoteForm(from = draft || {}) {
  draft = null;
  startForm("New agent");
  const req = from.req || { ...lastSettings(), context: "", namespace: "" };
  const picked = from.picked || new Map();
  let typed = null; // the one project that the typed text leads to
  let settingsOpen = false;

  const chosen = () => (picked.size || !typed ? [...picked.values()] : [typed]);

  const form = el("form", "remote-form");
  const main = el("div");
  const foot = el("div", "sheet-foot");
  const risk = riskBox();
  const picker = projectPicker(picked, (guess) => { typed = guess; drawFoot(); }, from.text || "", (text) => { draft = { picked, req, text }; });

  const others = el("div", "others");
  const running = new Set(state.remotes.remotes.map((r) => r.harness));
  // Codex and opencode serve every project at once: one each is enough.
  for (const h of ["codex", "opencode"]) {
    if (running.has(h)) continue;
    const b = el("button", "linkish", `Use ${NAMES[h]} instead`);
    b.type = "button";
    b.addEventListener("click", () => renderOtherForm(h));
    others.append(b);
  }

  // drawFoot redraws the foot: what will happen, and the button that does it.
  function drawFoot() {
    foot.textContent = "";
    const projects = chosen();
    const n = projects.length;
    if (settingsOpen) {
      foot.append(actionBtn("Done", "primary wide", () => { settingsOpen = false; show(); }));
      return;
    }
    const local = req.place === "kubernetes" ? projects.filter((p) => !p.repo) : [];
    const summary = el("button", "summary");
    summary.type = "button";
    const text = el("span");
    text.append(el("span", "title", capital(`${onlyPlace(req) ? "" : `sees ${sees(req.place)}, `}${asks(req.access)}${req.starts_agents ? ", starts others" : ""}`)),
      el("span", "about", n > 1 ? `Same settings for all ${n}` : "What it can do"));
    summary.append(text, el("span", "change", "Change"));
    summary.addEventListener("click", () => { settingsOpen = true; show(); });
    foot.append(summary);
    if (risky(req)) foot.append(risk.row);
    const go = el("button", "btn primary wide", !n ? "Pick a project" : n === 1 ? `Start agent on ${projects[0].name}` : `Start ${n} agents`);
    go.type = "submit";
    go.disabled = !n || !!local.length;
    foot.append(go);
    if (local.length) foot.append(el("p", "help", `A cluster can only work on online projects: ${local.map((p) => p.name).join(", ")} is on this server.`));
    else if (n) foot.append(el("p", "help", `By starting, you allow Claude's Remote Control and trust ${n === 1 ? "this project: Claude runs the scripts it contains" : "these projects: Claude runs the scripts they contain"}.`));
  }

  function show() {
    main.replaceChildren(...(settingsOpen ? [settingsFields(req, state.clusters || [], drawFoot)] : [picker, others]));
    drawFoot();
  }
  show();

  form.append(main, foot);
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    if (risky(req) && !risk.ok()) { toastError(RISK_ERROR); return; }
    const go = foot.querySelector("[type=submit]");
    go.disabled = true;
    const projects = chosen();
    const here = stay();
    const failed = [];
    let last = null;
    let there = null; // the agent that a project already has
    for (const p of projects) {
      const body = { harness: "claude", dir: p.repo || p.dir, place: req.place, access: req.access, starts_agents: !!req.starts_agents, trust_folder: true };
      if (req.place === "kubernetes") Object.assign(body, { context: req.context, namespace: req.namespace });
      try {
        last = await api("/api/remotes", body);
        picked.delete(projectKey(p));
        if (last.session_id) putSession(last.id, { id: last.session_id, state: "running", tool: "create", input: "none", title: p.name, from: p.typed && p.repo && { req: { ...req }, text: p.repo } });
      } catch (err) {
        failed.push(`${p.name}: ${err.message}`);
        there = err.id;
      }
    }
    if (failed.length) {
      await refreshRemotes();
      const open = projects.length === 1 && (state.sessions[there] || state.remotes.remotes.some((r) => r.id === there));
      if (here() && open) openRemote(there); else if (here()) show();
      toastError(failed.join("\n"));
      return;
    } else if (here()) {
      if (projects.length > 1) closeSheet(); else state.remote = last.id;
    }
    await refreshRemotes();
  });
  sheetBody.append(form);
}

// renderOtherForm starts Codex or opencode, which take no project.
function renderOtherForm(harness) {
  startForm(`Start ${NAMES[harness]}`);
  const form = el("form", "remote-form");
  const { url, row } = addressField();
  form.append(el("p", "hint", `${NAMES[harness]} sees the whole server: all your projects, files, tools and accounts.`));
  if (harness === "codex") form.append(el("p", "hint", "Experimental: it may not work on this server."));
  else form.append(row);
  const go = el("button", "btn primary wide", `Start ${NAMES[harness]}`);
  go.type = "submit";
  const back = el("button", "linkish", "Use Claude instead");
  back.type = "button";
  back.addEventListener("click", () => renderRemoteForm());
  form.append(go, back);
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    go.disabled = true;
    const here = stay();
    try {
      const res = await api("/api/remotes", harness === "opencode" ? { harness, url: url.value.trim() } : { harness });
      if (res.session_id) putSession(res.id, { id: res.session_id, state: "running", tool: "create", input: "none", title: NAMES[harness] });
      if (here()) state.remote = res.id;
      await refreshRemotes();
    } catch (err) { toastError(err); }
    go.disabled = false;
  });
  sheetBody.append(form);
}

// The link with the access key, opened again: keep the key off the screen.
if (location.hash) history.replaceState(null, "", location.pathname);
// Pasted while the page is open, after `hauth link --new` for example.
addEventListener("hashchange", () => location.reload());
loadCachedStatuses();
refreshStatus();
refreshRemotes().then(() => {
  let id;
  try { id = sessionStorage.getItem("hauth.agent"); sessionStorage.removeItem("hauth.agent"); } catch { /* blocked */ }
  if (!document.body.classList.contains("sheet-open") && state.remotes.remotes.some((r) => r.id === id)) openRemote(id);
});
connect();
// Coming back to the page (a phone unlocked) shows the current state at once.
document.addEventListener("visibilitychange", () => { if (!document.hidden) refreshRemotes(); });
