"use strict";
const $ = (id) => document.getElementById(id);
const REFRESH = 3000;
const groups = new Map(); // node ID -> section
const cards = new Map(); // agent key -> list item
const busy = new Map(); // agent key -> what is happening
const problems = new Map(); // agent key -> last error
let host = null;
let nodes = []; // hosts and Kubernetes clusters, as last listed
let timer = 0;
let epoch = 0; // drops replies that were overtaken by a change or sign-out

class SignedOut extends Error {}

async function call(method, path, body) {
  const r = await fetch(path, {
    method,
    headers: body ? { "Content-Type": "application/json" } : {},
    body: body && JSON.stringify(body),
  });
  const data = await r.json().catch(() => ({}));
  if (r.status === 401 && path !== "/login") throw new SignedOut();
  if (!r.ok) throw new Error(data.error || `The daemon replied ${r.status}.`);
  return data;
}

const agentPath = (a, sub) => `/v1/nodes/${encodeURIComponent(a.nodeID)}/agents/${encodeURIComponent(a.name)}/${sub}`;
const title = (a) => (a.nodeSelf ? a.name : `${a.nodeName}/${a.name}`);

function showLogin() {
  epoch++;
  clearTimeout(timer);
  host = null;
  for (const d of document.querySelectorAll("dialog[open]")) d.close();
  $("app").hidden = true;
  $("login").hidden = false;
  $("password").focus();
}

const looks = {
  running: "good",
  ready: "good",
  working: "good",
  done: "good",
  "waiting for you": "warn",
  "stopped by an error": "bad",
  restarting: "warn",
  failed: "bad",
  "needs setup": "warn",
  "stopped outside agentctl": "warn",
  "started outside agentctl": "warn",
  starting: "warn",
  moving: "move",
  "building image": "warn",
  "image build failed": "bad",
};
const isUp = (a) => ["running", "restarting", "started outside agentctl", "building image", "starting"].includes(a.state);

function note(a) {
  if (problems.has(a.key)) return problems.get(a.key);
  if (a.state === "failed") return "It kept crashing, so it was stopped. Open Screen to see why, then turn it on again.";
  if (a.state === "image build failed") return `Its image did not build. See Images under ${a.nodeName}, then turn it on again.`;
  if (a.state === "building image") return "It starts when its image is built. This can take some minutes.";
  if (a.note && a.live) return a.note;
  if (a.job && a.live) return a.job === "waiting for you" ? "Its job needs an answer from you to go on." : "It is doing a job. See Job.";
  if (a.building && a.live) return "A newer image is being built for it.";
  if (a.state === "needs setup" && a.type === "agy") return `Finish on ${a.nodeName} with: agentctl setup ${a.name}`;
  return "";
}

// place puts el at position i of its list, moving it only if needed.
function place(list, el, i) {
  if (list.children[i] !== el) list.insertBefore(el, list.children[i] || null);
}

const isIncompatible = (h) => h.status === "incompatible";

// versionOf says which agentctl a host runs, and the newest one if it is behind.
function versionOf(h) {
  if (!h.version) return "";
  const name = (v) => (v.build || "version unknown") + (nodes.some(isIncompatible) ? ` (protocol ${v.protocol})` : "");
  const newest = h.outdated && nodes.filter((x) => x.version && !x.outdated)[0];
  return `agentctl ${name(h.version)}${newest ? `, newest is ${name(newest.version)}` : ""}`;
}

function render(list) {
  nodes = list;
  const all = nodes.flatMap((h) =>
    h.agents.map((a) => ({ ...a, key: `${h.id}/${a.name}`, nodeID: h.id, nodeName: h.name, nodeSelf: h.self, nodeTarget: h.target || h.id, nodeKind: h.kind, live: h.self || h.status === "online", nodeMemory: h.memory_mb, nodeCPUs: h.cpus })),
  );
  const keys = new Set(all.map((a) => a.key));
  const ids = new Set(nodes.map((h) => h.id));
  for (const [map, keep] of [[cards, keys], [groups, ids]]) {
    for (const [k, el] of map) {
      if (!keep.has(k)) {
        el.remove();
        map.delete(k);
      }
    }
  }
  nodes.forEach((h, i) => {
    let g = groups.get(h.id);
    if (!g) {
      g = $("group").content.firstElementChild.cloneNode(true);
      groups.set(h.id, g);
    }
    place($("groups"), g, i);
    g.node = h;
    const live = h.self || h.status === "online";
    foldable(g, `node ${h.id}`, h.name);
    g.querySelector(".state span").textContent = h.error || (h.self ? "this host" : h.kind === "k8s" ? `cluster${h.via ? ` on ${h.via}` : ""} · ${h.status}` : h.status) + (h.outdated && live ? " · behind" : "");
    g.querySelector(".state").className = `state ${h.error || !live ? "bad" : h.outdated ? "warn" : ""}`;
    g.querySelector(".agents").classList.toggle("old", !live);
    const version = g.querySelector(".version");
    version.hidden = !h.outdated && !isIncompatible(h);
    if (version.textContent !== versionOf(h)) version.textContent = versionOf(h);
    const m = live && h.metrics;
    const load = g.querySelector(".load");
    load.hidden = !m;
    if (m) {
      const bad = (m.conditions || []).map((c) => pressure[c] || c);
      load.classList.toggle("warn", bad.length > 0);
      const text = `CPU ${Math.round(m.cpu_percent)}% · Memory ${gb(m.memory_used_mb)} of ${gb(m.memory_mb)} GB${h.kind === "k8s" ? "" : ` · Disk ${Math.round(m.disk_percent)}%`}${bad.length ? ` · ${bad.join(", ")}` : ""}`;
      if (load.textContent !== text) load.textContent = text;
    }
    const waits = h.agents.filter((a) => live && a.activity === "waiting for you").length;
    const failed = h.agents.filter((a) => a.state === "failed").length;
    const count = g.querySelector(".count");
    const parts = [`${h.agents.length || "No"} agent${h.agents.length === 1 ? "" : "s"}`];
    if (live && h.agents.length) parts.push(`${h.agents.filter((a) => a.state === "running").length} running`);
    if (waits) parts.push(`${waits} waiting for you`);
    if (failed) parts.push(`${failed} failed`);
    if (count.textContent !== parts.join(" · ")) count.textContent = parts.join(" · ");
    count.classList.toggle("warn", waits + failed > 0);
    g.querySelector(".add").hidden = !live || !!h.error;
    g.querySelector(".add").onclick = () => openAdd(h);
    g.querySelector(".images").hidden = !live || !!h.error;
    g.querySelector(".images").onclick = () => openImages(h);
    g.querySelector(".empty").hidden = h.agents.length > 0 || !live || !!h.error;
    renderAgents(g.querySelector(".agents"), all.filter((a) => a.nodeID === h.id));
  });
  const n = all.filter((a) => a.live && a.state === "running").length;
  const waiting = all.filter((a) => a.live && a.activity === "waiting for you").length;
  $("summary").textContent = `${n} of ${all.length} running${waiting ? ` · ${waiting} waiting for you` : ""}`;
  renderHealth(all);
  renderNow(all);
  arrive(all);
  document.title = `${waiting ? `(${waiting}) ` : ""}${host.name} · agentctl`;
}

// Nodes and agents are closed until tapped. What is open lasts as long as the tab.
const open = new Set(JSON.parse(sessionStorage.getItem("open") || "[]"));

function foldable(el, key, name) {
  const b = el.querySelector(":scope > .fold .toggle");
  if (b.textContent !== name) b.textContent = name;
  const show = () => {
    b.setAttribute("aria-expanded", open.has(key));
    el.querySelector(":scope > .body").hidden = !open.has(key);
  };
  b.onclick = () => {
    if (!open.delete(key)) open.add(key);
    sessionStorage.setItem("open", JSON.stringify([...open]));
    show();
  };
  show();
}

