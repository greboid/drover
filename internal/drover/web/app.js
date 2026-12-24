"use strict";

const live = document.getElementById("live");

const store = {
  get(k) { try { return JSON.parse(sessionStorage.getItem(k)); } catch { return null; } },
  set(k, v) { sessionStorage.setItem(k, JSON.stringify(v)); },
};

let pending;

// Preserve open sections, menus and input across live updates.
function swap(html) {
  // Replacing the text would clear a selection, so wait until it is gone.
  const sel = getSelection();
  if (!sel.isCollapsed && live.contains(sel.anchorNode)) {
    pending = html;
    return;
  }
  pending = undefined;
  const details = new Map([...live.querySelectorAll("details[data-key]")].map((d) => [d.dataset.key, d.open]));
  const scroll = live.querySelector(".side-nav")?.scrollTop ?? 0;
  const scrolled = [...live.querySelectorAll(".tw")].map((t) => t.scrollLeft);
  // Restore values in fields marked data-keep.
  const kept = [...live.querySelectorAll("[data-keep]")];
  const focused = kept.some((k) => k.contains(document.activeElement)) ? document.activeElement : null;
  live.innerHTML = html;
  for (const k of kept) live.querySelector(`[data-keep="${k.dataset.keep}"]`)?.replaceWith(k);
  focused?.focus({ preventScroll: true });
  const nav = live.querySelector(".side-nav");
  if (nav) nav.scrollTop = scroll;
  for (const d of live.querySelectorAll("details[data-key]")) {
    if (details.has(d.dataset.key)) d.open = details.get(d.dataset.key);
  }
  setUp();
  const wraps = live.querySelectorAll(".tw");
  if (wraps.length === scrolled.length) wraps.forEach((t, i) => (t.scrollLeft = scrolled[i]));
}

document.addEventListener("selectionchange", () => {
  if (pending !== undefined && getSelection().isCollapsed) swap(pending);
});

function setUp() {
  showTab();
  live.querySelectorAll("table[data-table]").forEach(setUpTable);
}

function showTab() {
  const links = [...live.querySelectorAll("[data-tab-link]")];
  if (!links.length) return;
  const current = links.find((a) => "#" + a.dataset.tabLink === location.hash) ?? links[0];
  for (const a of links) {
    if (a === current) a.setAttribute("aria-current", "page");
    else a.removeAttribute("aria-current");
  }
  for (const p of live.querySelectorAll("[data-tab]")) p.hidden = p.dataset.tab !== current.dataset.tabLink;
}
window.addEventListener("hashchange", showTab);

const tableKey = (t, what) => what + ":" + location.pathname + ":" + t.dataset.table;

function setUpTable(t) {
  [...t.tHead.rows[0].cells].forEach((th, i) => {
    if (!th.textContent) return;
    const b = document.createElement("button");
    b.type = "button";
    b.textContent = th.textContent;
    b.addEventListener("click", () => {
      const s = store.get(tableKey(t, "sort"));
      store.set(tableKey(t, "sort"), { col: i, down: s?.col === i && !s.down });
      sortTable(t);
    });
    th.replaceChildren(b);
  });
  sortTable(t);
  const f = live.querySelector(`[data-filter="${t.dataset.table}"]`);
  if (!f) return;
  f.value ||= store.get(tableKey(t, "filter")) ?? "";
  filterTable(t, f.value);
}

const units = { B: 0, K: 1, M: 2, G: 3, T: 4, P: 5 };

// The value a cell sorts by: its data-sort number, a number for sizes, percentages and counts, otherwise its text.
function sortValue(cell) {
  if (cell.dataset.sort) return Number(cell.dataset.sort);
  const text = cell.innerText.trim();
  const m = /^([\d.]+)\s*(?:([KMGTP]?)i?B|%)?$/.exec(text);
  if (m) return m[1] * 1024 ** (units[m[2]] ?? 0);
  return text === "—" || text === "…" ? -1 : text.toLowerCase();
}

