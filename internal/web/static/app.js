// Mounts an xterm log viewer into a `.term[data-term-log]` element and streams logs
// over WebSocket. Mounting is driven by krillEnhance (DOMContentLoaded +
// htmx:afterSettle), so any log view added by a page swap mounts automatically;
// the data-mounted guard makes it idempotent and the singleton id is gone.
const KRILL_TERM_THEME = { background: "#10121a", foreground: "#e1e4f2", cursor: "#bfadff", selectionBackground: "#403864" };
// The same mono font as the rest of the UI (--font-outlier); xterm measures
// its cells on open, so the terminals refit once the web fonts are loaded.
const KRILL_TERM_FONT = '"JetBrains Mono", ui-monospace, monospace';
function closeStream(ws) {
  if (!ws) return;
  ws.onopen = ws.onmessage = ws.onclose = ws.onerror = null;
  ws.close();
}

function openTerminal(el, term, disconnect) {
  const fit = new FitAddon.FitAddon();
  term.loadAddon(fit);
  term.open(el);
  // A boosted swap can mount before layout or web fonts are ready.
  const refit = () => { if (el.isConnected && el.clientHeight) fit.fit(); };
  requestAnimationFrame(refit);
  if (document.fonts) document.fonts.ready.then(() => {
    if (!el.isConnected) return;
    term.options.fontFamily = KRILL_TERM_FONT;
    refit();
  });
  const observer = new ResizeObserver(refit);
  observer.observe(el);
  el.addEventListener("htmx:beforeCleanupElement", e => {
    if (e.target !== el) return;
    observer.disconnect();
    disconnect();
    term.dispose();
  });
  return refit;
}

function mountTerminalEl(el) {
  if (!el?.isConnected || el.dataset.mounted) return;
  const wsPath = el.dataset.termLog;
  if (!wsPath) return;
  // After an hx-boost swap the external xterm.js / addon-fit.js scripts may
  // still be loading; wait for them before building, and only mark mounted on
  // an actual build.
  if (typeof Terminal === "undefined" || typeof FitAddon === "undefined" || !FitAddon.FitAddon) {
    setTimeout(function () { mountTerminalEl(el); }, 50);
    return;
  }
  el.dataset.mounted = "1";

  const term = new Terminal({ convertEol: true, fontSize: 12, fontFamily: KRILL_TERM_FONT, theme: KRILL_TERM_THEME });
  openTerminal(el, term, () => closeStream(ws));

  const proto = location.protocol === "https:" ? "wss" : "ws";
  const ws = new WebSocket(`${proto}://${location.host}${wsPath}`);
  let gotData = false;
  ws.onmessage = (e) => { gotData = true; term.writeln(e.data); };
  // The messages come from the page (data-i18n-*), in the panel's language.
  const t = el.dataset;
  ws.onclose = () => term.writeln(gotData
    ? "\x1b[90m[" + (t.i18nClosed || "log stream closed") + "]\x1b[0m"
    : "\x1b[90m[" + (t.i18nEmpty || "no logs yet") + "]\x1b[0m");
  ws.onerror = () => term.writeln("\x1b[31m[" + (t.i18nError || "log stream error") + "]\x1b[0m");
}

// Mounts an INTERACTIVE exec terminal into `.term[data-term-ws]`: xterm with
// stdin (binary frames), resize (text JSON frames), and binary output.
function mountExecTerminal(el) {
  if (!el?.isConnected || el.dataset.mounted) return;
  if (typeof Terminal === "undefined" || typeof FitAddon === "undefined" || !FitAddon.FitAddon) {
    setTimeout(function () { mountExecTerminal(el); }, 50);
    return;
  }
  el.dataset.mounted = "1";
  const term = new Terminal({ fontSize: 12, fontFamily: KRILL_TERM_FONT, cursorBlink: true, theme: KRILL_TERM_THEME });
  const refit = openTerminal(el, term, () => closeStream(ws));

  const t = el.dataset; // messages in the panel's language (data-i18n-*)
  const statusEl = document.getElementById("term-status");
  const setStatus = (s) => { if (statusEl) statusEl.textContent = s; };
  let ws = null;
  const sendResize = () => { if (ws && ws.readyState === 1) ws.send(JSON.stringify({ rows: term.rows, cols: term.cols })); };
  term.onData((d) => { if (ws && ws.readyState === 1) ws.send(new TextEncoder().encode(d)); });
  term.onResize(() => sendResize());

  function connect() {
    closeStream(ws);
    term.reset();
    const cmd = (document.getElementById("term-cmd") || {}).value || "/bin/sh";
    const proto = location.protocol === "https:" ? "wss" : "ws";
    setStatus(t.i18nConnecting || "connecting…");
    ws = new WebSocket(`${proto}://${location.host}${el.dataset.termWs}?cmd=${encodeURIComponent(cmd)}`);
    ws.binaryType = "arraybuffer";
    ws.onopen = () => { setStatus(""); refit(); sendResize(); term.focus(); };
    ws.onmessage = (e) => term.write(new Uint8Array(e.data));
    ws.onclose = () => setStatus(t.i18nEnded || "session ended");
    ws.onerror = () => setStatus(t.i18nError || "connection error");
  }
  // Connects only on the button: opening the tab must not start a shell in a
  // container (or report a raw daemon error for an app that has none).
  el._krillConnect = connect;
}

// Mounts the structured log viewer into `[data-logs]`: streams JSON frames
// {t,lvl,msg}, renders time|level|message rows with per-level colors, and does
// client-side text search + level filtering. Status text is hardcoded English.
function mountLogViewer(el) {
  if (!el || el.dataset.mounted) return;
  el.dataset.mounted = "1";
  const MAX_ROWS = 2000;
  const body = el.querySelector("[data-logs-body]");
  const searchEl = el.querySelector("[data-logs-search]");
  let level = "all";
  let query = "";

  function rowVisible(row) {
    // A row without a timestamp is not the service's output but a word about
    // the stream (nothing yet, lines missing, stream broken): filters keep it.
    if (row.dataset.notice) return true;
    const lvlOK = level === "all" || row.dataset.level === level;
    const txtOK = query === "" || row.dataset.text.indexOf(query) !== -1;
    return lvlOK && txtOK;
  }
  function applyFilter() {
    body.querySelectorAll("li").forEach((r) => { r.hidden = !rowVisible(r); });
  }
  if (searchEl) {
    searchEl.addEventListener("input", () => { query = searchEl.value.toLowerCase(); applyFilter(); });
  }
  const chips = el.querySelectorAll("[data-level]");
  chips.forEach((chip) => {
    chip.addEventListener("click", () => {
      level = chip.dataset.level;
      chips.forEach((c) => c.setAttribute("aria-pressed", String(c === chip)));
      applyFilter();
    });
  });

  function fmtTime(t) {
    if (!t) return "";
    const d = new Date(t);
    if (isNaN(d.getTime())) return "";
    const p = (n) => String(n).padStart(2, "0");
    const today = new Date();
    const clock = `${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`;
    return d.toDateString() === today.toDateString() ? clock : `${p(d.getMonth() + 1)}-${p(d.getDate())} ${clock}`;
  }
  // placeholder is the one row saying there is nothing to show yet: the
  // server has sent its backlog and it was empty. A real line replaces it.
  let placeholder = null;
  function setPlaceholder(text) {
    if (!placeholder) {
      addRow({ msg: text });
      placeholder = body.lastElementChild;
      placeholder.dataset.placeholder = "1";
    } else {
      placeholder.querySelector("code").textContent = text;
    }
  }
  function addRow(line) {
    if (placeholder && line.t) { placeholder.remove(); placeholder = null; }
    const row = document.createElement("li");
    const lv = (line.lvl || "").toLowerCase();
    row.dataset.level = lv;
    if (!line.t) row.dataset.notice = "1";
    row.dataset.text = (line.msg || "").toLowerCase();
    const t = document.createElement("time");
    t.textContent = fmtTime(line.t);
    if (line.t) t.dateTime = line.t;
    const lvl = document.createElement("span");
    lvl.className = "lvl" + (lv ? " lvl--" + lv : "");
    lvl.textContent = lv;
    const msg = document.createElement("code");
    msg.textContent = line.msg || "";
    row.append(t, lvl, msg);
    row.hidden = !rowVisible(row);
    const nearBottom = body.scrollHeight - body.scrollTop - body.clientHeight < 40;
    body.appendChild(row);
    while (body.childElementCount > MAX_ROWS) body.removeChild(body.firstElementChild);
    if (nearBottom) body.scrollTop = body.scrollHeight;
  }

  const proto = location.protocol === "https:" ? "wss" : "ws";
  const ws = new WebSocket(`${proto}://${location.host}${el.dataset.logs}`);
  let got = false;
  ws.onmessage = (e) => {
    let line;
    try { line = JSON.parse(e.data); } catch (_) { return; }
    // {"ev":"live"}: the backlog is through, the live stream follows.
    if (line.ev === "live") { if (!got) setPlaceholder(el.dataset.waiting || "no lines yet"); return; }
    // Only the service's own lines (they carry docker's timestamp) count:
    // a notice about the stream keeps the waiting text coming.
    if (line.t) got = true;
    addRow(line);
  };
  ws.onclose = () => { if (!got) setPlaceholder(el.dataset.empty || "no logs yet"); };
  ws.onerror = () => addRow({ lvl: "error", msg: el.dataset.error || "log stream error" });
  el.addEventListener("htmx:beforeCleanupElement", e => {
    if (e.target === el) closeStream(ws);
  });
}

// krillExecConnect (re)connects the terminal using the current command field.
window.krillExecConnect = function () {
  const el = document.querySelector(".term[data-term-ws]");
  if (el && el._krillConnect) el._krillConnect();
};

