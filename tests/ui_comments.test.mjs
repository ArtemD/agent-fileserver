// Browser tests for the visitor comment script (ui/comments.js), run with
// `node tests/ui_comments.test.mjs`. A local server here implements the HTTP
// side the script talks to, strictly, and serves sample pages with the script
// appended as the commented copy does. Needs playwright and Chromium.
// FSERVER_UI_SHOTS=<folder> also writes screenshots of the main states.
import { createRequire } from "node:module";
import { createServer } from "node:http";
import { readFileSync, mkdirSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, join } from "node:path";
import { createHash, randomBytes } from "node:crypto";
import { deflateSync } from "node:zlib";
import assert from "node:assert/strict";
import { PHONES, TOUCH, INPUT_FONT } from "./ui_host.mjs";

const require = createRequire(import.meta.url);
const { chromium } = require("playwright");
const SCRIPT = readFileSync(join(dirname(fileURLToPath(import.meta.url)), "..", "ui", "comments.js"));
const SHOTS = process.env.FSERVER_UI_SHOTS || "";
const TOKEN = "AbCdEfGhIjKlMnOpQrStUv";
const TAG = '<script src="/_fserver-comments.js" defer></script>';
const ID = /^[A-Za-z0-9_-]{22}$/;
const newId = () => randomBytes(16).toString("base64url");

// ---- sample pages ----

const html = (body, head = "") => `<!doctype html><html lang="en"><head><meta charset="utf-8">` +
  `<meta name="viewport" content="width=device-width, initial-scale=1"><title>Sample</title>${head}</head><body>${body}</body></html>`;
const STYLE = `<style>body{font:16px/1.5 system-ui,sans-serif;margin:0;padding:24px;max-width:760px}button{padding:8px 14px}
.card{border:1px solid #ccc;border-radius:8px;padding:16px;margin:16px 0}</style>`;
const PROPOSAL = `<h1 id="title">Autumn proposal</h1><p id="intro">We suggest a calmer front page with one clear action.</p>
<div class="card"><h2>Pricing</h2><p>Forty euros a month, billed yearly.</p><button id="buy">Order now</button></div>
<div class="card"><h2>Timeline</h2><p>Six weeks from the first sketch to launch.</p></div>
<script>
  window.__clicks = [];
  for (const type of ["pointerdown", "mousedown", "click", "keydown"]) {
    document.addEventListener(type, () => window.__clicks.push("document " + type));
    document.addEventListener(type, () => window.__clicks.push("capture " + type), true);
  }
  document.getElementById("buy").addEventListener("click", () => window.__clicks.push("button click"));
</script>`;

const PAGES = {
  "": html(PROPOSAL, STYLE),
  "second.html": html(`<h1>Second page</h1><p id="p">Terms and conditions.</p>`, STYLE),
  "fragment.html": `<h1>A fragment</h1><p id="p">Only a heading and a paragraph.</p>\n`,
  "unclosed.html": `<!doctype html><html><body><div class="card"><p id="p">Unclosed tags everywhere<ul><li>one<li>two<table><tr><td>cell`,
  "replace.html": html(`<p>Loading…</p><script>addEventListener("load", () => setTimeout(() => {
    const body = document.createElement("body");
    body.innerHTML = '<h1>Replaced</h1><p id="p">The body was replaced after load.</p>';
    document.documentElement.replaceChild(body, document.body);
  }, 100));</script>`, STYLE),
  "hash.html": html(`<nav><a href="#/one">One</a> <a href="#/two">Two</a> <a href="#note">A plain anchor</a></nav><main></main><script>
    const render = () => { if (location.hash && !location.hash.startsWith("#/")) return;
      const name = location.hash === "#/two" ? "Second view text" : "First view text";
      document.querySelector("main").innerHTML = '<p id="p">' + name + '</p>'; };
    addEventListener("hashchange", render); render();</script>`, STYLE),
  "push.html": html(`<button id="next">Go to reports</button><main><p id="p">Home of the app</p></main><script>
    const show = (t) => { document.querySelector("main").innerHTML = '<p id="p">' + t + '</p>'; };
    document.getElementById("next").onclick = () => { history.pushState({}, "", "push/reports"); show("Reports of the app"); };
    addEventListener("popstate", () => show("Home of the app"));</script>`, STYLE),
  "hostile.html": html(`<main><p id="p">Strict styles everywhere.</p></main>`, `<style>
    *:not(html):not(body):not(main):not(main *) { display: none !important; visibility: hidden !important; opacity: 0 !important; }
    * { font-size: 40px !important; color: red !important; box-sizing: content-box !important; position: static !important;
        pointer-events: auto; text-transform: uppercase !important; }
    div, button, input, textarea, fserver-comments { width: 900px !important; height: 3px !important; z-index: -1 !important; transform: scale(3) !important; }
  </style>`),
  "csp.html": html(`<p id="p">A page with a strict policy.</p>`,
    `<meta http-equiv="Content-Security-Policy" content="default-src 'none'; script-src 'self'; connect-src 'self'">`),
  "frame.html": html(`<p>Outer</p><iframe src="second.html" style="width:400px;height:200px"></iframe>`),
  "twice.html": html(`<p>The script twice.</p>${TAG}`),
  "long.html": html(`<h1>Long page</h1><div style="height:1500px"></div><p id="low">Far below the fold.</p>
    <div id="scroller" style="height:120px;overflow:auto"><div style="height:300px"></div><p id="inner">Inside a scroller.</p><div style="height:300px"></div></div>
    <div style="height:900px"></div>`, STYLE),
};

// ---- the contract's HTTP side ----

async function startSite() {
  const state = {
    password: "correct horse", comments: [], shots: new Map(), requests: [], version: 1,
    fail: null,     // {on: "post" | "shot" | "get", status, error, hint}: answer the next such request with this
    drop: null,     // "before" | "after": cut the next post's answer, before or after storing
    delay: 0,
    hold: {},       // {shot: promise}: the next screenshot upload is answered after it
    deep: false,    // signed in below the root: the API is refused until the root was asked for
  };
  const etag = () => '"v' + state.version + '"';
  const server = createServer(async (req, res) => {
    const chunks = [];
    for await (const c of req) chunks.push(c);
    const body = Buffer.concat(chunks);
    const path = req.url;
    const send = (status, value, headers = {}) => {
      res.writeHead(status, { "Content-Type": "application/json", "Referrer-Policy": "no-referrer", ...headers });
      res.end(value === undefined ? "" : JSON.stringify(value));
    };
    const fail = (status, error, hint) => send(status, { error, hint, request_id: "r1" });
    if (path === "/favicon.ico") return send(204);
    if (path === "/_fserver-comments.js") {
      res.writeHead(200, { "Content-Type": "text/javascript; charset=utf-8" });
      return res.end(SCRIPT);
    }
    state.requests.push({ method: req.method, path, headers: req.headers, body });
    if (req.method === "HEAD" && path === `/${TOKEN}/` && state.deep === true) state.deep = false;
    const auth = "Basic " + Buffer.from("viewer:" + state.password).toString("base64");
    const base = `/${TOKEN}/_fserver-comments`;
    if (path === base || path.startsWith(base + "/")) {
      if (req.headers.authorization !== auth || state.deep) return fail(401, "password required", "Reload the page and sign in.");
      const kind = req.method === "GET" ? "get" : path === base ? "post" : "shot";
      if (state.fail && state.fail.on === kind) {
        const f = state.fail;
        state.fail = null;
        return fail(f.status, f.error, f.hint);
      }
      const held = state.hold[kind];
      delete state.hold[kind];
      if (req.method === "GET" && path === base) {
        if (req.headers["if-none-match"] === etag()) { res.writeHead(304, { ETag: etag() }); return res.end(); }
        return send(200, { version: "2026-01-02T03:04:05Z", comments: state.comments }, { ETag: etag() });
      }
      const shot = path.startsWith(base + "/screenshots/") && path.slice(base.length + 13);
      if (req.method === "GET" && shot) {
        const stored = ID.test(shot) && state.shots.get(shot);
        if (!stored) return fail(404, "comments not available", "Nothing to retry.");
        res.writeHead(200, { "Content-Type": stored.type });
        return res.end(stored.data);
      }
      if (req.method !== "POST") return fail(404, "comments not available", "Nothing to retry.");
      if (req.headers["x-fserver-comment"] !== "1" || req.headers.origin !== `http://${req.headers.host}`) {
        return fail(403, "not a same-origin request", "Use the page's own button.");
      }
      if (path === base + "/screenshots") {
        const type = req.headers["content-type"];
        if (type !== "image/png" && type !== "image/jpeg") return fail(415, "unsupported type", "Send PNG or JPEG.");
        if (body.length > 2 * 1024 * 1024) return fail(413, "too large", "Send a smaller image.");
        const magic = type === "image/png" ? "89504e47" : "ffd8ff";
        if (!body.toString("hex", 0, 4).startsWith(magic)) return fail(422, "not a usable image", "Send PNG or JPEG.");
        await held;
        const id = newId();
        state.shots.set(id, { type, data: body });
        return send(201, { id });
      }
      if (path !== base) return fail(404, "comments not available", "Nothing to retry.");
      if (req.headers["content-type"] !== "application/json") return fail(415, "unsupported type", "Send JSON.");
      let input;
      try { input = JSON.parse(body.toString("utf8")); } catch { input = null; }
      const problem = invalid(input, state);
      if (problem) return fail(400, "invalid comment: " + problem, "Fix the field and post again.");
      if (state.delay) await new Promise((r) => setTimeout(r, state.delay));
      const drop = state.drop;
      state.drop = null;
      if (drop === "before") return cut(res, 201);
      const old = state.comments.find((c) => c.id === input.id);
      if (old) {
        const same = ["parent", "name", "text", "page", "screenshot"].every((k) => old[k] === input[k]) &&
          JSON.stringify(old.anchor) === JSON.stringify(input.anchor);
        if (!same) return fail(409, "comment id already used", "Use a new id.");
        return send(200, old);
      }
      if (input.screenshot && state.comments.some((c) => c.screenshot === input.screenshot)) {
        return fail(409, "comment id already used", "Use a new id.");
      }
      const stored = add(state, input, "visitor");
      if (drop === "after") return cut(res, 201);
      return send(201, stored);
    }
    const page = path.startsWith(`/${TOKEN}/`) && path.slice(TOKEN.length + 2).split("?")[0];
    if (path === "/plain.html") {
      res.writeHead(200, { "Content-Type": "text/html; charset=utf-8" });
      return res.end(PAGES["second.html"] + TAG);
    }
    if (page !== false) {
      if (req.headers.authorization !== auth) {
        res.writeHead(401, { "WWW-Authenticate": 'Basic realm="release"' });
        return res.end();
      }
      const content = PAGES[page === "index.html" ? "" : page === "push/reports" ? "push.html" : page];
      if (content !== undefined) {
        res.writeHead(200, { "Content-Type": "text/html; charset=utf-8", "Referrer-Policy": "no-referrer" });
        return res.end(content + TAG);
      }
    }
    fail(404, "not found", "Check the address.");
  });
  await new Promise((r) => server.listen(0, "127.0.0.1", r));
  const origin = `http://127.0.0.1:${server.address().port}`;
  return {
    state, origin, url: (page = "") => `${origin}/${TOKEN}/${page}`,
    add: (over) => add(state, { id: newId(), name: "Ada", text: "Hello", page: "", ...over }, over.author || "visitor"),
    change: (fn) => { fn(state.comments); state.version++; },
    posts: () => state.requests.filter((r) => r.method === "POST" && r.path.endsWith("/_fserver-comments")).map((r) => JSON.parse(r.body)),
    gets: () => state.requests.filter((r) => r.method === "GET" && r.path.endsWith("/_fserver-comments")),
    close: () => { server.closeAllConnections(); return new Promise((r) => server.close(r)); },
  };
}

