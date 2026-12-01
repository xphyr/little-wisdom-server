"use strict";
const $ = (id) => document.getElementById(id);
let token = sessionStorage.getItem("lw-admin") || "";

async function api(method, path, body) {
  const res = await fetch(path, {
    method,
    headers: { "Authorization": "Bearer " + token, "Content-Type": "application/json" },
    body: body ? JSON.stringify(body) : undefined,
  });
  const data = await res.json().catch(() => ({}));
  if (res.status === 401) { signOut(); throw new Error("Token rejected"); }
  if (!res.ok) throw new Error(data.message || ("HTTP " + res.status));
  return data;
}

function say(text, err) { const m = $("msg"); m.textContent = text; m.className = err ? "err" : ""; }
function el(tag, props, ...kids) {
  const e = document.createElement(tag);
  Object.assign(e, props || {});
  for (const k of kids) e.append(k);
  return e;
}
function ago(ts) {
  if (!ts || ts.startsWith("0001")) return "never";
  const s = Math.round((Date.now() - new Date(ts)) / 1000);
  if (s < 60) return s + "s ago";
  if (s < 3600) return Math.round(s / 60) + " min ago";
  if (s < 86400) return Math.round(s / 3600) + " h ago";
  return new Date(ts).toLocaleString();
}

function button(label, cls, fn) {
  return el("button", { textContent: label, className: cls || "", onclick: fn, type: "button" });
}

async function act(id, what, confirmText) {
  if (confirmText && !confirm(confirmText)) return;
  try {
    const method = what === "delete" ? "DELETE" : "POST";
    const path = "/api/devices/" + encodeURIComponent(id) + (what === "delete" ? "" : "/" + what);
    const r = await api(method, path);
    say("Device " + id + ": " + r.action + ".");
    load();
  } catch (e) { say(e.message, true); }
}

async function load() {
  try {
    const [d, s] = await Promise.all([api("GET", "/api/devices"), api("GET", "/api/status")]);
    const body = $("devices");
    body.replaceChildren();
    for (const dev of d.devices || []) {
      const name = dev.name ? el("div", {}, dev.name) : "";
      const pendingCode = dev.activation_code ? el("div", { className: "muted" }, "code " + dev.activation_code + (dev.pending_client_id ? " (new install)" : "")) : "";
      const actions = el("div", { className: "actions" });
      if (dev.status !== "approved" || dev.pending_client_id) actions.append(button("Approve", "primary", () => act(dev.id, "approve")));
      if (dev.online) actions.append(button("Disconnect", "", () => act(dev.id, "disconnect")));
      actions.append(button("Rename", "", async () => {
        const n = prompt("Name for " + dev.id, dev.name || "");
        if (n === null) return;
        try { await api("PATCH", "/api/devices/" + encodeURIComponent(dev.id), { name: n }); load(); } catch (e) { say(e.message, true); }
      }));
      if (dev.status !== "revoked") actions.append(button("Revoke", "danger", () => act(dev.id, "revoke", "Revoke " + dev.id + "? It will be disconnected and blocked.")));
      actions.append(button("Forget", "danger", () => act(dev.id, "delete", "Forget " + dev.id + "? It will need approval again.")));
      body.append(el("tr", {},
        el("td", {}, name, el("div", { className: "mono" }, dev.id)),
        el("td", {}, el("span", { className: "pill " + dev.status }, dev.status), dev.online ? el("div", { className: "muted" }, "online") : "", pendingCode),
        el("td", {}, (dev.board || "?"), el("div", { className: "muted mono" }, dev.app_version || "")),
        el("td", {}, ago(dev.last_seen)),
        el("td", {}, actions)));
    }
    if (!(d.devices || []).length) body.append(el("tr", {}, el("td", { colSpan: 5, className: "muted" }, "No devices have checked in yet. Point a device's OTA URL at this server.")));
    const mcp = (s.mcp_servers || []).map(m => m.name + ": " + (m.connected ? m.tools + " tools" : "down" + (m.last_error ? " (" + m.last_error + ")" : ""))).join("; ");
    $("status").textContent = "version " + s.version + " · up " + Math.round(s.uptime_s / 60) + " min · " + (s.sessions || []).length + " active session(s)" + (mcp ? " · MCP " + mcp : "");
  } catch (e) { say(e.message, true); }
}

function signOut() { token = ""; sessionStorage.removeItem("lw-admin"); $("app").hidden = true; $("login").hidden = false; }
function signIn() { $("login").hidden = true; $("app").hidden = false; load(); }

$("loginForm").onsubmit = (e) => { e.preventDefault(); token = $("token").value.trim(); sessionStorage.setItem("lw-admin", token); $("token").value = ""; signIn(); };
$("codeForm").onsubmit = async (e) => {
  e.preventDefault();
  try { const r = await api("POST", "/api/activate", { code: $("code").value.trim() }); say("Approved " + r.device.id + ". It will connect on its next check."); $("code").value = ""; load(); }
  catch (err) { say(err.message, true); }
};
$("refresh").onclick = load;
$("logout").onclick = signOut;
if (token) signIn();
setInterval(() => { if (token && !document.hidden) load(); }, 10000);