// The monitoring page: CPU and memory per node as SVG lines (% of the node),
// and a column per node with its containers. Polls every 10 s; the timer is
// cleared by krillEnhance when the page is left.
function mountMonitoring(el) {
  if (el.__krillMonitoring) return;
  el.__krillMonitoring = true;
  const base = el.dataset.url;
  const t = el.dataset;
  const nodeSeg = el.querySelector("[data-mon-nodes]");
  let range = el.querySelector('[data-range][aria-pressed=true]').dataset.range;
  let nodeFilter = nodeSeg.querySelector('[aria-pressed=true]').dataset.node;
  let last = null;
  const status = el.querySelector(".mon-status");
  el.querySelectorAll("[data-range]").forEach((b) => b.addEventListener("click", () => {
    range = b.dataset.range;
    el.querySelectorAll("[data-range]").forEach((x) => x.setAttribute("aria-pressed", String(x === b)));
    load();
  }));
  nodeSeg.addEventListener("click", (e) => {
    const b = e.target.closest("button[data-node]");
    if (!b) return;
    nodeFilter = b.dataset.node;
    nodeSeg.querySelectorAll("button").forEach((x) => x.setAttribute("aria-pressed", String(x === b)));
    if (last) build(last);
  });
  // Escapes for text and for double- or single-quoted attribute values: names
  // such as a worker's come from operators and go into aria-label="…".
  const esc = (s) => String(s == null ? "" : s).replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]);
  const gib = (b) => b >= 1073741824 ? (b / 1073741824).toFixed(2) + " GiB" : Math.round(b / 1048576) + " MiB";
  const CLS = ["s1", "s2", "s3", "s4", "s5", "s6"];
  function nodeSeries(d) {
    // Per node, per bucket: sum of the containers' values, as % of the node.
    // Maps, not plain objects: node names are operators' words, and a worker
    // named "constructor" would find Object.prototype's.
    const cap = new Map();
    (d.nodes || []).forEach((n) => { cap.set(n.node, n); });
    const out = new Map();
    const len = (d.x || []).length;
    (d.series || []).forEach((s) => {
      const n = cap.get(s.node) || {};
      if (!out.has(s.node)) out.set(s.node, { cpu: new Array(len).fill(null), mem: new Array(len).fill(null) });
      const acc = out.get(s.node);
      for (let i = 0; i < len; i++) {
        const c = s.cpu[i], m = s.mem[i];
        if (c != null && n.ncpu) acc.cpu[i] = (acc.cpu[i] || 0) + c / n.ncpu;
        if (m != null && n.mem_total) acc.mem[i] = (acc.mem[i] || 0) + m * 1048576 * 100 / n.mem_total;
      }
    });
    return out;
  }
  function path(pts) {
    let d = "", pen = false;
    const n = pts.length;
    pts.forEach((v, i) => {
      if (v == null) { pen = false; return; }
      const x = (n > 1 ? i * 600 / (n - 1) : 0).toFixed(1);
      const y = (200 - Math.max(0, Math.min(100, v)) * 2).toFixed(1);
      d += (pen ? "L" : "M") + x + " " + y;
      pen = true;
    });
    return d;
  }
  function lastVal(pts) { for (let i = pts.length - 1; i >= 0; i--) if (pts[i] != null) return pts[i]; return null; }
  function chart(kind, series, names) {
    const sec = el.querySelector('[data-chart="' + kind + '"]');
    const svg = sec.querySelector("svg");
    let html = '<line x1="0" y1="0.5" x2="600" y2="0.5"/><line x1="0" y1="100" x2="600" y2="100"/><line x1="0" y1="199.5" x2="600" y2="199.5"/>';
    let ends = "";
    names.forEach((n, i) => {
      if (nodeFilter && n !== nodeFilter) return;
      const pts = (series.get(n) || {})[kind] || [];
      html += '<path class="' + CLS[i % CLS.length] + '" d="' + path(pts) + '"/>';
      const v = lastVal(pts);
      ends += '<li class="' + CLS[i % CLS.length] + '"><span class="swatch"></span>' + esc(n) + "<b>" + (v == null ? "—" : Math.round(v) + "%") + "</b></li>";
    });
    svg.innerHTML = html;
    sec.querySelector(".ends").innerHTML = ends;
  }
  function spark(pts) {
    return '<svg class="spark" viewBox="0 0 120 32" preserveAspectRatio="none" aria-hidden="true"><path d="' +
      path(pts).replace(/([ML])([\d.]+) ([\d.]+)/g, (m, c, x, y) => c + (x / 5).toFixed(1) + " " + (y * 0.16).toFixed(1)) + '"/></svg>';
  }
  function meter(pct, warn) {
    return '<span class="meter' + (warn ? " meter--warn" : "") + '" aria-hidden="true"><span style="width:' + Math.max(0, Math.min(100, pct)) + '%"></span></span>';
  }
  function build(d) {
    last = d;
    status.textContent = "";
    const nodes = (d.nodes || []).map((n) => n.node);
    // The node switch keeps the current choice when the node still exists.
    if (nodeFilter && nodes.indexOf(nodeFilter) < 0) nodeFilter = "";
    const all = nodeSeg.querySelector('[data-node=""]');
    // Replacing the buttons on every click or poll drops keyboard focus.
    const current = Array.from(nodeSeg.querySelectorAll("button:not([data-node=''])"));
    if (current.length !== nodes.length || current.some((b, i) => b.dataset.node !== nodes[i])) {
      current.forEach((b) => b.remove());
      nodes.forEach((n) => {
        const b = document.createElement("button");
        b.type = "button"; b.dataset.node = n; b.textContent = n;
        b.setAttribute("aria-pressed", String(n === nodeFilter));
        nodeSeg.appendChild(b);
      });
    }
    all.setAttribute("aria-pressed", String(nodeFilter === ""));
    const series = nodeSeries(d);
    chart("cpu", series, nodes);
    chart("mem", series, nodes);
    const rows = d.rows || [];
    const ord = (g) => g === "control" ? 0 : g === "infra" ? 1 : g === "app" ? 2 : g === "db" ? 3 : 9;
    let cols = "";
    (d.nodes || []).forEach((n) => {
      if (nodeFilter && n.node !== nodeFilter) return;
      const memPct = n.mem_total ? Math.round(n.mem_used * 100 / n.mem_total) : 0;
      const warn = memPct >= 85;
      const st = n.stale ? '<span class="state state--idle"><svg class="sig sig--idle" aria-hidden="true"><use href="#s-idle"></use></svg>' + esc(t.i18nStale) + "</span>"
        : warn ? '<span class="state state--warn"><svg class="sig sig--warn" aria-hidden="true"><use href="#s-warn"></use></svg>' + esc((t.i18nPressure || "%d").replace("%d", memPct).replace("%%", "%")) + "</span>"
        : '<span class="state state--ok"><svg class="sig sig--ok" aria-hidden="true"><use href="#s-ok"></use></svg>' + esc(t.i18nHealthy) + "</span>";
      const comps = rows.filter((r) => r.node === n.node).sort((a, b) => ord(a.group) - ord(b.group) || (a.name || "").localeCompare(b.name || ""));
      const cpuPts = (series.get(n.node) || {}).cpu || [];
      cols += '<section class="nodecol' + (warn ? " nodecol--warn" : "") + '" aria-label="' + esc(n.node) + '">' +
        '<div class="nodecol-head"><h2>' + esc(n.node) + "</h2>" + st + "</div>" +
        '<div class="figs"><div class="fig"><b>' + Math.round(n.cpu_pct || 0) + "%</b><span>" + esc(n.cores_text || (t.i18nCores || "%d").replace("%d", n.ncpu || 0)) + "</span>" + spark(cpuPts) + "</div>" +
        '<div class="fig"><b><span class="fig-v">' + gib(n.mem_used || 0) + "</span> <small>" + esc(t.i18nOf) + " " + gib(n.mem_total || 0) + "</small></b><span>" + esc(t.i18nMemory) + "</span>" + meter(memPct, warn) + "</div></div>" +
        '<h3 class="list-head">' + esc((t.i18nContainers || "%d").replace("%d", n.containers != null ? n.containers : comps.length)) + "</h3><ul class=\"comps\">" +
        comps.map((r) => {
          const name = r.href ? '<a href="' + esc(r.href) + '">' + esc(r.name) + "</a>" : "<span>" + esc(r.name) + "</span>";
          const lim = r.mem_limit && r.mem_limit > 0 ? meter(Math.round(r.mem * 100 / r.mem_limit), r.mem * 100 / r.mem_limit >= 85) + gib(r.mem) + " / " + gib(r.mem_limit) : gib(r.mem);
          return '<li><span class="comp-name">' + name + "<em>" + esc(r.detail || r.group || "") + '</em></span><span class="comp-cpu">' + (r.cpu || 0).toFixed(1) + '%</span><span class="comp-mem">' + lim + "</span></li>";
        }).join("") + "</ul></section>";
    });
    el.querySelector(".nodecols").innerHTML = cols;
  }
  let pending;
  function load() {
    if (pending?.range === range) return;
    pending?.controller.abort();
    const controller = new AbortController();
    pending = { range, controller };
    fetch(base + "?range=" + range, { signal: controller.signal }).then((r) => { if (!r.ok) throw new Error(r.status); return r.json(); })
      .then(build).catch(() => { if (!controller.signal.aborted) status.textContent = t.i18nError; })
      .finally(() => { if (pending?.controller === controller) pending = null; });
  }
  el.addEventListener("htmx:beforeCleanupElement", (e) => {
    if (e.target === el) pending?.controller.abort();
  });
  load();
  if (window.__krillMonTimer) clearInterval(window.__krillMonTimer);
  window.__krillMonTimer = setInterval(load, 10000);
}

// krillEnhance wires up content present on the page or just swapped in: it mounts
// any unmounted log terminals and initializes the env editor. Idempotent.
window.krillEnhance = function () {
  krillShellEnhance();
  krillSyncPlacement();
  krillGuardForms();
  document.querySelectorAll(".term[data-term-log]:not([data-mounted])").forEach(mountTerminalEl);
  document.querySelectorAll(".term[data-term-ws]:not([data-mounted])").forEach(mountExecTerminal);
  document.querySelectorAll("[data-logs]:not([data-mounted])").forEach(mountLogViewer);
  document.querySelectorAll(".mon").forEach(mountMonitoring);
  const envForm = document.getElementById("env-form");
  if (envForm && !envForm.envLines) {
    let mode = "kv";
    try { mode = localStorage.getItem("krillEnvMode") || "kv"; } catch (_) { /* private mode */ }
    krillEnvMode(mode);
  }
  krillMountDBLink();
  document.querySelectorAll(".seg").forEach(krillSegScroll);
  krillTermState();
  krillMountMaps();
  // Stop a monitoring poll timer from a previous page (cleared on every nav/swap;
  // re-armed by mountMonitoring only when the monitoring page is present).
  if (!document.querySelector(".mon")) {
    if (window.__krillMonTimer) { clearInterval(window.__krillMonTimer); window.__krillMonTimer = null; }
  }
};

// krillTermState follows the terminal's "no running replica" state from the
// sheet's status badge, which refreshes every 3 s with the running replica
// count: a replica started elsewhere enables Connect without a reload.
function krillTermState() {
  const btn = document.getElementById("term-connect");
  const badge = document.getElementById("app-state");
  if (!btn || !badge || badge.dataset.running == null) return;
  const running = parseInt(badge.dataset.running, 10);
  if (isNaN(running) || running < 0) return;
  btn.disabled = running === 0;
  const note = document.getElementById("term-noreplica");
  if (note) note.hidden = running !== 0;
}

