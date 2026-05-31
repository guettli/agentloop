// agentloop WebRTC SPA shell.
//
// On load it derives the room id from the wildcard subdomain (location.hostname,
// e.g. "s1" of s1.loop.sharedinbox.de) — or from ?id= for local testing without
// wildcard DNS — opens a websocket to the signaling broker as the OFFERER,
// negotiates a WebRTC DataChannel directly with the agent, and exposes rpc().
// The broker only relays the SDP/ICE handshake; rpc() traffic is peer-to-peer.
//
// The DataChannel protocol mirrors internal/webrtc/wire (Go):
//   phone -> agent: {t:"req",   id, m, p, h, d}
//   agent -> phone: {t:"head",  id, s, h} {t:"chunk", id, q, d}* {t:"end", id}
//                   or {t:"err", id, d}

const REQUEST_TIMEOUT_MS = 30_000;
const RECONNECT_MIN_MS = 1_000;
const RECONNECT_MAX_MS = 15_000;

// --- room / url derivation -------------------------------------------------

function roomId() {
  const override = new URLSearchParams(location.search).get("id");
  if (override) return override;
  return location.hostname.split(".")[0];
}

function brokerWsUrl(id) {
  const proto = location.protocol === "https:" ? "wss:" : "ws:";
  return `${proto}//${location.host}/ws?role=phone&id=${encodeURIComponent(id)}`;
}

// --- base64 helpers (binary-safe) ------------------------------------------

function b64encode(bytes) {
  let s = "";
  for (const b of bytes) s += String.fromCharCode(b);
  return btoa(s);
}