// cut sends half an answer and drops the connection.
function cut(res, status) {
  res.writeHead(status, { "Content-Type": "application/json", "Content-Length": "500" });
  res.write('{"id":');
  setTimeout(() => res.socket.destroy(), 20);
}

function add(state, input, author) {
  const stored = { ...input, author, created_at: "2026-01-02T10:00:00Z", version: "2026-01-02T03:04:05Z" };
  delete stored.resolved;
  if (input.resolved) stored.resolved = true;
  state.comments.push(stored);
  state.version++;
  return stored;
}

// invalid mirrors the strict decoder: unknown fields and bad values refused.
function invalid(c, state) {
  const only = (o, keys) => o && typeof o === "object" && !Array.isArray(o) && Object.keys(o).every((k) => keys.includes(k));
  const str = (v, min, max) => typeof v === "string" && v.length >= min && v.length <= max && !/(?![\n\t])\p{Cc}/u.test(v);
  if (!only(c, ["id", "parent", "name", "text", "page", "anchor", "viewport", "screenshot"])) return "fields";
  if (!ID.test(c.id)) return "id";
  if (!str(c.name, 1, 80) || /\p{Cc}/u.test(c.name)) return "name";
  if (!str(c.text, 1, 4000)) return "text";
  if (typeof c.page !== "string" || Buffer.byteLength(c.page) > 1024) return "page";
  if ("parent" in c) {
    if (!state.comments.some((o) => o.id === c.parent && !o.parent)) return "parent";
    if ("anchor" in c || "viewport" in c) return "reply with a place";
  }
  if ("anchor" in c) {
    const a = c.anchor;
    if (!only(a, ["selector", "quote", "x", "y"])) return "anchor";
    if (typeof a.selector !== "string" || Buffer.byteLength(a.selector) > 512) return "selector";
    if (typeof a.quote !== "string" || [...a.quote].length > 200 || /\p{Cc}/u.test(a.quote)) return "quote";
    if (![a.x, a.y].every((v) => typeof v === "number" && v >= 0 && v <= 1)) return "position";
  }
  if ("viewport" in c && !(only(c.viewport, ["w", "h"]) && Number.isInteger(c.viewport.w) && Number.isInteger(c.viewport.h))) return "viewport";
  if ("screenshot" in c && !state.shots.has(c.screenshot)) return "screenshot";
  return "";
}

// ---- browser helpers ----

let browser;

// open gives a case its own server and browser context, checks at the end that
// nothing was logged and nothing outside the contract was requested.
async function withSite(fn) {
  const site = await startSite();
  const contexts = [];
  const errors = [];
  const outside = [];
  const allowed = [];
  const open = async (page = "", { phone = 0, scheme = "light", clock = false, on = site, init, password } = {}) => {
    const context = await browser.newContext({
      httpCredentials: { username: "viewer", password: password || site.state.password }, colorScheme: scheme,
      reducedMotion: "reduce",
      ...(phone ? { viewport: { width: phone, height: 720 }, screen: { width: phone, height: 720 }, isMobile: true, hasTouch: true, deviceScaleFactor: 2 }
        : { viewport: { width: 1000, height: 700 } }),
    });
    contexts.push(context);
    context.setDefaultTimeout(8000);
    const tab = await context.newPage();
    tab.on("pageerror", (e) => errors.push(String(e)));
    tab.on("console", (m) => { if (m.type() === "error") errors.push(m.text()); });
    tab.on("request", (r) => {
      const u = new URL(r.url());
      const rest = u.pathname.slice(TOKEN.length + 2);
      const api = /^_fserver-comments(\/screenshots(\/[A-Za-z0-9_-]{22})?)?$/.test(rest);
      const known = u.pathname === "/_fserver-comments.js" || u.pathname === "/plain.html" || u.pathname === "/favicon.ico" ||
        (u.pathname.startsWith(`/${TOKEN}/`) && !u.search && (api || rest === "" || rest === "index.html" || rest === "push/reports" || rest in PAGES));
      if (u.origin !== on.origin || !known) outside.push(r.method() + " " + r.url());
    });
    if (init) await tab.addInitScript(init);
    if (clock) await tab.clock.install();
    await tab.goto(on.url(page));
    return tab;
  };
  try {
    await fn({ site, open, expectStatus: (...codes) => allowed.push(...codes) });
    const unexpected = errors.filter((e) => !allowed.some((code) =>
      code === "cut" ? e.includes("ERR_CONTENT_LENGTH_MISMATCH") : e.includes(`status of ${code} `)));
    assert.deepEqual(unexpected, [], "no console or page errors");
    assert.deepEqual(outside, [], "no request outside the contract");
  } finally {
    for (const c of contexts) await c.close();
    await site.close();
  }
}

const button = (page, name) => page.getByRole("button", { name, exact: true });
const commentButton = (page) => page.getByRole("button", { name: /^Comment(, \d+ open)?$/ });
const pin = (page, n) => page.getByRole("button", { name: new RegExp(`^Comment ${n} by `) });
const sheet = (page) => page.getByRole("dialog");
const nameField = (page) => sheet(page).getByLabel("Your name");
const textField = (page) => sheet(page).getByRole("textbox", { name: /^(Comment|Reply)$/ });
const until = async (check, what, limit = 8000) => {
  const end = Date.now() + limit;
  while (!(await check())) {
    if (Date.now() > end) throw new Error("timed out waiting for " + what);
    await new Promise((r) => setTimeout(r, 25));
  }
};
const seen = (locator) => locator.first().waitFor({ state: "visible" });
const gone = (locator) => locator.first().waitFor({ state: "hidden" });
// ready waits for the script to have drawn itself and read the comments.
async function ready(page, site, gets = 1) {
  await seen(commentButton(page));
  await until(() => site.gets().length >= gets, "the first list");
}

// commentOn enters comment mode and clicks a page element at its middle.
async function commentOn(page, selector, touch = false) {
  await commentButton(page)[touch ? "tap" : "click"]();
  await seen(page.getByText("Click anywhere to comment"));
  const box = await page.locator(selector).boundingBox();
  const x = box.x + box.width / 2, y = box.y + box.height / 2;
  if (touch) await page.touchscreen.tap(x, y); else await page.mouse.click(x, y);
  await seen(nameField(page));
}
async function fill(page, name, text) {
  await nameField(page).fill(name);
  await textField(page).fill(text);
}
async function post(page, selector, name, text) {
  await commentOn(page, selector);
  await fill(page, name, text);
  await button(page, "Post").click();
  await seen(sheet(page).getByText(text));
}
// near checks that a pin's lower left corner sits on an element.
async function near(page, n, selector) {
  await until(async () => {
    const p = await pin(page, n).boundingBox();
    const e = await page.locator(selector).boundingBox();
    return p && e && p.x >= e.x - 2 && p.x <= e.x + e.width + 2 && p.y + p.height >= e.y - 2 && p.y + p.height <= e.y + e.height + 2;
  }, `pin ${n} on ${selector}`);
}