function renderAgents(list, agents) {
  agents.forEach((a, i) => {
    let el = cards.get(a.key);
    if (!el) {
      el = $("agent").content.firstElementChild.cloneNode(true);
      el.querySelector(".power").onclick = () => power(el.agent);
      el.querySelector(".restart").onclick = () => restart(el.agent);
      el.querySelector(".logs").onclick = () => openScreen(el.agent);
      el.querySelector(".limits").onclick = () => openLimits(el.agent);
      el.querySelector(".talks").onclick = () => openTalks(el.agent);
      el.querySelector(".remove").onclick = () => openRemove(el.agent);
      el.querySelector(".job").onclick = () => openJob(el.agent);
      el.querySelector(".move").onclick = () => openMove(el.agent);
      cards.set(a.key, el);
    }
    place(list, el, i);
    el.agent = a;
    foldable(el, `agent ${a.key}`, a.name);
    const doing = busy.get(a.key) || (a.state === "moving" ? "moving…" : "");
    const up = isUp(a);
    const set = (sel, text) => {
      const n = el.querySelector(sel);
      if (n.textContent !== text) n.textContent = text;
    };
    const shown = a.activity || a.state;
    set(".state span", doing || (a.live ? shown : `was ${shown}`));
    el.classList.toggle("moving", doing === "moving…");
    el.querySelector(".state").className = `state ${doing === "moving…" ? "move" : doing || !a.live ? "" : looks[shown] || ""}`;
    const signIn = a.auth === "account" ? "remote control" : a.auth === "apikey" ? "API key, no remote control" : "not signed in";
    // Limits come a moment after an agent on another host is first heard of.
    const using = a.live && a.used_memory_mb;
    const limits = using
      ? `CPU ${Math.round((a.used_cpus || 0) * 10) / 10} of ${a.cpus} · Memory ${gb(a.used_memory_mb)} of ${gb(a.memory_mb)} GB`
      : `limits ${a.cpus} CPUs, ${gb(a.memory_mb)} GB`;
    set(".facts", a.memory_mb ? `${a.type} · ${limits}` : a.type);
    set(".sign", `Sign-in: ${signIn}`);
    set(".image", a.image ? `Image: ${imageLabel(a.image)}` : "");
    set(".folder", a.dir);
    set(".note", note(a));
    el.querySelector(".note").hidden = !note(a);
    el.querySelector(".note").classList.toggle("error", problems.has(a.key));
    const unsigned = a.state === "needs setup";
    set(".power", unsigned ? "Sign in" : up ? "Turn off" : "Turn on");
    el.querySelector(".power").disabled = !a.live || !!doing || (unsigned ? a.type === "agy" : !a.auth);
    el.querySelector(".restart").disabled = !a.live || !!doing || !a.on;
    el.querySelector(".limits").disabled = !a.live || !!doing || !a.memory_mb;
    el.querySelector(".talks").hidden = a.type !== "claude";
    el.querySelector(".talks").disabled = !a.live || !!doing || !a.auth;
    el.querySelector(".logs").disabled = !a.live || !a.auth || a.state === "moving";
    el.querySelector(".job").hidden = a.type !== "claude";
    el.querySelector(".job").disabled = !a.live || !!doing || !a.auth || a.state === "moving";
    el.querySelector(".move").hidden = a.type !== "claude" || !elsewhere(a).length;
    el.querySelector(".remove").disabled = !a.live || !!doing;
    el.querySelector(".move").disabled = !a.live || !!doing || !a.auth;
    el.querySelector(".grip").hidden = !draggable(el);
  });
}

// The pages are #agents, #notifications and #health. #agent/WHERE/NAME opens one
// agent; notifications on the phone lead there too. #node/WHERE opens one node
// or cluster and closes the others.
const pages = ["health", "agents", "notifications"]; // the first is shown by default
let page = "";
let wanted = null; // the agent to open, once the agents are known
let wantedNode = null; // the node to open, the same
const agentLink = (target, name) => `#agent/${encodeURIComponent(target)}/${encodeURIComponent(name)}`;

function route() {
  const [kind, ...rest] = location.hash.slice(1).split("/");
  $("missing").hidden = true;
  if (kind === "agent" && rest.length === 2) {
    try {
      wanted = { target: decodeURIComponent(rest[0]), name: decodeURIComponent(rest[1]) };
    } catch {} // not one of our links
    page = "agents";
    history.replaceState(null, "", "#agents"); // so that a reload does not jump again, and the link works twice
  } else {
    page = pages.includes(kind) ? kind : pages[0];
    if (kind === "node" && rest.length === 1) {
      page = "agents";
      try {
        wantedNode = decodeURIComponent(rest[0]);
      } catch {} // not one of our links
      history.replaceState(null, "", "#agents");
    }
    window.scrollTo(0, 0);
  }
}
window.onhashchange = () => {
  route();
  if (!$("app").hidden) refresh();
  showPage();
};
route();

function showPage() {
  for (const p of pages) {
    $(`page-${p}`).hidden = p !== page;
    const a = document.querySelector(`nav a[href="#${p}"]`);
    if (p === page) a.setAttribute("aria-current", "page");
    else a.removeAttribute("aria-current");
  }
}

// arrive opens the wanted agent. If it has moved, that is the one of its name.
function arrive(all) {
  if (wantedNode !== null) {
    const h = nodes.find((h) => (h.target || h.id) === wantedNode);
    wantedNode = null;
    if (h) {
      for (const x of nodes) {
        if (open.has(`node ${x.id}`) !== (x === h)) groups.get(x.id).querySelector(":scope > .fold .toggle").click();
      }
      showPage();
      requestAnimationFrame(() => groups.get(h.id).scrollIntoView({ block: "nearest" }));
    } else {
      $("missing").textContent = "That node is not there any more.";
      $("missing").hidden = false;
    }
  }
  if (!wanted) return;
  const { target, name } = wanted;
  wanted = null;
  const named = all.filter((a) => a.name === name);
  const a = named.find((a) => a.nodeTarget === target) || (named.length === 1 ? named[0] : null);
  if (!a) {
    $("missing").textContent = `The agent ${name} is not there any more.`;
    $("missing").hidden = false;
    return;
  }
  for (const d of document.querySelectorAll("dialog[open]")) d.close();
  const el = cards.get(a.key);
  for (const [x, key] of [[groups.get(a.nodeID), `node ${a.nodeID}`], [el, `agent ${a.key}`]]) {
    if (!open.has(key)) x.querySelector(":scope > .fold .toggle").click();
  }
  showPage();
  el.classList.add("found");
  setTimeout(() => el.classList.remove("found"), 4000);
  requestAnimationFrame(() => {
    el.scrollIntoView({ block: "start" });
    el.querySelector(".toggle").focus({ preventScroll: true });
  });
}

const kinds = {
  waiting: ["warn", "Waiting for you"],
  done: ["good", "Done"],
  error: ["bad", "Stopped by an error"],
  crash: ["bad", "Kept crashing, so it was turned off"],
  job: ["bad", "Did not finish its job"],
};

function ago(t) {
  const s = (Date.now() - t) / 1000;
  if (s < 60) return "just now";
  if (s < 3600) return `${Math.floor(s / 60)} min ago`;
  if (s < 86400) return `${Math.floor(s / 3600)} h ago`;
  return t.toLocaleString([], { dateStyle: "medium", timeStyle: "short" });
}

function eventRow({ target, node, agent, look, text, time, fresh }) {
  const li = document.createElement("li");
  const a = document.createElement("a");
  const who = document.createElement("strong");
  const state = document.createElement("span");
  a.href = agentLink(target, agent);
  who.textContent = `${node}/${agent}`;
  a.append(who);
  if (time) {
    const t = document.createElement("time");
    t.dateTime = time.toISOString();
    t.title = time.toLocaleString();
    t.textContent = ago(time);
    a.append(t);
  }
  state.className = `state ${look}`;
  state.append(document.createElement("i"), text);
  a.append(state);
  li.append(a);
  li.classList.toggle("new", !!fresh);
  return li;
}