function sortTable(t) {
  const s = store.get(tableKey(t, "sort"));
  if (!s || !t.tHead.rows[0].cells[s.col]) return;
  [...t.tHead.rows[0].cells].forEach((th, i) => {
    if (i === s.col) th.setAttribute("aria-sort", s.down ? "descending" : "ascending");
    else th.removeAttribute("aria-sort");
  });
  const rows = [...t.tBodies[0].rows].filter((r) => !r.dataset.none).map((r) => [r, r.cells[s.col] ? sortValue(r.cells[s.col]) : ""]);
  rows.sort(([, a], [, b]) => {
    const order = typeof a === "number" && typeof b === "number" ? a - b : String(a).localeCompare(String(b), undefined, { numeric: true });
    return s.down ? -order : order;
  });
  t.tBodies[0].append(...rows.map(([r]) => r));
}

function filterTable(t, value) {
  const words = value.toLowerCase().split(/\s+/).filter(Boolean);
  const body = t.tBodies[0];
  let shown = 0;
  for (const r of body.rows) {
    if (r.dataset.none) continue;
    // Menus are left out, as every row offers much the same actions.
    const text = [...r.cells].filter((c) => !c.classList.contains("actions")).map((c) => c.textContent).join(" ").toLowerCase();
    r.hidden = !words.every((w) => text.includes(w));
    if (!r.hidden) shown++;
  }
  body.querySelector("[data-none]")?.remove();
  if (shown || !words.length) return;
  const none = body.insertRow();
  none.dataset.none = "1";
  const cell = none.insertCell();
  cell.colSpan = t.tHead.rows[0].cells.length;
  cell.className = "muted";
  cell.textContent = "Nothing matches the filter.";
}

document.addEventListener("input", (e) => {
  const key = e.target.dataset?.filter;
  const t = key && live.querySelector(`table[data-table="${key}"]`);
  if (!t) return;
  store.set(tableKey(t, "filter"), e.target.value);
  filterTable(t, e.target.value);
});

const menu = document.getElementById("menu");

const closeMenus = () => menu.close();

// Shows a copy of a menu's actions in a dialog, which live updates leave alone.
function openMenu(m) {
  document.getElementById("menu-title").textContent = m.dataset.subject;
  const items = m.querySelector(".items").cloneNode(true);
  items.hidden = false;
  document.getElementById("menu-items").replaceChildren(items);
  menu.classList.toggle("busy", busy());
  menu.showModal();
}
document.getElementById("menu-close").addEventListener("click", closeMenus);
menu.addEventListener("click", (e) => (e.target === menu || e.target.closest("a")) && closeMenus());

setUp();

if (document.body.hasAttribute("data-live")) {
  const es = new EventSource(location.pathname + location.search);
  es.addEventListener("live", (e) => swap(e.data));
  es.addEventListener("open", () => document.body.classList.remove("offline"));
  es.addEventListener("error", () => document.body.classList.add("offline"));
}

if (document.body.dataset.job) {
  const out = document.getElementById("out");
  const es = new EventSource(document.body.dataset.job + "?from=" + document.body.dataset.from);
  const atEnd = () => window.innerHeight + window.scrollY >= document.body.scrollHeight - 4;
  es.addEventListener("output", (e) => {
    const follow = atEnd();
    out.insertAdjacentHTML("beforeend", e.data);
    if (follow) window.scrollTo(0, document.body.scrollHeight);
  });
  // The page renders the finished job's state and the refreshed sidebar.
  es.addEventListener("done", () => {
    es.close();
    location.reload();
  });
}

const ask = document.getElementById("ask");

function showOptions(f) {
  const box = document.getElementById("ask-options");
  const opts = f.dataset.options ? JSON.parse(f.dataset.options) : [];
  if (peerDown() && f.getAttribute("action") === "/run") opts.push({ Flag: "--without-peer", Label: "Run without the unreachable members" });
  box.replaceChildren();
  box.hidden = opts.length === 0;
  for (const o of opts) {
    const label = document.createElement("label");
    const field = document.createElement("input");
    field.dataset.flag = o.Flag;
    field.autocomplete = "off";
    if (o.Value) {
      label.className = "opt-value";
      field.placeholder = o.Value;
      field.pattern = "\\S+";
      label.append(o.Label, field);
    } else {
      label.className = "opt";
      field.type = "checkbox";
      label.append(field, o.Label);
    }
    box.append(label);
  }
}

