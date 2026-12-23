"use strict";

/* Remote control section: the servers that let the vendors' own apps drive
   the agents on this host. Uses the helpers of app.js, loaded before it. */

const remotesEl = $("#remotes");
const remoteListEl = $("#remote-list");

const REMOTE_HARNESSES = ["claude", "codex", "opencode"];

async function refreshRemotes() {
  try {
    const res = await fetch("/api/remotes");
    if (!res.ok) return;
    state.remotes = await res.json();
  } catch { return; }
  seedRemoteSessions();
  render();
}

function signedOut(harness) {
  const h = view(harness);
  return !!h && (h.source === "none" || h.validity === "invalid");
}

const PLACE_NAMES = { container: "sandbox", microvm: "micro-VM", kubernetes: "cluster" };
const sandboxed = (r) => r.place in PLACE_NAMES;

function needsLogin(r) {
  if (sandboxed(r)) return !!r.needs_login;
  return r.harness !== "opencode" && signedOut(r.harness);
}

// Sessions of remotes: which kind each server-side method is.
const TOOL_OF_METHOD = { create: "create", remote: "connect", shell: "shell" };

function seedRemoteSessions() {
  for (const [id, v] of Object.entries(state.remotes.sessions || {})) {
    const s = state.sessions[id];
    if (!s && v.state === "running") {
      state.sessions[id] = {
        id: v.id, state: v.state, tool: TOOL_OF_METHOD[v.method],
        input: v.method === "paste_code" ? "code" : "none",
        url: v.url, code: v.code, prompt: v.prompt,
      };
    } else if (s && s.id === v.id) {
      s.url ||= v.url;
      s.code ||= v.code;
      s.prompt ||= v.prompt;
      if (s.state === "running") s.state = v.state;
    }
  }
}

function remoteWording(r) {
  const s = state.sessions[r.id];
  if (s && s.state === "running" && s.tool === "create") return "preparing…";
  if (r.state === "running") return "running";
  if (needsLogin(r)) return "needs sign-in";
  return r.state;
}

function remoteDot(r) {
  return `dot ${r.state === "running" ? "valid" : r.state === "stopped" ? "none" : "invalid"}`;
}

function renderRemotes() {
  remotesEl.hidden = !state.remotes.sessions || !!state.remotes.unavailable;
  $("#logins-title").hidden = remotesEl.hidden;
  remoteListEl.textContent = "";
  for (const r of state.remotes.remotes) {
    const row = el("button", "row");
    row.type = "button";
    row.append(el("span", remoteDot(r)));
    const name = el("span", "name", r.name);
    const about = [r.name === r.harness ? "" : r.harness, PLACE_NAMES[r.place] || "", r.access === "full" ? "full access" : ""];
    if (about.some(Boolean)) name.append(el("span", "account", about.filter(Boolean).join(" · ")));
    const st = el("span", "state", remoteWording(r));
    if (state.sessions[r.id] && state.sessions[r.id].state === "running") st.classList.add("busy");
    row.append(name, st, el("span", "chev", "›"));
    row.addEventListener("click", () => openRemote(r.id, row));
    remoteListEl.append(row);
  }
  const add = el("button", "row add");
  add.type = "button";
  add.append(el("span", "plus", "+"), el("span", "name", "Start an agent"), el("span"), el("span", "chev", "›"));
  add.addEventListener("click", () => openRemote("new", add));
  remoteListEl.append(add);
}

function openRemote(id, focusOrigin) {
  closeTerm();
  state.selected = null;
  state.remote = id;
  state.returnFocus = focusOrigin || null;
  document.body.classList.add("sheet-open");
  if (id === "new") renderRemoteForm(); else renderRemoteSheet();
  $("#sheet-close").focus({ preventScroll: true });
}