// fill redraws a list only when it changed, so that a tap is not lost.
function fill(list, rows, make) {
  const now = JSON.stringify(rows);
  if (list.drawn === now) return;
  list.drawn = now;
  list.replaceChildren(...rows.map(make));
}

function renderNow(all) {
  const rows = all
    .filter((a) => a.live && (["waiting for you", "stopped by an error"].includes(a.activity) || ["failed", "image build failed"].includes(a.state)))
    .map((a) => ({ target: a.nodeTarget, node: a.nodeName, agent: a.name, look: looks[a.activity || a.state], text: a.activity || (a.state === "failed" ? "kept crashing" : a.state) }));
  $("now").hidden = !rows.length;
  fill($("now-list"), rows, eventRow);
}

const events = new Map(); // node ID -> its events, kept while it is offline
let shownEvents = 10;
let eventsDue = 0;
let eventsBusy = false;
// What was read is remembered by this browser only.
let seen = Number(localStorage.getItem("seen") || 0);
let seenBefore = seen; // what counts as new while the page is open

async function loadEvents() {
  const here = page === "notifications";
  if (eventsBusy || (!here && Date.now() < eventsDue)) return renderEvents();
  eventsBusy = true;
  eventsDue = Date.now() + 15000;
  const hosts = nodes.filter((h) => h.kind !== "k8s"); // a cluster's are with the host that manages it
  const missing = [];
  const jobs = hosts.map(async (h) => {
    try {
      if (!h.self && h.status !== "online") throw new Error();
      events.set(h.id, (await call("GET", nodePath(h.id, "events"))).map((e) => ({ ...e, node: e.node || e.host }))); // older hosts say host
    } catch {
      missing.push(h.name); // off, or runs a version without this
    }
  });
  if (here) jobs.push(loadPush());
  await Promise.all(jobs);
  eventsBusy = false;
  $("events-note").textContent = missing.length ? `Notifications from ${missing.join(", ")} may be missing: it can’t be reached or needs an update.` : "";
  renderEvents();
}

function renderEvents() {
  const all = [...events.values()].flat().map((e) => ({ ...e, time: new Date(e.time) })).sort((a, b) => b.time - a.time);
  const newest = all.length ? +all[0].time : 0;
  if (page === "notifications" && !document.hidden && newest > seen) {
    seen = newest;
    localStorage.setItem("seen", seen);
  } else if (page !== "notifications") {
    seenBefore = seen;
  }
  const unread = all.filter((e) => e.time > seen).length;
  $("unread").hidden = !unread;
  $("unread").textContent = unread > 99 ? "99+" : unread;
  $("unread").setAttribute("aria-label", `${unread} new`);
  if (page !== "notifications") return;
  if (!all.length && !$("events-note").textContent) $("events-note").textContent = "Nothing yet. You will see here when an agent is done or needs you.";
  const rows = all.slice(0, shownEvents).map((e) => ({ ...e, look: (kinds[e.kind] || [""])[0], text: (kinds[e.kind] || ["", e.kind])[1], fresh: e.time > seenBefore, ago: ago(e.time) }));
  fill($("events"), rows, eventRow);
  $("events-more").hidden = all.length <= shownEvents;
}
$("events-more").onclick = () => {
  shownEvents += 50;
  renderEvents();
};

// Moves, jobs and image builds that are under way, and for a while how they ended.
let workBusy = false;
let work = [];
const workID = (w) => `${w.kind} ${w.target} ${w.name} ${w.started}`;
const cleared = new Set(JSON.parse(localStorage.getItem("cleared") || "[]"));

async function loadWork() {
  if (workBusy) return;
  workBusy = true;
  const hosts = nodes.filter((h) => h.kind !== "k8s" && (h.self || h.status === "online"));
  const lists = await Promise.all(hosts.map((h) => call("GET", nodePath(h.id, "work")).catch(() => [])));
  workBusy = false;
  work = lists.flat();
  renderWork();
}

function renderWork() {
  const active = work.filter((w) => !w.ended);
  const shown = [...active, ...work.filter((w) => w.ended && !cleared.has(workID(w)))];
  $("ongoing").hidden = !active.length;
  $("ongoing").textContent = active.length;
  $("ongoing").setAttribute("aria-label", `${active.length} under way`);
  $("work").hidden = !shown.length;
  $("work-title").textContent = active.length ? "Under way" : "Just finished";
  $("work-clear").hidden = shown.length === active.length;
  // The time is part of a row, so that it keeps running.
  fill($("work-list"), shown.map((w) => ({ ...w, when: w.ended ? ago(new Date(w.ended)) : lasting(new Date(w.started)) })), workRow);
}
$("work-clear").onclick = () => {
  const ids = work.filter((w) => w.ended).map(workID);
  cleared.clear(); // the ones before are not listed any more
  for (const id of ids) cleared.add(id);
  localStorage.setItem("cleared", JSON.stringify(ids));
  renderWork();
};

function lasting(since) {
  const s = Math.max(0, Math.round((Date.now() - since) / 1000));
  return s < 60 ? `${s} s` : s < 3600 ? `${Math.floor(s / 60)} min` : `${Math.floor(s / 3600)} h ${Math.floor((s % 3600) / 60)} min`;
}

function workRow(w) {
  const make = (tag, text, cls) => {
    const el = document.createElement(tag);
    if (text) el.textContent = text;
    if (cls) el.className = cls;
    return el;
  };
  const li = make("li");
  const moved = w.kind === "move" && w.state === "done";
  const what = {
    move: `${w.ended ? (moved ? "Moved" : "Move of") : "Moving"} ${w.name} from ${w.node} to ${w.to}`,
    job: `Job for ${w.node}/${w.name}`,
    build: `Image ${imageLabel(w.name)} on ${w.node}`,
  }[w.kind] || w.name;
  const top = make("div", "", "top");
  if (w.kind === "build") {
    top.append(make("strong", what));
  } else {
    const a = make("a", what);
    a.href = agentLink(moved ? w.to_target : w.target, w.name);
    top.append(a);
  }
  const look = w.state === "done" ? "good" : w.state === "failed" ? "bad" : w.state === "waiting for you" ? "warn" : w.kind === "move" ? "move" : "busy";
  const word = w.ended ? w.state : w.kind === "build" ? "building" : w.kind === "move" ? "moving" : w.state;
  const state = make("span", "", `state ${look}`);
  state.append(make("i"), word);
  top.append(state);
  li.append(top);
  if (w.text) li.append(make("p", w.text, "what"));
  if (w.message) li.append(make("p", w.message));
  if (w.total_mb && !w.ended) {
    const track = make("div", "", "bar-track");
    const percent = Math.min(100, (100 * (w.done_mb || 0)) / w.total_mb);
    track.setAttribute("role", "progressbar");
    track.setAttribute("aria-label", what);
    track.setAttribute("aria-valuenow", Math.round(percent));
    const bar = make("i");
    bar.style.width = `${percent}%`;
    track.append(bar);
    li.append(track, make("p", `${w.done_mb || 0} of ${w.total_mb} MB · ${w.when}`));
  } else {
    li.append(make("p", w.ended ? w.when : `for ${w.when}`));
  }
  return li;
}

