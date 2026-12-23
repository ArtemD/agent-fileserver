// Visitor comments on a published page. The server adds this script to the end
// of every HTML page of a commented release. It runs inside a page it knows
// nothing about, so it keeps everything in its own shadow root, leaves the
// page's events alone outside comment mode, catches its own errors and shows
// visitor data as text only.
(function () {
  "use strict";

  if (window.top !== window || window.__fserverComments) { return; }
  var match = /^\/([A-Za-z0-9_-]{22})\//.exec(location.pathname);
  var docEl = document.documentElement;
  if (!match || !(docEl instanceof HTMLElement) || !docEl.attachShadow) { return; }
  Object.defineProperty(window, "__fserverComments", { value: true });

  var ROOT = location.origin + "/" + match[1] + "/";
  var API = ROOT + "_fserver-comments";
  var POLL = 30000;
  var MAX_IMAGE = 1024 * 1024;
  var MAX_SIDE = 4096;
  var PIN_STEPS = 8;       // how far a pin moves aside before it may overlap
  // Taken now, so a later change by the page does not reach our requests.
  var doFetch = window.fetch.bind(window);

  var comments = [];
  var byId = {};
  var etag = "";
  var stopped = "";        // why comments stopped working, "" while they work
  var epoch = 0;           // bumped by a post, so an older poll cannot undo it
  var polls = 0;           // only the latest poll may set the list
  var loaded = false;
  var view = null;         // {kind: "list" | "thread" | "new", id}
  var picking = false;
  var showResolved = false;
  var found = {};          // comment id -> anchored element on this page, or null
  var pins = {};           // comment id -> pin button
  var shots = {};          // screenshot id -> thumbnail node, of the open sheet
  var loading = Promise.resolve(); // screenshots are loaded one at a time
  var drafts = {};         // thread id, or "new" -> composer
  var opener = null;       // where focus returns when the sheet closes
  var scale = 1;           // >1 on a phone showing a page without a viewport tag
  var here = "";

  var STYLE = [
    // The page may style every element; important rules of a shadow tree's
    // :host win over the page's, so these cannot be undone from outside.
    ":host{all:initial!important;display:block!important;position:fixed!important;top:0!important;left:0!important;width:0!important;height:0!important;",
    "z-index:2147483647!important;direction:ltr!important;color-scheme:light dark!important;",
    "font:14px/1.45 system-ui,-apple-system,'Segoe UI',sans-serif!important}",
    ":host([data-capturing]){visibility:hidden!important}",
    ".root{--bg:#fff;--bg2:#f4f4f5;--text:#18181b;--text2:#52525b;--line:#d4d4d8;--accent:#2563eb;--on:#fff;--danger:#b91c1c;color:var(--text)}",
    "@media (prefers-color-scheme:dark){.root{--bg:#18181b;--bg2:#27272a;--text:#f4f4f5;--text2:#a1a1aa;--line:#52525b;--accent:#60a5fa;--on:#0b1220;--danger:#f87171}}",
    "*{box-sizing:border-box;-webkit-tap-highlight-color:transparent}[hidden]{display:none!important}",
    "button,input,textarea{font:inherit;color:var(--text);margin:0}",
    "button,a.btn{display:inline-flex;align-items:center;justify-content:center;gap:6px;background:var(--bg2);border:1px solid var(--line);border-radius:8px;padding:5px 11px;cursor:pointer;text-decoration:none;color:var(--text);min-height:30px}",
    "a.btn{max-width:100%;min-width:0;overflow-wrap:anywhere}",
    "button:hover:not(:disabled),a.btn:hover{border-color:var(--accent)}",
    "button:disabled{opacity:.5;cursor:default}",
    "button.primary{background:var(--accent);border-color:var(--accent);color:var(--on);font-weight:600}",
    ":focus-visible{outline:3px solid var(--accent);outline-offset:2px}",
    "a{color:var(--accent)}",
    "input[type=text],textarea{display:block;width:100%;background:var(--bg);border:1px solid var(--line);border-radius:8px;padding:6px 8px}",
    "textarea{min-height:76px;resize:vertical}",
    "label{display:block;margin:0 0 8px;color:var(--text2)}",
    ".card{background:var(--bg);border:1px solid var(--line);border-radius:12px;box-shadow:0 8px 30px rgba(0,0,0,.25)}",
    ".tools{position:fixed;right:12px;bottom:12px;display:flex;gap:6px;padding:6px}",
    ".count{min-width:20px;padding:0 5px;border-radius:999px;background:var(--on);color:var(--accent);font-size:12px;line-height:20px}",
    ".notice{position:fixed;right:12px;bottom:70px;max-width:min(320px,calc(100% - 24px));padding:10px 12px}",
    ".overlay{position:fixed;inset:0;cursor:crosshair;box-shadow:inset 0 0 0 3px var(--accent)}",
    ".bar{position:fixed;bottom:12px;left:8px;right:8px;margin:0 auto;max-width:520px;display:flex;flex-wrap:wrap;gap:8px;align-items:center;padding:8px 12px}",
    ".bar strong{flex:1 1 180px}.small .bar strong{flex-basis:100%}",
    ".sheet{position:fixed;right:12px;bottom:12px;width:360px;max-height:calc(100vh - 24px);display:flex;flex-direction:column;overflow:hidden}",
    ".head{display:flex;align-items:center;gap:8px;padding:8px 8px 8px 14px;border-bottom:1px solid var(--line)}",
    ".head h2{flex:1;margin:0;font-size:15px}",
    ".body{overflow-y:auto;overscroll-behavior:contain;padding:12px 14px}",
    ".small .sheet{left:0;right:0;bottom:0;top:auto;width:auto;border-radius:14px 14px 0 0;padding-bottom:env(safe-area-inset-bottom)}",
    ".row{display:flex;flex-wrap:wrap;gap:8px;align-items:center}",
    ".muted{color:var(--text2);font-size:13px;margin:0 0 8px;overflow-wrap:anywhere}.muted:empty{display:none}",
    ".error{color:var(--danger);margin:8px 0}.error:empty{display:none}",
    ".error p{margin:0}",
    "ul{list-style:none;margin:0 0 8px;padding:0}",
    "li{border-bottom:1px solid var(--line);padding:6px 0}",
    "button.item{display:block;width:100%;text-align:left;background:none;border-color:transparent;padding:4px 6px}",
    "h3{margin:10px 0 2px;font-size:13px;color:var(--text2)}",
    ".who{font-weight:600;unicode-bidi:isolate;overflow-wrap:anywhere}",
    ".badge{display:inline-block;margin-left:6px;padding:0 7px;border:1px solid var(--accent);border-radius:999px;color:var(--accent);font-size:12px;font-weight:600}",
    ".when{margin-left:6px;color:var(--text2);font-size:12px}",
    ".text{display:block;white-space:pre-wrap;overflow-wrap:anywhere;unicode-bidi:plaintext}",
    ".clip{display:-webkit-box;-webkit-line-clamp:3;-webkit-box-orient:vertical;overflow:hidden}",
    ".msg{margin:0 0 12px}",
    ".shot{margin:6px 0 0}",
    ".box{height:170px;background:var(--bg2);border:1px solid var(--line);border-radius:8px;display:flex;align-items:center;justify-content:center;overflow:hidden}",
    ".box canvas{width:100%;height:100%;object-fit:contain}",
    ".preview{margin:0 0 8px}.preview .box{margin-bottom:6px}",
    ".form{margin-top:4px}.form .row{margin-bottom:8px}",
    ".pin{position:fixed;width:30px;height:30px;min-height:0;padding:0;border-radius:50% 50% 50% 4px;background:var(--accent);border:2px solid var(--on);color:var(--on);font-weight:700;box-shadow:0 2px 8px rgba(0,0,0,.35)}",
    ".pin:hover:not(:disabled){border-color:var(--text)}",
    ".sr{position:absolute;width:1px;height:1px;overflow:hidden;clip:rect(0 0 0 0);white-space:nowrap}",
    "@media (pointer:coarse){button,a.btn,input[type=text]{min-height:44px;min-width:44px}input,textarea{font-size:16px}.pin{width:44px;height:44px}}",
    "@media (prefers-reduced-motion:no-preference){.sheet{animation:in .16s ease-out}@keyframes in{from{opacity:0;transform:translateY(8px)}}}"
  ].join("");

  // safe keeps an error of ours from ever reaching the page's error handlers.
  function safe(fn) {
    return function () {
      try {
        var r = fn.apply(this, arguments);
        if (r && typeof r.then === "function") { r.then(null, function () {}); }
        return r;
      } catch (e) { return undefined; }
    };
  }

  // el builds DOM: strings become text nodes, "on..." keys become listeners.
  function el(tag, attrs) {
    var node = document.createElement(tag);
    Object.keys(attrs || {}).forEach(function (k) {
      var v = attrs[k];
      if (v === null || v === undefined || v === false) { return; }
      if (typeof v === "function") { node.addEventListener(k.slice(2), safe(v)); return; }
      node.setAttribute(k, v === true ? "" : String(v));
    });
    for (var i = 2; i < arguments.length; i++) {
      var c = arguments[i];
      if (c === null || c === undefined || c === false) { continue; }
      node.appendChild(typeof c === "object" ? c : document.createTextNode(String(c)));
    }
    return node;
  }
  function empty(node) { while (node.firstChild) { node.removeChild(node.firstChild); } }

  function newId() {
    var bytes = crypto.getRandomValues(new Uint8Array(16));
    return btoa(String.fromCharCode.apply(null, bytes)).replace(/\+/g, "-").replace(/\//g, "_").slice(0, 22);
  }
  function stored(name) {
    try { return name === undefined ? sessionStorage.getItem("fserver-comment-name") || "" : sessionStorage.setItem("fserver-comment-name", name); }
    catch (e) { return ""; }
  }
  function fmtDate(iso) {
    var d = new Date(iso);
    if (isNaN(d.getTime())) { return ""; }
    function p(x) { return (x < 10 ? "0" : "") + x; }
    return p(d.getDate()) + "." + p(d.getMonth() + 1) + "." + d.getFullYear() + " " + p(d.getHours()) + ":" + p(d.getMinutes());
  }

  // ---- pages ----

  // currentPage is the path below the release, plus a hash that is a route.
  function currentPage() {
    var path = location.pathname.slice(match[0].length);
    var route = location.hash.indexOf("#/") === 0 ? location.hash : "";
    return path.length + route.length > 1024 ? path.slice(0, 1024) : path + route;
  }
  // pageURL is the address of a stored page, or "" if it would leave the release.
  function pageURL(page) {
    try {
      var u = new URL(ROOT + (page || ""));
      return u.href.indexOf(ROOT) === 0 ? u.href : "";
    } catch (e) { return ""; }
  }
  function pageKey(page) {
    var url = pageURL(page);
    if (!url) { return page; }
    var u = new URL(url);
    return u.pathname.replace(/\/index\.html$/, "/") + (u.hash.indexOf("#/") === 0 ? u.hash : "");
  }
  function onThisPage(c) { return pageKey(c.page) === pageKey(currentPage()); }

  // ---- anchors ----

  // The server refuses control characters, which pages and pasted text can have.
  function clean(s) { return s.replace(/(?![\n\t])\p{Cc}/gu, "").trim(); }
  // A name is one line, so a pasted tab becomes a space.
  function cleanName(s) { return clean(s).replace(/[\n\t]+/g, " "); }

  // quoteOf is the first 200 characters of an element's text, spaces collapsed.
  function quoteOf(node) {
    var walker = document.createTreeWalker(node, NodeFilter.SHOW_TEXT);
    var out = "";
    for (var t = walker.nextNode(); t && out.length < 500; t = walker.nextNode()) {
      var parent = t.parentNode.nodeName;
      if (parent !== "SCRIPT" && parent !== "STYLE" && parent !== "NOSCRIPT") { out = (out + t.data.slice(0, 1000)).replace(/[\s\p{Cc}]+/gu, " ").replace(/^ /, ""); }
    }
    out = out || (node.getAttribute("alt") || node.getAttribute("aria-label") || "").replace(/[\s\p{Cc}]+/gu, " ").replace(/^ /, "");
    return Array.from(out).slice(0, 200).join("").trim();
  }
  function uniqueId(node) {
    return node.id && document.querySelectorAll("#" + CSS.escape(node.id)).length === 1 ? "#" + CSS.escape(node.id) : "";
  }
  function bytes(s) { return new TextEncoder().encode(s).length; }
  function selectorFor(node) {
    var parts = [];
    for (var n = node; n && n.nodeType === 1; n = n.parentElement) {
      var id = uniqueId(n);
      if (id) { parts.unshift(id); break; }
      if (n === document.body || n === docEl) { parts.unshift(n.localName); break; }
      var i = 1;
      for (var s = n.previousElementSibling; s; s = s.previousElementSibling) { if (s.localName === n.localName) { i++; } }
      parts.unshift(CSS.escape(n.localName) + ":nth-of-type(" + i + ")");
    }
    while (parts.length && bytes(parts.join(" > ")) > 512) { parts.shift(); }
    return parts.join(" > ");
  }
  // textsOf lists the page's elements with their quotes, for one search pass.
  function textsOf() {
    var all = document.body ? document.body.getElementsByTagName("*") : [];
    var out = [];
    for (var i = 0; i < all.length && i < 5000; i++) {
      if (all[i] !== host && all[i].nodeName !== "SCRIPT" && all[i].nodeName !== "STYLE") { out.push({ node: all[i], quote: quoteOf(all[i]) }); }
    }
    return out;
  }
  // findElement places an anchor: by selector while the text still matches,
  // else by the text alone. null means the place is gone.
  function findElement(anchor, texts) {
    var node = null;
    try { node = anchor.selector ? document.querySelector(anchor.selector) : null; } catch (e) { node = null; }
    if (node && (!anchor.quote || quoteOf(node) === anchor.quote)) { return node; }
    if (!anchor.quote) { return null; }
    var tag = (/([a-z0-9-]+)(?::nth-of-type\(\d+\))?$/.exec(anchor.selector || "") || [])[1];
    var all = texts();
    var first = null;
    for (var i = 0; i < all.length; i++) {
      if (all[i].quote !== anchor.quote) { continue; }
      if (all[i].node.localName === tag) { return all[i].node; }
      // Prefer the innermost of nested elements with the same text.
      if (!first || first.contains(all[i].node)) { first = all[i].node; }
    }
    return first;
  }

  // ---- requests ----

  // A browser sends the password by itself only below the folder where it was
  // asked for, and our refusals carry no challenge, so a visitor who signed in
  // on a page further down is refused at first. Asking for the release root
  // once, which does challenge, makes the browser use it for the whole release.
  // Never after comments have loaded: a changed password must not open a prompt.
  var knock = null;

  // request resolves to {status, data, res}; status 0 means no answer arrived.
  // The default fetch mode is kept: "same-origin" would send Origin: null under
  // the server's no-referrer policy.
  // current, if given, tells whether the answer still counts: a late refusal of
  // an older poll must not stop comments that work.
  function request(url, options, current) {
    var control = new AbortController();
    // An upload over a slow phone connection needs longer than a poll.
    var timer = setTimeout(function () { control.abort(); }, options && options.method === "POST" ? 4 * POLL : POLL);
    options = Object.assign({ cache: "no-store", credentials: "same-origin", signal: control.signal }, options);
    var send = function () { return doFetch(url, options); };
    return send().then(function (res) {
      if (res.status !== 401 || loaded) { return res; }
      knock = knock || doFetch(ROOT, { method: "HEAD", cache: "no-store", credentials: "same-origin", signal: control.signal }).catch(function () {});
      return knock.then(send);
    }).then(function (res) {
      if (res.status === 401 && (!current || current())) { stop("The password has changed. Reload the page."); }
      if (options.binary && res.ok) { return res.blob().then(function (b) { return { status: res.status, data: b, res: res }; }); }
      // A success whose body was cut off counts as no answer.
      return res.json().catch(function () { return null; }).then(function (data) { return { status: res.ok && !data ? 0 : res.status, data: data, res: res }; });
    }).catch(function () { return { status: 0, data: null }; }).then(function (r) { clearTimeout(timer); return r; });
  }

  var pollTimer = 0;
  var polledAt = 0;
  function poll() {
    clearTimeout(pollTimer);
    if (stopped || document.visibilityState === "hidden") { return; }
    polledAt = Date.now();
    var started = epoch;
    var mine = ++polls;
    var latest = function () { return mine === polls; };
    request(API, { headers: etag ? { "If-None-Match": etag } : {} }, latest).then(safe(function (r) {
      // A newer poll is out: its answer counts, and it sets the next one.
      if (!latest()) { return; }
      if (r.status === 404) { stop("Comments are not available."); }
      if (r.status === 200 && r.data && Array.isArray(r.data.comments) && started === epoch) {
        etag = r.res.headers.get("ETag") || "";
        setComments(r.data.comments);
      }
      if (!stopped) { clearTimeout(pollTimer); pollTimer = setTimeout(safe(poll), POLL); }
    }));
  }
  function stop(why) {
    if (stopped) { return; }
    stopped = why;
    clearTimeout(pollTimer);
    setPicking(false);
    notice.textContent = why;
    notice.hidden = false;
    commentButton.disabled = true;
    Object.keys(drafts).forEach(function (k) { drafts[k].refresh(); });
  }

  function setComments(list) {
    comments = list.filter(function (c) { return c && typeof c.id === "string"; });
    byId = {};
    comments.forEach(function (c) { byId[c.id] = c; });
    loaded = true;
    refresh();
  }
  function roots() { return comments.filter(function (c) { return !c.parent; }); }
  function number(c) { return roots().indexOf(c) + 1; }
  function replies(id) { return comments.filter(function (c) { return c.parent === id; }); }

  // ---- interface ----

  var host = el("fserver-comments", {});
  var shadow = host.attachShadow({ mode: "open" });
  try {
    var sheetCSS = new CSSStyleSheet();
    sheetCSS.replaceSync(STYLE);
    shadow.adoptedStyleSheets = [sheetCSS]; // not limited by a page's style-src
  } catch (e) { shadow.appendChild(el("style", {}, STYLE)); }

  var countBadge = el("span", { class: "count", hidden: true });
  var commentButton = el("button", { type: "button", class: "primary", onclick: function () { startComment(commentButton); } }, "Comment", countBadge);
  var listButton = el("button", { type: "button", "aria-label": "All comments", onclick: function () { opener = listButton; openList(); } }, "All");
  var tools = el("div", { class: "tools card" }, commentButton, listButton);
  var notice = el("div", { class: "notice card", role: "status", hidden: true });
  var overlay = el("div", { class: "overlay", hidden: true });
  var cancelPick = el("button", { type: "button", onclick: function () { setPicking(false); backToDraft(); } }, "Cancel");
  var bar = el("div", { class: "bar card", role: "region", "aria-label": "Comment mode", hidden: true },
    el("strong", { role: "status" }, "Click anywhere to comment"),
    el("button", { type: "button", onclick: function () { place(null); } }, "Whole page"), cancelPick);
  var pinLayer = el("div", {});
  var marker = el("button", { type: "button", class: "pin", "aria-hidden": "true", tabindex: "-1", hidden: true }, "+");
  var sheetTitle = el("h2", { id: "fs-title" });
  var backButton = el("button", { type: "button", onclick: function () { openList(); } }, "Back");
  var sheetBody = el("div", { class: "body" });
  var sheet = el("div", { class: "sheet card", role: "dialog", "aria-labelledby": "fs-title", hidden: true },
    el("div", { class: "head" }, sheetTitle, backButton,
      el("button", { type: "button", "aria-label": "Close comments", onclick: function () { closeSheet(); } }, "Close")),
    sheetBody);
  var ui = el("div", { class: "root" }, pinLayer, marker, overlay, bar, tools, notice, sheet);
  shadow.appendChild(ui);

  // Events from our controls stay ours: a page's click-outside or keyboard
  // shortcut handlers must not react to someone typing a comment.
  ["click", "dblclick", "pointerdown", "pointerup", "mousedown", "mouseup", "touchstart", "touchend",
    "keydown", "keyup", "keypress", "input", "change", "wheel", "contextmenu", "paste", "copy", "cut"].forEach(function (type) {
    shadow.addEventListener(type, function (e) { e.stopPropagation(); }, { passive: true });
  });
  shadow.addEventListener("keydown", safe(function (e) {
    if (e.key !== "Escape") { return; }
    e.preventDefault();
    if (picking) { setPicking(false); backToDraft(); } else if (view) { closeSheet(); }
  }));

  // In comment mode the next click belongs to us. The overlay catches the
  // pointer; this also blocks clicks that keyboards send to page elements, and
  // listeners the page has on the document.
  ["pointerdown", "pointerup", "mousedown", "mouseup", "touchstart", "touchend", "click", "dblclick", "auxclick", "contextmenu", "keydown"].forEach(function (type) {
    window.addEventListener(type, safe(function (e) {
      if (!picking) { return; }
      var path = e.composedPath();
      var ours = path.indexOf(host) >= 0;
      if (type === "keydown") {
        if (e.key === "Escape" && !ours) { e.preventDefault(); e.stopImmediatePropagation(); setPicking(false); backToDraft(); }
        return;
      }
      if (ours && path[0] !== overlay) { return; }
      e.stopImmediatePropagation();
      if (type !== "touchstart" && type !== "touchend" && type !== "pointerdown" && type !== "pointerup") { e.preventDefault(); }
      if (type !== "click") { return; }
      var target = path[0];
      var x = e.clientX, y = e.clientY;
      if (ours) {
        var under = document.elementsFromPoint(x, y).filter(function (n) { return n !== host; });
        target = under[0] || document.body || docEl;
      } else {
        var r = target.getBoundingClientRect();
        x = r.left + r.width / 2;
        y = r.top + r.height / 2;
      }
      place({ node: target, x: x, y: y });
    }), { capture: true, passive: false });
  });

  function setPicking(on) {
    if (picking === on || (on && stopped)) { return; }
    picking = on;
    overlay.hidden = bar.hidden = !on;
    pinLayer.inert = on; // the keyboard must not open a thread meanwhile
    if (on) {
      sheet.hidden = true;
      marker.hidden = true;
      view = null;
    }
    tools.hidden = on || !!view;
    if (on) { cancelPick.focus(); } else if (!view) { focusOpener(); }
    schedule();
  }
  function focusOpener() {
    var target = opener && opener.isConnected && !opener.hidden ? opener : commentButton;
    target.focus({ preventScroll: true });
  }
  // A comment already being written survives picking a new place.
  function backToDraft() { if (drafts.new) { openNew(); } }
  // Closing the form keeps what was written, and asking for a new comment goes
  // back to it; "Change place" there picks another spot. Only an empty one is
  // dropped.
  function startComment(from) {
    opener = from;
    if (drafts.new && !drafts.new.empty()) { openNew(); return; }
    delete drafts.new;
    setPicking(true);
  }

  // place opens the form for a new comment at a point, or for the whole page.
  function place(at) {
    var draft = drafts.new || (drafts.new = composer(""));
    draft.page = currentPage();
    draft.anchor = null;
    draft.at = null;
    if (at) {
      var node = at.node.nodeType === 1 ? at.node : document.body;
      var r = node.getBoundingClientRect();
      var clamp = function (v) { return isFinite(v) ? Math.round(Math.min(1, Math.max(0, v)) * 10000) / 10000 : 0; };
      draft.anchor = { selector: selectorFor(node), quote: quoteOf(node), x: clamp((at.x - r.left) / r.width), y: clamp((at.y - r.top) / r.height) };
      draft.at = { node: node, x: draft.anchor.x, y: draft.anchor.y, cx: at.x, cy: at.y };
    }
    setPicking(false);
    openNew();
  }

  function openSheet(kind, id, title) {
    view = { kind: kind, id: id };
    empty(sheetBody);
    shots = {}; // the pictures of what was shown before are not kept
    sheetTitle.textContent = title;
    backButton.hidden = kind !== "thread";
    sheet.hidden = false;
    tools.hidden = true;
    notice.hidden = true;
    marker.hidden = true;
    sheet.style.left = sheet.style.top = sheet.style.right = sheet.style.bottom = "";
  }
  function closeSheet() {
    view = null;
    sheet.hidden = true;
    empty(sheetBody); // drafts are kept elsewhere; pictures stop loading
    shots = {};
    marker.hidden = true;
    tools.hidden = false;
    notice.hidden = !stopped;
    focusOpener();
    schedule();
  }

  function openNew() {
    var draft = drafts.new;
    openSheet("new", "", draft.anchor ? "New comment" : "Comment on this page");
    if (!onThisPage(draft)) {
      sheetBody.appendChild(el("p", { class: "muted" }, "This comment is for " + (draft.page || "the front page") + ". Change place moves it here."));
    }
    sheetBody.appendChild(draft.node);
    positionForm();
    schedule();
    draft.focus();
  }
  // On a wide screen the form opens next to the place; on a phone it is a
  // bottom sheet.
  function positionForm() {
    if (!view || view.kind !== "new" || !drafts.new || !drafts.new.at || !onThisPage(drafts.new)) { return; }
    if (ui.classList.contains("small")) {
      sheet.style.left = sheet.style.top = sheet.style.right = sheet.style.bottom = "";
      return;
    }
    var at = drafts.new.at;
    var box = sheet.getBoundingClientRect();
    var left = at.cx + 40 + box.width < innerWidth ? at.cx + 40 : at.cx - 24 - box.width;
    sheet.style.left = Math.max(8, Math.min(left, docEl.clientWidth - box.width - 8)) / scale + "px";
    sheet.style.top = Math.max(8, Math.min(at.cy - 20, innerHeight - box.height - 8)) / scale + "px";
    sheet.style.right = sheet.style.bottom = "auto";
  }

  function byline(c) {
    return el("div", {}, el("span", { class: "who" }, c.name), c.author === "agent" && el("span", { class: "badge" }, "Agent"),
      el("span", { class: "when" }, fmtDate(c.created_at)));
  }

  function openList() {
    openSheet("list", "", "Comments");
    renderList();
    sheetBody.scrollTop = 0;
    var first = sheetBody.querySelector("button");
    (first || sheet.querySelector("button[aria-label]")).focus({ preventScroll: true });
  }
  function renderList() {
    var focused = shadow.activeElement && shadow.activeElement.getAttribute("data-key");
    var scroll = sheetBody.scrollTop;
    empty(sheetBody);
    var add = el("button", { type: "button", class: "primary", "data-key": "add", disabled: !!stopped, onclick: function () { startComment(listButton); } }, "Add comment");
    sheetBody.appendChild(el("div", { class: "row" }, add));
    if (stopped) { sheetBody.appendChild(el("p", { class: "error", role: "alert" }, stopped)); }
    var all = roots();
    var open = all.filter(function (c) { return !c.resolved; });
    var resolved = all.filter(function (c) { return c.resolved; });
    var gone = open.filter(function (c) { return onThisPage(c) && c.anchor && found[c.id] === null; });
    group("On this page", open.filter(function (c) { return onThisPage(c) && gone.indexOf(c) < 0; }));
    group("Unplaced", gone);
    group("Other pages", open.filter(function (c) { return !onThisPage(c); }));
    if (!open.length) { sheetBody.appendChild(el("p", { class: "muted" }, loaded ? "No open comments." : "Loading…")); }
    if (resolved.length) {
      sheetBody.appendChild(el("button", { type: "button", "data-key": "resolved", "aria-expanded": String(showResolved), onclick: function () { showResolved = !showResolved; renderList(); } },
        (showResolved ? "Hide resolved (" : "Show resolved (") + resolved.length + ")"));
      if (showResolved) { group("Resolved", resolved); }
    }
    sheetBody.appendChild(el("p", { class: "muted" }, "Names are typed by visitors and are not verified."));
    sheetBody.scrollTop = scroll;
    if (focused) {
      var again = sheetBody.querySelector('[data-key="' + focused.replace(/[^\w-]/g, "") + '"]');
      if (again) { again.focus({ preventScroll: true }); }
    }
  }
  function group(title, list) {
    if (!list.length) { return; }
    var ul = el("ul", { "aria-label": title });
    list.forEach(function (c) {
      var n = replies(c.id).length;
      var elsewhere = !onThisPage(c) && pageURL(c.page);
      ul.appendChild(el("li", {},
        el("button", { type: "button", class: "item", "data-key": c.id, onclick: function () { openThread(c.id, true); } },
          byline(c), el("span", { class: "text clip" }, number(c) + ". " + c.text),
          n > 0 && el("span", { class: "muted" }, n === 1 ? "1 reply" : n + " replies")),
        elsewhere && el("a", { class: "btn", href: elsewhere, "data-key": "go-" + c.id }, "Go to " + (c.page || "the front page"))));
    });
    sheetBody.appendChild(el("h3", {}, title));
    sheetBody.appendChild(ul);
  }

  function openThread(id, scrollTo) {
    var c = byId[id];
    if (!c) { return; }
    openSheet("thread", id, "Comment " + number(c));
    var draft = drafts[id] || (drafts[id] = composer(id));
    sheetBody.appendChild(el("div", { class: "messages" }));
    sheetBody.appendChild(draft.node);
    renderThread();
    draft.refresh();
    sheetBody.scrollTop = 0;
    if (scrollTo && found[id]) { found[id].scrollIntoView({ block: "center", inline: "nearest" }); }
    schedule();
    // Reading comes first: a phone should not open its keyboard on a tap.
    sheet.querySelector("button[aria-label]").focus({ preventScroll: true });
  }
  function renderThread() {
    var box = sheetBody.querySelector(".messages");
    var c = byId[view.id];
    var list = c ? [c].concat(replies(c.id)) : [];
    var state = JSON.stringify([list, c && found[c.id] === null, c && onThisPage(c)]);
    if (box.fsState === state) { return; }
    box.fsState = state;
    empty(box);
    if (!c) { box.appendChild(el("p", { class: "muted" }, "This comment was deleted.")); return; }
    if (c.resolved) { box.appendChild(el("p", { class: "muted" }, "Resolved.")); }
    if (!onThisPage(c)) {
      var url = pageURL(c.page);
      if (url) { box.appendChild(el("p", {}, el("a", { class: "btn", href: url }, "Go to " + (c.page || "the front page")))); }
    } else if (c.anchor && found[c.id] === null) {
      box.appendChild(el("p", { class: "muted" }, "Unplaced: the commented part of the page is gone."));
    }
    list.forEach(function (m) {
      box.appendChild(el("div", { class: "msg" }, byline(m), el("span", { class: "text" }, m.text), m.screenshot && thumbnail(m.screenshot)));
    });
  }

  // thumbnail loads a screenshot when its thread opens, into a box of a fixed
  // size. It is drawn on a canvas, which a page's img-src cannot refuse. Anyone
  // may attach many large pictures, so they are loaded and decoded one by one,
  // and only a copy of about twice the box is kept.
  function thumbnail(id) {
    if (shots[id]) { return shots[id]; }
    if (!/^[A-Za-z0-9_-]{22}$/.test(id)) { return null; }
    var url = API + "/screenshots/" + id;
    var box = el("div", { class: "box" }, el("span", { class: "muted" }, "Loading screenshot…"));
    var node = shots[id] = el("div", { class: "shot" }, box,
      el("a", { href: url, target: "_blank", rel: "noopener" }, "Open full size"));
    var forget = function () { if (shots[id] === node) { delete shots[id]; } };
    var fail = function () { box.firstChild.textContent = "Screenshot not available."; forget(); };
    var load = function () {
      // The visitor has moved on: leave it for the next time.
      if (!sheetBody.contains(node)) { forget(); return; }
      return request(url, { binary: true }).then(function (r) {
        if (r.status !== 200) { fail(); return; }
        return createImageBitmap(r.data).then(function (bitmap) {
          try {
            var k = Math.min(1, 2 * (box.clientWidth || 360) / bitmap.width, 2 * (box.clientHeight || 170) / bitmap.height);
            var canvas = el("canvas", { role: "img", "aria-label": "Screenshot" });
            canvas.width = Math.max(1, Math.round(bitmap.width * k));
            canvas.height = Math.max(1, Math.round(bitmap.height * k));
            canvas.getContext("2d").drawImage(bitmap, 0, 0, canvas.width, canvas.height);
            empty(box);
            box.appendChild(canvas);
          } finally { bitmap.close(); }
        });
      }).catch(fail);
    };
    loading = loading.then(load).then(null, function () {});
    return node;
  }

  // ---- screenshots ----

  function encode(canvas, type, quality) {
    return new Promise(function (resolve) { canvas.toBlob(resolve, type, quality); });
  }
  // shrink draws an image and encodes it small enough to upload.
  async function shrink(source, width, height, type) {
    var k = Math.min(1, MAX_SIDE / Math.max(width, height));
    var quality = 0.85;
    for (;;) {
      var canvas = el("canvas", { role: "img", "aria-label": "Screenshot preview" });
      canvas.width = Math.max(1, Math.floor(width * k));
      canvas.height = Math.max(1, Math.floor(height * k));
      var g = canvas.getContext("2d");
      if (type === "image/jpeg") { g.fillStyle = "#fff"; g.fillRect(0, 0, canvas.width, canvas.height); }
      g.drawImage(source, 0, 0, canvas.width, canvas.height);
      var blob = await encode(canvas, type, quality);
      if (!blob) { throw new Error("cannot encode"); }
      if (blob.size <= MAX_IMAGE) { return { blob: blob, canvas: canvas }; }
      if (type === "image/png") { type = "image/jpeg"; }
      else if (quality > 0.7) { quality = 0.7; }
      else { k *= 0.75; }
    }
  }
  function canCapture() {
    var data = navigator.userAgentData;
    return !!(navigator.mediaDevices && navigator.mediaDevices.getDisplayMedia) && !(data && data.mobile);
  }
  // captureTab takes one frame of what the visitor agrees to share, with our
  // interface hidden, and stops every track at once.
  async function captureTab() {
    var stream = null;
    host.setAttribute("data-capturing", "");
    try {
      stream = await navigator.mediaDevices.getDisplayMedia({ video: true, audio: false, preferCurrentTab: true, selfBrowserSurface: "include" });
      var video = document.createElement("video");
      video.muted = true;
      video.srcObject = stream;
      await video.play();
      // Give the shared picture time to show the page without our interface.
      await new Promise(function (r) { setTimeout(r, 250); });
      var frame = document.createElement("canvas");
      frame.width = video.videoWidth;
      frame.height = video.videoHeight;
      frame.getContext("2d").drawImage(video, 0, 0);
      video.srcObject = null;
      stream.getTracks().forEach(function (t) { t.stop(); });
      return await shrink(frame, frame.width, frame.height, "image/png");
    } finally {
      if (stream) { stream.getTracks().forEach(function (t) { t.stop(); }); }
      host.removeAttribute("data-capturing");
    }
  }

  // ---- the form, for a new comment (parent "") or a reply ----

  function composer(parent) {
    var key = parent || "new";
    var draft = { id: newId(), page: "", anchor: null, at: null };
    var image = null;   // {blob, canvas}
    var uploaded = "";  // the screenshot id of this image, once stored
    var busy = false;
    var preparing = false; // an image is being read, shrunk or captured
    var turn = 0;          // counts attachment changes, so an older one is ignored
    var sent = null;       // what the last attempt posted, to retry exactly that
    var name = el("input", { type: "text", maxlength: "80", autocomplete: "name", "aria-required": "true" });
    var text = el("textarea", { maxlength: "4000", "aria-required": "true", rows: "3",
      onkeydown: function (e) { if (e.key === "Enter" && (e.ctrlKey || e.metaKey)) { e.preventDefault(); submit(); } } });
    var file = el("input", { type: "file", accept: "image/png,image/jpeg", hidden: true, onchange: attach });
    var capture = canCapture() && el("button", { type: "button", onclick: doCapture }, "Capture this tab");
    var attachButton = el("button", { type: "button", onclick: function () { file.click(); } }, "Attach image");
    var previewBox = el("div", { class: "box" });
    var removeButton = el("button", { type: "button", onclick: function () { supersede(); setImage(null); attachButton.focus(); } }, "Remove screenshot");
    var preview = el("div", { class: "preview", hidden: true }, previewBox, removeButton);
    var progress = el("p", { class: "muted", role: "status" });
    var error = el("div", { class: "error", role: "alert" });
    var post = el("button", { type: "submit", class: "primary" }, "Post");
    var move = !parent && el("button", { type: "button", onclick: function () { setPicking(true); } }, "Change place");
    var cancel = el("button", { type: "button", onclick: function () { supersede(); delete drafts[key]; closeSheet(); } }, "Cancel");
    draft.node = el("form", { class: "form", novalidate: true, "aria-label": parent ? "Reply" : "New comment",
      onsubmit: function (e) { e.preventDefault(); return submit(); } },
      el("label", {}, "Your name", name), el("label", {}, parent ? "Reply" : "Comment", text),
      preview, progress, el("div", { class: "row" }, capture, attachButton, file), error, el("div", { class: "row" }, post, move, cancel));
    name.value = stored();

    draft.focus = function () { (name.value ? text : name).focus({ preventScroll: true }); };
    draft.empty = function () { return !text.value.trim() && !image && !preparing; };
    draft.refresh = function () {
      if (!name.value) { name.value = stored(); }
      update();
      if (stopped) { say(stopped); }
    };
    // While posting, nothing that is being sent can change.
    function update() {
      post.disabled = busy || preparing || !!stopped;
      [capture, attachButton, file, removeButton].forEach(function (n) { if (n) { n.disabled = busy; } });
      if (move) { move.disabled = busy || !!stopped; }
      cancel.disabled = busy; // it may be stored already; Close keeps the text
      progress.textContent = preparing ? "Preparing the image…" : "";
    }
    // prepare starts an attachment change and returns its turn; supersede makes
    // the result of any change still under way be ignored.
    function prepare() {
      var mine = ++turn;
      preparing = true;
      update();
      return mine;
    }
    function supersede() {
      turn++;
      preparing = false;
      update();
    }
    function say(message, hint) {
      empty(error);
      if (message) { error.appendChild(el("p", {}, message)); }
      if (hint) { error.appendChild(el("p", {}, hint)); }
      positionForm();
    }
    function setImage(next) {
      image = next;
      uploaded = "";
      empty(previewBox);
      if (image) { previewBox.appendChild(image.canvas); }
      preview.hidden = !image;
      positionForm();
    }
    async function attach() {
      var f = file.files[0];
      file.value = "";
      if (!f) { return; }
      say("");
      if (f.type !== "image/png" && f.type !== "image/jpeg") { say("Only PNG and JPEG images can be attached."); return; }
      var mine = prepare();
      var next = null;
      try {
        var bitmap = await createImageBitmap(f);
        try { next = await shrink(bitmap, bitmap.width, bitmap.height, f.type); }
        finally { bitmap.close(); }
      } catch (e) { next = null; }
      if (mine !== turn) { return; }
      supersede();
      if (next) { setImage(next); } else { say("This image could not be read."); }
    }
    async function doCapture() {
      say("");
      var mine = prepare();
      var next = null;
      var problem = "";
      try { next = await captureTab(); }
      catch (e) { if (!e || e.name !== "NotAllowedError") { problem = "This browser could not capture the tab. Attach an image instead."; } }
      if (mine !== turn) { return; }
      supersede();
      if (next) { setImage(next); }
      if (problem) { say(problem); }
      capture.focus({ preventScroll: true });
    }
    // failed shows why a post did not go through. The text stays, and so does
    // the id: if the server has the comment already, a retry finds it.
    function failed(r) {
      var data = r.data || {};
      post.textContent = "Retry";
      if (r.status === 404) { poll(); }
      if (r.status === 0) { say("Could not reach the server. Your text is kept."); }
      else if (r.status === 401) { say(stopped); }
      else if (r.status === 429) { say("Too many requests. Your text is kept: try again shortly."); }
      else if (r.status === 409) {
        sent = null;
        uploaded = ""; // that comment has the screenshot; this one needs its own
        draft.id = newId();
        say("An earlier version of this comment was already saved. Press Retry to post this one as well.");
        poll();
      } else {
        if (r.status === 400) { uploaded = ""; sent = null; }
        say(typeof data.error === "string" ? data.error : "The comment was not accepted.", typeof data.hint === "string" ? data.hint : "");
      }
    }
    // send posts the comment. After a lost answer the same name, text, place and
    // image post the very same body again (a resized window would otherwise
    // change it), so a comment the server already has is found, not refused.
    async function send() {
      var picture = image; // taken before the first await
      var body = { id: draft.id, name: cleanName(name.value), text: clean(text.value), page: draft.page };
      if (parent) {
        body.parent = parent;
        body.page = byId[parent] ? byId[parent].page : currentPage();
      } else if (draft.anchor) {
        body.anchor = draft.anchor;
      }
      var typed = JSON.stringify([body.name, body.text, draft.page, draft.anchor]);
      if (!sent || sent.typed !== typed || sent.picture !== picture) {
        if (!parent) { body.viewport = { w: Math.round(innerWidth), h: Math.round(innerHeight) }; }
        if (picture && !uploaded) {
          var up = await request(API + "/screenshots", { method: "POST", headers: { "Content-Type": picture.blob.type, "X-Fserver-Comment": "1" }, body: picture.blob });
          if (up.status !== 201 || !up.data || !up.data.id) { return up; }
          uploaded = up.data.id;
        }
        if (picture) { body.screenshot = uploaded; }
        sent = { typed: typed, picture: picture, body: JSON.stringify(body) };
      }
      return request(API, { method: "POST", headers: { "Content-Type": "application/json", "X-Fserver-Comment": "1" }, body: sent.body });
    }
    async function submit() {
      if (busy || preparing || stopped) { return; }
      if (!clean(name.value)) { say("Enter your name."); name.focus(); return; }
      if (!clean(text.value)) { say("Write a comment."); text.focus(); return; }
      stored(cleanName(name.value));
      say("");
      busy = true;
      name.readOnly = text.readOnly = true;
      update();
      post.textContent = "Posting…";
      var r = await send();
      busy = false;
      name.readOnly = text.readOnly = false;
      post.textContent = "Post";
      draft.refresh();
      if ((r.status !== 201 && r.status !== 200) || !r.data || !r.data.id) { failed(r); return; }
      sent = null; // the next reply may well say the same
      epoch++;
      etag = "";
      var list = comments.filter(function (c) { return c.id !== r.data.id; }).concat([r.data]);
      var shown = view && (parent ? view.kind === "thread" && view.id === parent : view.kind === "new" && drafts.new === draft);
      if (parent) {
        draft.id = newId();
        text.value = "";
        setImage(null);
        setComments(list);
        if (shown) { text.focus({ preventScroll: true }); }
      } else {
        if (drafts.new === draft) { delete drafts.new; }
        setComments(list);
        if (shown) {
          openThread(r.data.id, false);
          if (pins[r.data.id]) { opener = pins[r.data.id]; }
        }
      }
    }
    draft.refresh();
    return draft;
  }

  // ---- pins and positions ----

  // resolve finds the element of every open comment of this page.
  function resolve() {
    found = {};
    var list = null;
    var texts = function () { return list || (list = textsOf()); };
    roots().forEach(function (c) {
      if (c.anchor && onThisPage(c)) { found[c.id] = findElement(c.anchor, texts); }
    });
    var keep = {};
    roots().forEach(function (c) {
      if (c.resolved || !found[c.id]) { return; }
      keep[c.id] = true;
      if (!pins[c.id]) {
        var pin = pins[c.id] = el("button", { type: "button", class: "pin", onclick: function () { opener = pin; openThread(c.id, false); } });
        pinLayer.appendChild(pin);
      }
      pins[c.id].textContent = String(number(c));
      pins[c.id].setAttribute("aria-label", "Comment " + number(c) + " by " + c.name);
    });
    Object.keys(pins).forEach(function (id) {
      if (!keep[id]) { pins[id].remove(); delete pins[id]; }
    });
    watch();
    schedule();
  }

  var scheduled = false;
  function schedule() {
    if (scheduled) { return; }
    scheduled = true;
    requestAnimationFrame(safe(position));
  }
  // position reads every rectangle first and writes afterwards.
  function position() {
    scheduled = false;
    var width = docEl.clientWidth, height = innerHeight;
    var spots = [];
    // A point scrolled out of a box of the page is as hidden as its element.
    var clipped = function (node, x, y) {
      for (var n = node.parentElement; n && n !== document.body && n !== docEl; n = n.parentElement) {
        var style = getComputedStyle(n);
        if (style.overflowX === "visible" && style.overflowY === "visible") { continue; }
        var box = n.getBoundingClientRect();
        if (x < box.left || x > box.right || y < box.top || y > box.bottom) { return true; }
      }
      return false;
    };
    var spot = function (node, anchor, button) {
      var r = node.getBoundingClientRect();
      var x = r.left + r.width * anchor.x, y = r.top + r.height * anchor.y;
      var visible = node.isConnected && (r.width > 0 || r.height > 0) && x >= 0 && x <= width && y >= 0 && y <= height && !clipped(node, x, y);
      spots.push({ button: button, x: x, y: y, visible: visible });
    };
    Object.keys(pins).forEach(function (id) { spot(found[id], byId[id].anchor, pins[id]); });
    if (view && view.kind === "new" && drafts.new && drafts.new.at && onThisPage(drafts.new)) { spot(drafts.new.at.node, drafts.new.at, marker); }
    else { marker.hidden = true; }
    var size = (spots.length && matchMedia("(pointer: coarse)").matches ? 44 : 30) * scale;
    var half = size / 2, maxX = Math.max(0, width - size), maxY = Math.max(0, height - size);
    // Pins on the same spot would hide each other. The placed ones are kept in a
    // grid of cells holding one pin at most, and a pin moves aside only a few
    // times, so any number of comments costs little. Beyond that pins overlap;
    // the list still reaches them all.
    var taken = new Map();
    var cell = function (x, y) { return Math.floor(x / half) + "," + Math.floor(y / half); };
    var under = function (x, y) {
      for (var i = -1; i <= 1; i++) {
        for (var j = -1; j <= 1; j++) {
          var p = taken.get(cell(x + i * half, y + j * half));
          if (p && Math.abs(p.x - x) < half && Math.abs(p.y - y) < half) { return p; }
        }
      }
      return null;
    };
    spots.forEach(function (s) {
      s.button.hidden = !s.visible;
      if (!s.visible) { return; }
      var x = Math.max(0, Math.min(s.x, maxX));
      var y = Math.max(0, Math.min(s.y - size, maxY));
      var down = y < maxY / 2 ? 1 : -1;
      for (var step = 0; step <= PIN_STEPS; step++) {
        var other = under(x, y);
        if (!other) { taken.set(cell(x, y), { x: x, y: y }); break; }
        if (step === PIN_STEPS) { break; }
        if (x + size * 1.75 <= width) { x = other.x + size * 0.75; } else { y = other.y + down * size * 0.75; }
        x = Math.max(0, Math.min(x, maxX));
        y = Math.max(0, Math.min(y, maxY));
      }
      s.button.style.left = x / scale + "px";
      s.button.style.top = y / scale + "px";
    });
  }

  // fit handles a phone showing a page with no viewport tag (a fragment, say):
  // the page is laid out wide and shrunk, so our parts are enlarged to match.
  function fit() {
    // iOS keeps screen.width at its portrait value when the phone is turned.
    var side = innerWidth > innerHeight ? Math.max(screen.width, screen.height) : Math.min(screen.width, screen.height);
    var next = matchMedia("(pointer: coarse)").matches && side > 0 ? innerWidth / side : 1;
    scale = next < 1.2 ? 1 : next;
    ui.classList.toggle("small", innerWidth / scale <= 600);
    [tools, notice, bar, sheet, pinLayer, marker].forEach(function (n) { n.style.zoom = scale === 1 ? "" : String(scale); });
    // Zoom multiplies lengths, viewport units too.
    sheet.style.maxHeight = ui.classList.contains("small") ? 85 / scale + "vh" : "";
  }

  function refresh() {
    var open = roots().filter(function (c) { return !c.resolved; }).length;
    countBadge.textContent = String(open);
    countBadge.hidden = !open;
    commentButton.setAttribute("aria-label", open ? "Comment, " + open + " open" : "Comment");
    resolve();
    if (view && view.kind === "list") { renderList(); }
    if (view && view.kind === "thread") { renderThread(); }
  }

  var resizes = window.ResizeObserver && new ResizeObserver(safe(function () { schedule(); }));
  var formResizes = window.ResizeObserver && new ResizeObserver(safe(positionForm));
  if (formResizes) { formResizes.observe(sheet); }
  var watched = [];
  function watch() {
    if (!resizes) { return; }
    var next = [docEl, document.body].concat(Object.keys(pins).map(function (id) { return found[id]; })).filter(Boolean);
    if (next.length === watched.length && next.every(function (n, i) { return n === watched[i]; })) { return; }
    watched = next;
    resizes.disconnect();
    next.forEach(function (n) { resizes.observe(n); });
  }

  // Content changes are looked at a few times a second at most, and less often
  // when looking is slow, so a page that animates its DOM stays quick.
  var changed = 0;
  var cost = 0;
  function contentChanged() {
    if (changed) { return; }
    changed = setTimeout(safe(function () {
      changed = 0;
      var start = performance.now();
      refreshAnchors();
      cost = performance.now() - start;
    }), Math.max(300, cost * 20));
  }
  function refreshAnchors() {
    var before = JSON.stringify(Object.keys(found).map(function (id) { return [id, !!found[id]]; }));
    resolve();
    var after = JSON.stringify(Object.keys(found).map(function (id) { return [id, !!found[id]]; }));
    if (before === after) { return; }
    if (view && view.kind === "list") { renderList(); }
    if (view && view.kind === "thread") { renderThread(); }
  }
  function navigated() {
    if (here === location.href) { return; }
    here = location.href;
    refresh();
  }

  var reattached = 0;
  function attach() {
    // Bounded, so a page that keeps removing us cannot make a busy loop.
    if (host.parentNode !== document.documentElement && document.documentElement && reattached++ < 1000) {
      document.documentElement.appendChild(host);
    }
  }

  safe(function start() {
    here = location.href;
    fit();
    attach();
    var removed = new MutationObserver(safe(function () { attach(); contentChanged(); }));
    removed.observe(docEl, { childList: true });
    new MutationObserver(safe(contentChanged)).observe(docEl, { childList: true, subtree: true, characterData: true, attributes: true });
    window.addEventListener("scroll", safe(schedule), { capture: true, passive: true });
    window.addEventListener("resize", safe(function () { fit(); schedule(); positionForm(); }), { passive: true });
    window.addEventListener("popstate", safe(function () { setTimeout(safe(navigated), 0); }));
    window.addEventListener("hashchange", safe(navigated));
    document.addEventListener("transitionend", safe(schedule), true);
    document.addEventListener("animationend", safe(schedule), true);
    // pushState has no event, and patching the page's history would be rude.
    setInterval(safe(function () { navigated(); attach(); if (Object.keys(pins).length) { schedule(); } }), 500);
    document.addEventListener("visibilitychange", safe(function () {
      clearTimeout(pollTimer);
      if (document.visibilityState === "hidden" || stopped) { return; }
      var wait = POLL - (Date.now() - polledAt);
      if (wait <= 0) { poll(); } else { pollTimer = setTimeout(safe(poll), wait); }
    }));
    poll();
  })();
})();