// krillSegScroll keeps a one-line segmented bar usable when its items are wider
// than the bar: the current item is scrolled into view (sideways only — the
// page must not jump), and is-scroll-start/-end fade the edge that hides more.
function krillSegScroll(seg) {
  const edges = () => {
    const more = seg.scrollWidth - seg.clientWidth;
    seg.classList.toggle("is-scroll-start", more > 1 && seg.scrollLeft < more - 1);
    seg.classList.toggle("is-scroll-end", more > 1 && seg.scrollLeft > 1);
  };
  if (!seg.__krillMounted) {
    seg.__krillMounted = true;
    seg.addEventListener("scroll", edges, { passive: true });
    if (window.ResizeObserver) new ResizeObserver(edges).observe(seg);
  }
  // Only when the bar appears or its current item changes: krillEnhance also
  // runs on unrelated swaps (the status badge every 3 s), and must not undo
  // the user's own scrolling of the bar.
  const cur = seg.querySelector('[aria-current="page"], [aria-pressed="true"]');
  const curKey = cur ? (cur.getAttribute("href") || cur.dataset.node || cur.dataset.range || cur.textContent) : "";
  const moved = seg.__krillCurrent !== curKey;
  if (moved) seg.__krillCurrent = curKey;
  if (moved && cur && seg.scrollWidth > seg.clientWidth) {
    const left = cur.getBoundingClientRect().left - seg.getBoundingClientRect().left + seg.scrollLeft, right = left + cur.offsetWidth;
    if (left < seg.scrollLeft || right > seg.scrollLeft + seg.clientWidth) {
      seg.scrollLeft = Math.max(0, left - (seg.clientWidth - cur.offsetWidth) / 2);
    }
  }
  edges();
}

// Only Postgres URLs have a choice of schemes. The server sets the scheme
// for instance links and still requires a valid Postgres alias for non-URL fields.
function krillMountDBLink() {
  const dbSel = document.getElementById("dblink-db");
  const schemeSel = document.getElementById("dblink-scheme");
  if (!dbSel || !schemeSel || schemeSel.dataset.mounted) return;
  schemeSel.dataset.mounted = "1";
  const hint = document.getElementById("dblink-scheme-hint");
  const fieldSel = document.getElementById("dblink-field");
  const schemeWrap = document.getElementById("dblink-scheme-wrap");
  const allFields = fieldSel
    ? Array.from(fieldSel.options).map((o) => ({ value: o.value, label: o.textContent, engines: (o.dataset.engines || "").split(" ") }))
    : [];
  const engineOf = () => {
    const opt = dbSel.selectedOptions && dbSel.selectedOptions[0];
    return (opt && opt.dataset.engine) || dbSel.value.split(":")[0] || "";
  };
  const apply = () => {
    const engine = engineOf();
    schemeSel.disabled = engine !== "pg";
    if (fieldSel) {
      const prevField = fieldSel.value;
      fieldSel.innerHTML = "";
      allFields.filter((o) => o.engines.includes(engine)).forEach((o) => {
        const opt = document.createElement("option");
        opt.value = o.value;
        opt.textContent = o.label;
        fieldSel.appendChild(opt);
      });
      // Falls back to the first visible option when the prior field isn't valid for this engine.
      if (Array.from(fieldSel.options).some((o) => o.value === prevField)) fieldSel.value = prevField;
    }
    const showScheme = engine === "pg" && (!fieldSel || fieldSel.value === "url");
    if (schemeWrap) schemeWrap.style.display = showScheme ? "" : "none";
    if (hint) hint.style.display = showScheme ? "" : "none";
  };
  dbSel.addEventListener("change", apply);
  if (fieldSel) fieldSel.addEventListener("change", apply);
  apply();
}

// The confirmation dialog (#confirm, in the page frame). Used from a form's
// onsubmit: `return krillConfirm(this, 'Delete the app api?')`, optionally
// with the confirm button's verb, its kind ("primary" for a non-destructive
// action) and a second line saying what is lost; the form's data-ok, data-kind
// and data-more attributes supply them when the arguments are left out.
// Returns false to block the triggering submit and submits the form natively
// once confirmed. The form must carry hx-boost="false" so htmx does not fire
// its own request on the submit event.
// krillFormIdentity names the exact operation a form performs: its action and
// every hidden field (an archive's object key, say). Two forms with the same
// identity do the same thing; forms that share an action do not.
function krillFormIdentity(form) {
  const parts = [form.getAttribute("action") || ""];
  form.querySelectorAll('input[type="hidden"]').forEach(function (i) { parts.push(i.name + "=" + i.value); });
  return parts.join("\n");
}
// krillLiveForm returns the form a confirmation was given for: the form
// itself while it is on the page, else a replacement with the same identity
// (a polled list re-rendered it), else null — never another operation.
function krillLiveForm(form, identity) {
  if (form.isConnected) return form;
  return Array.from(document.querySelectorAll("form")).find(function (f) { return krillFormIdentity(f) === identity; }) || null;
}
// krillFormGone tells the operator that what they confirmed is no longer on
// the page, so nothing was sent.
function krillFormGone() {
  const dlg = document.getElementById("confirm");
  krillShowToast((dlg && dlg.dataset.gone) || "The list changed; choose again.", "warn");
}

window.krillConfirm = function (form, message, confirmLabel, kind, more) {
  const d = (form && form.dataset) || {};
  const dlg = document.getElementById("confirm");
  // Without the dialog the native prompt still names the action.
  if (!dlg || typeof dlg.showModal !== "function") return confirm([message || d.confirm || "", more || d.more || ""].filter(Boolean).join("\n\n"));
  dlg.querySelector(".confirm-q").textContent = message || d.confirm || "";
  dlg.querySelector(".confirm-more").textContent = more || d.more || "";
  const okEl = dlg.querySelector("#confirm-ok");
  okEl.textContent = confirmLabel || d.ok || d.label || okEl.dataset.default || okEl.textContent;
  if (!okEl.dataset.default) okEl.dataset.default = okEl.textContent;
  okEl.className = (kind || d.kind) === "primary" ? "btn btn--primary" : "btn btn--danger";
  const identity = krillFormIdentity(form);
  window.__krillConfirmAction = function () {
    // A polled list may have replaced the form while the dialog was open:
    // only the same operation may go out, never a neighbour sharing its action.
    const target = krillLiveForm(form, identity);
    if (!target) { krillFormGone(); return; }
    // form.submit() fires no submit event, so the double-submit guard below
    // would not see it: mark the form busy here, and refuse a second run.
    if (krillFormBusy(target)) target.submit();
  };
  dlg.returnValue = "";
  dlg.showModal();
  okEl.focus();
  return false;
};
// The dialog's own form (method="dialog") closes it with the button's value:
// run the pending action on "ok" only. 'close' does not bubble, so listen in
// the capture phase.
if (!window.__krillConfirmInit) {
  window.__krillConfirmInit = true;
  document.addEventListener("close", function (e) {
    if (!e.target || e.target.id !== "confirm" || e.target.open) return;
    const action = window.__krillConfirmAction;
    window.__krillConfirmAction = null;
    if (e.target.returnValue === "ok" && action) action();
  }, true);
}

// ── Unsaved changes in a sibling form ───────────────────────────────────────
// A card such as a domain holds several small forms side by side (exposure
// and paths with their own Save, a TLS toggle, primary, delete). Submitting
// one reloads the page and silently drops what was changed but not saved in
// another — a ticked "Open to the internet" was lost this way by pressing
// "Toggle HTTPS". Within a [data-unsaved-scope], submitting one form while
// another has unsaved changes asks first.
function krillFormDirty(form) {
  for (const el of form.elements) {
    if (!el.name || el.disabled) continue;
    const t = (el.type || "").toLowerCase();
    if (t === "hidden" || t === "submit" || t === "button" || t === "reset" || t === "file") continue;
    if (t === "checkbox" || t === "radio") {
      if (el.checked !== el.defaultChecked) return true;
    } else if (el.tagName === "SELECT") {
      for (const o of el.options) if (o.selected !== o.defaultSelected) return true;
    } else if (el.value !== el.defaultValue) {
      return true;
    }
  }
  return false;
}
if (!window.__krillUnsavedInit) {
  window.__krillUnsavedInit = true;
  // Capture phase: runs before htmx and before a form's own onsubmit.
  document.addEventListener("submit", function (e) {
    const form = e.target;
    if (!(form instanceof HTMLFormElement) || form.__krillUnsavedOK) {
      if (form) form.__krillUnsavedOK = false;
      return;
    }
    const scope = form.closest("[data-unsaved-scope]");
    if (!scope) return;
    const dirty = Array.from(scope.querySelectorAll("form")).some(function (f) { return f !== form && krillFormDirty(f); });
    if (!dirty) return;
    e.preventDefault();
    e.stopImmediatePropagation();
    const submitter = e.submitter || null;
    const msg = scope.dataset.unsavedMsg || "Unsaved changes will be lost. Continue?";
    // Re-dispatch through the normal path (htmx, the form's own confirm),
    // skipping this check once.
    const identity = krillFormIdentity(form);
    const resubmit = function () {
      const target = krillLiveForm(form, identity);
      if (!target) { krillFormGone(); return; }
      const button = submitter && target.contains(submitter) ? submitter : null;
      target.__krillUnsavedOK = true;
      target.requestSubmit(button);
    };
    const dlg = document.getElementById("confirm");
    if (!dlg || typeof dlg.showModal !== "function") {
      if (confirm(msg)) resubmit();
      return;
    }
    krillConfirm(form, msg, scope.dataset.unsavedLabel || "Continue", "primary");
    window.__krillConfirmAction = resubmit;
  }, true);
}

// ── Double-submit guard ─────────────────────────────────────────────────────
// A slow POST (closing the panel's direct port, a lockdown, a deploy) used to
// leave its button live, and a second click sent the request again. Boosted
// forms get htmx's own guards, set per form by krillGuardForms: hx-sync drops a
// submit while the form's request is in flight (htmx's default would queue it
// and send it afterwards), and hx-disabled-elt disables the form's submit
// buttons — including ones outside it, tied by form= — until the response,
// error or not. Forms submitted natively (hx-boost="false", and the confirm
// dialog's form.submit()) navigate away, so they are marked busy once and
// stay that way; a page restored from the back/forward cache is reset.

// The form's submit buttons, wherever they sit in the document.
function krillSubmitButtons(form) {
  return Array.prototype.filter.call(form.elements, function (el) {
    return (el.tagName === "BUTTON" && el.type === "submit") || (el.tagName === "INPUT" && el.type === "submit");
  });
}

// Marks a natively submitted form busy and disables its submit buttons.
// Returns false when it was already busy: the caller must not submit again.
window.krillFormBusy = function (form) {
  if (form.hasAttribute("data-k-busy")) return false;
  form.setAttribute("data-k-busy", "");
  // Disabled after the event, not during it: a disabled submitter is left out
  // of the form data, and its name/value may be what the server reads.
  setTimeout(function () {
    krillSubmitButtons(form).forEach(function (b) {
      if (b.disabled) return;
      b.disabled = true;
      b.setAttribute("data-k-busy-btn", "");
    });
  }, 0);
  return true;
};