let pushBusy = false;
function renderPush(s) {
  $("push-state").textContent = s.url ? "Notifications are sent to your phone through ntfy." : "Off. They need the free ntfy app, and hold only the names of the node and agent and what happened.";
  $("push-on").hidden = !!s.url;
  $("push-set").hidden = !s.url;
  $("push-topic").textContent = s.url;
  if (s.url) $("push-topic").href = s.url;
  for (const c of $("push-kinds").querySelectorAll("input")) c.checked = !(s.skip || []).includes(c.value);
}
async function loadPush() {
  if (pushBusy) return;
  const s = await call("GET", "/v1/notify").catch(() => null);
  if (s && !pushBusy) renderPush(s);
}
async function push(button, method, path, body, done) {
  if (pushBusy) return;
  pushBusy = true;
  button.disabled = true;
  $("push-note").classList.remove("error");
  $("push-note").textContent = "";
  try {
    const s = await call(method, path, body);
    if (s && "url" in s) renderPush(s);
    $("push-note").textContent = done;
  } catch (e) {
    if (e instanceof SignedOut) showLogin();
    $("push-note").textContent = e instanceof TypeError ? "Can’t reach this host." : e.message;
    $("push-note").classList.add("error");
  }
  button.disabled = false;
  pushBusy = false;
  loadPush();
}
$("push-on").onclick = (e) => push(e.target, "POST", "/v1/notify/on", {}, "On. Now subscribe to the address above, then send a test.");
$("push-test").onclick = (e) => push(e.target, "POST", "/v1/notify/test", {}, "Sent. It should be on your phone now.");
$("push-kinds").onchange = () =>
  push($("push-kinds"), "PUT", "/v1/notify/skip", { skip: [...$("push-kinds").querySelectorAll("input:not(:checked)")].map((c) => c.value) }, "Saved.");

function renderHealth(all) {
  const isLive = (h) => h.self || h.status === "online";
  const blocked = (h) => `Nothing can be done with it from ${host.name} until ${h.outdated ? h.name : host.name} is updated`;
  const wrong = (h) => (h.error ? [h.error] : isIncompatible(h) ? [blocked(h)] : isLive(h) ? ((h.metrics || {}).conditions || []).map((c) => pressure[c] || c) : []);
  const bad = nodes.filter((h) => wrong(h).length).length;
  const off = nodes.filter((h) => !isLive(h) && !isIncompatible(h)).length;
  const old = nodes.filter((h) => h.outdated && isLive(h)).length; // not known of hosts that are off
  $("unwell").hidden = !bad;
  $("unwell").textContent = bad;
  $("unwell").setAttribute("aria-label", `${bad} with a problem`);
  $("verdict").textContent = (bad ? `${bad} of ${nodes.length} need${bad === 1 ? "s" : ""} attention` : old ? "" : off ? "Everything that is online is fine" : "Everything is fine") + (old ? `${bad ? " · " : ""}${old} host${old === 1 ? " is" : "s are"} behind` : "") + (off ? ` · ${off} offline` : "");
  const list = $("health");
  while (list.children.length > nodes.length) list.lastChild.remove();
  nodes.forEach((h, i) => {
    let el = list.children[i];
    if (!el) list.append((el = $("node").content.firstElementChild.cloneNode(true)));
    const live = isLive(h);
    const problems = wrong(h);
    const m = live && h.metrics;
    const link = el.querySelector("h3 a");
    if (link.textContent !== h.name) link.textContent = h.name;
    link.href = `#node/${encodeURIComponent(h.target || h.id)}`;
    el.querySelector(".state").className = `state ${problems.length ? "bad" : h.outdated ? "warn" : live ? "good" : ""}`;
    el.querySelector(".state span").textContent = isIncompatible(h) ? h.status : problems.length ? "needs attention" : !live ? h.status : h.outdated ? "behind" : "healthy";
    el.querySelector(".wrong").textContent = problems.join(" · ");
    el.querySelector(".wrong").hidden = !problems.length;
    el.querySelector(".meters").hidden = !m;
    const meter = (is, percent, text, over) => {
      const x = el.querySelector(`[data-is="${is}"]`);
      x.hidden = percent === null;
      if (percent === null) return;
      const p = Math.max(0, Math.min(100, percent));
      const track = x.querySelector(".bar-track");
      track.setAttribute("aria-valuenow", Math.round(p));
      track.setAttribute("aria-valuetext", text);
      track.firstElementChild.style.width = `${p}%`;
      x.querySelector(".value").textContent = text;
      x.classList.toggle("over", over);
    };
    if (m) {
      const has = (c) => (m.conditions || []).includes(c);
      meter("cpu", m.cpu_percent, `${Math.round(m.cpu_percent)}% of ${h.cpus} CPUs`, has("CPUPressure"));
      meter("memory", m.memory_mb ? (100 * m.memory_used_mb) / m.memory_mb : 0, `${gb(m.memory_used_mb)} of ${gb(m.memory_mb)} GB`, has("MemoryPressure"));
      meter("disk", h.kind === "k8s" ? null : m.disk_percent, `${Math.round(m.disk_percent)}% full`, has("DiskPressure"));
    }
    const up = h.agents.filter((a) => a.state === "running").length;
    const facts = [h.kind === "k8s" ? `Kubernetes cluster${h.via ? ` on ${h.via}` : ""}` : h.self ? "This host" : "Linked host"];
    facts.push(h.agents.length ? (live ? `${up} of ${h.agents.length} agents running` : `${h.agents.length} agent${h.agents.length === 1 ? "" : "s"}`) : "no agents");
    if (h.version) facts.push(versionOf(h));
    const last = new Date(h.last_seen);
    if (!live && !isIncompatible(h) && last.getFullYear() > 2000) facts.push(`last seen ${ago(last)}`);
    el.querySelector(".count").textContent = facts.join(" · ");
    const using = all
      .filter((a) => a.nodeID === h.id && live && (a.used_memory_mb || a.state === "moving"))
      .sort((a, b) => (b.used_memory_mb || 0) - (a.used_memory_mb || 0))
      .map((a) => a.state === "moving" ? { target: a.nodeTarget, name: a.name, cpus: "", memory: "moving…", moving: true } : ({ target: a.nodeTarget, name: a.name, cpus: `${Math.round((a.used_cpus || 0) * 10) / 10} of ${a.cpus}`, memory: `${gb(a.used_memory_mb)} of ${gb(a.memory_mb)} GB` }));
    el.querySelector("table").hidden = !using.length;
    fill(el.querySelector("tbody"), using, (u) => {
      const tr = document.createElement("tr");
      if (u.moving) tr.className = "moving";
      const a = Object.assign(document.createElement("a"), { href: agentLink(u.target, u.name), textContent: u.name });
      const cells = [a, u.cpus, u.memory].map((c) => {
        const td = document.createElement("td");
        td.append(c);
        return td;
      });
      tr.append(...cells);
      return tr;
    });
  });
}

function renderHosts(hosts) {
  $("others").hidden = hosts.length === 0;
  $("hosts").replaceChildren(
    ...hosts.map((h) => {
      const li = document.createElement("li");
      const state = document.createElement("span");
      li.append(h.name, state);
      state.textContent = h.status + (h.degraded ? ", low on disk" : "");
      return li;
    }),
  );
}

const pressure = { DiskPressure: "low on disk", MemoryPressure: "short of memory", CPUPressure: "CPUs overloaded", PIDPressure: "too many processes", NetworkUnavailable: "a machine has no network", NodeNotReady: "a machine is not ready" };
const gb = (mb) => Math.round((mb / 1024) * 10) / 10;

async function refresh() {
  clearTimeout(timer);
  const mine = ++epoch;
  try {
    if (!host) host = await call("GET", "/v1/host");
    const [all, hosts] = await Promise.all([call("GET", "/v1/all"), call("GET", "/v1/nodes")]);
    if (mine !== epoch) return;
    $("host").textContent = host.name;
    render(all);
    renderHosts(hosts.filter((h) => !h.self && !h.linked));
    $("banner").hidden = true;
    $("login").hidden = true;
    $("app").hidden = false;
    showPage();
    loadEvents();
    loadWork();
  } catch (e) {
    if (mine !== epoch) return;
    if (e instanceof SignedOut) return showLogin();
    $("app").hidden = false;
    $("banner").textContent = e instanceof TypeError ? "Can’t reach this host. Trying again…" : e.message;
    $("banner").hidden = false;
  }
  if (!document.hidden) timer = setTimeout(refresh, REFRESH);
}

