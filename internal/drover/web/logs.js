"use strict";

const logsForm = document.getElementById("logs-form");
const logsOutput = document.getElementById("logs-output");
const logsStatus = document.getElementById("logs-status");
const logsCount = document.getElementById("logs-count");
const logsLatest = document.getElementById("logs-latest");
const followButton = document.getElementById("logs-follow");
const searchInput = document.getElementById("logs-search");
const regexButton = document.getElementById("logs-regex");
const containerSelect = document.getElementById("logs-container");
const levelButtons = [...document.querySelectorAll("[data-level-filter]")];

const maxEntries = 10000;
const sourceColors = 6;

const levelNames = {
  error: ["error", "err", "erro", "eror", "fatal", "ftl", "fata", "crit", "critical", "severe", "emerg", "emergency", "alert", "panic"],
  warn: ["warn", "warning", "wrn"],
  info: ["info", "inf", "information", "notice", "note", "log"],
  debug: ["debug", "dbg", "debg", "debu", "trace", "trc", "trac", "verbose"],
};
const levelOf = new Map(Object.entries(levelNames).flatMap(([level, names]) => names.map((n) => [n, level])));
const levelWords = [...levelOf.keys()].sort((a, b) => b.length - a.length).join("|");
// Level words are also ordinary words, so outside a level field they only count
// in upper case, or in brackets, between tabs or before a colon.
const upperLevel = new RegExp(`(?:^|[\\s[|(<])(${levelWords.toUpperCase()})(?=[\\s\\]|:)>,]|$)`);
const taggedLevel = new RegExp(`[[<(](${levelWords})[\\])>]|\\t(${levelWords})\\t|(?:^|\\s)(${levelWords}):(?=\\s|$)`, "i");
const fieldLevel = /(?:^|[\s,{])"?(?:level|lvl|severity)"?[=:]\s*"?([a-z]+)/i;
const redisLevels = { ".": "debug", "-": "info", "*": "info", "#": "warn" };

function textLevel(text) {
  const head = text.slice(0, 200);
  const field = levelOf.get(fieldLevel.exec(head)?.[1].toLowerCase());
  if (field) return field;
  const klog = /^([EWIF])\d{4} \d\d:\d\d:\d\d/.exec(head);
  if (klog) return { E: "error", F: "error", W: "warn", I: "info" }[klog[1]];
  const redis = /^\d+:[A-Z] \d\d \w{3} \d{4} [\d:.]+ ([.*#-]) /.exec(head);
  if (redis) return redisLevels[redis[1]];
  if (/^(?:Traceback \(|[\w.]*(?:Error|Exception)\b.*:)/.test(head)) return "error";
  const found = [upperLevel.exec(head), taggedLevel.exec(head)].filter(Boolean).sort((a, b) => a.index - b.index)[0];
  return found ? levelOf.get(found.slice(1).find(Boolean).toLowerCase()) : undefined;
}

function jsonLevel(o) {
  const v = o.level ?? o.lvl ?? o.severity ?? o.levelname ?? o["log.level"] ?? o.log?.level;
  // Pino and bunyan write numbers.
  if (typeof v === "number") return v >= 50 ? "error" : v >= 40 ? "warn" : v >= 30 ? "info" : "debug";
  return typeof v === "string" ? levelOf.get(v.toLowerCase()) : undefined;
}

function span(cls, text) {
  const s = document.createElement("span");
  s.className = cls;
  s.textContent = text;
  return s;
}

const ansiColors = ["black", "red", "green", "yellow", "blue", "magenta", "cyan", "white"];

function ansiNodes(text) {
  const nodes = [];
  let bold = false, faint = false, reverse = false, color = "";
  let at = 0;
  const add = (t) => {
    if (!t) return;
    const cls = [bold && "b", faint && "f", reverse && "rev", color && "c-" + color].filter(Boolean).join(" ");
    nodes.push(cls ? span(cls, t) : document.createTextNode(t));
  };
  for (const m of text.matchAll(/\x1b\[([\d;:]*)m/g)) {
    add(text.slice(at, m.index));
    at = m.index + m[0].length;
    const codes = m[1].split(/[;:]/).map(Number);
    for (let i = 0; i < codes.length; i++) {
      const c = codes[i];
      if (c === 0) { bold = faint = reverse = false; color = ""; }
      else if (c === 1) bold = true;
      else if (c === 2) faint = true;
      else if (c === 7) reverse = true;
      else if (c === 22) bold = faint = false;
      else if (c === 27) reverse = false;
      else if (c === 39) color = "";
      else if (c >= 30 && c <= 37) color = ansiColors[c - 30];
      else if (c >= 90 && c <= 97) color = ansiColors[c - 90];
      // Extended colours are not shown, but their arguments must not be read as codes.
      else if (c === 38 || c === 48) i += codes[i + 1] === 2 ? 4 : 2;
    }
  }
  add(text.slice(at));
  return nodes;
}

function fieldNodes(text) {
  const nodes = [];
  let at = 0;
  for (const m of text.matchAll(/(^|\s)([\w.\-/]+=)("(?:[^"\\]|\\.)*"|\S*)/g)) {
    nodes.push(document.createTextNode(text.slice(at, m.index) + m[1]), span("log-key", m[2]), span("log-value", m[3]));
    at = m.index + m[0].length;
  }
  nodes.push(document.createTextNode(text.slice(at)));
  return nodes;
}

function parseMessage(raw) {
  // Removes control sequences other than colours.
  const colored = raw.replace(/\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b\[[\d;:?]*[A-Za-ln-z]/g, "").replace(/\r/g, "");
  const text = colored.replace(/\x1b\[[\d;:]*m/g, "");
  if (text.startsWith("{")) {
    try {
      const o = JSON.parse(text);
      const nodes = Object.entries(o).flatMap(([k, v], i) => [
        document.createTextNode(i ? "  " : ""), span("log-key", k + "="), span("log-value", typeof v === "string" ? v : JSON.stringify(v)),
      ]);
      return { text, nodes, level: jsonLevel(o) };
    } catch { /* Not JSON, so shown as text. */ }
  }
  const nodes = colored !== text ? ansiNodes(colored) : /^[\w.\-/]+=\S/.test(text) ? fieldNodes(text) : [document.createTextNode(text)];
  return { text, nodes, level: textLevel(text) };
}

const pad = (n) => String(n).padStart(2, "0");

function localTime(stamp) {
  const d = new Date(stamp);
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

// Lines in time order. Each container's stream is in order, but they interleave.
let entries = [];
let sources = new Map();
let dropped = false;
let unseen = 0;
let active;

function sourceOf(node, name) {
  const key = node + "/" + name;
  let s = sources.get(key);
  if (!s) {
    const prefix = logsForm.dataset.stack + "-";
    s = { key, node, label: name.startsWith(prefix) ? name.slice(prefix.length) : name, color: sources.size % sourceColors, stamp: "", level: undefined };
    sources.set(key, s);
    showSources();
  }
  return s;
}

function showSources() {
  const nodes = new Set([...sources.values()].map((s) => s.node));
  logsOutput.classList.toggle("one-source", sources.size < 2);
  logsOutput.classList.toggle("one-node", nodes.size < 2);
  const width = Math.max(0, ...[...sources.values()].map((s) => s.label.length + (nodes.size > 1 ? s.node.length + 1 : 0)));
  logsOutput.style.setProperty("--source-width", Math.min(width, 32) + "ch");
  // Keeps a selected container that has not logged anything yet.
  const chosen = containerSelect.value;
  const keys = [...new Set([...sources.keys(), ...(chosen ? [chosen] : [])])].sort();
  containerSelect.replaceChildren(new Option("All", ""), ...keys.map((k) => new Option(k, k, false, k === chosen)));
  containerSelect.closest("label").hidden = keys.length < 2 && !chosen;
}

function parseLine(line) {
  const m = /^([^\s/]+)\/([^\s|]+) \| (.*)$/s.exec(line);
  if (!m) {
    // Drover's own errors have no container prefix.
    if (!line.trim()) return;
    return { source: undefined, stamp: entries.at(-1)?.stamp ?? "", text: line, nodes: [document.createTextNode(line)], level: "error" };
  }
  const source = sourceOf(m[1], m[2]);
  const t = /^(\d{4}-\d\d-\d\dT[\d:.]+(?:Z|[+-]\d\d:\d\d)) ?/.exec(m[3]);
  // The rest of a very long line has no timestamp of its own.
  if (t) source.stamp = t[1];
  const e = { source, stamp: source.stamp, ...parseMessage(t ? m[3].slice(t[0].length) : m[3]) };
  // Keeps stack traces with the line they belong to.
  if (!e.level && /^(?:\s+\S|Caused by:)/.test(e.text)) e.level = source.level;
  source.level = e.level;
  e.level ??= "other";
  return e;
}

function buildRow(e) {
  const row = document.createElement("div");
  row.className = "log-row";
  row.dataset.level = e.level;
  const time = span("log-time", e.stamp ? localTime(e.stamp) : "");
  time.title = e.stamp;
  const source = document.createElement("button");
  source.type = "button";
  source.className = "log-source";
  if (e.source) {
    source.classList.add("s" + e.source.color);
    source.title = `Only show ${e.source.key}`;
    source.dataset.source = e.source.key;
    source.append(e.source.label, span("log-node", "@" + e.source.node));
  } else {
    source.disabled = true;
    source.textContent = "drover";
  }
  const mark = span("log-mark", "");
  mark.title = e.level === "other" ? "" : e.level;
  e.message = span("log-message", "");
  e.message.append(...e.nodes);
  delete e.nodes;
  e.shown = e.message.textContent;
  row.append(time, source, mark, e.message);
  e.row = row;
}

// Filters

let matcher;

function readMatcher() {
  matcher = undefined;
  searchInput.removeAttribute("aria-invalid");
  searchInput.title = "";
  const q = searchInput.value;
  if (!q) return;
  const regex = regexButton.getAttribute("aria-pressed") === "true";
  try {
    matcher = new RegExp(regex ? q : q.replace(/[.*+?^${}()|[\]\\]/g, "\\$&"), "gi");
  } catch (err) {
    searchInput.setAttribute("aria-invalid", "true");
    searchInput.title = err.message;
  }
}

const matches = (text) => {
  matcher.lastIndex = 0;
  return matcher.test(text);
};

const chosenLevels = () => new Set(levelButtons.filter((b) => b.getAttribute("aria-pressed") === "true").map((b) => b.dataset.levelFilter));

// Drover's own errors are always shown.
function filterEntry(e, levels) {
  e.found = !e.source || (!containerSelect.value || e.source.key === containerSelect.value) && (!matcher || matches(e.text) || matches(e.shown));
  e.visible = e.found && (!e.source || !levels.size || levels.has(e.level));
  e.row.hidden = !e.visible;
}

const highlights = window.Highlight && CSS.highlights ? new Highlight() : undefined;
if (highlights) CSS.highlights.set("log-match", highlights);

function highlight(e) {
  if (!highlights) return;
  for (const r of e.ranges ?? []) highlights.delete(r);
  e.ranges = undefined;
  if (!matcher || !e.visible) return;
  matcher.lastIndex = 0;
  const found = [...e.shown.matchAll(matcher)].filter((m) => m[0]);
  if (!found.length) return;
  const parts = [];
  const walker = document.createTreeWalker(e.message, NodeFilter.SHOW_TEXT);
  for (let n, at = 0; (n = walker.nextNode()); at += n.length) parts.push({ n, at });
  const place = (r, edge, i) => {
    const p = parts.find((p) => i <= p.at + p.n.length);
    r[edge](p.n, i - p.at);
  };
  e.ranges = found.map((m) => {
    const r = new Range();
    place(r, "setStart", m.index);
    place(r, "setEnd", m.index + m[0].length);
    highlights.add(r);
    return r;
  });
}

function showCounts() {
  const counts = {};
  let visible = 0;
  for (const e of entries) {
    if (e.found) counts[e.level] = (counts[e.level] ?? 0) + 1;
    if (e.visible) visible++;
  }
  for (const b of levelButtons) b.querySelector(".count").textContent = (counts[b.dataset.levelFilter] ?? 0).toLocaleString();
  const total = entries.length.toLocaleString();
  logsCount.textContent = visible === entries.length ? `${total} lines` : `${visible.toLocaleString()} of ${total} lines`;
  logsCount.title = dropped ? `Only the latest ${maxEntries.toLocaleString()} lines are kept. Download the logs to see them all.` : "";
  logsOutput.dataset.empty = visible ? "" : entries.length ? "No lines match the filters" : active ? "Waiting for log output…" : "No log output";
}

const atEnd = () => logsOutput.scrollHeight - logsOutput.scrollTop - logsOutput.clientHeight < 24;

function toEnd() {
  logsOutput.scrollTop = logsOutput.scrollHeight;
  unseen = 0;
  logsLatest.hidden = true;
}

function applyFilters() {
  const end = atEnd();
  readMatcher();
  const levels = chosenLevels();
  for (const e of entries) {
    filterEntry(e, levels);
    highlight(e);
  }
  showCounts();
  if (end) toEnd();
  saveFilters();
}

function addLines(lines) {
  const end = atEnd();
  const levels = chosenLevels();
  const added = [];
  for (const line of lines) {
    const e = parseLine(line);
    if (!e) continue;
    let lo = 0, hi = entries.length;
    if (!hi || entries[hi - 1].stamp <= e.stamp) lo = hi;
    while (lo < hi) {
      const mid = (lo + hi) >> 1;
      if (entries[mid].stamp <= e.stamp) lo = mid + 1;
      else hi = mid;
    }
    if (lo === entries.length) entries.push(e);
    else entries.splice(lo, 0, e);
    added.push(e);
    if (entries.length > maxEntries * 1.5) dropOldest();
  }
  dropOldest();
  const fresh = new Set(added.filter((e) => !e.gone));
  // Rows go in from the end, so each one's successor is already in place.
  let next = null;
  for (let i = entries.length - 1; i >= 0 && fresh.size; i--) {
    const e = entries[i];
    if (fresh.delete(e)) {
      buildRow(e);
      filterEntry(e, levels);
      highlight(e);
      logsOutput.insertBefore(e.row, next);
      if (!end && e.visible) unseen++;
    }
    next = e.row;
  }
  showCounts();
  if (end) toEnd();
  else if (unseen) {
    logsLatest.textContent = `↓ ${unseen.toLocaleString()} new ${unseen === 1 ? "line" : "lines"}`;
    logsLatest.hidden = false;
  }
}

function dropOldest() {
  if (entries.length <= maxEntries) return;
  dropped = true;
  for (const e of entries.splice(0, entries.length - maxEntries)) {
    e.gone = true;
    for (const r of e.ranges ?? []) highlights.delete(r);
    e.row?.remove();
  }
}

// Stream

function showState(state, text) {
  followButton.dataset.state = state;
  followButton.setAttribute("aria-pressed", String(state === "live"));
  followButton.title = state === "live" ? "Stop following" : "Reload and follow";
  logsStatus.textContent = text;
}

async function showLogs() {
  active?.abort();
  if (!logsForm.reportValidity()) return;
  const controller = new AbortController();
  active = controller;
  entries = [];
  sources = new Map();
  dropped = false;
  unseen = 0;
  logsLatest.hidden = true;
  highlights?.clear();
  logsOutput.replaceChildren();
  showSources();
  showCounts();
  saveFilters();
  showState("live", "Connecting…");

  let lines = [];
  let partial = "";
  let timer;
  const flush = () => {
    clearTimeout(timer);
    timer = undefined;
    if (active !== controller || !lines.length) return;
    const batch = lines;
    lines = [];
    addLines(batch);
  };
  let result = ["ended", "Ended"];
  try {
    const query = new URLSearchParams(new FormData(logsForm));
    query.set("follow", "on");
    query.set("timestamps", "on");
    const response = await fetch(logsForm.action + "?" + query, { signal: controller.signal });
    if (!response.ok) throw new Error(await response.text());
    showState("live", "Live");
    const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
    while (true) {
      const { value, done } = await reader.read();
      if (done) break;
      const parts = (partial + value).split("\n");
      partial = parts.pop();
      lines.push(...parts);
      timer ??= setTimeout(flush, 50);
    }
  } catch (err) {
    if (controller.signal.aborted) result = ["paused", "Paused"];
    else {
      result = ["ended", "Disconnected"];
      lines.push("Error: " + err.message.trim());
    }
  }
  if (partial) lines.push(partial);
  flush();
  if (active !== controller) return;
  active = undefined;
  showState(...result);
  showCounts();
}

// Filters are kept in the address, so that they survive a reload and can be
// shared. Display choices are kept for the browser.

function saveFilters() {
  const q = new URLSearchParams();
  for (const name of ["service", "node", "tail", "since"]) {
    const field = logsForm.elements[name];
    if (field.value && !(name === "tail" && field.value === "100")) q.set(name, field.value);
  }
  if (containerSelect.value) q.set("container", containerSelect.value);
  if (searchInput.value) q.set("q", searchInput.value);
  if (regexButton.getAttribute("aria-pressed") === "true") q.set("regex", "on");
  const levels = [...chosenLevels()];
  if (levels.length) q.set("level", levels.join(","));
  history.replaceState(history.state, "", location.pathname + (q.size ? "?" + q : ""));
}

function loadFilters() {
  const q = new URLSearchParams(location.search);
  const tail = logsForm.elements.tail;
  if ([...tail.options].some((o) => o.value === q.get("tail"))) tail.value = q.get("tail");
  logsForm.elements.since.value = q.get("since") ?? "";
  const container = q.get("container");
  if (container) containerSelect.add(new Option(container, container, true, true));
  searchInput.value = q.get("q") ?? "";
  regexButton.setAttribute("aria-pressed", String(q.get("regex") === "on"));
  const levels = (q.get("level") ?? "").split(",");
  for (const b of levelButtons) b.setAttribute("aria-pressed", String(levels.includes(b.dataset.levelFilter)));
  readMatcher();
}

function setUpDisplay(id, cls) {
  const box = document.getElementById(id);
  const key = "logs-" + cls;
  box.checked = (localStorage.getItem(key) ?? "on") === "on";
  const show = () => {
    const end = atEnd();
    logsOutput.classList.toggle(cls, box.checked);
    if (end) toEnd();
  };
  box.addEventListener("change", () => {
    localStorage.setItem(key, box.checked ? "on" : "off");
    show();
  });
  show();
}

const toggle = (b) => b.setAttribute("aria-pressed", String(b.getAttribute("aria-pressed") !== "true"));

logsForm.addEventListener("submit", (e) => {
  if (e.submitter?.name === "download") return;
  e.preventDefault();
});
for (const name of ["service", "node", "tail", "since"]) {
  logsForm.elements[name].addEventListener("change", () => {
    // Another service or node has other containers.
    if (name === "service" || name === "node") containerSelect.value = "";
    showLogs();
  });
}
let typing;
searchInput.addEventListener("input", () => {
  clearTimeout(typing);
  typing = setTimeout(applyFilters, 120);
});
containerSelect.addEventListener("change", applyFilters);
for (const b of [regexButton, ...levelButtons]) {
  b.addEventListener("click", () => {
    toggle(b);
    applyFilters();
  });
}
followButton.addEventListener("click", () => (active ? active.abort() : showLogs()));
logsLatest.addEventListener("click", toEnd);
logsOutput.addEventListener("scroll", () => {
  if (!logsLatest.hidden && atEnd()) toEnd();
});
logsOutput.addEventListener("click", (e) => {
  const source = e.target.closest("[data-source]")?.dataset.source;
  if (!source) return;
  containerSelect.value = containerSelect.value === source ? "" : source;
  applyFilters();
});
// A row's columns would be copied as separate lines.
logsOutput.addEventListener("copy", (e) => {
  const sel = getSelection();
  const rows = entries.filter((x) => x.visible && sel.containsNode(x.row, true));
  if (rows.length < 2) return;
  const timed = logsOutput.classList.contains("timestamps");
  e.clipboardData.setData("text/plain", rows.map((x) => [timed && x.stamp, sources.size > 1 && x.source && x.source.key + " |", x.text].filter(Boolean).join(" ")).join("\n") + "\n");
  e.preventDefault();
});
window.addEventListener("pagehide", () => active?.abort());
// A page restored from the back/forward cache has lost its stream.
window.addEventListener("pageshow", (e) => e.persisted && showLogs());

setUpDisplay("logs-timestamps", "timestamps");
setUpDisplay("logs-wrap", "wrap");
loadFilters();
showLogs();