var krillFormSeq = 0;
function krillGuardForms() {
  document.querySelectorAll("form:not([data-k-guarded])").forEach(function (form) {
    form.setAttribute("data-k-guarded", "");
    if (form.closest('[hx-boost="false"]')) return; // native: see the submit listener
    if (!form.hasAttribute("hx-sync")) form.setAttribute("hx-sync", "this:drop");
    // A form with no submit button has nothing to disable, and htmx would
    // log an error for a selector list that matches nothing.
    if (!form.hasAttribute("hx-disabled-elt") && krillSubmitButtons(form).length > 0) {
      // A plain selector: htmx's "find" would only reach the first button and
      // none of the ones tied to the form from outside it.
      // htmx splits the list on top-level commas, so none may sit inside a
      // selector (no :is(a, b)).
      if (!form.id) form.id = "k-form-" + (++krillFormSeq);
      const id = form.id;
      form.setAttribute("hx-disabled-elt", [
        "#" + id + ' button:not([type="button"]):not([type="reset"])',
        "#" + id + ' input[type="submit"]',
        'button[form="' + id + '"]:not([type="button"]):not([type="reset"])',
        'input[type="submit"][form="' + id + '"]',
      ].join(", "));
    }
  });
}

if (!window.__krillSubmitGuardInit) {
  window.__krillSubmitGuardInit = true;
  // Bubble phase: htmx (boosted forms) and krillConfirm (dialog forms) have
  // already called preventDefault on the submits they take over.
  document.addEventListener("submit", function (e) {
    if (e.defaultPrevented) return;
    // A dialog's own form (the confirm dialog's cancel/ok) only closes it:
    // marking it busy would leave its buttons disabled for the next prompt.
    if ((e.target.getAttribute("method") || "").toLowerCase() === "dialog") return;
    if (!krillFormBusy(e.target)) e.preventDefault();
  });
  window.addEventListener("pageshow", function (e) {
    if (!e.persisted) return;
    krillApplyEnvReveal();
    document.querySelectorAll("form[data-k-busy]").forEach(function (f) { f.removeAttribute("data-k-busy"); });
    document.querySelectorAll("[data-k-busy-btn]").forEach(function (b) {
      b.disabled = false;
      b.removeAttribute("data-k-busy-btn");
    });
  });
}

window.krillCopyToClip = async function (text) {
  const host = document.getElementById("toasts");
  let copied = false;
  try {
    await navigator.clipboard.writeText(text);
    copied = true;
  } catch {
    // Plain HTTP and restricted clipboard permissions require the legacy path.
    const active = document.activeElement;
    const ta = document.createElement("textarea");
    ta.value = text;
    ta.style.position = "fixed";
    ta.style.opacity = "0";
    document.body.appendChild(ta);
    try {
      ta.select();
      copied = document.execCommand("copy");
    } catch {
      copied = false;
    } finally {
      ta.remove();
      active?.focus({ preventScroll: true });
    }
  }
  if (host?.isConnected) krillShowToast(copied ? host.dataset.copied : host.dataset.copyError, copied ? "ok" : "err");
};

// Show a transient toast. kind: "ok" | "err" | "warn" | "idle".
window.krillShowToast = function (msg, kind) {
  const host = document.getElementById("toasts");
  if (!host) return;
  const k = ["ok", "err", "warn", "idle"].indexOf(kind) >= 0 ? kind : "ok";
  const el = document.createElement("div");
  el.className = "toast toast--" + k;
  el.setAttribute("role", "status");
  el.innerHTML = '<svg class="sig sig--' + k + '" aria-hidden="true"><use href="#s-' + k + '"></use></svg><span></span>';
  el.querySelector("span").textContent = msg;
  host.appendChild(el);
  krillToastLater(el);
};
function krillToastLater(el) {
  el.addEventListener("click", function () { krillDismissToast(el); });
  setTimeout(function () { krillDismissToast(el); }, el.classList.contains("toast--err") ? 8000 : 4000);
}
window.krillDismissToast = function (el) {
  if (!el || el.dataset.gone) return;
  el.dataset.gone = "1";
  if (el.parentNode) el.parentNode.removeChild(el);
};

// Toggle masking of a single input (e.g. a connection string) between password
// and text; flips the eye icon on the button that triggered it.
window.krillReveal = function (btn) {
  const inp = btn.dataset.reveal ? document.getElementById(btn.dataset.reveal) : btn.parentElement.querySelector("input");
  if (!inp) return;
  inp.type = inp.type === "password" ? "text" : "password";
  btn.setAttribute("aria-pressed", inp.type === "text" ? "true" : "false");
};

// Environment editor state belongs to this form, never to the previous app.
// Keep original lines (including comments and whitespace) until actually edited.
function envLineKey(line) {
  if (!line.trim() || line.trimStart().startsWith("#")) return "";
  const i = line.indexOf("=");
  return i < 0 ? "" : line.slice(0, i).trim();
}
function envEditor() {
  const form = document.getElementById("env-form");
  if (!form) return null;
  if (!form.envLines) {
    const ordinary = new Set(document.getElementById("env-public-keys").value.split("\n"));
    form.envLines = document.getElementById("env-textarea").value.split("\n").map(function (text) {
      const key = envLineKey(text);
      return { text: text, ordinary: !!key && ordinary.has(key), draft: /^\s*=/.test(text) };
    });
  }
  return form;
}
window.krillEnvSyncToTextarea = function () {
  const form = envEditor();
  if (!form) return;
  document.getElementById("env-textarea").value = form.envLines.map(l => l.text).join("\n");
  document.getElementById("env-public-keys").value = form.envLines
    .filter(l => l.ordinary && envLineKey(l.text)).map(l => envLineKey(l.text)).join("\n");
};

// A mode switch or navigation resets ALL reveals. Raw secrets are hidden with
// the native hidden attribute, rather than browser-specific text masking CSS.
window.krillApplyEnvReveal = function () {
  const form = document.getElementById("env-form");
  if (!form) return;
  // HTMX serializes innerHTML for history: keep textarea text in step with
  // the live value and the hidden classification input's reflected attribute.
  const source = document.getElementById("env-textarea");
  source.defaultValue = source.value;
  krillEnvReveal(form, false);
};
// krillEnvReveal shows or hides every secret value, in both editors.
function krillEnvReveal(form, on) {
  form.dataset.revealed = on ? "1" : "";
  form.querySelectorAll("#env-secret-rows .env-row").forEach(function (row) {
    row.querySelector(".env-val").type = on ? "text" : "password";
    const eye = row.querySelector(".env-eye");
    if (!eye) return;
    const label = on ? form.dataset.hideOne : form.dataset.showOne;
    eye.setAttribute("aria-label", label); eye.title = label;
    eye.setAttribute("aria-pressed", String(on));
  });
  document.getElementById("env-secrets-raw").hidden = !on;
  document.getElementById("env-secrets-hidden").hidden = on;
  const button = document.getElementById("env-raw-reveal");
  button.setAttribute("aria-pressed", String(on));
  button.querySelector("span").textContent = on ? form.dataset.hide : form.dataset.show;
}
window.krillEnvRevealToggle = function () {
  const form = envEditor();
  if (!form) return;
  krillEnvReveal(form, form.dataset.revealed !== "1");
};
window.krillEnvAddRow = function (ordinary) {
  const form = envEditor();
  if (!form) return;
  const line = { text: "", ordinary: ordinary, draft: true };
  form.envLines.push(line);
  const row = envRenderRow(form, line);
  row.querySelector(".env-key").focus();
};
function envIcon(id) {
  return '<svg class="ico" aria-hidden="true"><use href="#' + id + '"></use></svg>';
}
function envRenderRow(form, line) {
  const row = document.createElement("li");
  row.className = "kv env-row";
  const k = document.createElement("input");
  k.className = "input input--mono env-key"; k.placeholder = form.dataset.key;
  k.setAttribute("aria-label", form.dataset.key);
  k.value = envLineKey(line.text);
  const v = document.createElement("input");
  v.className = "input input--mono env-val"; v.placeholder = form.dataset.value;
  v.setAttribute("aria-label", form.dataset.value);
  v.value = line.text.includes("=") ? line.text.slice(line.text.indexOf("=") + 1) : "";
  v.type = line.ordinary || form.dataset.revealed === "1" ? "text" : "password";
  k.autocomplete = "off"; v.autocomplete = "off";
  k.spellcheck = false; v.spellcheck = false;
  const move = document.createElement("button");
  move.type = "button"; move.className = "pill pill--icon env-move";
  move.innerHTML = envIcon(line.ordinary ? "i-lock" : "i-unlock");
  const moveLabel = line.ordinary ? form.dataset.toSecret : form.dataset.toVariable;
  move.setAttribute("aria-label", moveLabel); move.title = moveLabel;
  move.addEventListener("click", function () {
    line.ordinary = !line.ordinary;
    row.remove();
    const replacement = envRenderRow(form, line);
    krillEnvSyncToTextarea();
    replacement.querySelector(".env-move").focus();
  });
  const del = document.createElement("button");
  del.type = "button"; del.className = "pill pill--icon"; del.innerHTML = envIcon("i-trash");
  del.setAttribute("aria-label", form.dataset.remove); del.title = form.dataset.remove;
  del.addEventListener("click", function () {
    form.envLines.splice(form.envLines.indexOf(line), 1);
    row.remove();
    krillEnvSyncToTextarea();
  });
  function edit() {
    const key = k.value.trim();
    // Keep spacing before '=' if only the value changed.
    const prefix = key === envLineKey(line.text) && line.text.includes("=")
      ? line.text.slice(0, line.text.indexOf("=") + 1) : key + "=";
    line.text = prefix + v.value;
    line.draft = !key;
    krillEnvSyncToTextarea();
  }
  k.addEventListener("input", edit); v.addEventListener("input", edit);
  if (line.ordinary) {
    row.append(k, v, move, del);
  } else {
    // A secret row can be shown on its own, without revealing its neighbours.
    const eye = document.createElement("button");
    eye.type = "button"; eye.className = "pill pill--icon env-eye"; eye.innerHTML = envIcon("i-eye");
    const sync = function () {
      const shown = v.type === "text";
      const label = shown ? form.dataset.hideOne : form.dataset.showOne;
      eye.setAttribute("aria-label", label); eye.title = label;
      eye.setAttribute("aria-pressed", String(shown));
    };
    eye.addEventListener("click", function () {
      v.type = v.type === "password" ? "text" : "password";
      sync();
    });
    sync();
    row.append(k, v, eye, move, del);
  }
  document.getElementById(line.ordinary ? "env-variable-rows" : "env-secret-rows").appendChild(row);
  return row;
}
window.krillEnvBuildRows = function () {
  const form = envEditor();
  if (!form) return;
  document.getElementById("env-variable-rows").replaceChildren();
  document.getElementById("env-secret-rows").replaceChildren();
  form.envLines.forEach(function (line) {
    if (envLineKey(line.text) || line.draft) envRenderRow(form, line);
  });
};
window.krillEnvRawInput = function (ordinary) {
  const form = envEditor();
  if (!form) return;
  const text = document.getElementById(ordinary ? "env-variables-raw" : "env-secrets-raw").value;
  const lines = text === "" ? [] : text.split("\n").map(text => ({ text: text, ordinary: ordinary, draft: /^\s*=/.test(text) }));
  // Replace this section's slots in place. Unedited lines in the other section
  // keep their position; merely switching modes never rebuilds the raw source.
  let index = 0;
  const next = [];
  form.envLines.forEach(function (line) {
    if (line.ordinary !== ordinary) next.push(line);
    else if (index < lines.length) next.push(lines[index++]);
  });
  form.envLines = next.concat(lines.slice(index));
  krillEnvSyncToTextarea();
};
window.krillEnvMode = function (mode) {
  const form = envEditor();
  if (!form) return;
  mode = mode === "raw" ? "raw" : "kv";
  krillEnvBuildRows();
  document.getElementById("env-variables-raw").value = form.envLines.filter(l => l.ordinary).map(l => l.text).join("\n");
  document.getElementById("env-secrets-raw").value = form.envLines.filter(l => !l.ordinary).map(l => l.text).join("\n");
  document.getElementById("env-raw").style.display = mode === "raw" ? "" : "none";
  document.getElementById("env-kv").style.display = mode === "kv" ? "" : "none";
  form.dataset.mode = mode;
  try { localStorage.setItem("krillEnvMode", mode); } catch (_) { /* private mode */ }
  document.querySelectorAll("#env-seg [data-env-mode]").forEach(function (b) {
    b.setAttribute("aria-pressed", String(b.dataset.envMode === mode));
  });
  krillApplyEnvReveal();
};