function addOptions(f) {
  for (const old of f.querySelectorAll('input[name="opt"]')) old.remove();
  for (const field of document.querySelectorAll("#ask-options input")) {
    const v = field.type === "checkbox" ? (field.checked ? field.dataset.flag : "") : field.value.trim() && field.dataset.flag + "=" + field.value.trim();
    if (!v) continue;
    const hidden = document.createElement("input");
    hidden.type = "hidden";
    hidden.name = "opt";
    hidden.value = v;
    f.append(hidden);
  }
}

function askFor(f) {
  const input = ask.querySelector("input");
  const ok = document.getElementById("ask-ok");
  document.getElementById("ask-title").textContent = (f.dataset.label + " " + (f.elements.subject?.value ?? "")).trim();
  document.getElementById("ask-text").textContent = f.dataset.confirm || f.title;
  const args = f.elements.args ? JSON.parse(f.elements.args.value) : [];
  document.getElementById("ask-command").textContent = args.length ? "$ drover " + args.join(" ") : "";
  document.getElementById("ask-label").textContent = f.dataset.input || "";
  document.getElementById("ask-field").hidden = !f.dataset.input;
  input.value = "";
  input.required = !!f.dataset.input;
  ok.textContent = f.dataset.label;
  ok.className = "btn " + (f.hasAttribute("data-danger") ? "danger-btn" : "primary");
  showOptions(f);
  ask.onclose = () => {
    if (ask.returnValue !== "ok" || busy()) return;
    if (f.elements.value) f.elements.value.value = input.value;
    addOptions(f);
    run(f);
  };
  ask.returnValue = "";
  ask.showModal();
  (f.dataset.input ? input : ok).focus();
}

// Submits an action's form, showing its output below the page. Forms marked
// data-page make a file, which their own page offers.
async function run(f) {
  if (f.hasAttribute("data-page")) {
    // Reattach the form if a live update removed it while the dialog was open.
    if (!f.isConnected) {
      f.hidden = true;
      document.body.append(f);
    }
    f.submit();
    return;
  }
  if (f.dataset.sending) return;
  f.dataset.sending = "1";
  const data = new FormData(f);
  const upload = f.enctype === "multipart/form-data";
  const subject = f.elements.subject?.value ?? "";
  openDrawer(((f.dataset.label ?? f.querySelector("[type=submit]").textContent) + " " + subject).trim(), upload ? "Uploading…" : "Starting…");
  try {
    const r = await fetch(f.getAttribute("action"), { method: "POST", headers: { Accept: "application/json" }, body: upload ? data : new URLSearchParams(data) });
    if (!r.ok) throw new Error((await r.text()).trim() || r.statusText);
    const job = await r.json();
    for (const secret of f.querySelectorAll("input[type=password]")) secret.value = "";
    follow(job);
  } catch (err) {
    drawerDone("bad", "Failed: " + err.message);
  } finally {
    delete f.dataset.sending;
  }
}

const drawer = document.getElementById("drawer");
const drawerPart = (name) => document.getElementById("drawer-" + name);
let drawerEvents;
// Closing the stream leaves the job running.
let leaving = false;
window.addEventListener("beforeunload", () => (leaving = true));
window.addEventListener("pageshow", () => (leaving = false));

function openDrawer(title, status) {
  drawerEvents?.close();
  drawer.hidden = false;
  foldDrawer(false);
  drawerPart("title").textContent = title;
  drawerPart("command").textContent = "";
  drawerPart("out").replaceChildren();
  drawerPart("link").hidden = true;
  drawerPart("dot").className = "dot run";
  drawerPart("status").className = "muted";
  drawerPart("status").textContent = status;
}

function foldDrawer(folded) {
  drawer.classList.toggle("folded", folded);
  document.body.classList.toggle("drawer-open", !folded && !drawer.hidden);
  drawerPart("fold").textContent = folded ? "Show output" : "Minimise";
  drawerPart("fold").setAttribute("aria-expanded", !folded);
}

function drawerDone(tone, text) {
  drawerEvents?.close();
  sessionStorage.removeItem("job");
  drawerPart("dot").className = "dot " + tone;
  drawerPart("status").className = tone === "bad" ? "t-bad" : "muted";
  drawerPart("status").textContent = text;
}