async function change(a, doing, method, sub, body) {
  const name = a.key;
  if (busy.has(name)) return;
  busy.set(name, doing);
  problems.delete(name);
  refresh();
  try {
    await call(method, agentPath(a, sub), body);
  } catch (e) {
    if (e instanceof SignedOut) {
      busy.delete(name);
      return showLogin();
    }
    if (e instanceof TypeError) {
      // Common in a browser on the host itself, where starting or stopping a
      // container counts as a network change. The daemon carries on regardless.
      const text = "The connection dropped for a moment. Check the state shown here before trying again.";
      problems.set(name, text);
      setTimeout(() => problems.get(name) === text && problems.delete(name), 10000);
    } else {
      problems.set(name, e.message);
    }
  }
  busy.delete(name);
  refresh();
}

function ask(title, text, ok) {
  $("confirm-title").textContent = title;
  $("confirm-text").textContent = text;
  $("confirm-ok").textContent = ok;
  $("confirm").returnValue = "";
  $("confirm").showModal();
  return new Promise((done) => {
    $("confirm").onclose = () => done($("confirm").returnValue === "ok");
  });
}

const interrupts = "Anything it is doing now is interrupted. Its conversation is kept.";

async function power(a) {
  if (a.state === "needs setup") return openAdd(null, a);
  if (isUp(a)) {
    if (await ask(`Turn off ${title(a)}?`, interrupts, "Turn off")) change(a, "turning off…", "PUT", "state", { state: "off" });
  } else {
    change(a, "turning on…", "PUT", "state", { state: "on" });
  }
}

async function restart(a) {
  if (await ask(`Restart ${title(a)}?`, interrupts, "Restart")) change(a, "restarting…", "POST", "restart");
}

const imageLabel = (name) => (name === "base" ? "standard" : name);

// fillImages offers a node's images in a list. It returns whether that worked.
async function fillImages(select, nodeID, chosen, still) {
  select.replaceChildren(new Option(imageLabel(chosen), chosen));
  const list = await call("GET", nodePath(nodeID, "images")).catch(() => null);
  if (!list || !still()) return;
  const picked = select.value;
  const names = list.map((i) => i.name);
  if (!names.includes(chosen)) names.push(chosen);
  select.replaceChildren(...names.map((n) => new Option(imageLabel(n), n)));
  select.value = picked;
}

let imagesFor = 0; // counts openings of the dialog
async function openImages(h) {
  const mine = ++imagesFor;
  let viewing = false;
  const note = (text, bad) => {
    $("images-note").textContent = text;
    $("images-note").hidden = !text;
    $("images-note").classList.toggle("error", !!bad);
  };
  const view = async (what, get) => {
    let text;
    try {
      text = await get();
    } catch (e) {
      if (e instanceof SignedOut) return showLogin();
      return note(e.message, true);
    }
    if (mine !== imagesFor) return;
    viewing = true;
    $("images-what").textContent = what;
    $("images-text").textContent = text || "Nothing yet.";
    $("images-view").hidden = false;
    $("images-list").hidden = true;
  };
  const back = () => {
    viewing = false;
    $("images-view").hidden = true;
    $("images-list").hidden = false;
  };
  const path = (i, sub) => nodePath(h.id, `images/${encodeURIComponent(i.name)}${sub}`);
  const item = (i) => {
    const li = document.createElement("li");
    const add = (parent, tag, text, cls) => {
      const el = document.createElement(tag);
      el.textContent = text;
      if (cls) el.className = cls;
      parent.append(el);
      return el;
    };
    const top = add(li, "div", "", "top");
    add(top, "h3", imageLabel(i.name));
    const state = add(top, "span", "", `state ${{ ready: "good", "out of date": "warn", building: "warn" }[i.state] || ""}`);
    add(state, "i", "");
    add(state, "span", i.state);
    if (i.note) add(li, "p", i.note, i.failed ? "error" : "");
    const facts = [];
    if (i.built) facts.push(`${(i.size_mb / 1000).toFixed(1)} GB`, `built ${new Date(i.built).toLocaleDateString([], { dateStyle: "medium" })}`);
    facts.push(i.agents.length ? `used by ${i.agents.join(", ")}` : "not used here");
    add(li, "p", facts.join(" · "));
    if (i.name === "base") return li;
    const buttons = add(li, "div", "", "buttons");
    if (i.state !== "ready" && i.state !== "building") {
      add(buttons, "button", i.failed ? "Try again" : "Build now").onclick = async (e) => {
        e.target.disabled = true;
        try {
          await call("POST", path(i, "/build"), {});
        } catch (err) {
          if (err instanceof SignedOut) return showLogin();
          return note(err.message, true);
        }
        load();
      };
    }
    add(buttons, "button", "Recipe").onclick = () => view(`Recipe of ${i.name}`, async () => (await call("GET", path(i, ""))).text);
    if (i.state === "building" || i.failed) add(buttons, "button", "Build output").onclick = () => view(`Output of ${i.name}`, () => call("GET", path(i, "/log")));
    return li;
  };
  let last = "";
  const load = async () => {
    let list;
    try {
      list = await call("GET", nodePath(h.id, "images"));
    } catch (e) {
      if (mine !== imagesFor) return;
      if (e instanceof SignedOut) return showLogin();
      return note(e instanceof TypeError ? "Can’t reach this host." : e.message, true);
    }
    if (mine !== imagesFor) return;
    note(list.length > 1 ? "" : "There are no images of your own yet.");
    // Redrawn only when something changed, so that a tap is not lost.
    if (last !== (last = JSON.stringify(list))) $("images-list").replaceChildren(...list.map(item));
  };
  $("images-title").textContent = `Images on ${h.name}`;
  $("images-list").replaceChildren();
  $("images-back").onclick = back;
  back();
  note("Loading…");
  if (!$("images").open) $("images").showModal();
  while (mine === imagesFor) {
    if (!viewing && !document.hidden) await load();
    await new Promise((r) => setTimeout(r, REFRESH));
  }
}
$("images-close").onclick = () => $("images").close();
$("images").onclose = () => {
  imagesFor++;
  refresh();
};

let limitsFor = null;
function openLimits(a) {
  limitsFor = a;
  $("limits-title").textContent = `Settings for ${title(a)}`;
  $("memory").value = gb(a.memory_mb);
  $("cpus").value = a.cpus;
  $("limits-hint").textContent = a.nodeKind === "k8s"
    ? `${a.nodeName} can give one agent up to ${gb(a.nodeMemory)} GB. These apply at once if the cluster allows it.`
    : `${a.nodeName} has ${gb(a.nodeMemory)} GB and ${a.nodeCPUs} CPUs. These apply at once, without a restart.`;
  $("limits-error").textContent = "";
  fillImages($("image"), a.nodeID, a.image || "base", () => limitsFor === a);
  $("limits").showModal();
}
$("limits-cancel").onclick = () => $("limits").close();
$("limits-form").onsubmit = async (e) => {
  e.preventDefault();
  const body = {};
  // Send only what changed, so a rounded number on screen is never saved back.
  if (+$("memory").value !== gb(limitsFor.memory_mb)) body.memory_mb = Math.round(+$("memory").value * 1024);
  if (+$("cpus").value !== limitsFor.cpus) body.cpus = +$("cpus").value;
  try {
    if (Object.keys(body).length) await call("PUT", agentPath(limitsFor, "limits"), body);
    if ($("image").value !== (limitsFor.image || "base")) await call("PUT", agentPath(limitsFor, "image"), { image: $("image").value });
    $("limits").close();
    refresh();
  } catch (err) {
    if (err instanceof SignedOut) return showLogin();
    $("limits-error").textContent = err.message;
  }
};

// elsewhere lists where an agent could go.
const elsewhere = (a) => nodes.filter((h) => h.target && h.id !== a.nodeID && (h.self || h.status === "online"));