// Hints describe the DOM, not the last response: a lost swap or history
// restoration must not acknowledge content the user never saw.
document.addEventListener("htmx:configRequest", function (e) {
  const hint = (name, id) => {
    const version = document.getElementById(id)?.dataset.version;
    if (version) e.detail.headers["X-Krill-" + name] = version;
  };
  if (e.target.matches('[hx-get$="/deployments-list"]')) {
    hint("History", "deployments-list");
    hint("Summary", "deploy-summary");
    hint("Live", "deploy-live");
  } else if (e.target.matches("[data-canvas-poll]")) {
    hint("Canvas", "canvas-live");
  }
});

// Both polls can write the pending dot. Invalidate the other snapshot if it
// changed; the writer installs its own fresh marker last in the OOB batch.
document.addEventListener("htmx:oobBeforeSwap", function (e) {
  if (!e.target.matches(".svc-pending")) return;
  if (!!e.target.querySelector(".pending-dot") === !!e.detail.fragment.querySelector(".pending-dot")) return;
  for (const id of ["deploy-live", "canvas-live"]) {
    const marker = document.getElementById(id);
    if (marker) delete marker.dataset.version;
  }
});

// HTMX dispatches afterSettle for every OOB target, after processing all
// the nodes. A single pass after the batch also covers history restores.
let krillSettleQueued = false;
function krillSettle(e) {
  if (krillSettleQueued) return;
  krillSettleQueued = true;
  queueMicrotask(function () {
    krillSettleQueued = false;
    const target = e.detail?.target;
    if (target?.matches("[data-canvas-poll]")) {
      target.parentElement?.querySelector(".plane")?.__krillRefresh?.();
    } else if (target?.matches('#app-state[hx-get]')) {
      krillTermState();
    } else if (target?.matches('[hx-get$="/deployments-list"]')) {
      krillGuardForms();
      const seg = target.closest(".sheet")?.querySelector(".seg");
      if (seg) krillSegScroll(seg);
    } else {
      window.krillEnhance();
      if (target === document.body || e.type === "htmx:historyRestore") requestAnimationFrame(krillFragment);
    }
  });
}

// History snapshots contain markup, not the anchor scroll or the hashchange
// event. Only resolve known targets, never use a URL fragment as a selector.
function krillFragment() {
  const previous = document.querySelector(".grp.is-target");
  document.querySelectorAll(".is-target").forEach(el => el.classList.remove("is-target"));
  // A restored canvas may already have fitted the old snapshot's selection.
  if (previous && location.hash !== "#" + previous.id) previous.closest(".plane").__krillFit?.();
  let id;
  try { id = decodeURIComponent(location.hash.slice(1)); } catch { return; }
  if (!id) return;
  let target = document.getElementById(id);
  if (id.startsWith("node-")) {
    const matches = Array.from(document.querySelectorAll(".lanemap .lane")).filter(l => l.getAttribute("aria-label") === id.slice(5));
    if (matches.length !== 1) return;
    target = matches[0];
  }
  if (!target?.matches(".lanemap .lane, .grp, #new-env, #backups, .sheet .sec")) return;
  target.classList.add("is-target");
  if (target.matches(".grp") && matchMedia("(min-width: 60.0625rem)").matches) {
    target.closest(".plane").__krillFit?.();
    return;
  }
  target.scrollIntoView({ block: "start", inline: "nearest" });
}

let pendingBoostedGet;
function krillNavigation(e) {
  const { boosted, xhr, requestConfig } = e.detail;
  const source = e.target;
  if (!boosted && !source.matches('button[hx-get], #palette input, .envmenu-orgs')) return;
  const progress = boosted && document.querySelector(".nav-progress");
  let timer, busy = false;
  if (progress) {
    timer = setTimeout(() => {
      if (!source.isConnected) return;
      source.setAttribute("aria-busy", "true");
      progress.hidden = false;
      progress.pending = (progress.pending || 0) + 1;
      busy = true;
    }, 180);
  }
  function finish() {
    clearTimeout(timer);
    if (pendingBoostedGet === finish) pendingBoostedGet = null;
    if (!busy) return;
    busy = false;
    source.removeAttribute("aria-busy");
    if (--progress.pending === 0) progress.hidden = true;
  }
  xhr.addEventListener("loadend", finish);
  const navigation = boosted && requestConfig.verb === "get";
  if (navigation) {
    // A queued repeat would start after a newer click and supersede its GET.
    if (source.matches("a[href]") && !source.closest("[hx-sync], [data-hx-sync]")) {
      source.setAttribute("hx-sync", "this:drop");
    }
    pendingBoostedGet?.();
    pendingBoostedGet = finish;
    // A detached link can still swap the live body, but its events no
    // longer reach document. Veto before HTMX processes headers or history.
    const discard = event => {
      if (event.detail.xhr === xhr && (pendingBoostedGet !== finish || !source.isConnected)) event.preventDefault();
    };
    source.addEventListener("htmx:beforeOnLoad", discard);
    xhr.addEventListener("loadend", () => source.removeEventListener("htmx:beforeOnLoad", discard));
  }
  const failed = () => {
    if (navigation && pendingBoostedGet !== finish) return;
    const host = document.getElementById("toasts");
    if (host && source.isConnected) krillShowToast(host.dataset.loadError, "err");
  };
  xhr.addEventListener("load", () => { if (xhr.status >= 400) failed(); });
  xhr.addEventListener("error", failed);
  xhr.addEventListener("timeout", failed);
}

// Run enhancements on first load and after every hx-boost swap. Guarded so a
// re-executed app.js does not stack duplicate listeners.
if (!window.__krillEnhanceInit) {
  window.__krillEnhanceInit = true;
  // A late poll resolves OOB targets in the detached sheet or canvas. Its
  // beforeOnLoad no longer bubbles to document, so listen on the source itself.
  const discardStalePoll = function (e) {
    if (e.target === e.currentTarget && !e.target.isConnected) e.preventDefault();
  };
  document.addEventListener("htmx:beforeRequest", function (e) {
    if (e.target.matches('[data-canvas-poll], #app-state[hx-get], [hx-get$="/deployments-list"]')) {
      e.target.addEventListener("htmx:beforeOnLoad", discardStalePoll);
    }
  });
  // XHR follows a 303 but drops its fragment. Preserve the section only
  // when a form returns to the same resource, not after e.g. a deletion.
  document.addEventListener("htmx:beforeOnLoad", e => {
    const { boosted, requestConfig, xhr, pathInfo } = e.detail;
    if (!boosted || requestConfig.verb !== "post" || !xhr.responseURL) return;
    const section = e.target.closest('#backups, .sheet .sec[id^="s-"]');
    if (!section) return;
    const dest = new URL(xhr.responseURL);
    if (dest.pathname === location.pathname && (section.id === "backups" || dest.searchParams.get("tab") === "settings")) {
      pathInfo.anchor = section.id;
    }
  });
  document.addEventListener("htmx:beforeSend", krillNavigation);
  window.addEventListener("popstate", () => pendingBoostedGet?.(), true);
  document.addEventListener("DOMContentLoaded", window.krillEnhance);
  document.addEventListener("DOMContentLoaded", krillFragment);
  window.addEventListener("hashchange", krillFragment);
  document.addEventListener("htmx:afterSettle", krillSettle);
  document.addEventListener("htmx:beforeHistorySave", () => {
    window.krillApplyEnvReveal();
    const progress = document.querySelector(".nav-progress");
    if (progress) progress.hidden = true;
    document.querySelectorAll('[aria-busy="true"]').forEach(el => el.removeAttribute("aria-busy"));
    if (document.body.classList.contains("has-palette")) krillPalette(false);
    document.querySelectorAll(".bar details[open]").forEach(el => el.open = false);
    const menu = document.querySelector(".bar.is-open");
    if (menu) {
      menu.classList.remove("is-open");
      menu.querySelector(".pill--menu").setAttribute("aria-expanded", "false");
    }
  });
  document.addEventListener("htmx:historyRestore", krillSettle);
}