// Streams a job's output into the drawer, which other pages reopen until the job ends.
function follow(job) {
  const out = drawerPart("out");
  store.set("job", { ...job, title: drawerPart("title").textContent });
  drawerPart("command").textContent = "$ " + job.command;
  drawerPart("link").href = job.href;
  drawerPart("link").hidden = false;
  drawerPart("status").textContent = "Running…";
  const es = (drawerEvents = new EventSource(job.href + "?from=0"));
  es.addEventListener("output", (e) => {
    const atEnd = out.scrollHeight - out.scrollTop - out.clientHeight < 10;
    out.insertAdjacentHTML("beforeend", e.data);
    if (atEnd) out.scrollTop = out.scrollHeight;
  });
  es.addEventListener("done", (e) => {
    drawerDone(e.data.startsWith("Failed") ? "bad" : "ok", e.data);
    if (!document.body.hasAttribute("data-live")) refresh();
  });
  es.addEventListener("error", () => {
    if (!leaving && es.readyState === EventSource.CLOSED) drawerDone("bad", "The output is no longer available");
  });
}

// Updates a page that does not refresh live. Output pages hold a stream of
// their own, and the logs and terminal pages their contents.
async function refresh() {
  if (document.body.dataset.job || document.querySelector("#out, #logs-form, #terminal-form")) return;
  const r = await fetch(location.href);
  if (!r.ok) return;
  const page = new DOMParser().parseFromString(await r.text(), "text/html");
  swap(page.getElementById("live").innerHTML);
}

drawerPart("fold").addEventListener("click", () => foldDrawer(!drawer.classList.contains("folded")));
drawerPart("close").addEventListener("click", () => {
  drawerEvents?.close();
  sessionStorage.removeItem("job");
  drawer.hidden = true;
  foldDrawer(false);
});

const running = store.get("job");
if (running && running.href !== location.pathname) {
  openDrawer(running.title, "Running…");
  follow(running);
}

const jump = document.getElementById("jump");
const jumpInput = document.getElementById("jump-input");
const jumpList = document.getElementById("jump-list");

function openJump() {
  closeMenus();
  document.body.classList.remove("nav-open");
  jumpInput.value = "";
  listJumps();
  jump.showModal();
}

const stackSections = [
  ["logs", (p, n) => "/logs/" + n],
  ["terminal: choose a service", (p) => p + "#services", "shell exec command copy files"],
  ["volumes", (p) => p + "#volumes", "files export import"],
  ["backups", (p, n) => "/backups/" + n, "restore snapshots"],
  ["networks", (p, n) => "/networks/" + n, "ports"],
  ["deployments", (p) => p + "#deployments", "history"],
  ["resources", (p) => p + "#resources", "cpu memory usage"],
  ["config & secrets", (p) => p + "#settings", "settings dns encrypt"],
];
const nodeSections = [
  ["resources", (p) => p + "#resources", "cpu memory usage"],
  ["daemon", (p) => p + "#daemon", "build version"],
  ["keys", (p) => p + "/keys", "age secrets"],
];

function sectionsOf(item) {
  const sections = item.kind === "Node" ? nodeSections : "sections" in item ? stackSections : [];
  const name = item.href.split("/").pop();
  const here = location.pathname.split("/").includes(name);
  return sections.map(([label, href, words]) => ({ label: item.label + " › " + label, section: label, href: href(item.href, name), words, kind: item.kind, here }));
}

function pageItems() {
  const actions = busy() ? [] : [...live.querySelectorAll('.main .head form[action="/run"][data-label]')].map((f) => ({ label: f.dataset.label + " " + f.elements.subject.value, kind: "Action", words: f.title, args: f.elements.args.value }));
  const links = [...live.querySelectorAll(".main [data-find]")].map((a) => ({ label: a.dataset.find, href: a.getAttribute("href"), kind: a.dataset.kind ?? "This page", here: true }));
  return [...links, ...actions];
}

// Orders matches: the name typed, then names starting with it, then the rest,
// with sections after what they belong to unless it is the page shown.
function jumpRank(i, q) {
  const label = i.label.replace(" › ", " ").toLowerCase();
  const match = label === q ? 0 : i.section?.startsWith(q) ? 0.9 : label.startsWith(q) ? 1 : label.includes(q) ? 2 : 3;
  return match + (i.here ? -0.4 : i.section ? 0.5 : 0);
}