let jobFor = 0; // counts openings of the dialog
async function openJob(a) {
  const mine = ++jobFor;
  const show = (j) => {
    const busy = !!j && !j.ended;
    $("job-last").hidden = !j;
    if (j) {
      const took = j.ended && Math.max(1, Math.round((new Date(j.ended) - new Date(j.started)) / 60000));
      $("job-state").className = `state ${{ done: "good", failed: "bad", "waiting for you": "warn" }[j.state] || ""}`;
      $("job-state").lastElementChild.textContent = busy ? `Job: ${j.state}, started ${ago(new Date(j.started))}` : `Last job: ${j.state}, ${ago(new Date(j.ended))}, took ${took} min${j.note ? `. Note: ${j.note}` : ""}`;
      if ($("job-text").textContent !== j.text) $("job-text").textContent = j.text;
      if ($("job-result").textContent !== (j.result || "")) $("job-result").textContent = j.result || "";
    }
    $("job-new").hidden = $("job-ok").hidden = busy;
  };
  const get = () => call("GET", agentPath(a, "job")).catch((e) => {
    if (e instanceof SignedOut) showLogin();
    return null; // none yet, or cannot be reached
  });
  $("job-title").textContent = `Job for ${title(a)}`;
  $("job-error").textContent = "";
  $("job-hint").textContent = a.on ? "The agent is on, and stays on after the job." : "The agent is turned on for this and off again when it is done. If it asks you something, it waits.";
  $("job-ok").disabled = false;
  show(null);
  $("job-form").onsubmit = async (e) => {
    e.preventDefault();
    $("job-ok").disabled = true;
    $("job-error").textContent = "";
    try {
      const j = await call("POST", agentPath(a, "job"), { text: $("job-what").value, fresh: $("job-fresh").checked });
      $("job-what").value = "";
      if (mine === jobFor) show(j);
      refresh();
    } catch (err) {
      if (err instanceof SignedOut) return showLogin();
      if (mine === jobFor) $("job-error").textContent = err instanceof TypeError ? "Can’t reach this host." : err.message;
    }
    $("job-ok").disabled = false;
  };
  $("job").showModal();
  while (mine === jobFor) {
    const j = document.hidden || $("job-ok").disabled ? null : await get();
    if (mine === jobFor && j) show(j);
    await new Promise((r) => setTimeout(r, REFRESH));
  }
}
$("job-close").onclick = () => $("job").close();
$("job").onclose = () => {
  if (!$("job").open) jobFor++;
};

let moving = null;
let replacing = ""; // the old copy that the owner was told about

function showOld(old) {
  replacing = old ? old.check : "";
  $("move-old").hidden = !old;
  $("move-ok").textContent = old ? "Replace old copy" : "Move";
  if (!old) return;
  const has = [];
  if (old.unchecked) has.push("It could not be checked for unsaved work.");
  if (old.changes) has.push(`It has ${old.changes} file${old.changes === 1 ? "" : "s"} with uncommitted changes.`);
  if (old.commit_count) has.push(`It has ${old.commit_count} commit${old.commit_count === 1 ? "" : "s"} that the agent does not have: ${(old.commits || []).join("; ")}.`);
  $("move-old").textContent = `There is an old copy of this agent there. ${has.join(" ") || "It has no work that the agent does not have."} It is deleted once the agent has arrived.`;
}
function openMove(a, target) {
  moving = a;
  $("move-title").textContent = `Move ${title(a)}`;
  $("move-to").replaceChildren(...elsewhere(a).map((h) => new Option(h.kind === "k8s" ? `${h.name} (cluster)` : h.name, h.target)));
  if (target) $("move-to").value = target;
  $("move-error").textContent = "";
  $("move-ok").disabled = false;
  showOld(null);
  $("move").showModal();
}
// An agent can be dragged to another node: by its header with a mouse, by its grip
// with a finger, so that the page still scrolls. Browsers have no drag and drop of
// their own for touch. Dropping it only opens the dialog.
const draggable = (card) => !card.querySelector(".move").hidden && !card.querySelector(".move").disabled;
let drag = null;

$("groups").addEventListener("pointerdown", (e) => {
  const card = e.target.closest(".agent");
  const from = e.target.closest(e.pointerType === "mouse" ? ".agent > .fold" : ".grip");
  if (drag || !card || !from || e.button !== 0 || !draggable(card)) return;
  drag = { card, agent: card.agent, id: e.pointerId, x: e.clientX, y: e.clientY, startX: e.clientX, startY: e.clientY, ghost: null, over: null };
});
window.addEventListener("pointermove", (e) => {
  if (!drag || e.pointerId !== drag.id) return;
  drag.x = e.clientX;
  drag.y = e.clientY;
  if (!drag.ghost) {
    if (Math.hypot(drag.x - drag.startX, drag.y - drag.startY) < 8) return; // still a click
    lift();
  }
  hover();
});
window.addEventListener("pointerup", (e) => {
  if (!drag || e.pointerId !== drag.id) return;
  const { agent, over, ghost } = drag;
  drop();
  if (!ghost) return;
  // The click that follows would open or close whatever is under the mouse.
  const swallow = (c) => c.stopPropagation();
  window.addEventListener("click", swallow, { capture: true, once: true });
  setTimeout(() => window.removeEventListener("click", swallow, true));
  if (over) openMove(agent, over.node.target);
});
window.addEventListener("pointercancel", (e) => drag && e.pointerId === drag.id && drop());
window.addEventListener("blur", () => drag && drop());
window.addEventListener("keydown", (e) => e.key === "Escape" && drag && drop());
document.addEventListener("selectstart", (e) => drag && e.preventDefault());

function lift() {
  drag.targets = new Set(elsewhere(drag.agent).map((h) => h.target));
  drag.ghost = document.createElement("div");
  drag.ghost.className = "ghost";
  document.body.append(drag.ghost);
  document.body.classList.add("dragging");
  drag.card.classList.add("lifted");
  for (const g of groups.values()) g.classList.toggle("target", drag.targets.has(g.node.target));
  const scroll = () => {
    if (!drag || !drag.ghost) return;
    const edge = 70;
    const by = drag.y < edge ? drag.y - edge : drag.y > innerHeight - edge ? drag.y - innerHeight + edge : 0;
    if (by) {
      window.scrollBy(0, by / 5);
      hover();
    }
    requestAnimationFrame(scroll);
  };
  scroll();
}

function hover() {
  const at = document.elementFromPoint(drag.x, drag.y);
  const g = at && at.closest(".group");
  drag.over = g && drag.targets.has(g.node.target) ? g : null;
  for (const x of groups.values()) x.classList.toggle("over", x === drag.over);
  drag.ghost.textContent = drag.over ? `Move ${drag.agent.name} to ${drag.over.node.name}` : drag.agent.name;
  drag.ghost.style.left = `${Math.min(drag.x + 12, innerWidth - drag.ghost.offsetWidth - 8)}px`;
  drag.ghost.style.top = `${drag.y - 44}px`; // where a finger does not cover it
}

function drop() {
  if (drag.ghost) drag.ghost.remove();
  drag.card.classList.remove("lifted");
  document.body.classList.remove("dragging");
  for (const g of groups.values()) g.classList.remove("target", "over");
  drag = null;
}

$("move-to").onchange = () => {
  showOld(null);
  $("move-error").textContent = "";
};
$("move-cancel").onclick = () => $("move").close();
$("move-form").onsubmit = async (e) => {
  e.preventDefault();
  $("move-error").textContent = "";
  $("move-ok").disabled = true;
  try {
    const r = await call("POST", agentPath(moving, "move"), { target: $("move-to").value, replace: replacing });
    if (r.old) {
      showOld(r.old);
    } else {
      problems.delete(moving.key);
      $("move").close();
      refresh();
      window.scrollTo(0, 0); // to where its progress is shown
    }
  } catch (err) {
    if (err instanceof SignedOut) return showLogin();
    $("move-error").textContent = err.message;
  }
  $("move-ok").disabled = false;
};

