// Cuelight controlset v1. ES module, no dependencies. The same app can be
// assigned directly, framed by Cable or played locally with no controller.
export function connect({ onControl, onInput, onRemote } = {}) {
  const fragment = new URLSearchParams(location.hash.slice(1));
  let token = fragment.get("cuelight-token");
  const api = fragment.get("cuelight-api")?.replace(/\/+$/, "");
  const direct = !!(api && token);
  const parentOrigin = document.referrer && new URL(document.referrer).origin;
  let channel, current, closed = false, pending, posting = false, ready = !direct;
  let heartbeat, renewal;
  const poll = new AbortController();
  if (direct) {
    fragment.delete("cuelight-token");
    fragment.delete("cuelight-api");
    history.replaceState(history.state, "", location.pathname + location.search + (fragment.size ? `#${fragment}` : ""));
  }

  function receive(event) {
    if (event.type !== "control") onInput?.(event);
    else if (current?.controls && current.revision === event.revision) onControl?.(event.controlId, event.value);
  }

  function message({ source, origin, data, ports }) {
    if (source !== parent || parent === window || origin !== parentOrigin || data?.version !== 1) return;
    if (data.type === "cuelight:connect" && ports.length === 1) {
      channel?.close();
      channel = ports[0];
      channel.onmessage = ({ data }) => { if (data?.type === "input") receive(data.event); };
      if (current) channel.postMessage({ type: "controls", ...current });
    } else if (!channel && data.type === "cuelight:input" && data.event) {
      onInput?.(data.event);
    }
  }

  async function request(path, init) {
    const response = await fetch(`${api}/app/${path}`, {
      credentials: "omit", redirect: "error", cache: "no-store", ...init,
      headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" },
    });
    if (response.status === 401 || response.status === 403) stop();
    if (!response.ok) throw new Error(`Cuelight HTTP ${response.status}`);
    return response;
  }

  // At most one write in flight, coalescing intervening state changes.
  async function publish() {
    if (!current || !ready) return;
    if (!direct) { channel?.postMessage({ type: "controls", ...current }); return; }
    pending = current;
    if (posting) return;
    posting = true;
    while (pending) {
      const body = JSON.stringify(pending);
      pending = undefined;
      const abort = new AbortController();
      const timeout = setTimeout(() => abort.abort(), 8000);
      try {
        await request("remote/controls", { method: "POST", body, signal: abort.signal, keepalive: closed });
      } catch (error) { if (!closed) console.warn(error.message); }
      finally { clearTimeout(timeout); }
    }
    posting = false;
  }

  async function events() {
    let after = 0;
    while (!closed) {
      try {
        const response = await request(`remote/events?after=${after}&waitSeconds=${ready ? 25 : 0}`, { signal: poll.signal });
        const page = await response.json();
        if (closed) return;
        after = page.nextSequence;
        onRemote?.(page.remote);
        if (!ready) { ready = true; void publish(); }
        else for (const event of page.events) receive(event);
      } catch (error) {
        if (closed) return;
        console.warn(error.message);
        await new Promise(resolve => setTimeout(resolve, 1500));
      }
    }
  }

  async function renew() {
    let delay = 60000;
    try {
      const response = await request("token:renew", { method: "POST" });
      const next = await response.json();
      token = next.token;
      delay = Math.max(60000, Date.parse(next.expiresAt) - Date.now() - 600000);
    } catch (error) { console.warn(error.message); }
    if (!closed) renewal = setTimeout(renew, delay);
  }

  function set(controls) {
    if (closed) return;
    if (controls === null && !current?.controls) return;
    const revision = controls === null ? current.revision :
      Array.from(crypto.getRandomValues(new Uint8Array(16)), n => n.toString(16).padStart(2, "0")).join("");
    current = { revision, controls };
    void publish();
  }
  function stop() {
    closed = true;
    poll.abort();
    clearInterval(heartbeat);
    clearTimeout(renewal);
    removeEventListener("message", message);
    removeEventListener("pagehide", close);
  }
  function close() {
    if (closed) return;
    stop();
    if (current?.controls) { current = { revision: current.revision, controls: null }; void publish(); }
    channel?.close();
  }
  if (direct) {
    heartbeat = setInterval(publish, 25000);
    renewal = setTimeout(renew, 3600000);
    void events();
  } else addEventListener("message", message);
  addEventListener("pagehide", close);
  return { set, close };
}