// Require confirmation before running an action from search.
function runFound(args) {
  const f = [...live.querySelectorAll('.main .head form[action="/run"][data-label]')].find((f) => f.elements.args.value === args);
  if (f && !busy()) askFor(f);
}

function listJumps() {
  const q = jumpInput.value.trim().toLowerCase();
  const pages = [...live.querySelectorAll(".side-nav > a:has(.nav-icon)")].map((a) => ({ href: a.getAttribute("href"), label: a.textContent.trim(), kind: "Page" }));
  const items = [...live.querySelectorAll("#jump-items a")].map((a) => ({ href: a.getAttribute("href"), label: a.textContent, ...a.dataset }));
  const words = q.split(/\s+/).filter(Boolean);
  const all = q ? [...items, ...pages, ...pageItems(), ...items.flatMap(sectionsOf)] : [...items, ...pages];
  const found = all.filter((i) => {
    const text = [i.label.replace(" › ", " "), i.kind, i.words].join(" ").toLowerCase();
    return words.every((w) => text.includes(w));
  });
  if (q) found.sort((a, b) => jumpRank(a, q) - jumpRank(b, q));
  found.splice(80);
  jumpList.replaceChildren(...found.map((i, n) => {
    const a = document.createElement(i.args ? "button" : "a");
    if (i.args) {
      a.type = "button";
      a.addEventListener("click", () => runFound(i.args));
    } else {
      a.href = i.href;
    }
    a.setAttribute("aria-selected", n === 0);
    const dot = document.createElement("span");
    dot.className = "dot " + (i.tone ?? "");
    const kind = document.createElement("span");
    kind.className = "kind";
    kind.textContent = i.note || i.kind;
    a.append(dot, i.label, kind);
    return a;
  }));
  if (!found.length) jumpList.textContent = "Nothing matches.";
}

jumpInput.addEventListener("input", listJumps);
// Closing first lets an action open its dialog, and a link within the page shows its section.
jumpList.addEventListener("click", (e) => e.target.closest("[aria-selected]") && jump.close(), true);
jump.addEventListener("click", (e) => e.target === jump && jump.close());
jump.addEventListener("keydown", (e) => {
  const links = [...jumpList.querySelectorAll("[aria-selected]")];
  const at = links.findIndex((a) => a.getAttribute("aria-selected") === "true");
  if (e.key === "Enter" && links[at] && e.target === jumpInput) {
    e.preventDefault();
    links[at].click();
  }
  const step = { ArrowDown: 1, ArrowUp: -1 }[e.key];
  if (!step || !links.length) return;
  e.preventDefault();
  const next = (at + step + links.length) % links.length;
  links.forEach((a, i) => a.setAttribute("aria-selected", i === next));
  links[next].scrollIntoView({ block: "nearest" });
});

const importer = document.getElementById("import");
const importOK = document.getElementById("import-ok");

function askImport(b) {
  const f = importer.querySelector("form");
  f.reset();
  f.action = b.dataset.import;
  f.elements.node.value = b.dataset.node;
  document.getElementById("import-title").textContent = "Import " + b.dataset.volume + " on " + b.dataset.node + "?";
  document.getElementById("import-text").textContent = "Replaces everything in the volume. " + b.dataset.stack + " stops while the data is swapped in, and the old data is not kept.";
  document.getElementById("import-peer").hidden = !peerDown();
  importOK.disabled = false;
  importOK.textContent = "Import";
  importer.showModal();
}

importer.querySelector("form").addEventListener("submit", (e) => {
  if (busy() || importOK.disabled) {
    e.preventDefault();
    return;
  }
  importOK.disabled = true;
  importOK.textContent = "Uploading…";
});
document.getElementById("import-cancel").addEventListener("click", () => importer.close());
// Leaving the page stops an upload in progress.
importer.addEventListener("close", () => importOK.disabled && location.reload());

const busy = () => !!live.querySelector(".app.busy");

// While a member is unreachable, every action asks whether to run without it.
const peerDown = () => !!live.querySelector(".app[data-peer-down]");