// ── The page frame: theme, bar menu, pickers, copy, reveal, conditional fields ──
// Delegated on document, so boosted swaps need no re-binding. Guarded so a
// re-executed app.js does not stack listeners.
if (!window.__krillShellInit) {
  window.__krillShellInit = true;
  const root = document.documentElement;

  document.addEventListener("click", function (e) {
    const t = e.target;
    // Theme: system -> the opposite of what the system shows -> the other
    // one -> system again, so the first click always changes the page and
    // the last one hands it back to the system (the stored value is removed
    // and the head script's listener follows prefers-color-scheme again).
    const mode = t.closest && t.closest("#mode");
    if (mode) {
      const choice = root.dataset.choice || "system";
      const sys = window.matchMedia && matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light";
      const other = function (m) { return m === "dark" ? "light" : "dark"; };
      let next;
      if (choice === "system") next = other(sys);
      else if (choice === other(sys)) next = sys;
      else next = "system";
      try {
        if (next === "system") localStorage.removeItem("krill-mode");
        else localStorage.setItem("krill-mode", next);
      } catch (_) { /* private mode: the choice lasts for this page only */ }
      root.dataset.choice = next;
      root.dataset.mode = next === "system" ? sys : next;
      krillModeName();
      return;
    }
    // The bar's menu on narrow screens.
    const menu = t.closest && t.closest(".pill--menu");
    if (menu) {
      const open = document.querySelector(".bar").classList.toggle("is-open");
      menu.setAttribute("aria-expanded", String(open));
      return;
    }
    const copy = t.closest && t.closest("[data-copy]");
    if (copy) {
      krillCopyToClip(copy.dataset.copy);
      return;
    }
    const reveal = t.closest && t.closest("[data-reveal]");
    if (reveal) { krillReveal(reveal); return; }
    const open = t.closest && t.closest("[data-palette-open]");
    if (open) { krillPalette(true); return; }
    if (t.id === "palette-scrim") { krillPalette(false); return; }
    // An open picker closes on a click outside it.
    document.querySelectorAll("details.envpick[open]").forEach(function (d) {
      if (!d.contains(t)) d.open = false;
    });
  });

  document.addEventListener("keydown", function (e) {
    if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "k" && document.getElementById("palette")) {
      e.preventDefault();
      krillPalette(document.getElementById("palette").hidden);
      return;
    }
    if (e.key !== "Escape") return;
    const pal = document.getElementById("palette");
    if (pal && !pal.hidden) { krillPalette(false); return; }
    const picker = document.querySelector("details.envpick[open]");
    if (picker) { picker.open = false; picker.querySelector("summary").focus(); return; }
    const bar = document.querySelector(".bar.is-open");
    if (bar) { bar.classList.remove("is-open"); bar.querySelector(".pill--menu").setAttribute("aria-expanded", "false"); return; }
    // A sheet over the canvas closes with Escape unless focus is in a field.
    const close = document.querySelector(".sheet [data-sheet-close]");
    const typing = e.target.closest && e.target.closest("input, textarea, select, [contenteditable], .xterm");
    if (close && !typing && !document.querySelector("dialog[open]")) close.click();
  });

  // Fields shown only for one value of a radio group or select: data-when="name=value".
  document.addEventListener("change", function (e) {
    const form = e.target.form;
    if (form) krillSyncWhen(form);
  });
}

// krillModeName names the theme button by its current choice ("theme
// system"); CSS shows the matching word, so only the name needs script.
function krillModeName() {
  const b = document.getElementById("mode");
  if (!b) return;
  const choice = document.documentElement.dataset.choice || "system";
  const word = b.querySelector('[data-choice="' + choice + '"]');
  const lead = b.querySelector(".visually-hidden");
  if (word && lead) b.setAttribute("aria-label", lead.textContent + " " + word.textContent);
}

function krillSyncWhen(form) {
  form.querySelectorAll("[data-when]").forEach(function (g) {
    const parts = g.dataset.when.split("=");
    const el = form.querySelector('[name="' + parts[0] + '"]:checked') || form.querySelector('select[name="' + parts[0] + '"]');
    const values = (parts[1] || "").split("|");
    g.hidden = !el || values.indexOf(el.value) < 0;
    // A group marked data-when-disable also stops submitting while hidden: a
    // Dockerfile app must not carry the image group's registry along.
    if (g.hasAttribute("data-when-disable")) {
      g.querySelectorAll("input, select, textarea").forEach(function (f) { f.disabled = g.hidden; });
    }
  });
}

// The command palette: an overlay whose results come from the search route.
window.krillPalette = function (open) {
  const pal = document.getElementById("palette");
  const scrim = document.getElementById("palette-scrim");
  if (!pal) return;
  pal.hidden = !open;
  if (scrim) scrim.hidden = !open;
  document.body.classList.toggle("has-palette", open);
  const input = pal.querySelector("input");
  if (open) {
    window.__krillPaletteFrom = document.activeElement;
    pal.querySelector("#palette-results").replaceChildren();
    input.value = "";
    input.focus();
    if (window.htmx) htmx.trigger(input, "palette-open");
  } else {
    window.__krillPaletteFrom?.focus({ preventScroll: true });
    window.__krillPaletteFrom = null;
  }
};
// During the debounce interval Enter must not activate the previous query.
document.addEventListener("input", e => {
  if (e.target.matches("#palette input")) document.getElementById("palette-results").replaceChildren();
});
document.addEventListener("htmx:beforeSwap", e => {
  if (e.target.id === "palette-results" && e.detail.requestConfig.parameters.q !== document.querySelector("#palette input").value) e.preventDefault();
});
// Arrow keys move through the results, Enter opens the selected one.
document.addEventListener("keydown", function (e) {
  const pal = document.getElementById("palette");
  if (!pal || pal.hidden || !pal.contains(e.target) || e.isComposing) return;
  const items = Array.from(pal.querySelectorAll('[role="option"]'));
  const input = pal.querySelector("input");
  if (e.key === "Tab") {
    if (e.shiftKey && e.target === input) { e.preventDefault(); (items.at(-1) || input).focus(); }
    else if (!e.shiftKey && e.target === (items.at(-1) || input)) { e.preventDefault(); input.focus(); }
    return;
  }
  if (!items.length || !["ArrowDown", "ArrowUp", "Enter"].includes(e.key)) return;
  let i = items.findIndex(a => a.getAttribute("aria-selected") === "true");
  if (e.key === "Enter") {
    if (e.target !== input) return;
    e.preventDefault();
    const a = items[i < 0 ? 0 : i];
    krillPalette(false);
    a.click();
    return;
  }
  e.preventDefault();
  if (e.target !== input) i = items.indexOf(e.target);
  i = e.key === "ArrowDown" ? Math.min(items.length - 1, i + 1) : Math.max(0, i - 1);
  if (e.target !== input) items[i].focus();
  items.forEach(function (a, j) { a.setAttribute("aria-selected", String(j === i)); });
  items[i].scrollIntoView({ block: "nearest" });
});
document.addEventListener("htmx:afterSwap", function (e) {
  if (e.target && e.target.id === "palette-results") {
    e.target.scrollTop = 0;
    const first = e.target.querySelector("a, .palette-item");
    if (first) first.setAttribute("aria-selected", "true");
  }
});

// The page's layout classes (page, has-sheet, is-canvas) sit on <body>, which
// a boosted navigation and a history restore keep from the previous page; the
// #k-frame marker inside the swapped content says what this page needs.
function krillSyncBodyClass() {
  const m = document.getElementById("k-frame");
  if (!m) return;
  const want = (m.dataset.body || "").split(" ").filter(Boolean);
  ["page", "auth-page", "has-sheet", "is-canvas"].forEach(function (c) {
    document.body.classList.toggle(c, want.indexOf(c) >= 0);
  });
}
document.addEventListener("htmx:afterSwap", function (e) {
  if (e.target === document.body) krillSyncBodyClass();
});
document.addEventListener("htmx:historyRestore", krillSyncBodyClass);

// A resource sheet (.sheet--wide) spans the page unless the stored
// krill-sheet is "compact"; the head script puts that on <html> before the
// first paint, and CSS keys the width and the toggle's icon off it.
function krillSheetCompact() {
  return document.documentElement.dataset.sheet === "compact";
}
function krillSheetSize() {
  const compact = krillSheetCompact();
  document.querySelectorAll("[data-sheet-expand]").forEach(function (b) {
    const label = compact ? b.dataset.labelExpand : b.dataset.labelCollapse;
    b.setAttribute("aria-pressed", compact ? "false" : "true");
    if (label) { b.setAttribute("aria-label", label); b.setAttribute("title", label); }
  });
}
document.addEventListener("click", function (e) {
  const b = e.target.closest && e.target.closest("[data-sheet-expand]");
  if (!b) return;
  const compact = !krillSheetCompact();
  if (compact) document.documentElement.dataset.sheet = "compact";
  else delete document.documentElement.dataset.sheet;
  try {
    if (compact) localStorage.setItem("krill-sheet", "compact");
    else localStorage.removeItem("krill-sheet");
  } catch (_) { /* storage blocked: the choice lasts until the next full load */ }
  krillSheetSize();
  document.querySelectorAll(".plane").forEach(function (m) { if (m.__krillFit) m.__krillFit(); });
});

// Per page: the theme button's name, the sheet toggle's name, server toasts'
// timers, conditional fields.
function krillShellEnhance() {
  krillSyncBodyClass();
  krillModeName();
  krillSheetSize();
  const jump = document.querySelector(".sheet .jump");
  if (jump && !jump.__krillMounted) {
    jump.__krillMounted = true;
    const measure = () => {
      const height = getComputedStyle(jump).position === "sticky" ? jump.offsetHeight : 0;
      jump.closest(".sheet")?.style.setProperty("--jump-height", (height + 8) + "px");
    };
    measure();
    new ResizeObserver(measure).observe(jump);
  }
  document.querySelectorAll("[data-toast-auto]").forEach(function (el) {
    el.removeAttribute("data-toast-auto");
    krillToastLater(el);
  });
  document.querySelectorAll("form").forEach(function (f) { if (f.querySelector("[data-when]")) krillSyncWhen(f); });
  const pal = document.getElementById("palette");
  if (!pal || pal.hidden) document.body.classList.remove("has-palette");
}

// ── Wired maps: the environment canvas, the nodes lanes and the topology ──
// Cards carry data-to (and data-detected) with the element ids they link to;
// the map draws a curve per link into its .wires svg. Pointing at a card
// lights it and its links; a node chip (data-node) lights every card placed
// on that node and pins the filter when clicked. The canvas also zooms
// (buttons, ctrl+wheel) and pans (drag on the background).
// krillCardNodes is the Swarm node IDs a card runs on: its placement line's
// data-nodes, which the canvas's status poll replaces, else the card's own.
function krillCardNodes(c) {
  const where = c.querySelector(".where[data-nodes]");
  return ((where || c).dataset.nodes || "").split(" ").filter(Boolean);
}

