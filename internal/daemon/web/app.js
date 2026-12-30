"use strict";
const $ = (id) => document.getElementById(id);
const REFRESH = 3000;
const groups = new Map(); // host ID -> section
const cards = new Map(); // agent key -> list item
const busy = new Map(); // agent key -> what is happening
const problems = new Map(); // agent key -> last error
let host = null;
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

const agentPath = (a, sub) => `/v1/hosts/${encodeURIComponent(a.hostID)}/agents/${encodeURIComponent(a.name)}/${sub}`;
const title = (a) => (a.hostSelf ? a.name : `${a.hostName}/${a.name}`);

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
};

function note(a) {
  if (problems.has(a.key)) return problems.get(a.key);
  if (a.state === "failed") return "It kept crashing, so it was stopped. Open Screen to see why, then turn it on again.";
  if (a.state === "needs setup") return `Finish on ${a.hostName} with: agentctl setup ${a.name}`;
  return "";
}

// place puts el at position i of its list, moving it only if needed.
function place(list, el, i) {
  if (list.children[i] !== el) list.insertBefore(el, list.children[i] || null);
}

function render(hosts) {
  const all = hosts.flatMap((h) =>
    h.agents.map((a) => ({ ...a, key: `${h.id}/${a.name}`, hostID: h.id, hostName: h.name, hostSelf: h.self, live: h.self || h.status === "online", hostMemory: h.memory_mb, hostCPUs: h.cpus })),
  );
  const keys = new Set(all.map((a) => a.key));
  const ids = new Set(hosts.map((h) => h.id));
  for (const [map, keep] of [[cards, keys], [groups, ids]]) {
    for (const [k, el] of map) {
      if (!keep.has(k)) {
        el.remove();
        map.delete(k);
      }
    }
  }
  hosts.forEach((h, i) => {
    let g = groups.get(h.id);
    if (!g) {
      g = $("group").content.firstElementChild.cloneNode(true);
      groups.set(h.id, g);
    }
    place($("groups"), g, i);
    const live = h.self || h.status === "online";
    g.querySelector(".top").hidden = hosts.length === 1 && !h.error;
    g.querySelector("h2").textContent = h.name;
    g.querySelector(".state span").textContent = h.error || (h.self ? "this host" : h.status);
    g.querySelector(".state").className = `state ${h.error || !live ? "bad" : ""}`;
    g.querySelector(".agents").classList.toggle("old", !live);
    g.querySelector(".empty").hidden = h.agents.length > 0 || !live || !!h.error;
    renderAgents(g.querySelector(".agents"), all.filter((a) => a.hostID === h.id));
  });
  const n = all.filter((a) => a.live && a.state === "running").length;
  const waiting = all.filter((a) => a.live && a.activity === "waiting for you").length;
  $("summary").textContent = `${n} of ${all.length} running${waiting ? ` · ${waiting} waiting for you` : ""}`;
  document.title = `${waiting ? `(${waiting}) ` : ""}${host.name} · agentctl`;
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
      cards.set(a.key, el);
    }
    place(list, el, i);
    el.agent = a;
    const doing = busy.get(a.key);
    const up = ["running", "restarting", "started outside agentctl"].includes(a.state);
    const set = (sel, text) => {
      const n = el.querySelector(sel);
      if (n.textContent !== text) n.textContent = text;
    };
    set("h3", a.name);
    const shown = a.activity || a.state;
    set(".state span", doing || (a.live ? shown : `was ${shown}`));
    el.querySelector(".state").className = `state ${doing || !a.live ? "" : looks[shown] || ""}`;
    const signIn = a.auth === "account" ? "remote control" : a.auth === "apikey" ? "API key, no remote control" : "not signed in";
    // Limits come a moment after an agent on another host is first heard of.
    set(".facts", a.memory_mb ? `${a.type} · ${signIn} · ${gb(a.memory_mb)} GB, ${a.cpus} CPUs` : a.type);
    set(".folder", a.dir);
    set(".note", note(a));
    el.querySelector(".note").hidden = !note(a);
    el.querySelector(".note").classList.toggle("error", problems.has(a.key));
    set(".power", up ? "Turn off" : "Turn on");
    el.querySelector(".power").disabled = !a.live || !!doing || !a.auth;
    el.querySelector(".restart").disabled = !a.live || !!doing || !a.on;
    el.querySelector(".limits").disabled = !a.live || !!doing || !a.memory_mb;
    el.querySelector(".talks").hidden = a.type !== "claude";
    el.querySelector(".talks").disabled = !a.live || !!doing || !a.auth;
    el.querySelector(".logs").disabled = !a.live || !a.auth;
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

const gb = (mb) => Math.round((mb / 1024) * 10) / 10;

async function refresh() {
  clearTimeout(timer);
  const mine = ++epoch;
  try {
    if (!host) host = await call("GET", "/v1/host");
    const [all, hosts] = await Promise.all([call("GET", "/v1/all"), call("GET", "/v1/hosts")]);
    if (mine !== epoch) return;
    $("host").textContent = host.name;
    render(all);
    renderHosts(hosts.filter((h) => !h.self && !h.linked));
    $("banner").hidden = true;
    $("login").hidden = true;
    $("app").hidden = false;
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
  if (["running", "restarting", "started outside agentctl"].includes(a.state)) {
    if (await ask(`Turn off ${title(a)}?`, interrupts, "Turn off")) change(a, "turning off…", "PUT", "state", { state: "off" });
  } else {
    change(a, "turning on…", "PUT", "state", { state: "on" });
  }
}

async function restart(a) {
  if (await ask(`Restart ${title(a)}?`, interrupts, "Restart")) change(a, "restarting…", "POST", "restart");
}

let limitsFor = null;
function openLimits(a) {
  limitsFor = a;
  $("limits-title").textContent = `Limits for ${title(a)}`;
  $("memory").value = gb(a.memory_mb);
  $("cpus").value = a.cpus;
  $("limits-hint").textContent = `${a.hostName} has ${gb(a.hostMemory)} GB and ${a.hostCPUs} CPUs. Changes apply at once, without a restart.`;
  $("limits-error").textContent = "";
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
    $("limits").close();
    refresh();
  } catch (err) {
    if (err instanceof SignedOut) return showLogin();
    $("limits-error").textContent = err.message;
  }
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