function renderRemoteSheet() {
  const id = state.remote;
  const r = state.remotes.remotes.find((x) => x.id === id);
  const s = state.sessions[id];
  if (!r && !s) { closeSheet(); return; }
  sheetName.textContent = r ? r.name : s.title || "New agent";
  sheetBadge.textContent = r ? r.harness : "";
  if (s) { renderFlow({ name: id, synced: false }, s); return; }
  closeTerm();
  sheetBody.textContent = "";

  const signIn = needsLogin(r);
  const line = el("div", "status-line");
  line.append(el("span", remoteDot(r)), el("span", null,
    r.state === "running" ? `Running since ${relTime(r.since)}` :
    signIn ? "Waiting for you to sign in" :
    r.state === "retrying" ? "Not running, retried automatically" : "Not running"));
  sheetBody.append(line);

  if (signIn) {
    sheetBody.append(el("p", "hint", sandboxed(r)
      ? r.cluster ? `This agent has its own ${r.harness} login, kept in the cluster.` : `Sandboxes have their own ${r.harness} login, shared by all of them. The agent starts right after.`
      : "The agent starts right after."));
  } else if (r.state === "running") {
    sheetBody.append(el("p", "hint", {
      claude: `On your phone: Claude app, Code, then pick "${r.name}".`,
      codex: "On your phone: ChatGPT app, Codex, then enter the pairing code.",
      opencode: r.url ? `Served on 127.0.0.1:4096 and opened at ${r.url}.` : "Served on 127.0.0.1:4096. Start it again with an address to pair a phone.",
    }[r.harness]));
  } else if (r.log && r.log.length) {
    sheetBody.append(el("pre", "log", r.log.join("\n")));
  }

  if (r.harness === "claude") {
    const kv = el("dl", "kv");
    const add = (k, v, mono) => {
      const row = el("div");
      row.append(el("span", "k", k), el("span", mono ? "mono" : null, v));
      kv.append(row);
    };
    add("folder", r.dir, true);
    add("runs", r.cluster ? `in the cluster ${r.cluster}` :
      sandboxed(r) ? `in a ${PLACE_NAMES[r.place]} that sees only this folder` : "directly on this host");
    add("access", r.access === "full" ? "never asks" : "asks you first");
    sheetBody.append(kv);
  }

  const actions = el("div", "actions");
  if (signIn) {
    actions.append(actionBtn(`Sign in to ${r.harness}`, "primary", async () => {
      if (sandboxed(r)) await remoteSession(r, "login");
      else openSheet(r.harness, state.returnFocus);
    }));
  } else if (r.harness === "claude") {
    // Claude asks once per login whether Remote Control may be enabled.
    if (r.state !== "running") actions.append(actionBtn("Open in terminal", "primary", () => remoteSession(r, "connect")));
  } else if (r.state === "running" && (r.harness !== "opencode" || r.url)) {
    actions.append(actionBtn("Pair a phone", "primary", () => remoteSession(r, "connect")));
  }
  if (sandboxed(r)) {
    actions.append(actionBtn("Terminal", "", () => remoteSession(r, "shell")));
    actions.append(actionBtn("Sign in to GitHub", "", async () => {
      if (!confirm("The agents in your sandboxes will have the same access to GitHub as you. For one repository only, use a fine-grained token in the terminal instead: gh auth login --with-token.")) return;
      await remoteSession(r, "github");
    }));
    if (r.state !== "running" && !signIn) actions.append(actionBtn("Sign in again", "", () => remoteSession(r, "login")));
  }
  actions.append(actionBtn("Restart", "", async () => {
    await api(`/api/remotes/${r.id}/restart`);
    await refreshRemotes();
  }));
  actions.append(actionBtn("Remove", "danger", async () => {
    const lost = sandboxed(r) ? r.cluster ? " Its clone and its login in the cluster are deleted." : " What was installed in its sandbox is lost." : "";
    if (!confirm(`Stop ${r.name} and remove it?${r.cluster ? "" : " The project folder stays."}${lost}`)) return;
    await api(`/api/remotes/${r.id}/remove`);
    closeSheet();
    await refreshRemotes();
  }));
  sheetBody.append(actions);
}

async function remoteSession(r, kind) {
  const res = await api(`/api/remotes/${r.id}/session/${kind}`);
  const tool = kind === "login" || kind === "github" ? undefined : kind;
  state.sessions[r.id] = { id: res.session_id, state: "running", tool, input: kind === "login" ? "code" : "none" };
  if (tool) toggleTerm(true); else renderOpen();
  setTimeout(refreshRemotes, 900);
}

/* ---------- form ---------- */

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

// choice is a small radio group; options are [value, title, description].
function choice(label, options, value, onChange) {
  const g = el("div", options[0].length > 2 ? "options" : "choices");
  g.setAttribute("role", "radiogroup");
  g.setAttribute("aria-label", label);
  for (const [v, title, about, off] of options) {
    const b = el("button", "choice");
    b.type = "button";
    b.setAttribute("role", "radio");
    b.setAttribute("aria-checked", String(v === value));
    b.disabled = !!off;
    b.append(el("span", "title", title));
    if (about) b.append(el("span", "about", about));
    b.addEventListener("click", () => {
      for (const x of g.children) x.setAttribute("aria-checked", String(x === b));
      onChange(v);
    });
    g.append(b);
  }
  return g;
}

