// APE Saint-Agathon — service d'impression (front, sans dépendance)
"use strict";
(() => {
  const $ = (id) => document.getElementById(id);
  const el = (tag, cls, text) => {
    const e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text != null) e.textContent = text;
    return e;
  };
  const icon = (name) => {
    const ns = "http://www.w3.org/2000/svg";
    const s = document.createElementNS(ns, "svg");
    s.setAttribute("class", "ico");
    const u = document.createElementNS(ns, "use");
    u.setAttribute("href", "#i-" + name);
    s.appendChild(u);
    return s;
  };

  const state = {
    role: null, csrf: null, maxFileMB: 20,
    files: [],          // {id,name,pages,size} | {tmp,name,error}
    defaults: null, printer: null,
    opts: { color: "monochrome", sides: "two-sided-long-edge", quality: "4", orientation: "auto" },
    optsTouched: false, timer: null, printing: false,
    jobStates: {},      // job id -> last state seen, to report errors once
  };

  // ---------------- API ----------------
  class ApiError extends Error { constructor(status, msg) { super(msg); this.status = status; } }
  async function api(method, path, body, isForm) {
    const headers = {};
    if (state.csrf && method !== "GET") headers["X-CSRF-Token"] = state.csrf;
    let payload;
    if (body !== undefined) {
      if (isForm) payload = body;
      else { headers["Content-Type"] = "application/json"; payload = JSON.stringify(body); }
    }
    let res;
    try {
      res = await fetch(path, { method, headers, body: payload, credentials: "same-origin", cache: "no-store" });
    } catch {
      throw new ApiError(0, "Connexion au serveur impossible.");
    }
    let data = null;
    try { data = await res.json(); } catch { /* ignore */ }
    if (res.status === 401 && path !== "/api/login") { showLogin(); throw new ApiError(401, "Session expirée."); }
    if (!res.ok) throw new ApiError(res.status, (data && data.error) || "Erreur " + res.status);
    return data;
  }

  // ---------------- toast ----------------
  let toastTimer;
  function toast(msg, err) {
    const t = $("toast");
    t.textContent = msg;
    t.classList.toggle("err", !!err);
    t.hidden = false;
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => { t.hidden = true; }, err ? 6000 : 3500);
  }

  // ---------------- vues ----------------
  function show(view) {
    $("v-login").hidden = view !== "login";
    $("v-main").hidden = view !== "main";
    $("v-admin").hidden = view !== "admin";
    $("bar").hidden = view === "login";
  }
  function showLogin() {
    state.role = null; state.csrf = null;
    stopPolling();
    show("login");
    $("login-pw").value = "";
    setTimeout(() => $("login-pw").focus(), 50);
  }
  function route() {
    if (!state.role) return;
        if (location.hash === "#admin" && state.role === "admin") { show("admin"); loadAdmin(); }
    else { show("main"); setTab(location.hash === "#scan" ? "scan" : "print"); }
    startPolling();
  }
  window.addEventListener("hashchange", route);

  function afterLogin(me) {
    state.role = me.role; state.csrf = me.csrf;
    if (me.maxFileMB) state.maxFileMB = me.maxFileMB;
    $("drop-hint").textContent = `PDF uniquement · ${state.maxFileMB} Mo max par fichier`;
    const rb = $("btn-role");
    rb.replaceChildren(icon(me.role === "admin" ? "gear" : "user"), document.createTextNode(me.role === "admin" ? " Administrateur" : " Membre"));
    $("btn-admin").hidden = me.role !== "admin";
    route();
    loadFiles();
  }

  // ---------------- connexion ----------------
  $("login-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    const btn = e.submitter || $("login-form").querySelector("button");
    $("login-error").textContent = "";
    btn.disabled = true;
    try {
      const me = await api("POST", "/api/login", { password: $("login-pw").value });
      $("login-pw").value = "";
      afterLogin(me);
    } catch (err) {
      $("login-error").textContent = err.message;
      $("login-pw").select();
    } finally { btn.disabled = false; }
  });
  $("btn-logout").addEventListener("click", async () => {
    try { await api("POST", "/api/logout"); } catch { /* ignore */ }
    state.files = []; renderFiles();
    history.replaceState(null, "", location.pathname);
    showLogin();
  });
  $("btn-admin").addEventListener("click", () => { location.hash = "#admin"; });
  $("btn-role").addEventListener("click", () => { if (state.role === "admin") location.hash = location.hash === "#admin" ? "" : "#admin"; });
  $("btn-back").addEventListener("click", () => { location.hash = ""; });

  // ---------------- état imprimante ----------------
  function startPolling() {
    stopPolling();
    refresh();
        state.timer = setInterval(() => { if (document.visibilityState === "visible") refresh(); }, 5000);
    clearInterval(state.scanTimer);
    state.scanTimer = setInterval(() => {
      if (document.visibilityState === "visible" && state.tab === "scan" && sc.job && sc.job.state === "scanning") refreshScan();
    }, 1500);
  }
  function stopPolling() { clearInterval(state.timer); state.timer = null; }
  document.addEventListener("visibilitychange", () => { if (document.visibilityState === "visible" && state.role) refresh(); });

  async function refresh() {
    let data;
    try { data = await api("GET", "/api/status"); } catch { return; }
    state.printer = data.printer;
    if (!state.defaults || !state.optsTouched) applyDefaults(data.defaults);
    state.defaults = data.defaults;
    renderPrinter(data.printer);
    renderJobs(data.jobs);
    renderOptions();
        if (!$("v-admin").hidden) renderAdminStatus(data.printer);
    if (state.tab === "scan" && !$("v-main").hidden) refreshScan();
  }

  function applyDefaults(d) {
    state.opts.color = d.color;
    state.opts.sides = d.sides;
    state.opts.quality = String(d.quality);
    $("copies").max = d.maxCopies;
  }

  function renderPrinter(p) {
    $("printer-model").textContent = p.model ? p.model.replace(/ Series$/, "") : "Imprimante";
    $("st-dot").className = "dot " + p.level;
    $("st-label").textContent = p.label;
    const det = (p.details || []).filter((d) => d !== p.label);
    let sub = det.join(" · ");
    if (!sub && p.level === "ok") sub = p.queued ? `${p.queued} travail(x) en file` : "En attente de documents";
    if (!sub && p.level === "busy") sub = `${p.queued || 1} travail(x) en file`;
    $("st-detail").textContent = sub;

    const inks = $("inks");
    inks.replaceChildren(...(p.inks || []).map((k) => {
      const d = el("div", "ink" + (k.low ? " low" : ""));
      const t = el("div", "tank " + k.color);
      const fill = el("i");
      fill.style.height = (k.level >= 0 ? k.level : 0) + "%";
      t.appendChild(fill);
      d.append(t, document.createTextNode(k.name), el("div", "pct", k.level >= 0 ? k.level + " %" : "?"));
      d.title = `${k.name} : ${k.level >= 0 ? k.level + " %" : "niveau inconnu"}`;
      return d;
    }));
    const low = (p.inks || []).filter((k) => k.low).map((k) => k.name);
    $("ink-alert").hidden = low.length === 0;
    if (low.length) $("ink-alert-text").textContent =
      (low.length === 1 ? `${low[0]} presque vide` : `${low.join(", ")} presque vides`) + " — prévenir le bureau de l'APE.";
  }

  const JOB_LABEL = { queued: "En file", sending: "Envoi", pending: "En attente", processing: "Impression", stopped: "Bloqué", completed: "Terminé", canceled: "Annulé", aborted: "Erreur", unknown: "—" };
  function renderJobs(jobs) {
    const box = $("jobs");
    $("jobs-clear").hidden = !jobs.some((j) => j.removable);
    if (!jobs.length) { box.replaceChildren(el("p", "empty", "Aucun travail récent.")); return; }
    box.replaceChildren(...jobs.map((j) => {
      const row = el("div", "row");
      const nm = el("span", "nm", j.name);
      nm.title = j.name;
      const tm = el("span", "tm", new Date(j.time * 1000).toLocaleTimeString("fr-FR", { hour: "2-digit", minute: "2-digit" }));
      let label = JOB_LABEL[j.state] || j.state;
      if (j.state === "processing" && j.total) label += ` ${Math.min(j.completed, j.total)}/${j.total}`;
      if (j.state === "sending") label += ` ${j.sent} %`;
      const tag = el("span", "tag t-" + j.state, label);
      if (j.error) tag.title = j.error;
      if (j.mine && j.error && state.jobStates[j.id] && state.jobStates[j.id] !== "aborted") toast(`« ${j.name} » : ${j.error}.`, true);
      state.jobStates[j.id] = j.state;
      row.append(nm, tm, tag);
      if (j.cancelable) {
        const x = el("button", "x");
        x.type = "button"; x.title = "Annuler ce travail"; x.setAttribute("aria-label", "Annuler " + j.name);
        x.appendChild(icon("x"));
        x.addEventListener("click", async () => {
          if (!confirm(`Annuler l'impression de « ${j.name} » ?`)) return;
          try { await api("POST", `/api/jobs/${encodeURIComponent(j.id)}/cancel`); toast("Impression annulée."); refresh(); }
          catch (err) { toast(err.message, true); }
        });
        row.appendChild(x);
      } else if (j.removable) {
        const x = el("button", "x");
        x.type = "button"; x.title = "Retirer de la liste"; x.setAttribute("aria-label", "Retirer " + j.name + " de la liste");
        x.appendChild(icon("x"));
        x.addEventListener("click", async () => {
          try { await api("DELETE", `/api/jobs/${encodeURIComponent(j.id)}`); refresh(); }
          catch (err) { toast(err.message, true); }
        });
        row.appendChild(x);
      }
      return row;
    }));
  }
  $("jobs-clear").addEventListener("click", async () => {
    try { await api("DELETE", "/api/jobs"); refresh(); }
    catch (err) { toast(err.message, true); }
  });

  // ---------------- fichiers ----------------
  async function loadFiles() {
    try { state.files = await api("GET", "/api/files"); renderFiles(); } catch { /* ignore */ }
  }

  function renderFiles() {
    const box = $("files");
    box.replaceChildren(...state.files.map((f) => {
      const row = el("div", "file" + (f.error ? " err" : "") + (f.tmp && !f.error ? " busy" : ""));
      row.append(el("span", "pdf", "PDF"));
      const n = el("span", "n", f.name); n.title = f.name;
      row.append(n);
      if (f.error) row.append(el("span", "p", f.error));
      else if (f.tmp) row.append(el("span", "p", "envoi…"));
      else row.append(el("span", "p", f.pages ? `${f.pages} p.` : "? p."));
      if (!f.tmp || f.error) {
        const x = el("button", "x"); x.type = "button"; x.title = "Retirer"; x.setAttribute("aria-label", "Retirer " + f.name);
        x.appendChild(icon("x"));
        x.addEventListener("click", () => removeFile(f));
        row.append(x);
      }
      return row;
    }));
    updatePrintButton();
  }

  async function removeFile(f) {
    state.files = state.files.filter((x) => x !== f);
    renderFiles();
    if (f.id) { try { await api("DELETE", "/api/files/" + encodeURIComponent(f.id)); } catch { /* ignore */ } }
  }

  async function uploadFiles(list) {
    const files = [...list];
    if (!files.length) return;
    const maxBytes = state.maxFileMB * 1024 * 1024;
    const fd = new FormData();
    const pending = [];
    for (const f of files) {
      const isPdf = f.type === "application/pdf" || /\.pdf$/i.test(f.name);
      if (!isPdf) { state.files.push({ tmp: true, name: f.name, error: "pas un PDF" }); continue; }
      if (f.size > maxBytes) { state.files.push({ tmp: true, name: f.name, error: `> ${state.maxFileMB} Mo` }); continue; }
      const p = { tmp: true, name: f.name };
      pending.push(p); state.files.push(p);
      fd.append("file", f, f.name);
    }
    renderFiles();
    if (!pending.length) return;
    try {
      const results = await api("POST", "/api/files", fd, true);
      pending.forEach((p, i) => {
        const r = results[i];
        if (!r) { p.error = "non reçu"; return; }
        if (r.error) { p.error = r.error; return; }
        Object.assign(p, r.file); delete p.tmp;
      });
    } catch (err) {
      pending.forEach((p) => { p.error = err.message.length > 40 ? "échec de l'envoi" : err.message; });
      toast(err.message, true);
    }
    renderFiles();
  }

  $("file-input").addEventListener("change", (e) => { uploadFiles(e.target.files); e.target.value = ""; });
  const drop = $("drop");
  ["dragenter", "dragover"].forEach((ev) => drop.addEventListener(ev, (e) => { e.preventDefault(); drop.classList.add("over"); }));
  ["dragleave", "drop"].forEach((ev) => drop.addEventListener(ev, (e) => { e.preventDefault(); if (ev === "dragleave" && drop.contains(e.relatedTarget)) return; drop.classList.remove("over"); }));
  drop.addEventListener("drop", (e) => uploadFiles(e.dataTransfer.files));
  // Évite que le navigateur ouvre un PDF lâché à côté de la zone.
  window.addEventListener("dragover", (e) => e.preventDefault());
  window.addEventListener("drop", (e) => e.preventDefault());

  // ---------------- options ----------------
  function bindSeg(root, getter, setter) {
    root.querySelectorAll(".seg").forEach((seg) => {
      seg.addEventListener("click", (e) => {
        const b = e.target.closest("button");
        if (!b || b.disabled) return;
        setter(seg.dataset.name, b.dataset.v);
      });
    });
  }
  function paintSeg(seg, value) {
    seg.querySelectorAll("button").forEach((b) => {
      b.setAttribute("role", "radio");
      b.setAttribute("aria-checked", String(b.dataset.v === String(value)));
    });
  }
  bindSeg($("pr-opts"), null, (name, v) => { state.opts[name] = v; state.optsTouched = true; renderOptions(); });

  // Recto-verso pictograms: the sheet opened out, with the binding edge
  // highlighted. Which way it opens depends on the page orientation.
  function sidesPicto(v, landscape) {
    const w = landscape ? 20 : 14, h = landscape ? 14 : 20;
    const page = (x, y) => {
      let s = `<rect x="${x}" y="${y}" width="${w}" height="${h}" rx="1.5" class="pg"/>`;
      const n = landscape ? 3 : 4;
      for (let i = 0; i < n; i++) {
        const ly = y + 4 + i * ((h - 7) / (n - 1));
        s += `<line x1="${x + 3}" x2="${x + w - 3 - (i === n - 1 ? 4 : 0)}" y1="${ly}" y2="${ly}" class="ln"/>`;
      }
      return s;
    };
    let body;
    if (v === "one-sided") body = page(22 - w / 2, 20 - h / 2);
    else if ((v === "two-sided-long-edge") !== landscape) { // pages side by side
      const y = 20 - h / 2;
      body = page(22 - w, y) + page(22, y) + `<line x1="22" x2="22" y1="${y - 2}" y2="${y + h + 2}" class="hg"/>`;
    } else { // pages one above the other
      const x = 22 - w / 2;
      body = page(x, 20 - h) + page(x, 20) + `<line x1="${x - 2}" x2="${x + w + 2}" y1="20" y2="20" class="hg"/>`;
    }
    return `<svg class="picto" viewBox="0 0 44 44" aria-hidden="true">${body}</svg>`;
  }
  function paintSidesPictos(seg, landscape) {
    seg.classList.add("seg-picto");
    seg.querySelectorAll("button").forEach((b) => {
      if (!b.dataset.label) b.dataset.label = b.textContent;
      b.innerHTML = sidesPicto(b.dataset.v, landscape) + `<span>${b.dataset.label}</span>`;
    });
  }
  document.querySelectorAll('.seg[data-name="csides"], .seg[data-name="defaultSides"]')
    .forEach((seg) => paintSidesPictos(seg, false));

  // Capabilities of the printer, or null while it has not answered (offline,
  // unconfigured): the options are then all shown rather than greyed out.
  function knownCaps() {
    const p = state.printer;
    return p && p.caps && !["offline", "unconfigured"].includes(p.level) ? p.caps : null;
  }

  function renderOptions() {
    const c = knownCaps() || { color: true, duplex: true, quality: [3, 4, 5], orientation: true, pageRanges: true };
    $("pr-opts").querySelectorAll(".seg").forEach((seg) => {
      const name = seg.dataset.name;
      seg.querySelectorAll("button").forEach((b) => {
        let ok = true;
        if (name === "color" && b.dataset.v === "color") ok = c.color;
        if (name === "sides" && b.dataset.v !== "one-sided") ok = c.duplex;
        if (name === "quality") ok = !c.quality.length || c.quality.includes(+b.dataset.v) || (+b.dataset.v === 3 && c.ecoRaster);
        b.disabled = !ok;
      });
      if (name === "color" && !c.color) state.opts.color = "monochrome";
      if (name === "sides" && !c.duplex) state.opts.sides = "one-sided";
      if (name === "sides") paintSidesPictos(seg, c.orientation && state.opts.orientation === "landscape");
      paintSeg(seg, state.opts[name]);
    });
    $("o-orient").hidden = !c.orientation;
    $("o-pages").hidden = !c.pageRanges;
    updatePrintButton();
  }

  const copiesInput = $("copies");
  const clampCopies = () => {
    const max = +copiesInput.max || 20;
    let v = parseInt(copiesInput.value, 10);
    if (!Number.isFinite(v) || v < 1) v = 1;
    if (v > max) v = max;
    copiesInput.value = v;
    updatePrintButton();
  };
  $("cp-minus").addEventListener("click", () => { copiesInput.value = (+copiesInput.value || 1) - 1; clampCopies(); });
  $("cp-plus").addEventListener("click", () => { copiesInput.value = (+copiesInput.value || 1) + 1; clampCopies(); });
  copiesInput.addEventListener("change", clampCopies);
  copiesInput.addEventListener("input", updatePrintButton);

  const pagesInput = $("pages");
  const RANGE_RE = /^\s*\d+\s*(-\s*\d+\s*)?(,\s*\d+\s*(-\s*\d+\s*)?)*$/;
  function parseRanges(s) {
    if (!s.trim()) return null;
    if (!RANGE_RE.test(s)) return false;
    const out = [];
    for (const part of s.split(",")) {
      const [a, b] = part.split("-").map((x) => parseInt(x, 10));
      const hi = Number.isFinite(b) ? b : a;
      if (a < 1 || hi < a) return false;
      out.push([a, hi]);
    }
    return out;
  }
  function selected(ranges, n) {
    if (!ranges) return n;
    const set = new Set();
    for (const [a, b] of ranges) for (let i = a; i <= Math.min(b, n); i++) set.add(i);
    return set.size;
  }
  pagesInput.addEventListener("input", () => { pagesInput.classList.toggle("invalid", parseRanges(pagesInput.value) === false); updatePrintButton(); });

  function estimate() {
    const ready = state.files.filter((f) => f.id && !f.error);
    const ranges = parseRanges(pagesInput.value);
    const copies = Math.max(1, parseInt(copiesInput.value, 10) || 1);
    const duplex = state.opts.sides !== "one-sided";
    let pages = 0, sheets = 0, unknown = false;
    for (const f of ready) {
      if (!f.pages && !ranges) { unknown = true; continue; }
      const n = selected(ranges || null, f.pages || 9999);
      pages += n * copies;
      sheets += (duplex ? Math.ceil(n / 2) : n) * copies;
    }
    return { ready, pages, sheets, unknown, rangesOk: ranges !== false };
  }

  function updatePrintButton() {
    const e = estimate();
    const p = state.printer;
    const printerOk = p && p.caps && p.caps.pdf && !["offline", "unconfigured"].includes(p.level);
    const uploading = state.files.some((f) => f.tmp && !f.error);
    const disabled = state.printing || !e.ready.length || !e.rangesOk || uploading || !printerOk;
    document.querySelectorAll(".print-btn").forEach((b) => { b.disabled = disabled; });
    let main = "Imprimer", sub = "";
    if (state.printing) main = "Envoi en cours…";
    else if (!printerOk && p) main = p.level === "unconfigured" ? "Imprimante non configurée" : "Imprimante indisponible";
    else if (uploading) main = "Envoi des fichiers…";
    else if (!e.ready.length) main = "Ajoutez un PDF";
    else if (!e.rangesOk) main = "Plage de pages invalide";
    else {
      const docs = e.ready.length > 1 ? `${e.ready.length} documents, ` : "";
      sub = e.unknown ? `${docs}pages indéterminées` : `${docs}${e.sheets} feuille${e.sheets > 1 ? "s" : ""}`;
    }
    document.querySelectorAll(".print-label").forEach((s) => {
      s.textContent = main;
      if (sub) s.append(" ", el("small", null, "· " + sub));
    });
  }

  async function doPrint() {
    const e = estimate();
    if (!e.ready.length) return;
    if (state.defaults && e.pages > state.defaults.maxPages) {
      toast(`Trop de pages (${e.pages}) : la limite est de ${state.defaults.maxPages} par impression.`, true);
      return;
    }
    state.printing = true; updatePrintButton();
    try {
      const r = await api("POST", "/api/print", {
        files: e.ready.map((f) => f.id),
        copies: Math.max(1, parseInt(copiesInput.value, 10) || 1),
        color: state.opts.color, sides: state.opts.sides,
        pages: pagesInput.value.trim(), quality: parseInt(state.opts.quality, 10),
        orientation: state.opts.orientation,
      });
      const sent = new Set(e.ready.map((f) => f.id));
      state.files = state.files.filter((f) => !sent.has(f.id));
      pagesInput.value = "";
      toast(r.jobs.length > 1 ? `${r.jobs.length} documents envoyés à l'imprimante.` : "Document envoyé à l'imprimante.");
      refresh();
    } catch (err) {
      toast(err.message, true);
      loadFiles();
    } finally {
      state.printing = false; renderFiles();
    }
  }
  document.querySelectorAll(".print-btn").forEach((b) => b.addEventListener("click", doPrint));

  // ---------------- admin ----------------
  const adm = { set: null };
  bindSeg($("v-admin"), null, (name, v) => {
    if (!adm.set) return;
        adm.set[name] = name === "defaultQuality" || name === "scanMaxDpi" ? parseInt(v, 10) : name === "scanEnabled" ? v === "true" : v;
    paintAdmin();
  });
  function paintAdmin() {
        $("v-admin").querySelectorAll(".seg").forEach((seg) => paintSeg(seg, String(adm.set[seg.dataset.name])));
  }
  async function loadAdmin() {
    try {
      adm.set = await api("GET", "/api/admin/config");
    } catch (err) { toast(err.message, true); return; }
    $("ad-addr").value = adm.set.printerUri || "";
    $("ad-maxpages").value = adm.set.maxPages;
    $("ad-maxcopies").value = adm.set.maxCopies;
    $("ad-inkalert").value = adm.set.inkAlert;
        $("ad-uri").textContent = adm.set.printerUri || "aucune adresse";
    $("ad-scanurl").value = adm.set.scannerUrl || "";
    $("ad-scanmax").value = adm.set.scanMaxPages;
    paintAdmin();
    if (state.printer) renderAdminStatus(state.printer);
  }
  function renderAdminStatus(p) {
    $("ad-dot").className = "dot " + (["busy", "warn"].includes(p.level) ? "ok" : p.level);
    $("ad-label").textContent = p.level === "unconfigured" ? "Non configurée" : p.level === "offline" ? "Injoignable" : "Connectée";
  }
  function renderProbe(info) {
    const kv = $("ad-info");
    const item = (k, v) => { const d = el("div", null, k); d.append(el("b", null, v || "—")); return d; };
    kv.replaceChildren(item("Modèle", info.model), item("Firmware", info.firmware));
    const caps = [
            [info.caps.native ? "PDF natif" : info.caps.raster ? "PDF (converti en PWG-raster)" : "PDF", info.caps.pdf],
      ["Recto-verso", info.caps.duplex], ["Couleur", info.caps.color],
      ["Sélection de pages", info.caps.pageRanges], ["A4", (info.media || []).some((m) => m.startsWith("iso_a4"))],
    ];
    const box = $("ad-caps");
    box.replaceChildren(...caps.map(([n, ok]) => el("span", "tag " + (ok ? "ok" : "no"), (ok ? "✓ " : "✗ ") + n)),
      ...(info.formats || []).filter((f) => f !== "application/pdf").map((f) => el("span", "tag", f)));
  }
  function msg(id, text, kind) { const m = $(id); m.textContent = text; m.className = "form-msg " + (kind || ""); }

  $("ad-test").addEventListener("click", async (e) => {
    const b = e.currentTarget; b.disabled = true;
    msg("ad-test-msg", "Test en cours…");
    try {
      const info = await api("POST", "/api/admin/probe", { uri: $("ad-addr").value });
      renderProbe(info);
      $("ad-addr").value = info.uri;
      msg("ad-test-msg", info.caps.pdf ? `Imprimante trouvée : ${info.model}. Pensez à enregistrer.` :
        `Imprimante trouvée (${info.model}) mais elle n'accepte pas le PDF.`, info.caps.pdf ? "ok" : "err");
    } catch (err) { msg("ad-test-msg", err.message, "err"); }
    finally { b.disabled = false; }
  });
  $("ad-testpage").addEventListener("click", async (e) => {
    const b = e.currentTarget; b.disabled = true;
    try { await api("POST", "/api/admin/testpage"); msg("ad-test-msg", "Page de test envoyée à l'imprimante enregistrée.", "ok"); refresh(); }
    catch (err) { msg("ad-test-msg", err.message, "err"); }
    finally { b.disabled = false; }
  });
  async function saveAdmin(e) {
    if (!adm.set) return;
    const b = e.currentTarget; b.disabled = true;
    const body = {
      ...adm.set,
      printerUri: $("ad-addr").value.trim(),
      maxPages: parseInt($("ad-maxpages").value, 10) || 0,
      maxCopies: parseInt($("ad-maxcopies").value, 10) || 0,
            inkAlert: parseInt($("ad-inkalert").value, 10),
      scannerUrl: $("ad-scanurl").value.trim(),
      scanMaxPages: parseInt($("ad-scanmax").value, 10) || 0,
    };
    try {
      adm.set = await api("PUT", "/api/admin/config", body);
      $("ad-addr").value = adm.set.printerUri;
      $("ad-uri").textContent = adm.set.printerUri || "aucune adresse";
      state.optsTouched = false;
      msg("ad-save-msg", "Configuration enregistrée.", "ok");
      toast("Configuration enregistrée.");
      refresh();
    } catch (err) { msg("ad-save-msg", err.message, "err"); toast(err.message, true); }
    finally { b.disabled = false; }
  }
    $("ad-scantest").addEventListener("click", async (e) => {
    const b = e.currentTarget; b.disabled = true;
    msg("ad-scan-msg", "Test en cours…");
    try {
      const info = await api("POST", "/api/admin/scanprobe", { url: $("ad-scanurl").value.trim() });
      const c = info.caps;
      const caps = [["Vitre", c.platen], ["Chargeur", c.adf], ["Chargeur recto-verso", c.adfDuplex], ["Couleur", c.color], ["Niveaux de gris", c.gray]];
      $("ad-scancaps").replaceChildren(...caps.map(([n, ok]) => el("span", "tag " + (ok ? "ok" : "no"), (ok ? "✓ " : "✗ ") + n)),
        el("span", "tag", (c.resolutions || []).join(" / ") + " ppp"),
        ...(c.feederCapacity ? [el("span", "tag", `Chargeur ${c.feederCapacity} feuilles`)] : []));
      msg("ad-scan-msg", `Scanner trouvé : ${info.model || "modèle inconnu"} (eSCL ${info.version || "?"}) — ${info.url}`, "ok");
    } catch (err) { msg("ad-scan-msg", err.message, "err"); }
    finally { b.disabled = false; }
  });
  $("ad-save").addEventListener("click", saveAdmin);
  $("ad-save-m").addEventListener("click", saveAdmin);

  // ---------------- onglets ----------------
  function setTab(tab) {
    state.tab = tab;
    document.querySelectorAll(".tabs button").forEach((b) => b.setAttribute("aria-selected", String(b.dataset.tab === tab)));
    document.querySelectorAll("#v-main .pv").forEach((e) => { e.hidden = tab !== "print"; });
    document.querySelectorAll("#v-main .sv").forEach((e) => { e.hidden = tab !== "scan"; });
    if (tab === "scan") refreshScan();
  }
  document.querySelectorAll(".tabs button").forEach((b) => b.addEventListener("click", () => {
    const h = b.dataset.tab === "scan" ? "#scan" : "";
    if (location.hash !== h) history.replaceState(null, "", h || location.pathname);
    setTab(b.dataset.tab);
  }));

  // ---------------- numérisation ----------------
  const sc = {
    data: null, job: null, touched: false, lastJobId: null, pagesKey: "",
    opts: { source: "adf", duplex: "false", color: "gray", resolution: "300" },
    copy: { ccolor: "monochrome", csides: "one-sided" },
  };

  async function refreshScan() {
    let d;
    try { d = await api("GET", "/api/scan"); } catch { return; }
    sc.data = d;
    const prev = sc.job;
    sc.job = d.job;
    if (prev && prev.state === "scanning" && d.job && d.job.state !== "scanning") {
      if (d.job.state === "done") toast(d.job.pages > 1 ? `${d.job.pages} pages numérisées.` : "Page numérisée.");
      if (d.job.state === "error") toast(d.job.error || "La numérisation a échoué.", true);
    }
    renderScan();
  }

  function renderScan() {
    const d = sc.data;
    if (!d) return;
    const s = d.scanner, c = s.caps;
    $("sc-dot").className = "dot " + (s.level === "disabled" ? "offline" : s.level);
    $("sc-label").textContent = s.label;
    let det = (s.details || []).filter((x) => x !== s.label);
    if (c.adf && s.level !== "offline") det.unshift(s.adfLoaded ? "Chargeur : papier détecté" : "Chargeur vide");
    $("sc-detail").textContent = det.join(" · ");

    // options selon les capacités
    if (!sc.touched) sc.opts.source = c.adf && (s.adfLoaded || !c.platen) ? "adf" : "platen";
    if (sc.opts.source === "adf" && !c.adf && c.platen) sc.opts.source = "platen";
    if (sc.opts.source === "platen" && !c.platen && c.adf) sc.opts.source = "adf";
    if (!(sc.opts.source === "adf" && c.adfDuplex)) sc.opts.duplex = "false";
    if (sc.opts.color === "color" && !c.color) sc.opts.color = "gray";
    if (sc.opts.color === "gray" && !c.gray && c.color) sc.opts.color = "color";
    const res = c.resolutions || [];
    const resBox = $("sc-res");
    if (resBox.dataset.list !== res.join(",")) {
      resBox.dataset.list = res.join(",");
      resBox.replaceChildren(...res.map((r) => { const b = el("button", null, r + " ppp"); b.type = "button"; b.dataset.v = String(r); return b; }));
    }
    if (res.length && !res.includes(+sc.opts.resolution)) {
      sc.opts.resolution = String(res.includes(300) ? 300 : res.filter((r) => r <= 300).pop() || res[0]);
    }
    $("so-duplex").hidden = !(c.adfDuplex && sc.opts.source === "adf");
    $("sc-opts").querySelectorAll(".seg").forEach((seg) => {
      const n = seg.dataset.name;
      seg.querySelectorAll("button").forEach((b) => {
        let ok = true;
        if (n === "source") ok = b.dataset.v === "adf" ? c.adf : c.platen;
        if (n === "color") ok = b.dataset.v === "color" ? c.color : c.gray;
        b.disabled = !ok;
      });
      paintSeg(seg, sc.opts[n]);
    });

    // progression
    const running = d.job && d.job.state === "scanning";
    $("sc-progress").hidden = !running;
    if (running) $("sc-progress-text").textContent = d.job.pages ? `Numérisation… ${d.job.pages} page${d.job.pages > 1 ? "s" : ""}` : "Numérisation en cours…";
    let m = "", kind = "";
    if (d.busyOther) { m = "Le scanner est utilisé par un autre membre."; kind = "err"; }
    else if (d.job && d.job.id !== sc.lastJobId && d.job.state !== "scanning") {
      if (d.job.state === "error") { m = d.job.error; kind = "err"; }
      else if (d.job.state === "canceled") m = "Numérisation annulée.";
      else if (d.job.error) { m = d.job.error; kind = "err"; }
    }
    msg("sc-msg", m, kind);

    const usable = s.enabled && ["ok", "busy", "warn"].includes(s.level) && (c.adf || c.platen);
    const nPages = d.pages.length;
    let label = sc.opts.source === "platen" ? (nPages ? "Ajouter une page" : "Numériser la page") : (nPages ? "Numériser d'autres feuilles" : "Numériser le chargeur");
    if (!s.enabled) label = "Numérisation désactivée";
    else if (running) label = "Numérisation en cours…";
    else if (d.busyOther) label = "Scanner occupé";
    else if (!usable) label = s.label;
    document.querySelectorAll(".scan-btn").forEach((b) => { b.disabled = running || d.busyOther || !usable; });
    document.querySelectorAll(".scan-label").forEach((e) => { e.textContent = label; });

    renderScanDoc(d.pages, running);
  }

  function renderScanDoc(pages, running) {
    const n = pages.length;
    $("sd-title").textContent = n ? `Document numérisé · ${n} page${n > 1 ? "s" : ""}` : "Document numérisé";
    $("sd-empty").hidden = n > 0;
    $("sd-actions").hidden = n === 0;
    $("sd-copy").hidden = n === 0;
    $("sd-jpg-label").textContent = n > 1 ? "JPEG (zip)" : "JPEG";
    const key = pages.map((p) => p.id + p.rotate).join(",") + (running ? "r" : "");
    if (key !== sc.pagesKey) {
      sc.pagesKey = key;
      $("thumbs").replaceChildren(...pages.map((p, i) => {
        const t = el("div", "thumb");
        const img = el("img");
        img.loading = "lazy"; img.decoding = "async"; img.alt = `Page ${i + 1}`;
                img.src = "/api/scan/pages/" + encodeURIComponent(p.id);
        if (p.rotate === 180) img.classList.add("r180"); // back side delivered upside down by the feeder
        t.append(img, el("span", "no", String(i + 1)));
        if (!running) {
          const x = el("button", "x"); x.type = "button"; x.title = "Retirer cette page"; x.setAttribute("aria-label", `Retirer la page ${i + 1}`);
          x.appendChild(icon("x"));
          x.addEventListener("click", async () => {
            try { await api("DELETE", "/api/scan/pages/" + encodeURIComponent(p.id)); refreshScan(); }
            catch (err) { toast(err.message, true); }
          });
          t.append(x);
        }
        return t;
      }));
    }
    document.querySelectorAll("#sd-actions a, #sd-actions button").forEach((e) => e.classList.toggle("off", running));
    $("sd-clear").disabled = running;
    const copies = Math.max(1, parseInt($("sc-copies").value, 10) || 1);
    document.querySelectorAll(".copy-btn").forEach((b) => { b.disabled = running || n === 0 || !(state.printer && state.printer.caps && state.printer.caps.pdf); });
    document.querySelectorAll(".copy-label").forEach((e) => {
      e.textContent = "Photocopier";
      if (n) e.append(" ", el("small", null, `· ${n * copies} page${n * copies > 1 ? "s" : ""}`));
    });
    const pc = knownCaps() || {};
    $("sd-copy").querySelectorAll(".seg").forEach((seg) => {
      const nm = seg.dataset.name;
      seg.querySelectorAll("button").forEach((b) => {
        b.disabled = (nm === "ccolor" && b.dataset.v === "color" && pc.color === false) ||
          (nm === "csides" && b.dataset.v !== "one-sided" && pc.duplex === false);
      });
      paintSeg(seg, sc.copy[nm]);
    });
  }

  bindSeg($("sc-opts"), null, (name, v) => { sc.opts[name] = v; sc.touched = true; renderScan(); });
  bindSeg($("sd-copy"), null, (name, v) => { sc.copy[name] = v; renderScan(); });

  async function startScan() {
    if (!sc.data) return;
    sc.lastJobId = null;
    document.querySelectorAll(".scan-btn").forEach((b) => { b.disabled = true; });
    try {
      const job = await api("POST", "/api/scan/start", {
        source: sc.opts.source, duplex: sc.opts.duplex === "true",
        color: sc.opts.color, resolution: parseInt(sc.opts.resolution, 10),
      });
      sc.job = job;
      sc.data.job = job;
      renderScan();
      setTimeout(refreshScan, 800);
    } catch (err) {
      toast(err.message, true);
      refreshScan();
    }
  }
  document.querySelectorAll(".scan-btn").forEach((b) => b.addEventListener("click", startScan));
  $("sc-cancel").addEventListener("click", async () => {
    try { await api("POST", "/api/scan/cancel"); } catch (err) { toast(err.message, true); }
    refreshScan();
  });
  $("sd-clear").addEventListener("click", async () => {
    if (!confirm("Effacer toutes les pages numérisées ?")) return;
    try { await api("DELETE", "/api/scan"); sc.lastJobId = sc.job && sc.job.id; refreshScan(); } catch (err) { toast(err.message, true); }
  });

  const scCopies = $("sc-copies");
  const clampScCopies = () => {
    const max = +$("copies").max || 20;
    let v = parseInt(scCopies.value, 10);
    if (!Number.isFinite(v) || v < 1) v = 1;
    if (v > max) v = max;
    scCopies.value = v;
    renderScan();
  };
  $("scp-minus").addEventListener("click", () => { scCopies.value = (+scCopies.value || 1) - 1; clampScCopies(); });
  $("scp-plus").addEventListener("click", () => { scCopies.value = (+scCopies.value || 1) + 1; clampScCopies(); });
  scCopies.addEventListener("change", clampScCopies);

  document.querySelectorAll(".copy-btn").forEach((b) => b.addEventListener("click", async () => {
    b.disabled = true;
    try {
      const r = await api("POST", "/api/scan/copy", {
        copies: Math.max(1, parseInt(scCopies.value, 10) || 1), color: sc.copy.ccolor, sides: sc.copy.csides,
      });
      toast(`Photocopie envoyée (${r.pages} page${r.pages > 1 ? "s" : ""}).`);
      refresh();
    } catch (err) { toast(err.message, true); }
    finally { renderScan(); }
  }));

  // ---------------- démarrage ----------------
  (async () => {
    try { afterLogin(await api("GET", "/api/me")); }
    catch { showLogin(); }
  })();
})();
