// Browser tests for the releases dashboard panel (ui/releases.html, issue #24).
// Run: node tests/ui_releases.test.mjs (needs playwright + Chromium, see ui_host.mjs).
import assert from "node:assert/strict";
import { openPanel, textResult, run, BASE, expectContentSize, expectPhoneFit, PHONES } from "./ui_host.mjs";

const DAY = 86400000;
const iso = (offsetDays) => new Date(Date.now() + offsetDays * DAY).toISOString();
const tok = (n) => String(n).padStart(22, "t");

function view(n, extra = {}) {
  return {
    token: tok(n), url: `${BASE}/${tok(n)}/`, label: "", created_at: iso(-10 + n * 0.001),
    expires_at: null, source_basename: `site${n}`, files: 1, bytes: 1000 + n, spa: false,
    protected: false, ...extra,
  };
}
function listResult(releases, extra = {}) {
  const total = releases.reduce((a, r) => a + r.bytes, 0);
  const expiring = releases.filter((r) => r.expires_at && new Date(r.expires_at) - Date.now() <= 7 * DAY).length;
  return textResult({ releases, count: releases.length, total_bytes: total, truncated: false, expiring_within_7_days: expiring, ...extra });
}

const opened = [];
async function open(result, onCall) {
  const panel = await openPanel("releases.html", { onCall });
  opened.push(panel);
  if (result) { await panel.toolResult(result); }
  return panel;
}
const names = (panel) => panel.frame.$$eval("#rows tr", (trs) => trs.map((tr) => tr.querySelector(".name").textContent));
const head = (panel) => panel.frame.textContent("#head");
const rowFor = (panel, token) => panel.frame.locator(`tr[data-token="${token}"]`);
const toolCalls = (panel) => panel.calls.filter((c) => c.name !== undefined);

const sample = () => [
  view(1, { label: "Alpha", bytes: 5000, created_at: iso(-5) }),
  view(2, { label: "Bravo", bytes: 90000, created_at: iso(-1), expires_at: iso(20) }),
  view(3, { original_filename: "report.pdf", bytes: 300, created_at: iso(-3), updated_at: iso(-0.5), expires_at: iso(3), protected: true }),
  view(4, { source_basename: "gamma-site", bytes: 20000, created_at: iso(-9), expires_at: iso(1.5) }),
  view(5, { label: "Echo", bytes: 700, created_at: iso(-7), expires_at: iso(-1) }),
];

// expiryList is what a current server sends: after_expiry on every release,
// expired only when true, and the expired totals. skew shifts the server's
// clock from the browser's, in days.
function expiryList(skew = 0, totals = {}) {
  const at = (days) => iso(skew + days);
  return listResult([
    view(1, { after_expiry: "keep", expires_at: at(20) }),
    view(2, { after_expiry: "delete", expires_at: at(3) }),
    view(3, { after_expiry: "keep", expired: true, expires_at: at(-1), bytes: 700 }),
    view(4, { after_expiry: "delete", expired: true, expires_at: at(-2), bytes: 900 }),
    view(5, { after_expiry: "keep" }),
  ], { expiring_within_7_days: 1, expired_count: 2, expired_bytes: 1600, ...totals });
}
const fmtBytes = (panel, n) => panel.frame.evaluate((x) => window.fserver.fmtBytes(x), n);

// The confirm button ignores input for its first 500 ms.
const armed = (panel) => panel.page.waitForTimeout(600);

// deleteRow opens the panel with a paused fake clock, so the 500 ms guard and
// the 5 s timeout move only when the test says so.
async function deleteRow({ phone = 0, width = 0 } = {}) {
  const panel = await openPanel("releases.html", { phone, clock: true, onCall: () => textResult({ ok: true }) });
  opened.push(panel);
  if (width) { await panel.resize(width); }
  await panel.toolResult(listResult(sample()));
  await panel.frame.waitForSelector("#rows tr");
  await panel.page.clock.pauseAt(Date.now() + 60000);
  const row = rowFor(panel, tok(1));
  const del = row.getByRole("button", { name: "Delete", exact: true });
  const confirm = row.getByRole("button", { name: "Confirm delete" });
  const focused = (locator) => locator.evaluate((n) => n === document.activeElement);
  const run = (ms) => panel.page.clock.runFor(ms);
  return { panel, row, del, confirm, focused, run };
}
const deleted = async (t) => {
  await t.row.waitFor({ state: "detached" });
  assert.deepEqual(t.panel.calls, [{ name: "delete_release", args: { token: tok(1) } }]);
};

async function finish(panel) {
  assert.deepEqual(panel.errors, []);
  await panel.close();
}