// routeAround keeps a wire between two lanes off every other lane. The plain
// curve runs straight across, under whatever lane sits between its ends (a
// database server's lane between the ingress lane and the apps it routes to
// made the gateway's wires look like they came out of that server's card). A
// wire whose curve would enter another lane instead leaves its own lane into
// the gutter beside it, runs along the gap above the target's row, and comes
// down the gutter beside the target lane. It returns the path, or null when
// the plain curve is clear (or the ends share a lane).
function routeAround(l, lanes, colGap, rowGap, box, width) {
  const la = lanes.find(function (x) { return x.el.contains(l.from); });
  const lb = lanes.find(function (x) { return x.el.contains(l.to); });
  if (!la || !lb || la === lb) return null;
  const a = box(l.from), b = box(l.to);
  const ya = (a.top + a.bottom) / 2, yb = (b.top + b.bottom) / 2;
  const dir = b.left >= a.right ? 1 : b.right <= a.left ? -1 : 0;
  const x1 = dir < 0 ? a.left : a.right, x2 = dir > 0 ? b.left : b.right;
  const dx = Math.max(40, Math.abs(x2 - x1) / 2) * (dir || 1);
  const c1x = dir === 0 ? x1 + 48 : x1 + dx, c2x = dir === 0 ? x2 + 48 : x2 - dx;
  // Only lanes inside the curve's bounding box can be crossed (a map of the
  // ingress lane and one node lane has none, and returns at once).
  const minX = Math.min(x1, x2, c1x, c2x), maxX = Math.max(x1, x2, c1x, c2x);
  const minY = Math.min(ya, yb), maxY = Math.max(ya, yb);
  const others = lanes.filter(function (x) {
    return x !== la && x !== lb && x.right > minX && x.left < maxX && x.bottom > minY && x.top < maxY;
  });
  if (!others.length) return null;
  // Sampled about every 4px of the curve's extent (at least 24 points): a
  // fixed handful of points could step over a lane's corner.
  const steps = Math.max(24, Math.ceil((Math.abs(x2 - x1) + Math.abs(yb - ya) + 96) / 4));
  let blocked = false;
  for (let i = 1; i < steps && !blocked; i++) {
    const t = i / steps, u = 1 - t;
    const x = u * u * u * x1 + 3 * u * u * t * c1x + 3 * u * t * t * c2x + t * t * t * x2;
    const y = u * u * u * ya + 3 * u * u * t * ya + 3 * u * t * t * yb + t * t * t * yb;
    blocked = others.some(function (o) { return x > o.left + 1 && x < o.right - 1 && y > o.top + 1 && y < o.bottom - 1; });
  }
  if (!blocked) return null;
  // Gateway wires and database wires keep apart where both detour, so a
  // dashed database link never merges into a gateway's line.
  const shift = l.from.hasAttribute("data-gateway") ? 0 : 6;
  let out = dir < 0 ? la.left - colGap / 2 - shift : la.right + colGap / 2 + shift;
  let ax = x1, bx = x2;
  if (dir === 0 && out > width) {
    // Same column, rightmost lane: the gutter beyond it is outside the map
    // (clipped on the nodes page); go down the left side instead.
    out = la.left - colGap / 2 - shift;
    if (out < 0) return null;
    ax = a.left;
    bx = b.left;
  }
  const r = 10;
  // Rounded orthogonal segments through the given points.
  const pts = [[ax, ya], [out, ya]];
  if (dir === 0) {
    pts.push([out, yb], [bx, yb]);
  } else {
    const into = dir > 0 ? lb.left - colGap / 2 + shift : lb.right + colGap / 2 - shift;
    // Close above the row: a first row has only the page's own margin above
    // it (the topology legend sits there), not a full row gap.
    const yc = Math.max(la.top, lb.top) - Math.min(rowGap / 2, 12) + shift;
    pts.push([out, yc], [into, yc], [into, yb], [x2, yb]);
  }
  let d = "M" + pts[0][0] + " " + pts[0][1];
  for (let i = 1; i < pts.length - 1; i++) {
    const p0 = pts[i - 1], p1 = pts[i], p2 = pts[i + 1];
    const l1 = Math.hypot(p1[0] - p0[0], p1[1] - p0[1]), l2 = Math.hypot(p2[0] - p1[0], p2[1] - p1[1]);
    const q = Math.min(r, l1 / 2, l2 / 2);
    if (q < 0.5) { d += "L" + p1[0] + " " + p1[1]; continue; }
    const sx = p1[0] - (p1[0] - p0[0]) / l1 * q, sy = p1[1] - (p1[1] - p0[1]) / l1 * q;
    const ex = p1[0] + (p2[0] - p1[0]) / l2 * q, ey = p1[1] + (p2[1] - p1[1]) / l2 * q;
    d += "L" + sx + " " + sy + "Q" + p1[0] + " " + p1[1] + " " + ex + " " + ey;
  }
  return d + "L" + pts[pts.length - 1][0] + " " + pts[pts.length - 1][1];
}

// krillEngineFamily maps a database server's engine onto the wire colour
// family: "pg", "redis" (Redis-compatible) or "s3"; "" for anything else.
function krillEngineFamily(engine) {
  switch (engine) {
    case "postgres": return "pg";
    case "redis": case "valkey": case "dragonfly": return "redis";
    case "minio": return "s3";
  }
  return "";
}