let removing = null;
async function openRemove(a) {
  const mine = (removing = { agent: a, check: "" });
  $("remove-title").textContent = `Delete ${title(a)}?`;
  $("remove-what").textContent = "Checking it for unsaved work…";
  $("remove-lost").hidden = $("remove-sure").hidden = true;
  $("remove-agree").checked = $("remove-agree").required = false;
  $("remove-error").textContent = "";
  $("remove-ok").disabled = true;
  $("remove").showModal();
  let p;
  try {
    p = await call("GET", agentPath(a, "purge"));
  } catch (e) {
    if (mine !== removing) return;
    if (e instanceof SignedOut) return showLogin();
    $("remove-what").textContent = "Nothing was deleted.";
    $("remove-error").textContent = e instanceof TypeError ? "Can’t reach this host." : e.message;
    return;
  }
  if (mine !== removing) return;
  const lost = [];
  if (p.unchecked) lost.push(`It could not be checked: ${p.unchecked}`);
  if (p.changes) lost.push(`${p.changes} file${p.changes === 1 ? "" : "s"} with uncommitted changes`);
  const commits = p.commits || [];
  for (const c of commits) lost.push(`Commit ${c}`);
  if (p.commit_count > commits.length) lost.push(`${p.commit_count - commits.length} more commits`);
  $("remove-what").textContent = "This deletes its login and conversations for good" +
    (p.deletes_dir ? `, and its folder ${p.dir}.` : `. Your folder ${p.dir} is not touched.`) +
    (lost.length ? " This exists nowhere else:" : p.deletes_dir ? " Everything in the folder is committed and exists elsewhere." : "");
  $("remove-lost").replaceChildren(...lost.map((t) => Object.assign(document.createElement("li"), { textContent: t })));
  $("remove-lost").hidden = $("remove-sure").hidden = !lost.length;
  $("remove-agree").required = lost.length > 0;
  mine.check = p.check;
  $("remove-ok").disabled = false;
}
$("remove-cancel").onclick = () => $("remove").close();
$("remove").onclose = () => {
  if (!$("remove").open) removing = null; // this comes late, maybe after it was opened again
};
$("remove-form").onsubmit = (e) => {
  e.preventDefault();
  if (!removing || !removing.check) return;
  const { agent, check } = removing;
  $("remove").close();
  change(agent, "deleting…", "POST", "purge", { check });
};

let adding = 0; // counts openings of the dialog, so that late replies are dropped
const nodePath = (id, sub) => `/v1/nodes/${encodeURIComponent(id)}/${sub}`;

const home = (path) => path.replace(/^\/home\/[^/]+(?=\/|$)/, "~");

// openAdd asks for a new agent on a node, or for the sign-in of the given one.
async function openAdd(node, agent) {
  const mine = ++adding;
  $("add-form").reset();
  $("add-form").hidden = false;
  $("code-form").hidden = true;
  $("add-title").textContent = agent ? `Sign in ${title(agent)}` : `Add an agent on ${node.name}`;
  $("add-ok").textContent = agent ? "Sign in" : "Add";
  $("add-error").textContent = "";
  $("add-new").hidden = $("add-pick").hidden = !!agent;
  $("add-name").required = !agent;
  $("add-ok").disabled = false;
  const type = () => (agent ? agent.type : $("add-type").value);
  const show = () => {
    const other = !agent && $("add-repo").value === "";
    $("add-url").hidden = !other;
    $("add-url").required = other;
    const from = $("add-repo").value;
    if (from && node && node.kind === "k8s") {
      $("add-from").textContent = "Looking up its address…";
      call("GET", nodePath(node.id, `origin?repo=${encodeURIComponent(from)}`)).then(
        (o) => {
          if (mine !== adding || $("add-repo").value !== from) return;
          const n = o.unpushed;
          $("add-from").textContent = `The agent gets its own clone of ${o.address}.${n ? ` ${n} of your commits ${n === 1 ? "is" : "are"} not pushed there yet, so it will not have ${n === 1 ? "it" : "them"}.` : ""}`;
        },
        (e) => {
          if (mine === adding && $("add-repo").value === from) $("add-from").textContent = e.message;
        },
      );
      return finish();
    }
    $("add-from").textContent = from
      ? `The agent gets its own clone of ${home(from)}, with what is committed there. That folder is not changed.`
      : "The agent gets its own clone.";
    finish();
  };
  const finish = () => {
    const key = $("add-auth").value === "apikey";
    $("add-key").hidden = !key;
    $("add-key").required = key;
  };
  const methods = () => {
    const all = [new Option("API key (no phone app)", "apikey")];
    if (type() === "claude") all.unshift(new Option("Claude account (phone app)", "account"));
    $("add-auth").replaceChildren(...all);
    show();
  };
  $("add-type").onchange = methods;
  $("add-repo").onchange = $("add-auth").onchange = show;
  $("add-repo").replaceChildren(new Option("Git address…", ""));
  methods();
  $("add-form").onsubmit = (e) => {
    e.preventDefault();
    submitAdd(mine, node, agent, type());
  };
  if (!$("add").open) $("add").showModal();
  if (agent) {
    // A phone may have reloaded this page while the sign-in page was open.
    const s = await call("GET", agentPath(agent, "signin")).catch(() => null);
    if (s && s.state === "working" && mine === adding) followSignIn(mine, agent, () => openAdd(node, agent));
    return;
  }
  fillImages($("add-image"), node.id, "base", () => mine === adding);
  const repos = await call("GET", nodePath(node.id, "repos")).catch(() => []);
  if (mine !== adding || $("add-url").value) return;
  if (repos.length) {
    const group = (label, options) => {
      const g = document.createElement("optgroup");
      g.label = label;
      g.append(...options);
      return g;
    };
    const names = repos.map((r) => r.split("/").pop());
    // Repositories with the same name are told apart by their folder.
    const label = (r, i) => (names.filter((n) => n === names[i]).length > 1 ? `${names[i]} (${home(r.slice(0, r.lastIndexOf("/")))})` : names[i]);
    $("add-repo").replaceChildren(
      group(`Repositories found on ${node.kind === "k8s" ? node.via || $("host").textContent : node.name}`, repos.map((r, i) => new Option(label(r, i), r))),
      group("Somewhere else", [new Option("Git address…", "")]),
    );
    $("add-repo").selectedIndex = 0;
  }
  show();
}

async function submitAdd(mine, node, agent, type) {
  const fail = (e) => {
    if (e instanceof SignedOut) {
      $("add").close();
      return showLogin();
    }
    if (mine !== adding) return;
    $("add-error").textContent = e instanceof TypeError ? "The connection dropped. Check the list of agents before trying again." : e.message;
    $("add-ok").disabled = false;
    $("add-ok").textContent = agent ? "Sign in" : "Add";
    refresh();
  };
  const auth = $("add-auth").value;
  const key = auth === "apikey" ? $("add-key").value : "";
  $("add-error").textContent = "";
  $("add-ok").disabled = true;
  try {
    if (!agent) {
      const name = $("add-name").value;
      const path = `agents/${encodeURIComponent(name)}`;
      $("add-ok").textContent = "Cloning…";
      const a = await call("POST", nodePath(node.id, `${path}/create`), { type, repo: $("add-repo").value || $("add-url").value.trim(), image: $("add-image").value });
      agent = { ...a, nodeID: node.id, nodeName: node.name, nodeSelf: node.self, key: `${node.id}/${name}` };
      refresh();
      if (a.auth) {
        // It was removed earlier and is still signed in.
        if (mine === adding) $("add").close();
        return change({ ...agent, live: true }, "turning on…", "PUT", "state", { state: "on" });
      }
      if (mine !== adding) return; // closed meanwhile; its card offers to sign in
      $("add-title").textContent = `Sign in ${title(agent)}`;
      $("add-new").hidden = $("add-pick").hidden = true;
      $("add-name").required = $("add-url").required = false;
      $("add-form").onsubmit = (e) => {
        e.preventDefault();
        submitAdd(mine, node, agent, type);
      };
    }
    $("add-ok").textContent = "Signing in…";
    await call("POST", agentPath(agent, "signin"), { auth, key, trust: $("add-trust").checked }).catch((e) => {
      if (!(e instanceof TypeError)) throw e; // a dropped connection; the status tells
    });
  } catch (e) {
    return fail(e);
  }
  $("add-key").value = "";
  if (mine === adding) followSignIn(mine, agent, fail);
}