document.addEventListener("submit", (e) => {
  const f = e.target;
  if (f.closest("dialog:not(#menu)")) return;
  if (busy() && (f.getAttribute("action") === "/run" || f.hasAttribute("data-locked"))) {
    e.preventDefault();
    return;
  }
  closeMenus();
  if (f.dataset.confirm || f.dataset.input || (peerDown() && f.getAttribute("action") === "/run" && f.dataset.label)) {
    e.preventDefault();
    askFor(f);
    return;
  }
  if (f.method === "post" && !f.hasAttribute("data-page")) {
    e.preventDefault();
    run(f);
  }
});

document.addEventListener("click", (e) => {
  const open = e.target.closest("[data-menu]");
  if (open) {
    openMenu(open.parentElement);
    return;
  }
  const imp = e.target.closest("[data-import]");
  if (imp) {
    closeMenus();
    if (!busy()) askImport(imp);
    return;
  }
  const opts = e.target.closest("[data-ask]");
  if (opts) {
    closeMenus();
    if (!busy()) askFor(opts.form);
    return;
  }
  if (e.target.closest("[data-jump]")) {
    openJump();
    return;
  }
  if (e.target.closest("[data-help]")) {
    document.getElementById("help").showModal();
    return;
  }
  if (e.target.closest("[data-nav-toggle]")) {
    document.body.classList.toggle("nav-open");
    return;
  }
  if (e.target.closest("a, button, details, form")) return;
  const card = e.target.closest("[data-href]");
  if (card && !getSelection().toString()) location.href = card.dataset.href;
});

document.addEventListener("keydown", (e) => {
  if ((e.ctrlKey || e.metaKey) && e.key === "k" && !document.querySelector("dialog[open]") && !e.target.closest(".interactive-terminal")) {
    e.preventDefault();
    openJump();
    return;
  }
  if (e.ctrlKey || e.metaKey || e.altKey || e.target.closest("input, textarea, select") || document.querySelector("dialog[open]")) return;
  const go = (href) => href && (location.href = href);
  switch (e.key) {
    case "1": go("/"); break;
    case "2": go("/stacks"); break;
    case "3": go("/volumes"); break;
    case "/": openJump(); break;
    case "?": document.getElementById("help").showModal(); break;
    case "r": if (!document.body.dataset.job) location.reload(); break;
    case "o": go(document.getElementById("latest")?.getAttribute("href")); break;
    case "Escape":
      go(document.getElementById("back")?.getAttribute("href"));
      break;
    default: return;
  }
  e.preventDefault();
});

const logsForm = document.getElementById("logs-form");
if (logsForm) {
  const output = document.getElementById("logs-output");
  const status = document.getElementById("logs-status");
  const stop = document.getElementById("logs-stop");
  let active;

  async function showLogs() {
    active?.abort();
    const controller = new AbortController();
    active = controller;
    stop.disabled = false;
    const content = document.createTextNode("");
    output.replaceChildren(content);
    status.textContent = "Loading logs…";
    try {
      const query = new URLSearchParams(new FormData(logsForm));
      const response = await fetch(logsForm.action + "?" + query, { signal: controller.signal });
      if (!response.ok) throw new Error(await response.text());
      const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
      status.textContent = query.has("follow") ? "Following logs" : "Reading logs";
      while (true) {
        const { value, done } = await reader.read();
        if (done || active !== controller) break;
        const follow = output.scrollHeight - output.scrollTop - output.clientHeight < 10;
        content.appendData(value);
        // Bound the live view; the download contains the entire selected tail.
        if (content.length > 1024 * 1024) {
          content.deleteData(0, content.length - 768 * 1024);
        }
        if (follow) output.scrollTop = output.scrollHeight;
      }
      if (active === controller) status.textContent = content.length ? "Finished" : "No log output";
    } catch (err) {
      if (active === controller) status.textContent = controller.signal.aborted ? "Stopped" : err.message;
    } finally {
      if (active === controller) {
        active = undefined;
        stop.disabled = true;
      }
    }
  }

  logsForm.addEventListener("submit", (e) => {
    if (e.submitter?.name === "download") return;
    e.preventDefault();
    showLogs();
  });
  stop.addEventListener("click", () => active?.abort());
  window.addEventListener("pagehide", () => active?.abort());
  showLogs();
}