// png builds an RGB image; noise makes it hard to compress.
function png(width, height, noise = false) {
  const table = Array.from({ length: 256 }, (_, n) => { for (let k = 0; k < 8; k++) n = n & 1 ? 0xedb88320 ^ (n >>> 1) : n >>> 1; return n >>> 0; });
  const crc = (b) => { let c = 0xffffffff; for (const x of b) c = table[(c ^ x) & 255] ^ (c >>> 8); return (c ^ 0xffffffff) >>> 0; };
  const chunk = (type, data) => {
    const head = Buffer.alloc(4), tail = Buffer.alloc(4), typed = Buffer.concat([Buffer.from(type), data]);
    head.writeUInt32BE(data.length);
    tail.writeUInt32BE(crc(typed));
    return Buffer.concat([head, typed, tail]);
  };
  const ihdr = Buffer.alloc(13);
  ihdr.writeUInt32BE(width, 0);
  ihdr.writeUInt32BE(height, 4);
  ihdr[8] = 8;
  ihdr[9] = 2;
  const raw = noise ? randomBytes(height * (width * 3 + 1)) : Buffer.alloc(height * (width * 3 + 1), 0x88);
  for (let y = 0; y < height; y++) raw[y * (width * 3 + 1)] = 0;
  return Buffer.concat([Buffer.from("89504e470d0a1a0a", "hex"), chunk("IHDR", ihdr), chunk("IDAT", deflateSync(raw, { level: 1 })), chunk("IEND", Buffer.alloc(0))]);
}
const attach = (page, name, mimeType, buffer) => sheet(page).locator("input[type=file]").setInputFiles({ name, mimeType, buffer });
const previewCanvas = (page) => sheet(page).getByRole("img", { name: "Screenshot preview" });

// phoneFit is expectPhoneFit for the script's shadow root: nothing of ours
// outside the frame, no sideways scroll we caused, 44px controls, 16px fields.
async function phoneFit(page, state) {
  await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
  const problems = await page.evaluate(({ TOUCH, INPUT_FONT }) => {
    const out = [];
    const host = document.querySelector("fserver-comments");
    const width = document.documentElement.clientWidth;
    const k = Math.max(1, innerWidth / screen.width);
    const name = (n) => n.tagName.toLowerCase() + "." + n.className + ' "' + (n.getAttribute("aria-label") || n.textContent).trim().slice(0, 30) + '"';
    const shown = (n) => {
      for (let x = n; x; x = x.parentElement) if (x.hidden || getComputedStyle(x).display === "none") return false;
      return n.getBoundingClientRect().width > 1;
    };
    const elements = [...host.shadowRoot.querySelectorAll("*")].filter((n) => n.tagName !== "STYLE" && shown(n));
    if (elements.length === 0) out.push("nothing is shown");
    for (const n of elements) {
      const r = n.getBoundingClientRect();
      // A page shrunk to fit a phone rounds its width, by up to a layout pixel.
      if (r.left < -0.5 || r.right > width + 1.5) out.push(`${name(n)} is outside the frame (${Math.round(r.left)}..${Math.round(r.right)} of ${width})`);
      if (n.matches("button, textarea, input:not([type=file]), a.btn") && (r.width < TOUCH * k - 1 || r.height < TOUCH * k - 1)) {
        out.push(`${name(n)} is ${Math.round(r.width / k)}x${Math.round(r.height / k)}, below the tap target`);
      }
      if (n.matches("textarea, input:not([type=file])") && parseFloat(getComputedStyle(n).fontSize) < INPUT_FONT) out.push(name(n) + " has a small font");
      if (n.matches(".body, .sheet, .bar, .notice") && n.scrollWidth > n.clientWidth + 1) out.push(name(n) + " scrolls sideways");
    }
    const bar = elements.find((n) => n.matches(".sheet"));
    if (bar) {
      const r = bar.getBoundingClientRect();
      if (r.top < -0.5 || r.bottom > innerHeight + 0.5) out.push(`the sheet is off screen (${r.top}..${r.bottom} of ${innerHeight})`);
    }
    return out;
  }, { TOUCH, INPUT_FONT });
  assert.deepEqual(problems, [], `${state} at ${page.viewportSize().width}px`);
}
const shoot = async (page, name) => { if (SHOTS) await page.screenshot({ path: join(SHOTS, name + ".png") }); };

const fakeCapture = () => {
  navigator.mediaDevices.getDisplayMedia = async (options) => {
    window.__options = options;
    window.__hidden = getComputedStyle(document.querySelector("fserver-comments")).visibility;
    if (window.__refuse) throw new DOMException("no", "NotAllowedError");
    const canvas = document.createElement("canvas");
    canvas.width = 800;
    canvas.height = 500;
    const g = canvas.getContext("2d");
    const draw = () => { g.fillStyle = "#c33"; g.fillRect(0, 0, 800, 500); g.fillStyle = "#fff"; g.fillRect(40, 40, 300, 60); };
    draw();
    const timer = setInterval(draw, 30);
    const stream = canvas.captureStream();
    stream.addTrack(stream.getVideoTracks()[0].clone());
    window.__tracks = stream.getTracks();
    setTimeout(() => clearInterval(timer), 3000);
    return stream;
  };
};

// slowImages makes reading an attached file wait until window.__release(), and
// counts the bitmaps the script has not closed.
const slowImages = () => {
  const make = window.createImageBitmap.bind(window);
  window.__open = 0;
  window.__waiting = [];
  window.createImageBitmap = async (source) => {
    if (window.__slow && source instanceof File) await new Promise((r) => window.__waiting.push(r));
    const bitmap = await make(source);
    const close = bitmap.close.bind(bitmap);
    window.__open++;
    bitmap.close = () => { window.__open--; close(); };
    return bitmap;
  };
};
const gate = () => { let release; const held = new Promise((r) => { release = r; }); return { held, release }; };

// ---- cases ----