function mountWiredMap(map) {
  // A JS property, not an attribute: htmx's history cache restores a page from
  // its serialized HTML, which would carry an attribute but not the listeners.
  map.__krillMounted = true;
  const svg = map.querySelector(".wires");
  const cards = Array.from(map.querySelectorAll(".svc"));
  const links = [];
  cards.forEach(function (c) {
    (c.dataset.to || "").split(" ").filter(Boolean).forEach(function (id) {
      const to = document.getElementById(id);
      if (to && map.contains(to)) links.push({ from: c, to: to });
    });
    (c.dataset.detected || "").split(" ").filter(Boolean).forEach(function (id) {
      const to = document.getElementById(id);
      if (!to) return;
      links.forEach(function (l) { if (l.from === c && l.to === to) l.detected = true; });
    });
  });
  const draw = function () {
    if (!svg) return;
    if (getComputedStyle(svg).display === "none") return;
    const paths = document.createDocumentFragment();
    const host = map.getBoundingClientRect();
    const k = host.width / map.offsetWidth || 1;
    const box = function (el) {
      const r = el.getBoundingClientRect();
      return { el: el, left: (r.left - host.left) / k, right: (r.right - host.left) / k, top: (r.top - host.top) / k, bottom: (r.bottom - host.top) / k };
    };
    const lanes = Array.from(map.querySelectorAll(".lane")).filter(function (e) { return e.offsetParent; }).map(box);
    const cs = getComputedStyle(map);
    const colGap = parseFloat(cs.columnGap) || 24, rowGap = parseFloat(cs.rowGap) || colGap;
    links.forEach(function (l) {
      l.path = null;
      if (!l.from.offsetParent || !l.to.offsetParent || l.from.hidden || l.to.hidden) return;
      const a = l.from.getBoundingClientRect(), b = l.to.getBoundingClientRect();
      const dir = b.left >= a.right ? 1 : b.right <= a.left ? -1 : 0;
      const ya = (a.top + a.height / 2 - host.top) / k, yb = (b.top + b.height / 2 - host.top) / k;
      const p = document.createElementNS("http://www.w3.org/2000/svg", "path");
      if (dir === 0) {
        // Two cards in one column: the loop bulges right, but only as far as
        // the lane's own padding — 48px used to cross the gutter into the
        // next lane (and the ingress arc left its card).
        const x = (Math.max(a.right, b.right) - host.left) / k;
        const xa = (a.right - host.left) / k, xb = (b.right - host.left) / k;
        const lane = l.from.closest(".lane");
        const room = lane && lane === l.to.closest(".lane") ? (lane.getBoundingClientRect().right - host.left) / k - x - 3 : 48;
        const bulge = Math.max(6, Math.min(48, room));
        p.setAttribute("d", "M" + xa + " " + ya + "C" + (x + bulge) + " " + ya + " " + (x + bulge) + " " + yb + " " + xb + " " + yb);
      } else {
        const x1 = ((dir > 0 ? a.right : a.left) - host.left) / k;
        const x2 = ((dir > 0 ? b.left : b.right) - host.left) / k;
        const dx = Math.max(40, Math.abs(x2 - x1) / 2) * dir;
        p.setAttribute("d", "M" + x1 + " " + ya + "C" + (x1 + dx) + " " + ya + " " + (x2 - dx) + " " + yb + " " + x2 + " " + yb);
      }
      const routed = routeAround(l, lanes, colGap, rowGap, box, map.offsetWidth);
      if (routed) p.setAttribute("d", routed);
      if (l.from.hasAttribute("data-gateway")) p.classList.add("w-ingress");
      else if (l.detected) p.classList.add("w-detected");
      else if (l.from.closest(".lane") && l.from.closest(".lane") !== l.to.closest(".lane")) p.classList.add("w-cross");
      else p.classList.add("w-link");
      // The colour says which kind of server the wire reaches; the line's
      // style above says how.
      const target = l.to.closest("[data-engine]");
      const family = target && krillEngineFamily(target.dataset.engine);
      if (family && !l.from.hasAttribute("data-gateway")) p.classList.add("w-" + family);
      l.path = p;
      paths.append(p);
    });
    svg.replaceChildren(paths);
  };
  const scope = map.closest("main") || document;
  const chips = Array.from(scope.querySelectorAll(".chip[data-node]"));
  let pinned = chips.find(c => c.getAttribute("aria-pressed") === "true")?.dataset.node, hovered = null;
  const light = function (target) {
    hovered = target;
    const node = hovered && hovered.dataset.node ? hovered.dataset.node : (!hovered && pinned) || null;
    const notice = map.querySelector(".incident:not([data-clone-notice])");
    const card = !node && (hovered || map.querySelector('.svc[aria-current="true"]') ||
      (notice && notice.offsetWidth && cards.find(function (c) { return c.href === notice.href; })));
    cards.forEach(function (c) { c.classList.remove("is-source"); });
    chips.forEach(function (c) {
      c.classList.toggle("is-lit", c.dataset.node === node);
      c.setAttribute("aria-pressed", String(c.dataset.node === pinned));
    });
    if (node) {
      map.classList.add("is-focus");
      links.forEach(function (l) { if (l.path) l.path.classList.remove("is-lit"); });
      cards.forEach(function (c) { c.classList.toggle("is-lit", krillCardNodes(c).indexOf(node) >= 0); });
      return;
    }
    map.classList.toggle("is-focus", !!card);
    cards.forEach(function (c) { c.classList.remove("is-lit"); });
    links.forEach(function (l) {
      // A wire may end at a database chip inside a server's card: the card
      // lights it, and the chip's card lights up with it.
      const end = l.to.closest(".svc") || l.to;
      const hit = card && (l.from === card || l.to === card || end === card);
      if (l.path) l.path.classList.toggle("is-lit", !!hit);
      if (hit) { l.from.classList.add("is-lit"); l.to.classList.add("is-lit"); end.classList.add("is-lit"); }
    });
    if (card) card.classList.add("is-lit", "is-source");
  };
  cards.forEach(function (c) {
    c.addEventListener("pointerenter", function () { light(c); });
    c.addEventListener("pointerleave", function () { light(null); });
    c.addEventListener("focus", function () { light(c); });
    c.addEventListener("blur", function () { light(null); });
  });
  chips.forEach(function (c) {
    c.addEventListener("pointerenter", function () { light(c); });
    c.addEventListener("pointerleave", function () { light(null); });
    c.addEventListener("click", function () { pinned = pinned === c.dataset.node ? null : c.dataset.node; light(null); });
  });
  map.__krillRedraw = function () { draw(); light(hovered); };

  // Zoom and pan: the canvas only.
  const canvas = map.closest(".canvas");
  if (canvas && map.classList.contains("plane")) {
    const label = canvas.querySelector("[data-zoom-label]");
    const slot = map.querySelector(".canvas-slot");
    const groups = Array.from(map.querySelectorAll(".grp"));
    let zoom = 1, px = 0, py = 0, fitted = true, redrawPending = false;
    // Go supplies minimum offsets. A wrapped name pushes only the cards
    // below it in that column and the next system, never a sibling lane.
    const layout = function () {
      const heights = new Map(cards.map(c => [c, c.offsetHeight]));
      const slotSize = slot.offsetHeight;
      let shift = 0, height = map.offsetHeight, slotShift = 0;
      for (const g of groups) {
        const loose = g.classList.contains("grp--loose");
        const top = loose ? 0 : shift;
        g.style.setProperty("--shift", top + "px");
        const columns = new Map();
        for (const c of g.querySelectorAll(".svc")) {
          const column = c.style.getPropertyValue("--x");
          const dy = columns.get(column) || 0;
          c.style.setProperty("--shift", dy + "px");
          columns.set(column, dy + Math.max(0, heights.get(c) - 118));
        }
        const growth = Math.max(0, ...columns.values());
        g.style.setProperty("--growth", growth + "px");
        height = Math.max(height, parseFloat(g.style.getPropertyValue("--y")) + top + parseFloat(g.style.getPropertyValue("--h")) + growth);
        if (loose) slotShift = growth;
        else shift += growth;
      }
      slot.style.setProperty("--shift", slotShift + "px");
      // --y is the unshifted slot top. Reading offsetTop here would force
      // layout immediately after setting every card's shift.
      return slotSize ? Math.max(height, parseFloat(slot.style.getPropertyValue("--y")) + slotShift + slotSize + 24) : height;
    };
    const apply = function (autoFit) {
      fitted = !!autoFit;
      map.style.setProperty("--zoom", String(zoom));
      map.style.setProperty("--pan-x", px + "px");
      map.style.setProperty("--pan-y", py + "px");
      if (label) label.textContent = Math.round(zoom * 100) + "%";
      if (!redrawPending) {
        redrawPending = true;
        requestAnimationFrame(function () {
          redrawPending = false;
          if (map.isConnected) map.__krillRedraw();
        });
      }
    };
    const fit = function () {
      if (getComputedStyle(svg).display === "none") {
        light(hovered);
        return;
      }
      map.setAttribute("data-zoomed", "");
      // A wide resource sheet covers the whole canvas: fit to the canvas then,
      // and again when the sheet turns compact (the toggle's click handler).
      const sheet = document.querySelector(".sheet");
      const beside = sheet && !(sheet.classList.contains("sheet--wide") && !krillSheetCompact());
      const cw = canvas.clientWidth - (beside ? sheet.offsetWidth + 24 : 0);
      const top = 84, ch = canvas.clientHeight - top - 84;
      // A notice or creation preview may extend beyond the last group.
      const slotSize = slot.offsetHeight;
      const w = Math.max(map.offsetWidth, slotSize ? slot.offsetLeft + slot.offsetWidth + 24 : 0);
      const h = layout();
      zoom = Math.max(0.3, Math.min(1, (cw - 48) / w, ch / h));
      px = Math.max(24, (cw - w * zoom) / 2);
      py = top + Math.max(0, (ch - h * zoom) / 2);
      const system = map.querySelector(".grp.is-target");
      if (system && h * zoom > ch) py = top - system.offsetTop * zoom;
      apply(true);
    };
    map.__krillFit = fit;
    map.__krillRefresh = function () {
      // A failure marker can change wrapping. Re-anchor the wires after
      // the swap, preserving a manually chosen pan, zoom and pinned node.
      if (fitted) fit();
      else { layout(); map.__krillRedraw(); }
    };
    canvas.querySelectorAll("[data-zoom]").forEach(function (b) {
      b.addEventListener("click", function () {
        const z = b.dataset.zoom;
        if (z === "fit") { fit(); return; }
        const before = zoom;
        zoom = Math.max(0.3, Math.min(2, Math.round((zoom + (z === "in" ? 0.1 : -0.1)) * 10) / 10));
        const cx = canvas.clientWidth / 2, cy = canvas.clientHeight / 2;
        px = cx - (cx - px) * zoom / before;
        py = cy - (cy - py) * zoom / before;
        apply();
      });
    });
    // A wheel gesture pans, or zooms with ctrl/meta (a trackpad pinch), but a
    // horizontal-dominant one is left alone, so the browser's two-finger swipe
    // goes back or forward (any preventDefault in it cancels the navigation).
    // The choice is made on a gesture's first event and kept until the wheel
    // has been quiet for 150ms, so a diagonal swipe (or its momentum) does not
    // flip between panning and navigating halfway. Shift+wheel pans sideways.
    let wheelNav = false, wheelLast = -Infinity;
    canvas.addEventListener("wheel", function (e) {
      if (!map.hasAttribute("data-zoomed")) return;
      const zooming = e.ctrlKey || e.metaKey;
      if (e.timeStamp - wheelLast > 150) {
        wheelNav = !zooming && !e.shiftKey && Math.abs(e.deltaX) > Math.abs(e.deltaY);
      }
      wheelLast = e.timeStamp;
      if (wheelNav && !zooming) return;
      e.preventDefault();
      if (zooming) {
        const before = zoom;
        zoom = Math.max(0.3, Math.min(2, zoom * (e.deltaY < 0 ? 1.08 : 1 / 1.08)));
        const r = canvas.getBoundingClientRect();
        const mx = e.clientX - r.left, my = e.clientY - r.top;
        px = mx - (mx - px) * zoom / before;
        py = my - (my - py) * zoom / before;
      } else if (e.shiftKey) {
        px -= e.deltaX || e.deltaY;
      } else {
        px -= e.deltaX;
        py -= e.deltaY;
      }
      apply();
    }, { passive: false });
    let drag = null;
    canvas.addEventListener("pointerdown", function (e) {
      if (!map.hasAttribute("data-zoomed") || e.button !== 0 || e.target.closest(".svc, .float, a, button")) return;
      drag = { x: e.clientX, y: e.clientY, px: px, py: py, id: e.pointerId };
    });
    canvas.addEventListener("pointermove", function (e) {
      if (!drag || e.pointerId !== drag.id) return;
      if (!canvas.classList.contains("is-panning") && Math.abs(e.clientX - drag.x) + Math.abs(e.clientY - drag.y) < 4) return;
      canvas.classList.add("is-panning");
      px = drag.px + e.clientX - drag.x;
      py = drag.py + e.clientY - drag.y;
      apply();
    });
    const end = function () { drag = null; canvas.classList.remove("is-panning"); };
    canvas.addEventListener("pointerup", end);
    canvas.addEventListener("pointercancel", end);
    fit();
  } else {
    map.__krillRedraw();
  }
  if (document.fonts?.status === "loading") document.fonts.ready.then(function () {
    if (map.isConnected) (map.__krillRefresh || map.__krillRedraw)();
  });
}
// The stylesheet hides a map-mode canvas plane until fit() marks it
// data-zoomed, so it does not paint at its CSS place first and then jump.
// Should mounting fail before the fit, the plane is shown where it is rather
// than left invisible.
function krillMountMaps() {
  document.querySelectorAll(".plane, .lanemap, .topomap").forEach(function (m) {
    if (m.__krillMounted) return;
    try {
      mountWiredMap(m);
    } finally {
      if (m.classList.contains("plane") && !m.hasAttribute("data-zoomed")) m.style.visibility = "visible";
    }
  });
}
window.addEventListener("resize", function () {
  document.querySelectorAll(".plane, .lanemap, .topomap").forEach(function (m) {
    if (!m.__krillMounted) return;
    if (m.__krillFit) m.__krillFit(); else if (m.__krillRedraw) m.__krillRedraw();
  });
});
// The new-app sheet names its ghost card as the name is typed.
document.addEventListener("input", function (e) {
  if (!e.target.matches || !e.target.matches("[data-ghost-input]")) return;
  const g = document.querySelector("[data-ghost-name]");
  if (!g) return;
  g.textContent = e.target.value.trim() || g.dataset.empty || g.textContent;
  const plane = g.closest(".plane");
  if (plane && plane.__krillRefresh) plane.__krillRefresh();
});

// A button with data-toggle shows or hides the element it names (link forms).
document.addEventListener("click", function (e) {
  const b = e.target.closest && e.target.closest("[data-toggle]");
  if (b) {
    const el = document.getElementById(b.dataset.toggle);
    if (!el) return;
    el.hidden = !el.hidden;
    b.setAttribute("aria-expanded", String(!el.hidden));
    if (!el.hidden) { const f = el.querySelector("input, select, textarea"); if (f) f.focus(); }
    return;
  }
  const u = e.target.closest && e.target.closest("[data-unmask]");
  if (u) {
    const t = document.getElementById(u.dataset.unmask);
    if (!t) return;
    t.classList.toggle("masked");
    u.setAttribute("aria-pressed", String(!t.classList.contains("masked")));
  }
});
// Placement: the node picker only matters when the app is pinned or global.
function krillSyncPlacement() {
  document.querySelectorAll(".nodepick").forEach(function (pick) {
    const form = pick.closest("form");
    const on = form && form.querySelector('input[name="placement_mode"]:checked');
    const ro = pick.closest("fieldset.bare[disabled]");
    if (on && !ro) pick.disabled = on.value === "any";
  });
}
document.addEventListener("change", function (e) { if (e.target.name === "placement_mode") krillSyncPlacement(); });

// Small page behaviours: a select that submits its form on change, a
// member's role save shown only on change,
// and the new-server form's image placeholder following the engine.
document.addEventListener("change", function (e) {
  const t = e.target;
  if (t.matches && t.matches("select[data-autosubmit]") && t.form) { t.form.requestSubmit(); return; }
  if (t.matches && t.matches("select[data-was]")) {
    const b = t.form && t.form.querySelector("[data-role-save]");
    if (b) b.hidden = t.value === t.dataset.was;
    return;
  }
  if (t.name === "engine" && t.dataset.defaultImage !== undefined) {
    const v = t.form && t.form.querySelector('[name="version"]');
    if (v) v.placeholder = t.dataset.defaultImage;
  }
});

