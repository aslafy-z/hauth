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
  if (r.state === "running") return endsSoon(r) ? `sign in before ${shortDate(r.login_ends_at)}` : "running";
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
    if (endsSoon(r)) add("login ends", shortDate(r.login_ends_at));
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
    if (!signIn && (r.state !== "running" || endsSoon(r))) {
      const again = actionBtn("Sign in again", endsSoon(r) ? "primary" : "", () => remoteSession(r, "login"));
      if (endsSoon(r)) actions.prepend(again); else actions.append(again);
    }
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

// projectPicker lists what an agent could work on, with a search field that
// also takes an address or a folder. onPick gets {name, dir} or {name, repo}.
function projectPicker(onPick) {
  const box = el("div", "picker");
  const search = textInput("project-search", "Search, new name, path or address");
  search.type = "search";
  search.setAttribute("aria-label", "Search projects");
  const list = el("div", "list");
  const note = el("p", "hint");
  box.append(search, list, note);
  let data = null;

  const row = (p, about) => {
    const b = el("button", "row project");
    b.type = "button";
    const name = el("span", "name", p.name);
    if (about) name.append(el("span", "account", about));
    b.append(name, el("span", "state", p.updated ? relTime(p.updated) : ""), el("span", "chev", "›"));
    b.addEventListener("click", () => {
      const r = p.dir && state.remotes.remotes.find((x) => x.harness === "claude" && x.dir === p.dir);
      if (r) openRemote(r.id, state.returnFocus); else onPick(p);
    });
    return b;
  };

  const draw = () => {
    list.textContent = "";
    const text = search.value.trim();
    const words = text.toLowerCase().split(/\s+/).filter(Boolean);
    const match = (p) => words.every((w) => p.name.toLowerCase().includes(w));
    if (/^https:\/\/\S+\/\S+/.test(text)) {
      list.append(row({ name: text.replace(/\/+$/, "").split("/").pop().replace(/\.git$/, ""), repo: text }, "clone this repository"));
    }
    if (!data) { note.textContent = "Looking for your projects…"; return; }
    const busy = (p) => state.remotes.remotes.some((x) => x.harness === "claude" && x.dir === p.dir);
    const here = data.folders.filter(match);
    const github = data.github.filter(match);
    for (const p of here.filter((p) => !busy(p))) list.append(row(p, "on this host"));
    for (const p of github) list.append(row(p, p.private ? "GitHub · private" : "GitHub"));
    for (const p of here.filter(busy)) list.append(row(p, "has an agent"));
    // A plain name becomes a folder of ~/projects; a path is taken as it is.
    if (text && !/:\/\//.test(text)) {
      const dir = /^(~\/|\/)/.test(text) ? text : text.includes("/") ? `~/${text}` : `~/projects/${text}`;
      if (!data.folders.some((p) => p.dir === dir || `~/${p.name}` === dir)) {
        list.append(row({ name: dir, dir, typed: true }, "this folder, created if missing"));
      }
    }
    note.textContent = data.error || (list.childElementCount ? "" :
      text ? "" : "No project here yet. Type a name to create one.");
    if (data.sign_in && !text) {
      const b = el("button", "row add");
      b.type = "button";
      b.append(el("span", "plus", "+"), el("span", "name", "Show my GitHub repositories"), el("span"), el("span", "chev", "›"));
      b.addEventListener("click", () => openSheet("gh", state.returnFocus));
      list.append(b);
    }
  };
  search.addEventListener("input", draw);
  search.addEventListener("keydown", (e) => {
    if (e.key !== "Enter") return;
    e.preventDefault();
    const first = list.querySelector(".project");
    if (first && search.value.trim()) first.click();
  });
  draw();
  fetch("/api/projects").then((res) => {
    if (!res.ok) throw new Error(res.statusText);
    return res.json();
  }).then((v) => { data = v; state.clusters = v.clusters || []; draw(); }).catch(() => {
    data = { folders: [], github: [], error: "Could not list your projects. Paste an address, or type a folder starting with ~/." };
    draw();
  });
  return box;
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
  let project = null;
  let picker = null;
  const actions = el("div", "actions");
  if (choices.length > 1) form.append(choice("CLI", choices.map((h) => [h, h]), req.harness, (v) => { req.harness = v; show(); }));
  const fields = el("div", "fields");
  form.append(fields);

  const url = textInput("remote-url", "https://my-host.my-tailnet.ts.net:8443");
  url.type = "url";
  const trust = document.createElement("input");
  trust.type = "checkbox";
  trust.id = "remote-trust";
  const trustText = el("span");
  const cluster = document.createElement("select");
  cluster.id = "remote-cluster";
  const namespace = textInput("remote-namespace", "default");

  const describeTrust = () => {
    trust.checked = false;
    trustText.textContent = req.place === "host" && req.access === "full"
      ? "I understand: it can read, change and delete everything my user can on this host, without asking."
      : "I trust this folder: Claude will run its hooks and settings.";
  };
  const access = () => choice("Access", [
    ["full", "Never asks", sandboxed(req) ? "The rest of the host is out of reach." : "Risky: it can touch everything on this host."],
    ["ask", "Asks me first", "On the phone, before each sensitive action."],
  ], req.access, (v) => { req.access = v; describeTrust(); });

  function show() {
    fields.textContent = "";
    actions.hidden = req.harness === "claude" && !project;
    if (actions.hidden) {
      picker ||= projectPicker((p) => { project = p; show(); });
      fields.append(field("Project", picker));
    } else if (req.harness === "claude") {
      const chosen = el("div", "chosen");
      const name = el("span", "name", project.name);
      name.append(el("span", "account", project.typed ? "created if missing" : project.dir || project.repo.replace(/^https:\/\/|\.git$/g, "")));
      const change = el("button", "btn", "Change");
      change.type = "button";
      change.addEventListener("click", () => { project = null; show(); });
      chosen.append(name, change);
      fields.append(field("Project", chosen));
      const accessBox = el("div");
      accessBox.append(access());
      const clusters = state.clusters || [];
      if (req.place === "kubernetes" && !project.repo) { req.place = noContainer ? "host" : "container"; accessBox.replaceChildren(access()); }
      cluster.replaceChildren(...clusters.map((c) => new Option(c, c)));
      const where = el("div", "fields");
      where.append(field("Cluster", cluster), field("Namespace", namespace));
      where.hidden = req.place !== "kubernetes";
      fields.append(field("Where it runs", choice("Where it runs", [
        ["container", "In a sandbox", noContainer || "Sees only this folder.", noContainer],
        ["microvm", "In a micro-VM", state.remotes.no_microvm || "Same, with its own kernel. Experimental.", state.remotes.no_microvm],
        ["host", "On this host", "With your tools and logins."],
        ...(clusters.length ? [["kubernetes", "In a cluster", project.repo ? "Stays up when this host is off. Experimental." : "Needs a repository, not a folder.", !project.repo]] : []),
      ], req.place, (v) => {
        req.place = v;
        where.hidden = v !== "kubernetes";
        // Each place has its own sensible default.
        req.access = sandboxed(req) ? "full" : "ask";
        accessBox.replaceChildren(access());
        describeTrust();
      })));
      fields.append(where, field("What it may do", accessBox));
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
      if (req.harness === "claude") Object.assign(body, { dir: project.repo || project.dir, place: req.place, access: req.access, trust_folder: true });
      if (req.place === "kubernetes" && req.harness === "claude") Object.assign(body, { context: cluster.value, namespace: namespace.value.trim() });
      if (req.harness === "opencode") body.url = url.value.trim();
      const res = await api("/api/remotes", body);
      state.remote = res.id;
      if (res.session_id) {
        state.sessions[res.id] = { id: res.session_id, state: "running", tool: "create", input: "none", title: project && project.name };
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