function b64decode(str) {
  const bin = atob(str);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

// --- connection ------------------------------------------------------------

class Connection extends EventTarget {
  constructor(id) {
    super();
    this.id = id;
    this.pending = new Map(); // request id -> {resolve, reject, head, chunks, timer}
    this.reconnectDelay = RECONNECT_MIN_MS;
    this.closed = false;
    this.connect();

    // Mobile browsers freeze sockets when backgrounded; re-establish on return.
    document.addEventListener("visibilitychange", () => {
      if (document.visibilityState === "visible" && !this.isConnected()) {
        this.reconnect();
      }
    });
  }

  isConnected() {
    return this.dc && this.dc.readyState === "open";
  }

  setState(state) {
    this.dispatchEvent(new CustomEvent("state", { detail: state }));
  }

  connect() {
    this.setState("connecting");
    const ws = new WebSocket(brokerWsUrl(this.id));
    this.ws = ws;

    const pc = new RTCPeerConnection({
      iceServers: [{ urls: "stun:stun.l.google.com:19302" }],
    });
    this.pc = pc;

    const dc = pc.createDataChannel("rpc");
    this.dc = dc;
    dc.onopen = () => {
      this.reconnectDelay = RECONNECT_MIN_MS;
      this.setState("connected");
    };
    dc.onclose = () => this.reconnect();
    dc.onmessage = (e) => this.onFrame(e.data);

    pc.onicecandidate = (e) => {
      if (e.candidate) this.sendSignal({ kind: "ice", ice: e.candidate.toJSON() });
    };
    pc.onconnectionstatechange = () => {
      if (pc.connectionState === "failed" || pc.connectionState === "disconnected") {
        this.reconnect();
      }
    };

    ws.onmessage = (e) => this.onSignal(e.data);
    ws.onclose = () => {
      if (!this.isConnected()) this.reconnect();
    };
    ws.onerror = () => this.setState("failed");
    ws.onopen = async () => {
      const offer = await pc.createOffer();
      await pc.setLocalDescription(offer);
      this.sendSignal({ kind: "sdp", sdp: pc.localDescription });
    };
  }

  reconnect() {
    if (this.closed) return;
    this.teardown();
    this.setState("reconnecting");
    const delay = this.reconnectDelay;
    this.reconnectDelay = Math.min(this.reconnectDelay * 2, RECONNECT_MAX_MS);
    setTimeout(() => {
      if (!this.closed) this.connect();
    }, delay);
  }

  teardown() {
    try { this.dc && (this.dc.onclose = null, this.dc.close()); } catch {}
    try { this.pc && this.pc.close(); } catch {}
    try { this.ws && (this.ws.onclose = null, this.ws.close()); } catch {}
    // Fail pending requests so callers do not hang across a reconnect.
    for (const [id, p] of this.pending) {
      clearTimeout(p.timer);
      p.reject(new Error("connection lost"));
      this.pending.delete(id);
    }
  }

  sendSignal(sig) {
    if (this.ws && this.ws.readyState === WebSocket.OPEN) {
      this.ws.send(JSON.stringify(sig));
    }
  }

  onSignal(data) {
    let sig;
    try { sig = JSON.parse(data); } catch { return; }
    if (sig.kind === "sdp" && sig.sdp) {
      this.pc.setRemoteDescription(sig.sdp).catch(() => {});
    } else if (sig.kind === "ice" && sig.ice) {
      this.pc.addIceCandidate(sig.ice).catch(() => {});
    }
  }

  onFrame(data) {
    let f;
    try { f = JSON.parse(data); } catch { return; }
    const p = this.pending.get(f.id);
    if (!p) return;
    switch (f.t) {
      case "head":
        p.head = { status: f.s, headers: f.h || {} };
        break;
      case "chunk":
        if (f.d) p.chunks.push(b64decode(f.d));
        break;
      case "end":
        this.finish(f.id, p);
        break;
      case "err": {
        clearTimeout(p.timer);
        this.pending.delete(f.id);
        const msg = f.d ? new TextDecoder().decode(b64decode(f.d)) : "bridge error";
        p.reject(new Error(msg));
        break;
      }
    }
  }

  finish(id, p) {
    clearTimeout(p.timer);
    this.pending.delete(id);
    let total = 0;
    for (const c of p.chunks) total += c.length;
    const body = new Uint8Array(total);
    let off = 0;
    for (const c of p.chunks) { body.set(c, off); off += c.length; }
    const head = p.head || { status: 0, headers: {} };
    p.resolve({
      status: head.status,
      headers: head.headers,
      body,
      text: () => new TextDecoder().decode(body),
    });
  }

  // rpc issues one HTTP request over the DataChannel and resolves with
  // {status, headers, body:Uint8Array, text()}.
  rpc(method, path, headers = {}, body = null) {
    return new Promise((resolve, reject) => {
      if (!this.isConnected()) {
        reject(new Error("not connected"));
        return;
      }
      const id = crypto.randomUUID();
      const frame = { t: "req", id, m: method, p: path };
      if (headers && Object.keys(headers).length) frame.h = headers;
      if (body != null && body !== "") {
        const bytes = typeof body === "string" ? new TextEncoder().encode(body) : body;
        frame.d = b64encode(bytes);
      }
      const timer = setTimeout(() => {
        this.pending.delete(id);
        reject(new Error("request timed out"));
      }, REQUEST_TIMEOUT_MS);
      this.pending.set(id, { resolve, reject, head: null, chunks: [], timer });
      this.dc.send(JSON.stringify(frame));
    });
  }

  close() {
    this.closed = true;
    this.teardown();
  }
}

// --- UI --------------------------------------------------------------------

const id = roomId();
document.getElementById("room").textContent = id;

const stateEl = document.getElementById("state");
const outEl = document.getElementById("out");

const conn = new Connection(id);
conn.addEventListener("state", (e) => {
  const s = e.detail;
  stateEl.textContent = s;
  stateEl.className = s === "connected" ? "connected" : s === "failed" ? "failed" : "";
});

document.getElementById("req").addEventListener("submit", async (e) => {
  e.preventDefault();
  const method = document.getElementById("method").value;
  const path = document.getElementById("path").value;
  const body = document.getElementById("body").value;
  outEl.classList.remove("muted");
  outEl.textContent = "…";
  try {
    const res = await conn.rpc(method, path, {}, method === "GET" ? null : body);
    const headers = Object.entries(res.headers)
      .map(([k, v]) => `${k}: ${[].concat(v).join(", ")}`)
      .join("\n");
    outEl.textContent = `HTTP ${res.status}\n${headers}\n\n${res.text()}`;
  } catch (err) {
    outEl.textContent = `Error: ${err.message}`;
  }
});

// Expose for debugging / custom per-server UIs built on top of rpc().
window.agentloop = conn;