await run("ui_releases", {
  "fits a phone and can be used by touch in every state, including the delete confirmation": async () => {
    const long = "quarterly-report-final-version-without-any-spaces-at-all.pdf";
    for (const phone of PHONES) {
      const panel = await openPanel("releases.html", { phone, onCall: () => textResult({ error: "rate limited", hint: "Wait a minute, then try again." }, true) });
      opened.push(panel);
      await expectPhoneFit(panel, "waiting");
      await panel.toolResult(listResult([view(1, { label: long, protected: true, expires_at: iso(3) }), ...sample().slice(1)], { truncated: true }));
      await panel.frame.waitForSelector("#rows tr");
      await expectPhoneFit(panel, "list with a long name and the truncation note");
      await panel.frame.locator("#filter").tap();
      await panel.frame.locator("#filter").fill("zzz-no-match");
      await expectPhoneFit(panel, "filter with no match");
      await panel.frame.locator("#filter").fill("");
      const row = rowFor(panel, tok(1));
      await row.getByRole("button", { name: "Delete" }).tap();
      await row.getByRole("button", { name: "Confirm delete" }).waitFor();
      await expectPhoneFit(panel, "delete confirmation");
      await armed(panel);
      await row.getByRole("button", { name: "Confirm delete" }).tap();
      await row.locator(".rowerr").waitFor();
      await expectPhoneFit(panel, "row error");
      await panel.toolResult(listResult([]));
      await expectPhoneFit(panel, "empty");
      await panel.toolResult(textResult({ error: "unauthorized", hint: "Check the key." }, true));
      await expectPhoneFit(panel, "error result");
      await finish(panel);
    }
  },

  "reports its content height, grows and shrinks with it, never resends a size": async () => {
    const panel = await open(null);
    const waiting = await expectContentSize(panel);
    await panel.toolResult(listResult(sample().slice(0, 2)));
    await panel.frame.waitForSelector("#rows tr");
    const table = await expectContentSize(panel);
    assert.ok(table.height > waiting.height, "the dashboard is taller than the waiting line");
    await panel.toolResult(textResult({ error: "unauthorized", hint: "Check the key." }, true));
    await panel.frame.waitForFunction(() => /unauthorized/.test(document.getElementById("status").textContent));
    const error = await expectContentSize(panel);
    assert.ok(error.height < table.height, "the panel reports a smaller size after its content shrinks");
    await finish(panel);
  },

  "waits for the result, then renders totals and rows": async () => {
    const panel = await open(null);
    assert.match(await panel.frame.textContent("#status"), /Waiting for the result/);
    await panel.toolResult(listResult(sample()));
    await panel.frame.waitForSelector("#rows tr");
    assert.equal(await head(panel), "5 releases · 96 KB in total · 3 expiring within 7 days".replace("96 KB", await panel.frame.evaluate((n) => window.fserver.fmtBytes(n), 5000 + 90000 + 300 + 20000 + 700 + 15)));
    assert.equal((await names(panel)).length, 5);
    assert.ok((await names(panel)).includes("report.pdf"));
    assert.ok((await names(panel)).includes("gamma-site"));
    assert.equal(await panel.frame.locator("#trunc").isVisible(), false);
    const r3 = await rowFor(panel, tok(3)).textContent();
    assert.match(r3, /Password/);
    assert.match(r3, /Updated/);
    assert.match(r3, /3 days/);
    assert.match(await rowFor(panel, tok(1)).textContent(), /Public/);
    assert.match(await rowFor(panel, tok(1)).textContent(), /Never/);
    assert.match(await rowFor(panel, tok(1)).textContent(), /Created/);
    assert.match(await rowFor(panel, tok(5)).textContent(), /Expired/);
    assert.match(await rowFor(panel, tok(2)).textContent(), /20 days/);
    assert.ok(await rowFor(panel, tok(3)).locator(".badge.warn").count());
    assert.equal(await rowFor(panel, tok(2)).locator(".badge.warn").count(), 0);
    await finish(panel);
  },

  "error result shows error and hint": async () => {
    const panel = await open(textResult({ error: "unauthorized", hint: "Check the key." }, true));
    const t = await panel.frame.textContent("#status");
    assert.match(t, /unauthorized/);
    assert.match(t, /Check the key\./);
    assert.equal(await panel.frame.locator("#main").isVisible(), false);
    await finish(panel);
  },

  "an incomplete list is said so, also when nothing is listed": async () => {
    const panel = await open(listResult(sample()));
    assert.equal(await panel.frame.locator("#incomplete").isVisible(), false);
    await panel.toolResult(listResult(sample(), { incomplete: true }));
    await panel.frame.locator("#incomplete").waitFor();
    assert.match(await panel.frame.textContent("#incomplete"), /may be missing.*ask the server owner/i);
    assert.match(await head(panel), /^5 releases listed · /);
    await panel.toolResult(listResult([], { incomplete: true }));
    await panel.frame.getByText("No readable releases to show.").waitFor();
    assert.equal(await panel.frame.locator("#incomplete").isVisible(), true);
    assert.doesNotMatch(await panel.frame.textContent("#main"), /No releases yet/);
    await panel.toolResult(listResult([]));
    await panel.frame.getByText("No releases yet.").waitFor();
    assert.equal(await panel.frame.locator("#incomplete").isVisible(), false);
    await finish(panel);
  },

  "unknown access is never shown as public and offers only delete": async () => {
    const unknown = view(2, { label: "Damaged", access: "unknown", expires_at: iso(3) });
    delete unknown.protected;
    const panel = await open(listResult([view(1, { label: "Open one" }), unknown]));
    const row = rowFor(panel, tok(2));
    assert.match(await row.textContent(), /Access unknown/);
    assert.match(await row.textContent(), /Visitors cannot open it/);
    assert.doesNotMatch(await row.textContent(), /Public|Password|link withheld/);
    assert.deepEqual(await row.locator("button").allTextContents(), ["Delete"]);
    assert.match(await rowFor(panel, tok(1)).textContent(), /Public/);
    await finish(panel);
  },

  "incomplete and unknown access fit a phone, and delete works by touch": async () => {
    for (const phone of PHONES) {
      const unknown = view(1, { label: "quarterly-report-final-version-without-any-spaces-at-all", access: "unknown", expires_at: iso(3) });
      delete unknown.protected;
      const panel = await openPanel("releases.html", { phone, onCall: () => textResult({ ok: true }) });
      opened.push(panel);
      await panel.toolResult(listResult([unknown, view(2)], { incomplete: true, truncated: true }));
      await panel.frame.waitForSelector("#rows tr");
      await expectPhoneFit(panel, "incomplete list with unknown access");
      const row = rowFor(panel, tok(1));
      await row.getByRole("button", { name: "Delete" }).tap();
      const confirm = row.getByRole("button", { name: "Confirm delete" });
      await confirm.waitFor();
      await expectPhoneFit(panel, "delete confirmation for unknown access");
      await armed(panel);
      await confirm.press("Enter");
      await row.waitFor({ state: "detached" });
      await panel.toolResult(listResult([], { incomplete: true }));
      await panel.frame.getByText("No readable releases to show.").waitFor();
      await expectPhoneFit(panel, "incomplete list with nothing listed");
      await finish(panel);
    }
  },

  "truncated note": async () => {
    const panel = await open(listResult(sample(), { truncated: true }));
    assert.equal((await panel.frame.textContent("#trunc")).trim(), "Showing the newest 1,000");
    assert.equal(await panel.frame.locator("#trunc").isVisible(), true);
    await finish(panel);
  },

  "empty list": async () => {
    const panel = await open(listResult([]));
    assert.equal((await panel.frame.textContent("#empty")).trim(), "No releases yet.");
    assert.equal(await panel.frame.locator("#empty").isVisible(), true);
    assert.match(await head(panel), /^0 releases · 0 B in total · 0 expiring within 7 days$/);
    await finish(panel);
  },

  "bare array from older servers": async () => {
    const panel = await open(textResult(sample()));
    await panel.frame.waitForSelector("#rows tr");
    assert.equal((await names(panel)).length, 5);
    assert.match(await head(panel), /^5 releases · .* in total · 3 expiring within 7 days$/);
    await finish(panel);
  },

  "at phone width each release is a card that fits the frame (issue #30)": async () => {
    const releases = sample();
    releases[0] = { ...releases[0], label: "A rather long release name that has to wrap on a phone" };
    const panel = await open(listResult(releases));
    await panel.frame.waitForSelector("#rows tr");
    // Wide frame: a table with a visible header.
    assert.equal(await panel.frame.$eval("#rows tr", (tr) => getComputedStyle(tr).display), "table-row");
    assert.ok(await panel.frame.$eval("thead th", (th) => th.getBoundingClientRect().height > 1), "header shown");
    await panel.resize(375);
    const layout = await panel.frame.evaluate(() => {
      const root = document.documentElement;
      const out = { scroll: root.scrollWidth, client: root.clientWidth, rows: [] };
      for (const tr of document.querySelectorAll("#rows tr")) {
        const row = tr.getBoundingClientRect();
        const name = tr.querySelector("td.c-name").getBoundingClientRect();
        const boxes = [...tr.querySelectorAll("td, button")].map((n) => n.getBoundingClientRect())
          .filter((b) => b.width > 0).map((b) => [Math.floor(b.left), Math.ceil(b.right)]);
        out.rows.push({ display: getComputedStyle(tr).display, rowWidth: row.width, nameWidth: name.width, boxes,
          buttons: tr.querySelectorAll("button").length, expires: getComputedStyle(tr.querySelector("td.c-exp"), "::before").content });
      }
      out.header = document.querySelector("thead").getBoundingClientRect().height;
      return out;
    });
    assert.ok(layout.scroll <= layout.client, `no sideways scroll (${layout.scroll} > ${layout.client})`);
    assert.ok(layout.header <= 1, "column header hidden visually at phone width");
    assert.equal(layout.rows.length, releases.length);
    for (const r of layout.rows) {
      assert.equal(r.display, "flex", "a row is a card");
      assert.ok(r.nameWidth >= r.rowWidth - 1, "the name spans the card");
      assert.ok(r.buttons >= 3, "the actions are there");
      assert.equal(r.expires, '"Expires "', "the expiry is labelled");
      for (const [left, right] of r.boxes) {
        assert.ok(left >= 0 && right <= layout.client, `cell or button [${left}, ${right}] inside the ${layout.client}px frame`);
      }
    }
    await expectContentSize(panel);
    // Back to a wide frame: the table returns.
    await panel.resize(760);
    assert.equal(await panel.frame.$eval("#rows tr", (tr) => getComputedStyle(tr).display), "table-row");
    await finish(panel);
  },

  "filter narrows rows case-insensitively": async () => {
    const panel = await open(listResult(sample()));
    await panel.frame.fill("#filter", "ALPHA");
    assert.deepEqual(await names(panel), ["Alpha"]);
    await panel.frame.fill("#filter", "gamma");
    assert.deepEqual(await names(panel), ["gamma-site"]);
    await panel.frame.fill("#filter", "REPORT.pdf");
    assert.deepEqual(await names(panel), ["report.pdf"]);
    await panel.frame.fill("#filter", tok(2).toUpperCase());
    assert.deepEqual(await names(panel), ["Bravo"]);
    await panel.frame.fill("#filter", "files.example.com/" + tok(5));
    assert.deepEqual(await names(panel), ["Echo"]);
    await panel.frame.fill("#filter", "nothing-matches");
    assert.deepEqual(await names(panel), []);
    assert.match(await panel.frame.textContent("#empty"), /No releases match/);
    await panel.frame.fill("#filter", "");
    assert.equal((await names(panel)).length, 5);
    await finish(panel);
  },

  "sort orders": async () => {
    const panel = await open(listResult(sample()));
    // Newest: updated_at or created_at, descending. Bravo -1d, report -0.5d (updated), report first.
    assert.deepEqual(await names(panel), ["report.pdf", "Bravo", "Alpha", "Echo", "gamma-site"].sort((a, b) => 0));
    await panel.frame.selectOption("#sort", "largest");
    assert.deepEqual(await names(panel), ["Bravo", "gamma-site", "Alpha", "Echo", "report.pdf"]);
    await panel.frame.selectOption("#sort", "expiring");
    // 1.5d, 3d, 20d, then expired (-1d), never last.
    assert.deepEqual(await names(panel), ["gamma-site", "report.pdf", "Bravo", "Echo", "Alpha"]);
    // Kept releases that expired long ago never push the next to expire down.
    await panel.toolResult(listResult([
      view(1, { label: "never", after_expiry: "keep" }),
      view(2, { label: "long gone", after_expiry: "keep", expired: true, expires_at: iso(-90) }),
      view(3, { label: "just gone", after_expiry: "keep", expired: true, expires_at: iso(-1) }),
      view(4, { label: "next", after_expiry: "keep", expires_at: iso(2) }),
    ], { expired_count: 2, expired_bytes: 2005 }));
    assert.deepEqual(await names(panel), ["next", "just gone", "long gone", "never"]);
    await panel.toolResult(listResult(sample()));
    await panel.frame.selectOption("#sort", "newest");
    assert.deepEqual(await names(panel), ["report.pdf", "Bravo", "Alpha", "Echo", "gamma-site"]);
    await finish(panel);
  },

  "delete needs two clicks": async () => {
    const panel = await open(listResult(sample()), (name, args) => textResult({ ok: true }));
    const row = rowFor(panel, tok(3));
    await row.getByRole("button", { name: "Delete" }).click();
    assert.equal(panel.calls.length, 0);
    assert.equal(await row.getByRole("button", { name: "Confirm delete" }).count(), 1);
    await armed(panel);
    await row.getByRole("button", { name: "Confirm delete" }).click();
    await panel.frame.waitForSelector(`tr[data-token="${tok(3)}"]`, { state: "detached" });
    assert.deepEqual(panel.calls, [{ name: "delete_release", args: { token: tok(3) } }]);
    assert.equal((await names(panel)).length, 4);
    const h = await head(panel);
    assert.match(h, /^4 releases · /);
    assert.match(h, /2 expiring within 7 days$/);
    const bytes = await panel.frame.evaluate((n) => window.fserver.fmtBytes(n), 1000 * 0 + 5000 + 90000 + 20000 + 700 + 11);
    assert.ok(h.includes(bytes + " in total"), h + " vs " + bytes);
    const ctx = await panel.waitFor("ui/update-model-context");
    assert.equal(ctx[0].params.content[0].text, "Deleted release " + tok(3));
    await finish(panel);
  },

  "delete confirm reverts after 5 seconds without a call and returns focus": async () => {
    for (const width of PHONES) {
      const t = await deleteRow({ width });
      await t.del.click();
      assert.equal(await t.focused(t.confirm), true, "focus moved to Confirm delete");
      await t.run(4900);
      assert.equal(await t.confirm.count(), 1);
      await t.run(200);
      assert.equal(await t.confirm.count(), 0);
      assert.equal(await t.focused(t.del), true, "focus returns to Delete");
      // Focus that has moved elsewhere is left alone.
      await t.del.click();
      await t.panel.frame.locator("#filter").focus();
      await t.run(5100);
      assert.equal(await t.confirm.count(), 0);
      assert.equal(await t.focused(t.panel.frame.locator("#filter")), true);
      assert.equal(t.panel.calls.length, 0);
      await finish(t.panel);
    }
  },

  "a double click or double tap does not delete; a second press after 500 ms does": async () => {
    for (const width of PHONES) {
      for (const touch of [false, true]) {
        const t = await deleteRow(touch ? { phone: width } : { width });
        const press = (locator) => (touch ? locator.tap() : locator.click());
        if (touch) {
          await t.del.tap();
          await t.confirm.tap();
        } else {
          await t.del.dblclick();
        }
        await t.run(450);
        await press(t.confirm);
        assert.equal(t.panel.calls.length, 0, "input within 500 ms is ignored");
        assert.equal(await t.confirm.count(), 1, "still asking");
        await t.run(100);
        await press(t.confirm);
        await deleted(t);
        await finish(t.panel);
      }
    }
  },

  "keyboard: a repeated key within 500 ms is ignored, a later press deletes": async () => {
    for (const width of PHONES) {
      for (const key of ["Enter", "Space"]) {
        const t = await deleteRow({ width });
        await t.del.focus();
        await t.panel.page.keyboard.press(key);
        assert.equal(await t.focused(t.confirm), true, "focus moved to Confirm delete");
        await t.panel.page.keyboard.press(key);
        assert.equal(t.panel.calls.length, 0, "input within 500 ms is ignored");
        await t.run(600);
        await t.panel.page.keyboard.press(key);
        await deleted(t);
        await finish(t.panel);
      }
    }
  },

  "keyboard: a held Enter or Space never confirms": async () => {
    for (const width of PHONES) {
      for (const key of ["Enter", "Space"]) {
        const t = await deleteRow({ width });
        const down = () => t.panel.page.keyboard.down(key); // a second down is a key repeat
        await t.del.focus();
        await down();
        await down();
        await t.run(600);
        await down();
        await down();
        await t.panel.page.keyboard.up(key);
        assert.equal(t.panel.calls.length, 0, "held " + key);
        assert.equal(await t.confirm.count(), 1, "still asking");
        await t.run(600);
        await t.panel.page.keyboard.press(key);
        await deleted(t);
        await finish(t.panel);
      }
    }
  },

  "a refused Open is shown, for a rejected request and an isError result": async () => {
    for (const openLink of ["reject", "isError"]) {
      for (const phone of PHONES) {
        const panel = await openPanel("releases.html", { phone, openLink });
        opened.push(panel);
        await panel.toolResult(listResult(sample()));
        const row = rowFor(panel, tok(1));
        await row.getByRole("button", { name: "Open" }).tap();
        await row.getByText("Could not open the link").waitFor();
        await expectPhoneFit(panel, "refused Open, " + openLink);
        await panel.page.evaluate(() => { window.__openLink = ""; });
        const again = row.getByRole("button", { name: "Open" });
        await again.press("Enter");
        await row.getByText("Could not open the link").waitFor({ state: "detached" });
        assert.equal(await again.evaluate((n) => n === document.activeElement), true, "focus stays on Open");
        await finish(panel);
      }
    }
  },

  "focus stays on Confirm delete when another row changes, and returns after a failed delete": async () => {
    let release;
    const gate = new Promise((r) => { release = r; });
    const panel = await open(listResult(sample()), async (name) => {
      if (name === "delete_release") { return textResult({ error: "could not delete release", hint: "Retry." }, true); }
      await gate;
      return textResult({ ...sample()[1], expires_at: null });
    });
    const focused = (locator) => locator.evaluate((n) => n === document.activeElement);
    await rowFor(panel, tok(2)).getByRole("button", { name: "Keep forever" }).click();
    const row = rowFor(panel, tok(1));
    await row.getByRole("button", { name: "Delete", exact: true }).click();
    release();
    await rowFor(panel, tok(2)).getByText("Never").waitFor();
    const confirm = row.getByRole("button", { name: "Confirm delete" });
    assert.equal(await focused(confirm), true, "focus kept while the rows are redrawn");
    await armed(panel);
    await confirm.press("Enter");
    await row.getByText("could not delete release").waitFor();
    assert.equal(await focused(row.getByRole("button", { name: "Delete", exact: true })), true, "focus back after a failure");
    await finish(panel);
  },

  "a failed delete never takes the keyboard from the host": async () => {
    let fail;
    const gate = new Promise((r) => { fail = r; });
    const panel = await open(listResult(sample()), async () => {
      await gate;
      return textResult({ error: "could not delete release", hint: "Retry." }, true);
    });
    await panel.page.evaluate(() => document.body.append(document.createElement("textarea")));
    const chat = panel.page.locator("textarea");
    const row = rowFor(panel, tok(1));
    await row.getByRole("button", { name: "Delete", exact: true }).click();
    await armed(panel);
    await row.getByRole("button", { name: "Confirm delete" }).click();
    await chat.click();
    fail();
    await row.getByText("could not delete release").waitFor();
    await panel.page.keyboard.type("keep it online", { delay: 60 });
    assert.equal(await chat.inputValue(), "keep it online");
    assert.equal(await row.getByRole("button", { name: "Confirm delete" }).count(), 0);
    assert.equal(panel.calls.length, 1);
    await finish(panel);
  },

  "keep forever sends set_expiry 0 and updates the row": async () => {
    const panel = await open(listResult(sample()), (name, args) => {
      assert.equal(name, "set_expiry");
      return textResult({ ...sample()[2], expires_at: null, notice: "kept" });
    });
    const row = rowFor(panel, tok(3));
    assert.match(await row.textContent(), /3 days/);
    await row.getByRole("button", { name: "Keep forever" }).click();
    await row.getByText("Never").waitFor();
    assert.deepEqual(panel.calls, [{ name: "set_expiry", args: { token: tok(3), expires_in_days: 0 } }]);
    assert.equal(await row.getByRole("button", { name: "Keep forever" }).count(), 0);
    assert.match(await head(panel), /2 expiring within 7 days$/);
    // Releases that never expire have no Keep forever button.
    assert.equal(await rowFor(panel, tok(1)).getByRole("button", { name: "Keep forever" }).count(), 0);
    await finish(panel);
  },

  "failure shows error and hint inline and keeps the row": async () => {
    const panel = await open(listResult(sample()), () => textResult({ error: "release not found", hint: "It may already be deleted. Do not retry." }, true));
    const row = rowFor(panel, tok(2));
    await row.getByRole("button", { name: "Delete" }).click();
    await armed(panel);
    await row.getByRole("button", { name: "Confirm delete" }).click();
    await row.getByText("release not found").waitFor();
    assert.match(await row.textContent(), /It may already be deleted/);
    assert.equal((await names(panel)).length, 5);
    assert.equal(await row.getByRole("button", { name: "Delete" }).isDisabled(), false);
    await finish(panel);
  },

  "buttons are disabled while a call runs": async () => {
    let release;
    const gate = new Promise((r) => { release = r; });
    const panel = await open(listResult(sample()), async () => { await gate; return textResult({ ok: true }); });
    const row = rowFor(panel, tok(2));
    await row.getByRole("button", { name: "Delete" }).click();
    await armed(panel);
    await row.getByRole("button", { name: "Confirm delete" }).click();
    await panel.page.waitForTimeout(100);
    const states = await row.locator("button").evaluateAll((bs) => bs.map((b) => b.disabled));
    assert.ok(states.length >= 3 && states.every(Boolean), JSON.stringify(states));
    release();
    await panel.frame.waitForSelector(`tr[data-token="${tok(2)}"]`, { state: "detached" });
    await finish(panel);
  },

  "open and copy use the bridge": async () => {
    const panel = await open(listResult(sample()));
    const row = rowFor(panel, tok(1));
    await row.getByRole("button", { name: "Open" }).click();
    const m = await panel.waitFor("ui/open-link");
    assert.equal(m[0].params.url, `${BASE}/${tok(1)}/`);
    await panel.frame.evaluate(() => { window.__copied = []; Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText: (t) => { window.__copied.push(t); return Promise.resolve(); } } }); });
    await row.getByRole("button", { name: "Copy" }).click();
    await row.getByRole("button", { name: "Copied" }).waitFor();
    assert.deepEqual(await panel.frame.evaluate(() => window.__copied), [`${BASE}/${tok(1)}/`]);
    await finish(panel);
  },

  "expired releases: badge, what happens to the files, Restore and the header count": async () => {
    for (const phone of PHONES) {
      const panel = await openPanel("releases.html", { phone });
      opened.push(panel);
      await panel.toolResult(expiryList());
      await panel.frame.waitForSelector("#rows tr");
      const size = await fmtBytes(panel, 700 + 900);
      assert.match(await head(panel), /· 1 expiring within 7 days · 2 expired \(/);
      assert.ok((await head(panel)).endsWith("2 expired (" + size + ")"), await head(panel));
      const cell = (n) => rowFor(panel, tok(n)).locator(".c-exp").textContent();
      assert.equal(await cell(1), "20 daysstops working");
      assert.equal(await cell(2), "3 daysthen deleted");
      assert.equal(await cell(3), "Expiredfiles kept");
      assert.equal(await cell(4), "Expiredabout to be deleted");
      assert.equal(await cell(5), "Never");
      for (const n of [3, 4]) {
        assert.deepEqual(await rowFor(panel, tok(n)).locator("button").allTextContents(), ["Open", "Copy", "Restore 30 days", "Delete"]);
      }
      assert.deepEqual(await rowFor(panel, tok(1)).locator("button").allTextContents(), ["Open", "Copy", "Keep forever", "Delete"]);
      await expectPhoneFit(panel, "list with expired releases");
      await rowFor(panel, tok(3)).getByRole("button", { name: "Delete" }).tap();
      await rowFor(panel, tok(3)).getByRole("button", { name: "Confirm delete" }).waitFor();
      await expectPhoneFit(panel, "delete confirmation on an expired release");
      await finish(panel);
    }
  },

  "the expiring total follows the server's count, not this browser's clock": async () => {
    // Release 2 is the one the server counted; release 1 has 20 days left.
    for (const phone of PHONES) {
      for (const skew of [-400, 400]) {
        const panel = await openPanel("releases.html", { phone, onCall: () => textResult({ ok: true }) });
        opened.push(panel);
        await panel.toolResult(expiryList(skew));
        await panel.frame.waitForSelector("#rows tr");
        for (const [n, expiring] of [[1, 1], [2, 0]]) {
          const row = rowFor(panel, tok(n));
          await row.getByRole("button", { name: "Delete" }).tap();
          await armed(panel);
          await row.getByRole("button", { name: "Confirm delete" }).tap();
          await row.waitFor({ state: "detached" });
          assert.ok((await head(panel)).includes(expiring + " expiring within 7 days"), `skew ${skew}, after deleting ${n}`);
        }
        await expectPhoneFit(panel, "after deleting live releases");
        await finish(panel);
      }
    }
  },

  "restore and delete keep the totals right, with truncated lists and any clock": async () => {
    // Server totals include releases beyond the listed ones. The browser's
    // clock is years ahead or behind: expired still comes from the server.
    for (const phone of PHONES) {
      for (const skew of [-400, 400]) {
        const panel = await openPanel("releases.html", {
          phone,
          onCall: (name, args) => name === "delete_release" ? textResult({ ok: true })
            : textResult(view(3, { after_expiry: "keep", bytes: 700, expires_at: iso(skew + 30) })),
        });
        opened.push(panel);
        await panel.toolResult(expiryList(skew, { count: 2000, total_bytes: 100000, truncated: true,
          expiring_within_7_days: 40, expired_count: 10, expired_bytes: 50000 }));
        await panel.frame.waitForSelector("#rows tr");
        const header = async (count, bytes, expiring, expired, expiredBytes) => {
          const want = `${count} releases · ${await fmtBytes(panel, bytes)} in total · ${expiring} expiring within 7 days · ${expired} expired (${await fmtBytes(panel, expiredBytes)})`;
          assert.equal(await head(panel), want, "clock skew " + skew);
        };
        await header(2000, 100000, 40, 10, 50000);
        assert.match(await rowFor(panel, tok(3)).textContent(), /Expired/);
        assert.doesNotMatch(await rowFor(panel, tok(1)).textContent(), /Expired/);
        await rowFor(panel, tok(3)).getByRole("button", { name: "Restore 30 days" }).tap();
        await rowFor(panel, tok(3)).getByRole("button", { name: "Keep forever" }).waitFor();
        assert.deepEqual(panel.calls, [{ name: "set_expiry", args: { token: tok(3), expires_in_days: 30, after_expiry: "keep" } }]);
        assert.doesNotMatch(await rowFor(panel, tok(3)).textContent(), /Expired/);
        await header(2000, 100000, 40, 9, 49300);
        await expectPhoneFit(panel, "after restore");
        const row = rowFor(panel, tok(4));
        await row.getByRole("button", { name: "Delete" }).tap();
        await armed(panel);
        await row.getByRole("button", { name: "Confirm delete" }).tap();
        await row.waitFor({ state: "detached" });
        await header(1999, 99100, 40, 8, 48400);
        await expectPhoneFit(panel, "after deleting an expired release");
        await finish(panel);
      }
    }
  },

  "one expired and one expiring release: only the expiring one lowers the expiring count": async () => {
    for (const phone of PHONES) {
      for (const action of ["restore", "delete"]) {
        const panel = await openPanel("releases.html", {
          phone,
          onCall: (name) => textResult(name === "delete_release" ? { ok: true } : view(1, { after_expiry: "keep", expires_at: iso(30) })),
        });
        opened.push(panel);
        await panel.toolResult(listResult([
          view(1, { after_expiry: "delete", expired: true, expires_at: iso(-1) }),
          view(2, { after_expiry: "keep", expires_at: iso(2) }),
        ], { expiring_within_7_days: 1, expired_count: 1, expired_bytes: 1001 }));
        const remove = async (n) => {
          const row = rowFor(panel, tok(n));
          await row.getByRole("button", { name: "Delete" }).tap();
          await armed(panel);
          await row.getByRole("button", { name: "Confirm delete" }).tap();
          await row.waitFor({ state: "detached" });
        };
        assert.match(await head(panel), /· 1 expiring within 7 days · 1 expired \(/);
        if (action === "restore") {
          await rowFor(panel, tok(1)).getByRole("button", { name: "Restore 30 days" }).tap();
          await rowFor(panel, tok(1)).getByRole("button", { name: "Keep forever" }).waitFor();
        } else {
          await remove(1);
        }
        assert.match(await head(panel), /· 1 expiring within 7 days$/, action);
        await expectPhoneFit(panel, "expired row " + action + "d");
        await remove(2);
        assert.match(await head(panel), /· 0 expiring within 7 days$/, action);
        await finish(panel);
      }
    }
  },

  "an expired release with unknown access offers only Delete": async () => {
    for (const phone of PHONES) {
      const unknown = view(1, { access: "unknown", after_expiry: "keep", expired: true, expires_at: iso(-1) });
      delete unknown.protected;
      const panel = await openPanel("releases.html", { phone });
      opened.push(panel);
      await panel.toolResult(listResult([unknown], { expiring_within_7_days: 0, expired_count: 1, expired_bytes: 1001 }));
      const row = rowFor(panel, tok(1));
      assert.match(await row.textContent(), /Expired/);
      assert.deepEqual(await row.locator("button").allTextContents(), ["Delete"]);
      await expectPhoneFit(panel, "expired with unknown access");
      await finish(panel);
    }
  },

  "rows say when comments are on, with the open count": async () => {
    for (const phone of PHONES) {
      const panel = await openPanel("releases.html", { phone });
      opened.push(panel);
      await panel.toolResult(listResult([
        view(1, { protected: true, comments: true, open_comments: 1000 }),
        view(2, { protected: true, comments: true, open_comments: 0 }),
        view(3, { protected: true, comments: false, open_comments: 2 }),
        view(4),
      ]));
      for (const [n, want] of [[1, "Comments on, 1000 open"], [2, "Comments on, 0 open"], [3, null], [4, null]]) {
        const access = rowFor(panel, tok(n)).locator(".c-access");
        const got = await access.textContent();
        assert.equal(got.includes("Comments"), want !== null, got);
        if (want) assert.ok(got.includes(want), got);
      }
      await expectPhoneFit(panel, "rows with comments");
      await finish(panel);
    }
  },

  "a failed restore leaves the row expired and the totals alone": async () => {
    for (const phone of PHONES) {
      const panel = await openPanel("releases.html", { phone, onCall: () => textResult({ error: "rate limited", hint: "Wait a minute, then try again." }, true) });
      opened.push(panel);
      await panel.toolResult(expiryList());
      const before = await head(panel);
      const row = rowFor(panel, tok(3));
      await row.getByRole("button", { name: "Restore 30 days" }).tap();
      await row.locator(".rowerr").waitFor();
      assert.equal(await head(panel), before);
      assert.equal(await row.getByRole("button", { name: "Restore 30 days" }).isDisabled(), false);
      await expectPhoneFit(panel, "failed restore");
      await finish(panel);
    }
  },

  "the expired count leaves the header when the last expired release goes": async () => {
    for (const phone of PHONES) {
      const panel = await openPanel("releases.html", { phone, onCall: () => textResult({ ok: true }) });
      opened.push(panel);
      await panel.toolResult(listResult([view(1, { after_expiry: "keep", expired: true, expires_at: iso(-1) })],
        { expiring_within_7_days: 0, expired_count: 1, expired_bytes: 1001 }));
      assert.match(await head(panel), /1 expired \(/);
      const row = rowFor(panel, tok(1));
      await row.getByRole("button", { name: "Delete" }).tap();
      await armed(panel);
      await row.getByRole("button", { name: "Confirm delete" }).tap();
      await row.waitFor({ state: "detached" });
      assert.equal(await head(panel), "0 releases · 0 B in total · 0 expiring within 7 days");
      await expectPhoneFit(panel, "nothing left");
      await finish(panel);
    }
  },

  "label with HTML renders as text": async () => {
    const evil = `<img src=x onerror="window.__pwned=1"><b>bold</b>`;
    const panel = await open(listResult([view(1, { label: evil })]));
    assert.deepEqual(await names(panel), [evil]);
    assert.equal(await panel.frame.locator("#rows img, #rows b").count(), 0);
    assert.equal(await panel.frame.evaluate(() => window.__pwned), undefined);
    await finish(panel);
  },

  "foreign url is withheld": async () => {
    const panel = await open(listResult([view(1, { label: "Ours" }), view(2, { label: "Theirs", url: "https://evil.example.net/x/" })]));
    const bad = rowFor(panel, tok(2));
    assert.match(await bad.textContent(), /link withheld/);
    assert.equal(await bad.getByRole("button", { name: "Open" }).count(), 0);
    assert.equal(await bad.getByRole("button", { name: "Copy" }).count(), 0);
    assert.equal(await bad.getByRole("button", { name: "Delete" }).count(), 1);
    assert.equal(await rowFor(panel, tok(1)).getByRole("button", { name: "Open" }).count(), 1);
    await finish(panel);
  },

  "renders 1,000 rows quickly": async () => {
    const many = Array.from({ length: 1000 }, (_, i) => view(i + 1, { label: `Release ${i + 1}`, expires_at: i % 3 ? iso(i % 40) : null }));
    const panel = await open(null);
    const t0 = Date.now();
    await panel.toolResult(listResult(many, { truncated: true }));
    await panel.frame.waitForFunction(() => document.querySelectorAll("#rows tr").length === 1000);
    const ms = Date.now() - t0;
    assert.ok(ms < 2000, `render took ${ms} ms`);
    const t1 = Date.now();
    await panel.frame.fill("#filter", "Release 99");
    await panel.frame.selectOption("#sort", "largest");
    assert.ok(Date.now() - t1 < 2000, "filter and sort stay quick");
    await finish(panel);
  },
});

// Close browsers left open by failed tests so the process can exit.
await Promise.all(opened.map((p) => p.close().catch(() => {})));