// followSignIn shows the sign-in link and waits until the agent is signed in.
async function followSignIn(mine, agent, fail) {
  $("add-form").hidden = true;
  $("code-form").hidden = false;
  $("code-steps").hidden = true;
  $("code-title").textContent = `Sign in ${title(agent)}`;
  $("code-wait").textContent = "Starting…";
  $("code-error").textContent = "";
  $("code").value = "";
  $("code-ok").hidden = true;
  $("code-cancel").onclick = () => {
    $("add").close();
    call("DELETE", agentPath(agent, "signin")).catch(() => {});
  };
  $("code-form").onsubmit = async (e) => {
    e.preventDefault();
    const code = $("code").value.trim();
    if (!code) return;
    $("code-ok").disabled = true;
    $("code-error").textContent = "";
    try {
      await call("POST", agentPath(agent, "signin/code"), { code });
      $("code").value = "";
      $("code-wait").textContent = "Checking the code…";
    } catch (err) {
      if (mine === adding) $("code-error").textContent = err instanceof TypeError ? "The connection dropped. If nothing happens, try again." : err.message;
    }
    $("code-ok").disabled = false;
  };
  for (;;) {
    let s = null;
    try {
      s = await call("GET", agentPath(agent, "signin"));
    } catch (e) {
      if (e instanceof SignedOut) return fail(e);
    }
    if (mine !== adding) return;
    if (s && s.state === "done") {
      $("add").close();
      return refresh();
    }
    if (s && s.state !== "working") {
      $("add-form").hidden = false;
      $("code-form").hidden = true;
      return fail(new Error(s.message || "Signing in did not start. Try again."));
    }
    if (s && !s.url) $("code-wait").textContent = s.message || "Starting…";
    if (s && s.url) {
      if ($("code-steps").hidden) $("code-wait").textContent = "";
      $("code-steps").hidden = false;
      $("code-ok").hidden = false;
      $("code-link").href = s.url;
      if (s.message && !/success|finished/i.test(s.message)) {
        $("code-error").textContent = s.message;
        $("code-wait").textContent = "";
      }
    }
    await new Promise((r) => setTimeout(r, 1000));
  }
}
$("add-form").querySelector(".add-cancel").onclick = () => $("add").close();
$("add").onclose = () => {
  adding++;
  $("add-key").value = $("code").value = "";
  refresh();
};

let talksFor = "";
async function openTalks(a) {
  const note = (text, bad) => {
    $("talks-note").textContent = text;
    $("talks-note").hidden = !text;
    $("talks-note").classList.toggle("error", !!bad);
  };
  talksFor = a.key;
  $("talks-title").textContent = `Conversations of ${title(a)}`;
  $("talks-list").replaceChildren();
  $("talks-new").onclick = () => switchTalk(a, null);
  note("Loading…");
  if (!$("talks").open) $("talks").showModal();
  let list;
  try {
    const get = () => call("GET", agentPath(a, "sessions"));
    list = await get().catch((e) => {
      if (e instanceof TypeError) return get(); // the connection dropped; see change()
      throw e;
    });
  } catch (e) {
    if (e instanceof SignedOut) return showLogin();
    if (talksFor === a.key) note(e instanceof TypeError ? "Can’t reach this host." : e.message, true);
    return;
  }
  if (talksFor !== a.key) return; // another agent's list was opened meanwhile
  note(list.some((s) => s.current) ? "" : "The current one is new and has no messages yet.");
  $("talks-new").disabled = !list.some((s) => s.current);
  $("talks-list").replaceChildren(
    ...list.map((s) => {
      const li = document.createElement("li");
      const text = document.createElement("div");
      const when = document.createElement("time");
      when.dateTime = s.updated;
      when.textContent = new Date(s.updated).toLocaleString([], { dateStyle: "medium", timeStyle: "short" });
      text.append(s.title || "(no title)", when);
      const end = document.createElement(s.current ? "em" : "button");
      end.textContent = s.current ? "Current" : "Go back";
      if (!s.current) {
        end.setAttribute("aria-label", `Go back to ${s.title || "conversation of " + when.textContent}`);
        end.onclick = () => switchTalk(a, s);
      }
      li.append(text, end);
      return li;
    }),
  );
}

async function switchTalk(a, s) {
  const what = s ? `Go back to “${s.title || "this conversation"}”?` : `Start a fresh conversation?`;
  const text = `${a.on ? `Anything ${title(a)} is doing now is interrupted. ` : ""}The current conversation is kept, and files stay as they are.`;
  if (!(await ask(what, text, s ? "Go back" : "Start fresh"))) return;
  $("talks").close();
  change(a, "switching…", "PUT", "session", { id: s ? s.id : "" });
}
$("talks-close").onclick = () => $("talks").close();
$("talks").onclose = () => (talksFor = "");

let screenTimer = 0;
let screenInput = async () => false;
async function openScreen(a) {
  const name = title(a);
  const box = $("screen-text");
  $("screen-title").textContent = name;
  box.textContent = "Loading…";
  $("screen").showModal();
  let first = true;
  const say = (text, bad) => {
    $("screen-note").textContent = text;
    $("screen-note").classList.toggle("error", !!bad);
  };
  say("");
  $("screen-message").value = "";
  $("screen-input").hidden = !a.live || a.state !== "running";
  const load = async () => {
    let text;
    try {
      text = await call("GET", agentPath(a, "logs"));
    } catch (e) {
      if (e instanceof SignedOut) return showLogin();
      text = e.message;
    }
    if (!$("screen").open || $("screen-title").textContent !== name) return;
    text = String(text).trimEnd() || "Nothing on screen yet.";
    if (text !== box.textContent) {
      const atEnd = first || box.scrollTop + box.clientHeight > box.scrollHeight - 20;
      box.textContent = text;
      if (atEnd) box.scrollTop = box.scrollHeight;
    }
    first = false;
    screenTimer = setTimeout(load, REFRESH);
  };
  clearTimeout(screenTimer);
  load();
  screenInput = async (body) => {
    const parts = [...$("screen-input").querySelectorAll("button")];
    parts.forEach((b) => (b.disabled = true));
    say("");
    let ok = false;
    try {
      const r = await call("POST", agentPath(a, "input"), body);
      ok = true;
      if (body.text && !r.entered) say("Typed, but not sent, in case it is asking something. Check the screen, then tap Enter.");
    } catch (e) {
      if (e instanceof SignedOut) {
        $("screen").close();
        showLogin();
      } else {
        // It may have arrived, so do not send it twice.
        say(e instanceof TypeError ? "The connection dropped. Check the screen before trying again." : e.message, true);
      }
    }
    parts.forEach((b) => (b.disabled = false));
    if ($("screen").open) {
      const box = $("screen-text");
      box.scrollTop = box.scrollHeight;
      clearTimeout(screenTimer);
      screenTimer = setTimeout(load, 300);
    }
    return ok;
  };
}
$("screen-input").onclick = (e) => {
  const key = e.target.closest("[data-key]");
  if (key) screenInput({ key: key.dataset.key });
};
$("screen-form").onsubmit = async (e) => {
  e.preventDefault();
  const text = $("screen-message").value;
  if (text.trim() && (await screenInput({ text })) && $("screen-message").value === text) $("screen-message").value = "";
};
$("screen").onclose = () => clearTimeout(screenTimer);
$("screen-close").onclick = () => $("screen").close();

$("login-form").onsubmit = async (e) => {
  e.preventDefault();
  const button = e.submitter || e.target.querySelector("button");
  button.disabled = true;
  $("login-error").textContent = "";
  try {
    await call("POST", "/login", { password: $("password").value });
    $("password").value = "";
    await refresh();
  } catch (err) {
    $("login-error").textContent = err instanceof TypeError ? "Can’t reach this host." : err.message;
  }
  button.disabled = false;
};
$("logout").onclick = async () => {
  await call("POST", "/logout").catch(() => {});
  showLogin();
};
document.addEventListener("visibilitychange", () => {
  if (!document.hidden && !$("app").hidden) refresh();
});
refresh();