function renderRemoteForm() {
  sheetName.textContent = "Start an agent";
  sheetBadge.textContent = "";
  sheetBody.textContent = "";
  const taken = new Set(state.remotes.remotes.map((r) => r.harness));
  // Codex and opencode serve the whole host: one each is enough.
  const choices = REMOTE_HARNESSES.filter((h) => h === "claude" || !taken.has(h));
  const noContainer = state.remotes.no_container;
  const req = { harness: choices[0], place: noContainer ? "host" : "container", access: noContainer ? "ask" : "full" };

  const form = el("form", "remote-form");
  if (choices.length > 1) form.append(choice("CLI", choices.map((h) => [h, h]), req.harness, (v) => { req.harness = v; show(); }));
  const fields = el("div", "fields");
  form.append(fields);

  const dir = textInput("remote-dir", "projects/my-app or https://github.com/…");
  dir.setAttribute("list", "projects");
  const options = document.createElement("datalist");
  options.id = "projects";
  for (const p of state.remotes.projects) {
    const o = document.createElement("option");
    o.value = p;
    options.append(o);
  }
  const url = textInput("remote-url", "https://my-host.my-tailnet.ts.net:8443");
  url.type = "url";
  const trust = document.createElement("input");
  trust.type = "checkbox";
  trust.id = "remote-trust";
  const trustText = el("span");

  const describeTrust = () => {
    trust.checked = false;
    trustText.textContent = req.place === "host" && req.access === "full"
      ? "I understand: it can read, change and delete everything my user can on this host, without asking."
      : "I trust this folder: Claude will run its hooks and settings.";
  };
  const access = () => choice("Access", [
    ["full", "Never asks", sandboxed(req) ? "Best in a sandbox: the rest of the host is out of reach." : "Risky here: it can touch everything on this host."],
    ["ask", "Asks me first", "Each sensitive action waits for you on the phone."],
  ], req.access, (v) => { req.access = v; describeTrust(); });

  function show() {
    fields.textContent = "";
    if (req.harness === "claude") {
      fields.append(field("Project", dir, "A folder in your home directory, or the https:// address of a repository to clone."), options);
      const accessBox = el("div");
      accessBox.append(access());
      fields.append(field("Where it runs", choice("Where it runs", [
        ["container", "In a sandbox", noContainer || "It sees only this folder, and can install what it wants.", noContainer],
        ["microvm", "In a micro-VM", state.remotes.no_microvm || "Same as a sandbox, with its own kernel. Stronger isolation, experimental.", state.remotes.no_microvm],
        ["host", "On this host", "It works with your tools and logins."],
      ], req.place, (v) => {
        req.place = v;
        // Each place has its own sensible default.
        req.access = sandboxed(req) ? "full" : "ask";
        accessBox.replaceChildren(access());
        describeTrust();
      })));
      fields.append(field("What it may do", accessBox));
      describeTrust();
      const t = el("label", "check");
      t.append(trust, trustText);
      fields.append(t);
    } else if (req.harness === "codex") {
      fields.append(el("p", "hint", "Serves every project of this host. Experimental: OpenAI does not list Linux hosts as supported."));
    } else {
      fields.append(el("p", "hint", "Serves every project of this host."),
        field("Address for your phone", url, "Optional. Where you open port 4096 to your own devices."));
    }
  }
  show();

  const actions = el("div", "actions");
  const go = el("button", "btn primary", "Start");
  go.type = "submit";
  actions.append(go);
  form.append(actions);
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    if (req.harness === "claude" && !trust.checked) {
      toastError("Tick the box above the button first.");
      return;
    }
    go.disabled = true;
    try {
      const body = { harness: req.harness };
      if (req.harness === "claude") Object.assign(body, { dir: dir.value.trim(), place: req.place, access: req.access, trust_folder: true });
      if (req.harness === "opencode") body.url = url.value.trim();
      const res = await api("/api/remotes", body);
      state.remote = res.id;
      if (res.session_id) {
        state.sessions[res.id] = { id: res.session_id, state: "running", tool: "create", input: "none", title: body.dir };
        toggleTerm(true);
      }
      await refreshRemotes();
    } catch (err) { toastError(err); }
    go.disabled = false;
  });
  sheetBody.append(form);
}

loadCachedStatuses();
refreshStatus();
refreshRemotes();
connect();
// Coming back to the page (a phone unlocked) shows the current state at once.
document.addEventListener("visibilitychange", () => { if (!document.hidden) refreshRemotes(); });