const cases = {
  "a click in comment mode pins a comment and never reaches the page": () => withSite(async ({ site, open }) => {
    const page = await open();
    await ready(page, site);
    await page.locator("#buy").click();
    assert.ok((await page.evaluate(() => window.__clicks)).includes("button click"), "outside comment mode the page works");
    await commentButton(page).click();
    await page.evaluate(() => { window.__clicks = []; });
    const buy = await page.locator("#buy").boundingBox();
    await page.mouse.click(buy.x + buy.width / 2, buy.y + buy.height / 2);
    await seen(nameField(page));
    assert.deepEqual(await page.evaluate(() => window.__clicks), [], "the page saw nothing of the picking click");
    await fill(page, "Grace", "Make this button bigger");
    await page.keyboard.press("a");
    assert.deepEqual(await page.evaluate(() => window.__clicks.filter((c) => !c.startsWith("capture"))), [], "typing does not reach page shortcuts");
    await textField(page).fill("Make this button bigger");
    await button(page, "Post").click();
    await seen(sheet(page).getByRole("heading", { name: "Comment 1" }));
    const [sent] = site.posts();
    assert.match(sent.id, ID);
    assert.equal(sent.name, "Grace");
    assert.equal(sent.page, "");
    assert.equal(sent.anchor.selector, "#buy");
    assert.equal(sent.anchor.quote, "Order now");
    assert.ok(Math.abs(sent.anchor.x - 0.5) < 0.05 && Math.abs(sent.anchor.y - 0.5) < 0.1);
    assert.deepEqual(sent.viewport, { w: 1000, h: 700 });
    await near(page, 1, "#buy");
    await button(page, "Close comments").click();
    await seen(button(page, "Comment, 1 open"));
    await page.evaluate(() => { window.__clicks = []; });
    await page.locator("#intro").click();
    assert.ok((await page.evaluate(() => window.__clicks)).includes("document click"), "comment mode ended");
    await page.reload();
    await ready(page, site, 2);
    await near(page, 1, "#buy");
    await commentOn(page, "#intro");
    assert.equal(await nameField(page).inputValue(), "Grace", "the name is remembered");
    assert.equal(await page.evaluate(() => Object.keys(window).filter((k) => /fserver/i.test(k)).length), 0, "the guard is not enumerable");
    assert.equal(await page.evaluate(() => typeof window.__fserverComments), "boolean");
  }),

  "threads, replies, resolved comments, other pages and markup shown as text": () => withSite(async ({ site, open }) => {
    const evil = "<img src=x onerror=\"window.__ran=1\"><script>window.__ran=2</script>";
    const first = site.add({ name: evil, text: evil, anchor: { selector: "#intro", quote: "We suggest a calmer front page with one clear action.", x: 0.2, y: 0.5 } });
    site.add({ parent: first.id, name: "Claude", text: "Changed in the next version.", author: "agent" });
    site.add({ name: "Old", text: "Already handled", resolved: true });
    site.add({ name: "Lin", text: "On the other page", page: "second.html" });
    site.add({ name: "Eve", text: "A page that tries to leave", page: "../../elsewhere" });
    const page = await open();
    await ready(page, site);
    await seen(button(page, "Comment, 3 open"));
    await pin(page, 1).click();
    await seen(sheet(page).getByText("Changed in the next version."));
    assert.equal(await sheet(page).getByText(evil).count(), 2, "name and text are shown as typed");
    await seen(sheet(page).getByText("Agent", { exact: true }));
    await fill(page, "Grace", "Thanks, looks right");
    await button(page, "Post").click();
    await seen(sheet(page).getByText("Thanks, looks right"));
    const reply = site.posts()[0];
    assert.equal(reply.parent, first.id);
    assert.deepEqual(Object.keys(reply).sort(), ["id", "name", "page", "parent", "text"]);
    assert.equal(await textField(page).inputValue(), "", "the reply field is empty again");
    assert.equal(await page.getByRole("button", { name: /resolve|delete/i }).count(), 0, "visitors get no moderation");
    await button(page, "Back").click();
    await seen(sheet(page).getByText("Names are typed by visitors and are not verified."));
    assert.equal(await sheet(page).getByText("Already handled").count(), 0, "resolved ones are behind a toggle");
    await button(page, "Show resolved (1)").click();
    await seen(sheet(page).getByText("Already handled"));
    assert.equal(await button(page, "Hide resolved (1)").getAttribute("aria-expanded"), "true");
    assert.equal(await sheet(page).getByRole("link").count(), 1, "no link for a page outside the release");
    await sheet(page).getByRole("link", { name: "Go to second.html" }).click();
    await page.waitForURL(site.url("second.html"));
    await seen(button(page, "Comment, 3 open"));
    assert.equal(await pin(page, 1).count(), 0, "pins belong to their page");
    assert.equal(await page.evaluate(() => window.__ran), undefined);
    // index.html and the folder are the same page.
    await page.goto(site.url("index.html"));
    await seen(pin(page, 1));
    assert.equal(await page.evaluate(() => window.__ran), undefined);
  }),

  "a retry after a dropped answer sends the same id and does not post twice": () => withSite(async ({ site, open, expectStatus }) => {
    expectStatus("cut", 409);
    const page = await open();
    await ready(page, site);
    for (const when of ["before", "after"]) {
      site.state.drop = when;
      const before = site.posts().length;
      await commentOn(page, "#intro");
      await fill(page, "Ada", "Dropped " + when);
      await button(page, "Post").click();
      await seen(sheet(page).getByRole("alert").getByText("Could not reach the server. Your text is kept."));
      assert.equal(await textField(page).inputValue(), "Dropped " + when);
      await button(page, "Retry").click();
      await seen(sheet(page).getByRole("heading", { name: /^Comment \d/ }));
      const sent = site.posts().slice(before);
      assert.equal(sent.length, 2);
      assert.equal(sent[0].id, sent[1].id);
      assert.equal(site.state.comments.filter((c) => c.text === "Dropped " + when).length, 1);
      await button(page, "Close comments").click();
    }
    // Changing the text after the server stored it gives a new id, not a loss.
    site.state.drop = "after";
    await commentOn(page, "#intro");
    await fill(page, "Ada", "First wording");
    await button(page, "Post").click();
    await button(page, "Retry").waitFor();
    await textField(page).fill("Second wording");
    await button(page, "Retry").click();
    await seen(sheet(page).getByText("An earlier version of this comment was already saved."));
    await button(page, "Retry").click();
    await seen(sheet(page).getByRole("heading", { name: /^Comment \d/ }));
    assert.equal(site.state.comments.filter((c) => c.text.endsWith("wording")).length, 2);
    // The stored one has the screenshot, so the new one uploads its own.
    await button(page, "Close comments").click();
    site.state.drop = "after";
    await commentOn(page, "#intro");
    await fill(page, "Ada", "First picture");
    await attach(page, "a.png", "image/png", png(40, 30));
    await seen(previewCanvas(page));
    await button(page, "Post").click();
    await button(page, "Retry").waitFor();
    await textField(page).fill("Second picture");
    await button(page, "Retry").click();
    await seen(sheet(page).getByText("An earlier version of this comment was already saved."));
    await button(page, "Retry").click();
    await seen(sheet(page).getByRole("heading", { name: /^Comment \d/ }));
    const pictures = site.state.comments.filter((c) => c.text.endsWith("picture")).map((c) => c.screenshot);
    assert.equal(pictures.length, 2);
    assert.ok(pictures[0] && pictures[1] && pictures[0] !== pictures[1]);
  }),

  "control characters in the page and in pasted text do not stop a post": () => withSite(async ({ site, open }) => {
    const page = await open();
    await ready(page, site);
    await page.evaluate(() => { document.querySelector("#intro").textContent = "A\u0002 calm\u000b page"; });
    await commentOn(page, "#intro");
    await fill(page, "A\u0007da\tLovelace", "One\u000b line\nand\u0000 two");
    await button(page, "Post").click();
    await seen(sheet(page).getByRole("heading", { name: "Comment 1" }));
    const [sent] = site.posts();
    assert.deepEqual([sent.name, sent.text, sent.anchor.quote], ["Ada Lovelace", "One line\nand two", "A calm page"]);
    await button(page, "Close comments").click();
    await seen(pin(page, 1));
  }),

  "a retry sends the same body though the window changed, and a repeated reply is a new one": () => withSite(async ({ site, open, expectStatus }) => {
    expectStatus("cut");
    const page = await open();
    await ready(page, site);
    await commentOn(page, "#intro");
    await fill(page, "Ada", "Resized before the retry");
    await attach(page, "a.png", "image/png", png(40, 30));
    await seen(previewCanvas(page));
    site.state.drop = "after";
    await button(page, "Post").click();
    await button(page, "Retry").waitFor();
    await page.setViewportSize({ width: 800, height: 600 });
    await button(page, "Retry").click();
    await seen(sheet(page).getByRole("heading", { name: "Comment 1" }));
    const [first, second] = site.posts();
    assert.deepEqual(second, first);
    assert.equal(site.state.comments.length, 1);
    assert.equal(site.state.shots.size, 1, "the image was stored once");
    // The same words again, as a second reply, are not taken for a retry.
    for (const count of [2, 3]) {
      await textField(page).fill("+1");
      await button(page, "Post").click();
      await until(() => site.posts().length === count + 1 && site.state.comments.length === count, "reply " + count);
      await until(async () => (await textField(page).inputValue()) === "", "the empty field");
    }
  }),

  "nothing being sent can change while posting": () => withSite(async ({ site, open }) => {
    const page = await open("", { init: fakeCapture });
    await ready(page, site);
    await commentOn(page, "#intro");
    await fill(page, "Ada", "Hold on");
    await attach(page, "a.png", "image/png", png(40, 30));
    await seen(previewCanvas(page));
    const { held, release } = gate();
    site.state.hold.shot = held;
    await button(page, "Post").click();
    await seen(button(page, "Posting…"));
    for (const name of ["Attach image", "Capture this tab", "Remove screenshot", "Change place", "Cancel"]) {
      assert.equal(await button(page, name).isDisabled(), true, name);
    }
    assert.equal(await sheet(page).locator("input[type=file]").isDisabled(), true);
    release();
    await seen(sheet(page).getByRole("heading", { name: "Comment 1" }));
    assert.ok(site.posts()[0].screenshot);
  }),

  "nothing is posted while an image is prepared, and only the latest one counts": () => withSite(async ({ site, open }) => {
    const page = await open("", { init: slowImages });
    await ready(page, site);
    await commentOn(page, "#intro");
    await fill(page, "Ada", "With a picture");
    const preparing = sheet(page).getByText("Preparing the image…");
    const waiting = (n) => until(() => page.evaluate((c) => window.__waiting.length === c, n), n + " reads");
    const finish = (i) => page.evaluate((n) => window.__waiting[n](), i);
    const size = () => previewCanvas(page).evaluate((c) => c.width);
    await page.evaluate(() => { window.__slow = true; });
    await attach(page, "old.png", "image/png", png(40, 30));
    await waiting(1);
    await seen(preparing);
    await shoot(page, "desktop-preparing");
    assert.equal(await button(page, "Post").isDisabled(), true);
    await textField(page).press("Control+Enter");
    await nameField(page).press("Enter");
    assert.equal(site.posts().length, 0);
    // A newer choice wins, also when the older one is read last.
    await attach(page, "new.png", "image/png", png(50, 30));
    await waiting(2);
    await finish(1);
    await seen(previewCanvas(page));
    await gone(preparing);
    await finish(0);
    await until(() => page.evaluate(() => window.__open === 0), "every bitmap to be closed");
    assert.equal(await size(), 50);
    // A removal wins too.
    await attach(page, "third.png", "image/png", png(60, 30));
    await waiting(3);
    await button(page, "Remove screenshot").click();
    await gone(preparing);
    await finish(2);
    await until(() => page.evaluate(() => window.__open === 0), "every bitmap to be closed");
    assert.equal(await previewCanvas(page).count(), 0);
    // And a cancel: the next comment starts without it.
    await attach(page, "fourth.png", "image/png", png(70, 30));
    await waiting(4);
    await button(page, "Cancel").click();
    await finish(3);
    await commentOn(page, "#intro");
    assert.equal(await previewCanvas(page).count(), 0);
    assert.equal(await button(page, "Post").isDisabled(), false);
    assert.equal(site.posts().length, 0);
  }),

  "Escape and Close keep a written comment, Cancel drops it": () => withSite(async ({ site, open }) => {
    const page = await open();
    await ready(page, site);
    const bar = page.getByRole("region", { name: "Comment mode" });
    await commentOn(page, "#intro");
    await fill(page, "Ada", "Not finished yet");
    await textField(page).press("Escape");
    await gone(sheet(page));
    await commentButton(page).click();
    assert.equal(await textField(page).inputValue(), "Not finished yet");
    assert.equal(await bar.isVisible(), false);
    await button(page, "Close comments").click();
    await button(page, "All comments").click();
    await button(page, "Add comment").click();
    assert.equal(await textField(page).inputValue(), "Not finished yet");
    // Another spot, and back again without choosing one.
    await button(page, "Change place").click();
    await seen(bar);
    await page.keyboard.press("Escape");
    assert.equal(await textField(page).inputValue(), "Not finished yet");
    await button(page, "Change place").click();
    const buy = await page.locator("#buy").boundingBox();
    await page.mouse.click(buy.x + buy.width / 2, buy.y + buy.height / 2);
    await seen(textField(page));
    assert.equal(await textField(page).inputValue(), "Not finished yet");
    await button(page, "Post").click();
    await seen(sheet(page).getByRole("heading", { name: "Comment 1" }));
    assert.equal(site.posts()[0].anchor.selector, "#buy");
    await button(page, "Close comments").click();
    // Posted, so the next one starts fresh; so does one closed while empty.
    await commentOn(page, "#intro");
    await textField(page).press("Escape");
    await commentButton(page).click();
    await seen(bar);
    await button(bar, "Cancel").click();
    await gone(bar);
    assert.equal(await sheet(page).isVisible(), false);

    // A kept comment says so when the app has moved to another view.
    let gets = site.gets().length;
    for (const phone of [0, ...PHONES]) {
      const app = await open("push.html", { phone });
      await ready(app, site, ++gets);
      const press = (locator) => phone ? locator.tap() : locator.click();
      await commentOn(app, "#p", !!phone);
      await fill(app, "Ada", "About home");
      await press(button(app, "Close comments"));
      await press(app.locator("#next"));
      await press(commentButton(app));
      await seen(sheet(app).getByText("This comment is for push.html. Change place moves it here."));
      if (phone) await phoneFit(app, "a kept comment of another view");
      await shoot(app, `${phone || "desktop"}-kept-comment`);
      await app.close();
    }
  }),

  "many large screenshots are loaded one at a time and drawn small": () => withSite(async ({ site, open }) => {
    const root = site.add({ text: "Pictures", anchor: { selector: "#title", quote: "Autumn proposal", x: 0.1, y: 0.5 } });
    const store = (data) => { const id = newId(); site.state.shots.set(id, { type: "image/png", data }); return id; };
    const picture = png(1000, 800);
    site.add({ parent: root.id, screenshot: store(png(4096, 4096)) });
    for (let i = 0; i < 39; i++) site.add({ parent: root.id, screenshot: store(picture) });
    const page = await open("", { init: () => {
      // busy counts screenshots from the request until the bitmap is closed.
      window.__busy = 0;
      window.__most = 0;
      const ask = window.fetch.bind(window);
      window.fetch = (url, options) => {
        if (String(url).includes("/screenshots/")) window.__most = Math.max(window.__most, ++window.__busy);
        return ask(url, options);
      };
      const make = window.createImageBitmap.bind(window);
      window.createImageBitmap = async (source) => {
        const bitmap = await make(source);
        const close = bitmap.close.bind(bitmap);
        bitmap.close = () => { window.__busy--; close(); };
        return bitmap;
      };
    } });
    await ready(page, site);
    await pin(page, 1).click();
    const canvases = sheet(page).locator(".shot canvas");
    await until(async () => (await canvases.count()) === 40, "40 screenshots", 60000);
    assert.deepEqual(await page.evaluate(() => [window.__most, window.__busy]), [1, 0]);
    const largest = await canvases.evaluateAll((all) => all.reduce((m, c) => [Math.max(m[0], c.width), Math.max(m[1], c.height)], [0, 0]));
    const box = await sheet(page).locator(".shot .box").first().boundingBox();
    assert.ok(largest[0] <= 2 * box.width && largest[1] <= 2 * box.height, `${largest} for a box of ${box.width}x${box.height}`);
    assert.equal(await sheet(page).getByRole("link", { name: "Open full size" }).count(), 40);
  }),

  "a thousand comments on one spot are placed quickly and inside the window": () => withSite(async ({ site, open }) => {
    for (let i = 0; i < 1000; i++) site.add({ anchor: { selector: "#intro", quote: "We suggest a calmer front page with one clear action.", x: 1, y: 1 } });
    const page = await open("", { init: () => {
      const frame = window.requestAnimationFrame.bind(window);
      window.__passes = [];
      window.requestAnimationFrame = (fn) => frame((t) => {
        const start = performance.now();
        fn(t);
        window.__passes.push(performance.now() - start);
      });
    } });
    await ready(page, site);
    await until(() => page.evaluate(() => document.querySelector("fserver-comments").shadowRoot.querySelectorAll(".pin[aria-label]").length === 1000), "the pins");
    for (const [width, height] of [[1000, 700], [320, 480]]) {
      await page.evaluate(() => { window.__passes = []; });
      await page.setViewportSize({ width, height });
      // The best of three: a busy machine must not fail a quick pass.
      for (let n = 1; n <= 3; n++) {
        await page.evaluate(() => window.dispatchEvent(new Event("resize")));
        await until(() => page.evaluate((n) => window.__passes.length >= n, n), "a position pass", 30000);
      }
      const quickest = await page.evaluate(() => Math.min(...window.__passes));
      assert.ok(quickest < 500, `a pass took ${Math.round(quickest)} ms`);
      const outside = await page.evaluate(() => {
        const pins = [...document.querySelector("fserver-comments").shadowRoot.querySelectorAll(".pin[aria-label]")].filter((p) => !p.hidden);
        return [pins.length, pins.map((p) => p.getBoundingClientRect())
          .filter((r) => r.left < -0.5 || r.top < -0.5 || r.right > innerWidth + 0.5 || r.bottom > innerHeight + 0.5).length];
      });
      assert.ok(outside[0] > 0, "pins are shown");
      assert.equal(outside[1], 0, `pins outside ${width}x${height}`);
    }
  }),

  "an older poll answering late changes nothing": () => withSite(async ({ site, open, expectStatus }) => {
    expectStatus(409);
    site.add({ text: "First" });
    // The browser holds back a second request for the same address until the
    // first has answered, so the late answer is made in the page.
    const page = await open("", { clock: true, init: () => {
      const ask = window.fetch.bind(window);
      window.fetch = async (url, options) => {
        const hold = window.__hold && !options.method;
        if (hold) window.__hold = false;
        const res = await ask(url, options);
        if (hold) await new Promise((r) => { window.__release = r; });
        return res;
      };
    } });
    await ready(page, site);
    await seen(button(page, "Comment, 1 open"));
    await commentOn(page, "#intro");
    await fill(page, "Ada", "Mine");
    site.add({ text: "Second" });
    await page.evaluate(() => { window.__hold = true; });
    await page.clock.fastForward(30500);
    await until(() => page.evaluate(() => !!window.__release), "the slow poll");
    // A refused post asks for the list again while that one is still out.
    site.add({ text: "Third" });
    site.state.fail = { on: "post", status: 409, error: "comment id already used", hint: "Use a new id." };
    await button(page, "Post").click();
    await button(page, "Close comments").click();
    await seen(button(page, "Comment, 3 open"));
    await page.evaluate(() => window.__release());
    await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
    await page.clock.runFor(100);
    assert.equal(await button(page, "Comment, 3 open").count(), 1);
    await page.clock.fastForward(30500);
    await until(() => site.gets().length === 4, "the next poll");
    assert.equal(site.gets()[3].headers["if-none-match"], '"v4"', "the newer ETag is kept");
  }),

  "a late refusal of an older poll does not stop comments": () => withSite(async ({ site, open, expectStatus }) => {
    expectStatus(409);
    for (const status of [401, 404]) {
      const page = await open("", { clock: true, init: () => {
        const ask = window.fetch.bind(window);
        window.fetch = async (url, options) => {
          if (!window.__late || options.method) return ask(url, options);
          const status = window.__late;
          window.__late = 0;
          await new Promise((r) => { window.__release = r; });
          return new Response("{}", { status, headers: { "Content-Type": "application/json" } });
        };
      } });
      await ready(page, site);
      await commentOn(page, "#intro");
      await fill(page, "Ada", "Mine");
      await page.evaluate((s) => { window.__late = s; }, status);
      await page.clock.fastForward(30500);
      await until(() => page.evaluate(() => !!window.__release), "the slow poll");
      // A refused post asks for the list again while that one is still out.
      const asked = site.gets().length;
      site.state.fail = { on: "post", status: 409, error: "comment id already used", hint: "Use a new id." };
      await button(page, "Post").click();
      await until(() => site.gets().length > asked, "the newer poll");
      await page.evaluate(() => window.__release());
      await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
      await page.clock.runFor(100);
      assert.equal(await button(page, "Retry").isDisabled(), false, `stopped by a late ${status}`);
      await button(page, "Close comments").click();
      assert.equal(await commentButton(page).isDisabled(), false);
      await page.close();
    }
  }),

  "closing a thread stops loading its screenshots": () => withSite(async ({ site, open }) => {
    const root = site.add({ text: "Pictures", anchor: { selector: "#title", quote: "Autumn proposal", x: 0.1, y: 0.5 } });
    for (let i = 0; i < 10; i++) {
      const id = newId();
      site.state.shots.set(id, { type: "image/png", data: png(40, 30) });
      site.add({ parent: root.id, screenshot: id });
    }
    const page = await open("", { init: () => {
      const ask = window.fetch.bind(window);
      window.__asked = 0;
      window.fetch = async (url, options) => {
        if (String(url).includes("/screenshots/") && ++window.__asked === 1) await new Promise((r) => { window.__release = r; });
        return ask(url, options);
      };
    } });
    await ready(page, site);
    await pin(page, 1).click();
    await until(() => page.evaluate(() => !!window.__release), "the first screenshot");
    await button(page, "Close comments").click();
    await gone(sheet(page));
    await page.evaluate(() => window.__release());
    await page.waitForTimeout(500);
    assert.equal(await page.evaluate(() => window.__asked), 1, "loaded for a closed thread");
    await pin(page, 1).click();
    await until(async () => (await sheet(page).locator(".shot canvas").count()) === 10, "the screenshots", 30000);
  }),

  "a form next to its place becomes a bottom sheet when the window gets narrow": () => withSite(async ({ site, open }) => {
    const page = await open();
    await ready(page, site);
    await page.setViewportSize({ width: 900, height: 700 });
    await commentOn(page, "#intro");
    await fill(page, "Ada", "Turned");
    await page.setViewportSize({ width: 320, height: 640 });
    await until(async () => {
      const box = await sheet(page).boundingBox();
      return box.x >= 0 && box.x + box.width <= 320 && Math.abs(box.y + box.height - 640) < 2;
    }, "the bottom sheet");
    assert.equal(await textField(page).inputValue(), "Turned");
  }),

  "two visitors posting at once both keep their comment": () => withSite(async ({ site, open }) => {
    site.state.delay = 300;
    const a = await open("", { clock: true });
    const b = await open("", { clock: true });
    await ready(a, site);
    await ready(b, site, 2);
    await commentOn(a, "#title");
    await fill(a, "Ann", "From Ann");
    await commentOn(b, "#intro");
    await fill(b, "Bob", "From Bob");
    await Promise.all([button(a, "Post").click(), button(b, "Post").click()]);
    await seen(sheet(a).getByText("From Ann"));
    await seen(sheet(b).getByText("From Bob"));
    assert.equal(site.state.comments.length, 2);
    for (const page of [a, b]) {
      await page.clock.fastForward(30000);
      await seen(button(page, "Close comments"));
      await button(page, "Close comments").click();
      await seen(button(page, "Comment, 2 open"));
    }
  }),

  "polls every 30 seconds while visible, with the ETag, and keeps a reply being typed": () => withSite(async ({ site, open }) => {
    const root = site.add({ anchor: { selector: "#title", quote: "Autumn proposal", x: 0.1, y: 0.5 } });
    const page = await open("", { clock: true });
    await ready(page, site);
    assert.equal(site.gets()[0].headers["if-none-match"], undefined);
    await seen(pin(page, 1));
    await pin(page, 1).click();
    await fill(page, "Grace", "Half a rep");
    await page.clock.fastForward(29000);
    assert.equal(site.gets().length, 1);
    await page.clock.fastForward(1500);
    await until(() => site.gets().length === 2, "the second poll");
    assert.equal(site.gets()[1].headers["if-none-match"], '"v2"', "an unchanged list is asked for with its ETag");
    await seen(sheet(page).getByText("Hello"));
    site.add({ parent: root.id, name: "Lin", text: "Another visitor replied" });
    await page.clock.fastForward(30500);
    await seen(sheet(page).getByText("Another visitor replied"));
    assert.equal(await textField(page).inputValue(), "Half a rep");
    const hide = (state) => page.evaluate((s) => {
      Object.defineProperty(document, "visibilityState", { configurable: true, get: () => s });
      document.dispatchEvent(new Event("visibilitychange"));
    }, state);
    await hide("hidden");
    const count = site.gets().length;
    await page.clock.fastForward(120000);
    assert.equal(site.gets().length, count, "nothing is asked while hidden");
    site.add({ name: "Late", text: "While you were away" });
    await hide("visible");
    await until(() => site.gets().length === count + 1, "a poll on return");
  }),

  "a sign-in further down is widened to the release once, and never after comments loaded": () => withSite(async ({ site, open, expectStatus }) => {
    expectStatus(401);
    // With the password: the browser may first try each request without it.
    const knocks = () => site.state.requests.filter((r) => r.method === "HEAD" && r.headers.authorization).length;
    site.add({ name: "Ada", text: "Already here" });
    site.state.deep = true;
    const page = await open("", { clock: true });
    await seen(commentButton(page).getByText("1"));
    assert.equal(knocks(), 1);
    assert.equal(await commentButton(page).isDisabled(), false);

    site.state.password = "a new one";
    await page.clock.fastForward(30500);
    await seen(page.getByRole("status").getByText("The password has changed. Reload the page."));
    assert.equal(knocks(), 1, "a password that changed later asks for nothing");

    // Refused even after asking: one try, then the plain message.
    site.state.deep = "for good";
    const refused = await open("", { clock: true });
    await seen(refused.getByRole("status").getByText("The password has changed. Reload the page."));
    await refused.clock.fastForward(90000);
    assert.equal(knocks(), 2);
  }),

  "a changed password and comments turned off stop the polling with a plain message": () => withSite(async ({ site, open, expectStatus }) => {
    expectStatus(401, 404);
    const page = await open("", { clock: true });
    await ready(page, site);
    await commentOn(page, "#intro");
    await fill(page, "Ada", "Unsent words");
    site.state.password = "a new one";
    await page.clock.fastForward(30500);
    await seen(sheet(page).getByText("The password has changed. Reload the page."));
    assert.equal(await button(page, "Post").isDisabled(), true);
    assert.equal(await textField(page).inputValue(), "Unsent words");
    await button(page, "Cancel").click();
    await seen(page.getByRole("status").getByText("The password has changed. Reload the page."));
    assert.equal(await commentButton(page).isDisabled(), true);
    const count = site.gets().length;
    await page.clock.fastForward(90000);
    assert.equal(site.gets().length, count);

    site.state.password = "correct horse";
    const off = await open("", { clock: true });
    await ready(off, site, count + 1);
    site.state.fail = { on: "get", status: 404, error: "comments not available", hint: "Nothing to retry." };
    await off.clock.fastForward(30500);
    await seen(off.getByText("Comments are not available."));
    const after = site.gets().length;
    await off.clock.fastForward(90000);
    assert.equal(site.gets().length, after);

    const posting = await open();
    await ready(posting, site, after + 1);
    await commentOn(posting, "#intro");
    await fill(posting, "Ada", "Too late");
    site.state.fail = { on: "post", status: 404, error: "comments not available", hint: "Nothing to retry." };
    await button(posting, "Post").click();
    await seen(sheet(posting).getByRole("alert"));
  }),

  "server refusals show their error and hint as text and keep what was typed": () => withSite(async ({ site, open, expectStatus }) => {
    expectStatus(429, 413, 400, 507, 422);
    const page = await open();
    await ready(page, site);
    await commentOn(page, "#intro");
    await button(page, "Post").click();
    await seen(sheet(page).getByRole("alert").getByText("Enter your name."));
    await nameField(page).fill("Ada");
    await button(page, "Post").click();
    await seen(sheet(page).getByRole("alert").getByText("Write a comment."));
    assert.equal(site.posts().length, 0);
    await textField(page).fill("Keep me");
    const refuse = async (on, status, error, hint, shown) => {
      site.state.fail = { on, status, error, hint };
      await sheet(page).getByRole("button", { name: /^(Post|Retry)$/ }).click();
      await seen(sheet(page).getByRole("alert").getByText(shown));
      assert.equal(await textField(page).inputValue(), "Keep me");
    };
    await refuse("post", 429, "slow down", "Wait.", "Too many requests. Your text is kept: try again shortly.");
    await refuse("post", 413, "comment too large", "Shorten the <b>text</b>.", "Shorten the <b>text</b>.");
    await seen(sheet(page).getByRole("alert").getByText("comment too large"));
    await refuse("post", 507, "comment storage is full", "Tell the owner.", "Tell the owner.");
    await attach(page, "a.png", "image/png", png(40, 30));
    await seen(previewCanvas(page));
    await refuse("shot", 413, "screenshot too large", "Attach a smaller one.", "Attach a smaller one.");
    await refuse("shot", 422, "not a usable image", "Attach another.", "not a usable image");
    await button(page, "Retry").click();
    await seen(sheet(page).getByRole("heading", { name: "Comment 1" }));
    const ids = new Set(site.posts().map((p) => p.id));
    assert.equal(ids.size, 1, "every attempt used the same id");
  }),

  "a pin follows its element when the page changed, and says when it is gone": () => withSite(async ({ site, open }) => {
    const at = (selector, quote) => ({ anchor: { selector, quote, x: 0.1, y: 0.5 } });
    site.add({ text: "moved", ...at("body > div:nth-of-type(9) > p:nth-of-type(1)", "Six weeks from the first sketch to launch.") });
    site.add({ text: "reworded", ...at("#intro", "The old introduction.") });
    site.add({ text: "removed", ...at("#nothing-here", "A section that was deleted.") });
    site.add({ text: "bad selector", ...at(">>> not css", "Forty euros a month, billed yearly.") });
    site.add({ text: "no quote", ...at("#title", "") });
    const page = await open();
    await ready(page, site);
    await near(page, 1, ".card >> nth=1 >> p");
    await near(page, 4, ".card >> nth=0 >> p");
    await near(page, 5, "#title");
    assert.equal(await pin(page, 2).count() + await pin(page, 3).count(), 0);
    await button(page, "All comments").click();
    const unplaced = sheet(page).getByRole("list", { name: "Unplaced" });
    assert.equal(await unplaced.getByRole("listitem").count(), 2);
    await seen(unplaced.getByText("2. reworded"));
    // The page changes: the text returns, another part goes, content moves down.
    await page.evaluate(() => {
      document.getElementById("intro").textContent = "The old introduction.";
      document.getElementById("title").remove();
      document.body.insertAdjacentHTML("afterbegin", "<div style='height:120px'>New banner</div>");
    });
    await until(async () => (await unplaced.getByText("5. no quote").count()) === 1 && (await unplaced.getByRole("listitem").count()) === 2, "the list to follow");
    await button(page, "Close comments").click();
    await near(page, 2, "#intro");
    await near(page, 1, ".card >> nth=1 >> p");
    assert.equal(await pin(page, 5).count(), 0);
  }),

  "pins follow scrolling, inner scrollers and window resizes": () => withSite(async ({ site, open }) => {
    site.add({ page: "long.html", anchor: { selector: "#low", quote: "Far below the fold.", x: 0.1, y: 0.5 } });
    site.add({ page: "long.html", anchor: { selector: "#inner", quote: "Inside a scroller.", x: 0.1, y: 0.5 } });
    const page = await open("long.html");
    await ready(page, site);
    await gone(pin(page, 1));
    await button(page, "All comments").click();
    await sheet(page).getByText("1. Hello").click();
    await near(page, 1, "#low");
    await button(page, "Close comments").click();
    await page.evaluate(() => { document.getElementById("scroller").scrollIntoView({ block: "center" }); });
    await gone(pin(page, 2));
    await page.evaluate(() => { document.getElementById("scroller").scrollTop = 260; });
    await near(page, 2, "#inner");
    await page.setViewportSize({ width: 500, height: 500 });
    await page.evaluate(() => { document.getElementById("inner").scrollIntoView({ block: "center" }); });
    await near(page, 2, "#inner");
  }),

  "fragments, unclosed tags, a replaced body, hostile styles and a strict policy work": () => withSite(async ({ site, open }) => {
    let gets = 0;
    for (const [name, selector] of [["fragment.html", "#p"], ["unclosed.html", "#p"], ["replace.html", "#p"], ["hostile.html", "#p"], ["csp.html", "#p"]]) {
      const page = await open(name);
      await ready(page, site, ++gets);
      if (name === "replace.html") await seen(page.getByText("The body was replaced"));
      const before = site.state.comments.length;
      await post(page, selector, "Ada", "Note on " + name);
      assert.equal(site.state.comments[before].page, name);
      await near(page, before + 1, selector);
      await shoot(page, "page-" + name.replace(".html", ""));
      await button(page, "Close comments").click();
      // The page takes our element away, and even its whole body.
      await page.evaluate(() => { document.querySelector("fserver-comments").remove(); });
      await seen(commentButton(page));
      if (name === "fragment.html") {
        await page.evaluate(() => { document.body.innerHTML = '<p id="p">Only a heading and a paragraph.</p>'; });
        await seen(pin(page, before + 1));
      }
      await page.close();
    }
  }),

  "hash routes and pushState keep comments with their view": () => withSite(async ({ site, open }) => {
    const page = await open("hash.html");
    await ready(page, site);
    await post(page, "#p", "Ada", "About the first view");
    assert.equal(site.posts()[0].page, "hash.html");
    await button(page, "Close comments").click();
    await page.getByRole("link", { name: "Two" }).click();
    await gone(pin(page, 1));
    await post(page, "#p", "Ada", "About the second view");
    assert.equal(site.posts()[1].page, "hash.html#/two");
    await seen(pin(page, 2));
    await button(page, "Back").click();
    await sheet(page).getByRole("link", { name: "Go to hash.html" }).click();
    await seen(page.getByText("First view text"));
    await seen(pin(page, 1));
    await gone(pin(page, 2));
    await page.getByRole("link", { name: "A plain anchor" }).click();
    await commentOn(page, "#p");
    await fill(page, "Ada", "A plain hash is not part of the page");
    await button(page, "Post").click();
    await until(() => site.posts().length === 3, "the third post");
    assert.equal(site.posts()[2].page, "hash.html");

    const app = await open("push.html");
    await ready(app, site, 2);
    await app.locator("#next").click();
    await post(app, "#p", "Ada", "About the reports");
    assert.equal(site.posts()[3].page, "push/reports");
    await button(app, "Close comments").click();
    await seen(pin(app, 4));
    await app.goBack();
    await gone(pin(app, 4));
  }),

  "cancel paths post nothing and give focus back": () => withSite(async ({ site, open }) => {
    const page = await open();
    await ready(page, site);
    const focused = () => page.evaluate(() => {
      const a = document.querySelector("fserver-comments").shadowRoot.activeElement;
      return a ? a.getAttribute("aria-label") || a.textContent : "";
    });
    const bar = page.getByRole("region", { name: "Comment mode" });
    await commentButton(page).click();
    await button(bar, "Cancel").click();
    await gone(bar);
    assert.equal(await focused(), "Comment");
    await commentButton(page).click();
    await page.keyboard.press("Escape");
    await gone(bar);
    await commentOn(page, "#intro");
    await textField(page).fill("never mind");
    await button(page, "Cancel").click();
    await gone(sheet(page));
    assert.equal(await focused(), "Comment");
    await commentOn(page, "#intro");
    assert.equal(await textField(page).inputValue(), "", "Cancel dropped the draft");
    await textField(page).press("Escape");
    await gone(sheet(page));
    await button(page, "All comments").click();
    await seen(sheet(page).getByText("No open comments."));
    await button(page, "Close comments").click();
    assert.equal(await focused(), "All comments");
    await button(page, "All comments").click();
    await button(page, "Add comment").click();
    await seen(bar);
    await button(bar, "Cancel").click();
    assert.equal(site.posts().length, 0);
    await page.evaluate(() => { window.__clicks = []; });
    await page.locator("#buy").click();
    assert.ok((await page.evaluate(() => window.__clicks)).includes("button click"));
  }),

  "everything works with the keyboard alone": () => withSite(async ({ site, open }) => {
    const page = await open();
    await ready(page, site);
    const focused = () => page.evaluate(() => {
      const root = document.querySelector("fserver-comments").shadowRoot;
      const a = document.activeElement.tagName === "FSERVER-COMMENTS" ? root.activeElement : document.activeElement;
      return a.getAttribute("aria-label") || a.id || (a.labels && a.labels[0] && a.labels[0].textContent) || a.textContent;
    });
    const tabTo = async (label, key = "Tab") => {
      for (let i = 0; i < 30; i++) {
        if ((await focused()) === label) return;
        await page.keyboard.press(key);
      }
      assert.fail(`could not reach ${label}, at ${await focused()}`);
    };
    await tabTo("Comment");
    await page.keyboard.press("Enter");
    assert.equal(await focused(), "Cancel");
    await page.evaluate(() => { window.__clicks = []; });
    // Back into the page: Enter on its button places the comment there.
    await tabTo("buy", "Shift+Tab");
    await page.keyboard.press("Enter");
    await seen(nameField(page));
    assert.ok(!(await page.evaluate(() => window.__clicks)).includes("button click"));
    assert.equal(await focused(), "Your name");
    await page.keyboard.type("Keys");
    await page.keyboard.press("Tab");
    await page.keyboard.type("No mouse here");
    await page.keyboard.press("Control+Enter");
    await seen(sheet(page).getByText("No mouse here"));
    assert.equal(site.posts()[0].anchor.selector, "#buy");
    await page.keyboard.press("Escape");
    await gone(sheet(page));
    assert.equal(await focused(), "Comment 1 by Keys", "focus lands on the new pin");
    await page.keyboard.press("Enter");
    await seen(sheet(page));
    await page.keyboard.press("Escape");
    assert.equal(await focused(), "Comment 1 by Keys");
    await tabTo("Comment, 1 open");
    await page.keyboard.press("Enter");
    assert.equal(await pin(page, 1).evaluate((n) => !!n.closest("[inert]")), true, "pins are out of reach while picking");
    await page.keyboard.press("Shift+Tab");
    assert.equal(await focused(), "Whole page");
    await page.keyboard.press("Space");
    await seen(sheet(page).getByRole("heading", { name: "Comment on this page" }));
    await page.keyboard.type("About all of it");
    await page.keyboard.press("Control+Enter");
    await seen(sheet(page).getByRole("heading", { name: "Comment 2" }));
    assert.equal(site.posts()[1].anchor, undefined);
  }),

  "attached images are shrunk, previewed, removable and loaded only with their thread": () => withSite(async ({ site, open }) => {
    const page = await open();
    await ready(page, site);
    await commentOn(page, "#intro");
    await fill(page, "Ada", "See the picture");
    await attach(page, "a.gif", "image/gif", Buffer.from("GIF89a"));
    await seen(sheet(page).getByText("Only PNG and JPEG images can be attached."));
    await attach(page, "a.png", "image/png", Buffer.from("not an image"));
    await seen(sheet(page).getByText("This image could not be read."));
    await attach(page, "small.png", "image/png", png(40, 30));
    await seen(previewCanvas(page));
    await button(page, "Remove screenshot").click();
    await gone(previewCanvas(page));
    await attach(page, "big.png", "image/png", png(4600, 700, true));
    await seen(previewCanvas(page));
    const size = await previewCanvas(page).evaluate((c) => [c.width, c.height]);
    assert.ok(size[0] <= 4096 && size[1] <= 4096, String(size));
    await button(page, "Post").click();
    await seen(sheet(page).getByRole("heading", { name: "Comment 1" }));
    const up = site.state.requests.find((r) => r.method === "POST" && r.path.endsWith("/screenshots"));
    assert.ok(up.body.length <= 1024 * 1024, up.body.length + " bytes");
    assert.equal(up.headers["x-fserver-comment"], "1");
    assert.equal(up.headers["content-type"], "image/jpeg", "a noisy PNG only fits as JPEG");
    assert.ok(site.state.shots.has(site.posts()[0].screenshot));
    await seen(sheet(page).getByRole("img", { name: "Screenshot", exact: true }));
    const full = sheet(page).getByRole("link", { name: "Open full size" });
    assert.match(await full.getAttribute("href"), /_fserver-comments\/screenshots\/[\w-]{22}$/);

    const fetched = () => site.state.requests.filter((r) => r.method === "GET" && r.path.includes("/screenshots/")).length;
    const count = fetched();
    await page.reload();
    await ready(page, site, 2);
    await seen(pin(page, 1));
    assert.equal(fetched(), count, "no screenshot before its thread opens");
    await pin(page, 1).click();
    await seen(sheet(page).getByRole("img", { name: "Screenshot", exact: true }));
    assert.equal(fetched(), count + 1);
    const box = await sheet(page).locator(".shot .box").boundingBox();
    assert.equal(Math.round(box.height), 170, "the box keeps its size");
    // A reply can carry one too.
    await fill(page, "Lin", "And mine");
    await attach(page, "r.jpg", "image/png", png(60, 60));
    await seen(previewCanvas(page));
    await button(page, "Post").click();
    await seen(sheet(page).getByText("And mine"));
    assert.ok(site.posts()[1].screenshot);
  }),

  "a capture takes one frame with our interface hidden and stops every track": () => withSite(async ({ site, open }) => {
    const page = await open("", { init: fakeCapture });
    await ready(page, site);
    await commentOn(page, "#intro");
    await fill(page, "Ada", "Captured");
    await page.evaluate(() => { window.__refuse = true; });
    await button(page, "Capture this tab").click();
    await seen(sheet(page));
    assert.equal(await previewCanvas(page).count(), 0);
    await page.evaluate(() => { window.__refuse = false; });
    await button(page, "Capture this tab").click();
    await seen(previewCanvas(page));
    assert.deepEqual(await page.evaluate(() => window.__options), { video: true, audio: false, preferCurrentTab: true, selfBrowserSurface: "include" });
    assert.equal(await page.evaluate(() => window.__hidden), "hidden");
    assert.deepEqual(await page.evaluate(() => window.__tracks.map((t) => t.readyState)), ["ended", "ended"]);
    assert.equal(await sheet(page).isVisible(), true, "the interface is back");
    assert.deepEqual(await previewCanvas(page).evaluate((c) => [c.width, c.height]), [800, 500]);
    await shoot(page, "desktop-form-captured");
    await button(page, "Post").click();
    await seen(sheet(page).getByRole("img", { name: "Screenshot", exact: true }));
    assert.ok(site.posts()[0].screenshot);

    const without = await open("", { init: () => { navigator.mediaDevices.getDisplayMedia = undefined; } });
    await ready(without, site, 2);
    await commentOn(without, "#intro");
    assert.equal(await button(without, "Capture this tab").count(), 0, "offered only where it works");
    assert.equal(await button(without, "Attach image").count(), 1);
  }),

  "runs once, in the top window and under a release token only": () => withSite(async ({ site, open }) => {
    const page = await open("twice.html");
    await ready(page, site);
    assert.equal(await page.locator("fserver-comments").count(), 1);
    await page.goto(site.url("frame.html"));
    await ready(page, site, 2);
    await page.frameLocator("iframe").getByText("Terms and conditions.").waitFor();
    await page.waitForTimeout(300);
    assert.equal(await page.frameLocator("iframe").locator("fserver-comments").count(), 0);
    await page.goto(site.origin + "/plain.html");
    await page.waitForTimeout(300);
    assert.equal(await page.locator("fserver-comments").count(), 0);
  }),

  "every state fits a phone and works by touch": () => withSite(async ({ site, open, expectStatus }) => {
    expectStatus(401, 429);
    const long = "Averyveryveryveryveryverylongwordwithoutanyspaces".repeat(3);
    const root = site.add({ name: long.slice(0, 80), text: long, anchor: { selector: "#intro", quote: "We suggest a calmer front page with one clear action.", x: 0.95, y: 0.5 } });
    site.add({ parent: root.id, name: "Claude", text: "Fixed: " + long, author: "agent" });
    site.add({ name: "Old", text: "Handled", resolved: true });
    site.add({ name: "Lin", text: "Elsewhere", page: "a/very/long/path/to/a/page-with-a-long-name-that-cannot-wrap-easily.html" });
    site.add({ name: "Eve", text: "Lost", anchor: { selector: "#x", quote: "gone", x: 0, y: 0 } });
    site.add({ name: "Max", text: "An unbroken name", page: "Unbroken".repeat(15) + ".html" });
    for (const phone of PHONES) {
      site.state.password = "correct horse";
      const page = await open("", { phone, clock: true, init: fakeCapture });
      await ready(page, site);
      await seen(pin(page, 1));
      await phoneFit(page, "idle with pins");
      await button(page, "All comments").tap();
      await button(page, "Show resolved (1)").tap();
      await phoneFit(page, "the list");
      await shoot(page, `phone${phone}-long-names`);
      await sheet(page).getByText("An unbroken name").tap();
      await seen(sheet(page).getByRole("link", { name: /^Go to Unbroken/ }));
      await phoneFit(page, "a thread of another page");
      await button(page, "Close comments").tap();
      await pin(page, 1).tap();
      await seen(sheet(page).getByText("Agent", { exact: true }));
      await phoneFit(page, "a thread");
      await button(page, "Close comments").tap();
      await commentButton(page).tap();
      await phoneFit(page, "comment mode");
      const box = await page.locator("#buy").boundingBox();
      await page.touchscreen.tap(box.x + 5, box.y + 5);
      await seen(nameField(page));
      assert.ok(!(await page.evaluate(() => window.__clicks)).includes("button click"), "a tap does not reach the page");
      await phoneFit(page, "the new comment form");
      const sheetBox = await sheet(page).boundingBox();
      assert.ok(sheetBox.x === 0 && sheetBox.width === phone && Math.abs(sheetBox.y + sheetBox.height - 720) < 2, "a bottom sheet");
      await button(page, "Post").tap();
      await phoneFit(page, "a form error");
      await page.evaluate(() => {
        const make = window.createImageBitmap.bind(window);
        window.createImageBitmap = async (source) => {
          await new Promise((r) => { window.__release = r; });
          window.createImageBitmap = make;
          return make(source);
        };
      });
      await attach(page, "a.png", "image/png", png(40, 30));
      await seen(sheet(page).getByText("Preparing the image…"));
      await phoneFit(page, "the form while the image is prepared");
      await shoot(page, `phone${phone}-preparing`);
      await page.evaluate(() => window.__release());
      await seen(previewCanvas(page));
      await button(page, "Capture this tab").tap();
      await page.clock.runFor(1000);
      await seen(previewCanvas(page));
      await phoneFit(page, "the form with a preview");
      await shoot(page, `phone${phone}-form`);
      await fill(page, "Ada", "From a phone " + phone);
      site.state.fail = { on: "post", status: 429, error: "slow down", hint: "Wait." };
      await button(page, "Post").tap();
      await seen(button(page, "Retry"));
      await phoneFit(page, "a failed post");
      await button(page, "Retry").tap();
      await seen(sheet(page).getByRole("img", { name: "Screenshot", exact: true }));
      await phoneFit(page, "a thread with a screenshot");
      await shoot(page, `phone${phone}-thread-screenshot`);
      await button(page, "Close comments").tap();
      site.state.password = "changed";
      await page.clock.fastForward(30500);
      await seen(page.getByText("The password has changed. Reload the page."));
      await phoneFit(page, "stopped");
    }
    // A page without a viewport tag is laid out wide and shrunk by the phone.
    for (const phone of PHONES) {
      site.state.password = "correct horse";
      const page = await open("fragment.html", { phone });
      await seen(commentButton(page));
      await phoneFit(page, "a fragment, idle");
      await commentButton(page).tap();
      await phoneFit(page, "a fragment, comment mode");
      const box = await page.locator("#p").boundingBox();
      // Touch points are given in the page's layout pixels.
      await page.touchscreen.tap(box.x + 20, box.y + 5);
      await seen(nameField(page));
      await phoneFit(page, "a fragment, the form");
      await fill(page, "Ada", "Small page " + phone);
      await button(page, "Post").tap();
      await seen(sheet(page).getByRole("heading", { name: /^Comment \d/ }));
      await phoneFit(page, "a fragment, a thread");
      await shoot(page, `phone${phone}-fragment-thread`);
      await button(page, "Back").tap();
      await phoneFit(page, "a fragment, the list");
      await button(page, "Close comments").tap();
      await seen(page.getByRole("button", { name: /^Comment \d+ by Ada$/ }));
      await phoneFit(page, "a fragment with a pin");
    }
  }),

  "screenshots of the main states": () => withSite(async ({ site, open }) => {
    if (!SHOTS) return;
    mkdirSync(SHOTS, { recursive: true });
    const intro = "We suggest a calmer front page with one clear action.";
    for (const scheme of ["light", "dark"]) {
      for (const phone of [0, 375]) {
        site.state.comments.length = 0;
        site.state.version++;
        const root = site.add({ name: "Grace", text: "Could the action be a button rather than a link?", anchor: { selector: "#intro", quote: intro, x: 0.7, y: 0.6 } });
        site.add({ parent: root.id, name: "Claude", text: "Done in the new version: it is a button now.", author: "agent" });
        site.add({ name: "Lin", text: "Is the price per seat?", anchor: { selector: "#buy", quote: "Order now", x: 0.8, y: 0.3 } });
        site.add({ name: "Ada", text: "The terms need a date.", page: "second.html" });
        site.add({ name: "Eve", text: "This paragraph was great.", anchor: { selector: "#x", quote: "gone", x: 0, y: 0 } });
        site.add({ name: "Old", text: "Typo in the title.", resolved: true });
        const page = await open("", { phone, scheme, init: fakeCapture });
        await seen(pin(page, 1));
        const prefix = (phone ? "phone" : "desktop") + (scheme === "dark" ? "-dark" : "");
        const press = (locator) => phone ? locator.tap() : locator.click();
        await shoot(page, prefix + "-1-pins");
        await press(commentButton(page));
        await shoot(page, prefix + "-2-mode");
        const box = await page.locator(".card").nth(1).boundingBox();
        if (phone) await page.touchscreen.tap(box.x + 100, box.y + 60); else await page.mouse.click(box.x + 100, box.y + 60);
        await fill(page, "Grace", "Six weeks sounds tight.\nCan we see a plan?");
        await press(button(page, "Capture this tab"));
        await seen(previewCanvas(page));
        await shoot(page, prefix + "-3-form");
        await press(button(page, "Change place"));
        await press(button(page.getByRole("region", { name: "Comment mode" }), "Cancel"));
        await press(button(page, "Cancel"));
        await press(pin(page, 1));
        await shoot(page, prefix + "-4-thread");
        await press(button(page, "Back"));
        await press(button(page, "Show resolved (1)"));
        await shoot(page, prefix + "-5-list");
      }
    }
  }),
};

// ---- runner: the cases run a few at a time in one browser ----

browser = await chromium.launch();
const only = process.env.FSERVER_UI_ONLY || "";
const queue = Object.entries(cases).filter(([title]) => title.includes(only));
const results = new Map();
await Promise.all(Array.from({ length: 4 }, async () => {
  for (let next = queue.shift(); next; next = queue.shift()) {
    const [title, fn] = next;
    try {
      await fn();
      results.set(title, "PASS ui_comments: " + title);
    } catch (e) {
      results.set(title, "FAIL ui_comments: " + title + "\n  " + ((e && e.stack) || e));
      process.exitCode = 1;
    }
  }
}));
await browser.close();
for (const title of Object.keys(cases)) if (results.has(title)) console.log(results.get(title));
