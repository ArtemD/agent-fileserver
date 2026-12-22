// Browser tests for the release card panel (ui/release.html), run with
// `node tests/ui_release.test.mjs` against the mock MCP Apps host.
import assert from "node:assert/strict";
import { openPanel, textResult, run, BASE, expectContentSize, expectPhoneFit, PHONES } from "./ui_host.mjs";

const TOKEN = "AbCdEfGhIjKlMnOpQrStUv";
const DAY = 86400000;

function pad(x) { return (x < 10 ? "0" : "") + x; }
function fmt(iso) {
  const d = new Date(iso);
  return pad(d.getDate()) + "." + pad(d.getMonth() + 1) + "." + d.getFullYear() + " " + pad(d.getHours()) + ":" + pad(d.getMinutes());
}
function view(over = {}) {
  return {
    token: TOKEN, url: BASE + "/" + TOKEN + "/", label: "", created_at: new Date(Date.now() - 3 * DAY).toISOString(),
    expires_at: new Date(Date.now() + 20 * DAY + 3600000).toISOString(), source_basename: "site", files: 2, bytes: 1234,
    spa: false, protected: false, ...over,
  };
}

async function withPanel(opts, fn) {
  const panel = await openPanel("release.html", opts);
  try {
    await fn(panel);
    assert.deepEqual(panel.errors, [], "no console or page errors");
  } finally {
    await panel.close();
  }
}
const text = (panel) => panel.frame.locator("body").innerText();
const btn = (panel, name) => panel.frame.getByRole("button", { name, exact: true });
const waitText = (panel, s) => panel.frame.getByText(s).first().waitFor({ timeout: 5000 });

await run("ui_release", {
  "fits a phone and can be used by touch in every state": async () => {
    const long = "quarterly-report-final-version-without-any-spaces-at-all.pdf";
    for (const phone of PHONES) {
      let answer = textResult({ error: "rate limited", hint: "Wait a minute, then try again. Retrying is safe." }, true);
      await withPanel({ phone, onCall: () => answer }, async (p) => {
        await expectPhoneFit(p, "waiting");
        await p.toolResult(textResult(view({ original_filename: long, url: BASE + "/" + TOKEN + "/" + long, protected: true, username: "viewer",
          updated_at: new Date().toISOString(), expires_at: new Date(Date.now() + 3 * DAY).toISOString() })));
        await waitText(p, "Password: viewer");
        await expectPhoneFit(p, "protected release with a long name");
        await btn(p, "Keep forever").tap();
        await waitText(p, "rate limited");
        await expectPhoneFit(p, "a failed action with its hint");
        answer = textResult(view({ expires_at: null }));
        await btn(p, "Keep forever").tap();
        await waitText(p, "Never expires");
        await expectPhoneFit(p, "after a successful action");
        await p.toolResult(textResult(view({ url: "https://evil.example.net/" + long })));
        await waitText(p, "link withheld");
        await expectPhoneFit(p, "link withheld");
        await p.toolResult(textResult({ error: "release not found", hint: "The token is wrong or the release was deleted. Call list_releases." }, true));
        await waitText(p, "release not found");
        await expectPhoneFit(p, "error result");
      });
    }
  },

  "says when comments are on, with the open count, as text only": async () => {
    for (const phone of PHONES) {
      await withPanel({ phone, onCall: () => textResult(view({ comments: true, expires_at: null })) }, async (p) => {
        const shown = () => p.frame.locator(".badge", { hasText: "Comments" }).allTextContents();
        await p.toolResult(textResult(view({ protected: true, comments: true, comments_status: { enabled: true, open_comments: 12 } })));
        await waitText(p, "Comments on, 12 open");
        await expectPhoneFit(p, "comments on");
        // set_expiry reports no count; the card keeps the one it showed.
        await btn(p, "Keep forever").tap();
        await waitText(p, "Never expires");
        assert.deepEqual(await shown(), ["Comments on, 12 open"]);
        await p.toolResult(textResult(view({ protected: true, comments: true })));
        await p.frame.getByText("Comments on", { exact: true }).waitFor();
        await expectPhoneFit(p, "comments on, count unknown");
        await p.toolResult(textResult(view({ label: "Off", comments_status: { enabled: false, open_comments: 3, reason: "off" } })));
        await waitText(p, "Off");
        assert.deepEqual(await shown(), []);
      });
    }
  },

  "reports its content height, grows and shrinks with it, never resends a size": () => withPanel({}, async (p) => {
    const waiting = await expectContentSize(p);
    await p.toolResult(textResult(view({ label: "My site" })));
    await waitText(p, "My site");
    const card = await expectContentSize(p);
    assert.ok(card.height > waiting.height, "the card is taller than the waiting line");
    await p.notify("ui/notifications/tool-cancelled", {});
    await waitText(p, "Cancelled.");
    const cancelled = await expectContentSize(p);
    assert.ok(cancelled.height < card.height, "the panel reports a smaller size after its content shrinks");
  }),

  "waiting state before a result": () => withPanel({}, async (p) => {
    assert.match(await text(p), /Waiting for the result…/);
  }),

  "tool-cancelled shows Cancelled.": () => withPanel({}, async (p) => {
    await p.notify("ui/notifications/tool-cancelled", {});
    await waitText(p, "Cancelled.");
  }),

  "renders a public release with all fields": () => withPanel({}, async (p) => {
    const v = view({ label: "My site", updated_at: new Date().toISOString() });
    await p.toolResult(textResult(v));
    await waitText(p, "My site");
    const t = await text(p);
    assert.ok(t.includes(v.url));
    assert.ok(t.includes("Public"));
    assert.ok(t.includes("1.2 KB"));
    assert.ok(t.includes("2 files"));
    assert.ok(t.includes("Created " + fmt(v.created_at)));
    assert.ok(t.includes("Updated " + fmt(v.updated_at)));
    assert.match(t, /Expires \d\d\.\d\d\.\d{4} \d\d:\d\d \(in 21 days\)/);
    assert.equal(await p.frame.locator(".badge.warn").count(), 0, "no warn badge at 21 days");
    for (const n of ["Copy", "Open", "Keep 30 days", "Keep 1 year", "Keep forever"]) {
      assert.equal(await btn(p, n).count(), 1, n);
    }
    assert.ok(!t.includes("notice"));
  }),

  "title falls back to original filename then source basename and file count is singular": () => withPanel({}, async (p) => {
    await p.toolResult(textResult(view({ original_filename: "report.pdf", files: 1 })));
    await waitText(p, "report.pdf");
    assert.ok((await text(p)).includes("1 file") && !(await text(p)).includes("1 files"));
    await p.toolResult(textResult(view({ source_basename: "mysite" })));
    await waitText(p, "mysite");
  }),

  "notice text is not shown": () => withPanel({}, async (p) => {
    await p.toolResult(textResult(view({ notice: "Tell the user this secret model note" })));
    await waitText(p, "Public");
    assert.ok(!(await text(p)).includes("secret model note"));
  }),

  "protected release shows password badge": () => withPanel({}, async (p) => {
    await p.toolResult(textResult(view({ protected: true, username: "viewer" })));
    await waitText(p, "Password: viewer");
    assert.ok(!(await text(p)).includes("Public"));
  }),

  "Keep buttons are offered only when they extend the shown expiry": async () => {
    const at = (ms) => new Date(Date.now() + ms).toISOString();
    const all = ["Keep 30 days", "Keep 1 year", "Keep forever"];
    const cases = [
      ["never expires", null, []],
      ["invalid date", "not-a-date", ["Keep forever"]],
      ["expired", at(-2 * DAY), ["Restore for 30 days", "Restore for 1 year", "Restore forever"]],
      ["20 days left", at(20 * DAY), all],
      ["just set to 30 days", at(30 * DAY), ["Keep 1 year", "Keep forever"]],
      ["45 days left", at(45 * DAY), ["Keep 1 year", "Keep forever"]],
      ["just set to 1 year", at(365 * DAY), ["Keep forever"]],
      ["10 years left", at(3650 * DAY), ["Keep forever"]],
    ];
    for (const phone of PHONES) {
      await withPanel({ phone }, async (p) => {
        for (const [title, expires_at, want] of cases) {
          await p.toolResult(textResult(view({ label: title, expires_at })));
          await waitText(p, title);
          const got = await p.frame.getByRole("button", { name: /^(Keep|Restore)/ }).allTextContents();
          assert.deepEqual(got, want, title);
          await expectPhoneFit(p, title);
        }
      });
    }
  },

  "Saved stays visible and announced when no Keep button is left": async () => {
    for (const phone of PHONES) {
      await withPanel({ phone, onCall: () => textResult(view({ expires_at: null })) }, async (p) => {
        await p.toolResult(textResult(view()));
        await btn(p, "Keep forever").tap();
        const saved = p.frame.getByRole("status").filter({ hasText: "Saved" });
        await saved.waitFor();
        assert.equal(await saved.isVisible(), true);
        assert.equal(await p.frame.getByRole("button", { name: /^Keep/ }).count(), 0);
        await expectPhoneFit(p, "saved with no Keep button left");
      });
    }
  },

  "a refused Open is shown, for a rejected request and an isError result": async () => {
    for (const openLink of ["reject", "isError"]) {
      for (const phone of PHONES) {
        await withPanel({ phone, openLink }, async (p) => {
          await p.toolResult(textResult(view()));
          await btn(p, "Open").tap();
          await waitText(p, "The host did not open the link.");
          await expectPhoneFit(p, "refused Open, " + openLink);
          await p.page.evaluate(() => { window.__openLink = ""; });
          await btn(p, "Open").tap();
          await p.frame.getByText("The host did not open the link.").waitFor({ state: "detached" });
        });
      }
    }
  },

  "expiring soon shows a warn badge": () => withPanel({}, async (p) => {
    await p.toolResult(textResult(view({ expires_at: new Date(Date.now() + 2 * DAY).toISOString() })));
    await waitText(p, "(in 2 days)");
    assert.equal(await p.frame.locator(".badge.warn").count(), 1);
  }),

  "expired release shows Expired": () => withPanel({}, async (p) => {
    await p.toolResult(textResult(view({ expires_at: new Date(Date.now() - 2 * DAY).toISOString() })));
    await p.frame.locator(".badge.danger", { hasText: "Expired" }).waitFor();
    assert.ok(!/\(in /.test(await text(p)));
  }),

  "says whether the files stop working or are deleted, and offers Restore once expired": async () => {
    const later = new Date(Date.now() + 20 * DAY + 3600000).toISOString();
    const past = new Date(Date.now() - 2 * DAY).toISOString();
    const restore = ["Restore for 30 days", "Restore for 1 year", "Restore forever"];
    const keeps = ["Keep 1 year", "Keep forever"];
    const gone = "The link no longer works.";
    const cases = [
      // title, view fields, expected line, expired badge, buttons
      ["keeps", { after_expiry: "keep", expires_at: later }, "Stops working " + fmt(later) + " (in 21 days)", false, ["Keep 30 days", ...keeps]],
      ["deletes", { after_expiry: "delete", expires_at: later }, "Deleted " + fmt(later) + " (in 21 days)", false, ["Keep 30 days", ...keeps]],
      ["expired and kept", { after_expiry: "keep", expired: true, expires_at: past }, gone + " The files are kept.", true, restore],
      ["expired, to be deleted", { after_expiry: "delete", expired: true, expires_at: past }, gone + " The release is about to be deleted.", true, restore],
      ["expired, access unknown", { after_expiry: "keep", expired: true, expires_at: past, access: "unknown" }, gone + " The files are kept.", true, []],
      // The server's answer wins over this browser's clock, both ways.
      ["expired, clock behind", { after_expiry: "keep", expired: true, expires_at: later }, gone + " The files are kept.", true, restore],
      ["live, clock ahead", { after_expiry: "keep", expires_at: past }, "Stops working " + fmt(past), false, ["Keep 30 days", ...keeps]],
    ];
    for (const phone of PHONES) {
      await withPanel({ phone }, async (p) => {
        for (const [title, over, line, expired, want] of cases) {
          await p.toolResult(textResult(view({ label: title, ...over })));
          await p.frame.getByText(title, { exact: true }).waitFor();
          const t = await text(p);
          assert.ok(t.includes(line), title + ": " + t);
          assert.equal(await p.frame.locator(".badge.danger", { hasText: "Expired" }).count(), expired ? 1 : 0, title);
          assert.equal(t.includes(gone), expired, title);
          assert.ok(!/\(in -?0 days?\)/.test(t), title);
          assert.deepEqual(await p.frame.getByRole("button", { name: /^(Keep|Restore)/ }).allTextContents(), want, title);
          assert.equal(await p.frame.getByRole("button", { name: /delete/i }).count(), 0, "the card has no delete button");
          await expectPhoneFit(p, title);
        }
      });
    }
  },

  "Restore sends set_expiry with after_expiry keep and brings the release back": async () => {
    for (const phone of PHONES) {
      for (const [button, days] of [["Restore for 30 days", 30], ["Restore for 1 year", 365], ["Restore forever", 0]]) {
        let release;
        const gate = new Promise((r) => { release = r; });
        const expires_at = days ? new Date(Date.now() + days * DAY).toISOString() : null;
        await withPanel({ phone, onCall: async () => { await gate; return textResult(view({ after_expiry: "keep", expires_at })); } }, async (p) => {
          await p.toolResult(textResult(view({ after_expiry: "keep", expired: true, expires_at: new Date(Date.now() - DAY).toISOString() })));
          await btn(p, button).tap();
          await p.frame.locator("button:disabled").first().waitFor();
          await expectPhoneFit(p, "restoring");
          release();
          await waitText(p, "Saved");
          assert.deepEqual(p.calls, [{ name: "set_expiry", args: { token: TOKEN, expires_in_days: days, after_expiry: "keep" } }]);
          assert.equal(await p.frame.getByRole("button", { name: /^Restore/ }).count(), 0);
          assert.ok(!(await text(p)).includes("Expired"));
          await waitText(p, days ? "Stops working " + fmt(expires_at) : "Never expires");
          await expectPhoneFit(p, "restored with " + button);
        });
      }
    }
  },

  "a failed Restore keeps the release expired and shows the hint": async () => {
    for (const phone of PHONES) {
      await withPanel({ phone, onCall: () => textResult({ error: "rate limited", hint: "Wait a minute, then try again." }, true) }, async (p) => {
        await p.toolResult(textResult(view({ after_expiry: "keep", expired: true, expires_at: new Date(Date.now() - DAY).toISOString() })));
        await btn(p, "Restore forever").tap();
        await waitText(p, "rate limited");
        assert.equal(await btn(p, "Restore forever").isDisabled(), false);
        assert.ok((await text(p)).includes("Expired"));
        await expectPhoneFit(p, "failed restore");
      });
    }
  },

  "foreign and javascript URLs are withheld": () => withPanel({}, async (p) => {
    for (const url of ["https://files.example.com.evil/x", "javascript:alert(1)", "https://files.example.com@evil.example/x", "http://files.example.com/x"]) {
      await p.toolResult(textResult(view({ url })));
      await waitText(p, "link withheld");
      assert.equal(await btn(p, "Open").count(), 0, url);
      assert.equal(await btn(p, "Copy").count(), 0, url);
      assert.ok(!(await text(p)).includes(url), "the URL is not displayed: " + url);
      assert.equal(await p.frame.locator("a").count(), 0);
    }
    assert.equal((await p.messages("ui/open-link")).length, 0);
  }),

  "error result shows error, hint, entry and reason": () => withPanel({}, async (p) => {
    await p.toolResult(textResult({ error: "invalid path", hint: "Rename the file and retry.", entry: "a/../b", reason: "traversal" }, true));
    await waitText(p, "invalid path");
    const t = await text(p);
    assert.ok(t.includes("Rename the file and retry."));
    assert.ok(t.includes("a/../b"));
    assert.ok(t.includes("traversal"));
    assert.equal(await btn(p, "Keep 1 year").count(), 0);
  }),

  "Keep 1 year calls set_expiry, re-renders and updates model context": () => withPanel({
    onCall: (name, args) => {
      assert.equal(name, "set_expiry");
      return textResult(view({ expires_at: new Date(Date.now() + 365 * DAY).toISOString(), label: "after" }));
    },
  }, async (p) => {
    await p.toolResult(textResult(view({ label: "before" })));
    await waitText(p, "before");
    await btn(p, "Keep 1 year").click();
    await waitText(p, "Saved");
    assert.deepEqual(p.calls, [{ name: "set_expiry", args: { token: TOKEN, expires_in_days: 365 } }]);
    const t = await text(p);
    assert.ok(t.includes("after") && !t.includes("before"));
    assert.match(t, /\(in 365 days\)/);
    const ctx = await p.waitFor("ui/update-model-context");
    assert.match(ctx[0].params.content[0].text, new RegExp("^Release " + TOKEN + " now expires at \\d{4}-"));
  }),

  "Keep forever sends 0 and reports never expires in context": () => withPanel({
    onCall: () => textResult(view({ expires_at: null })),
  }, async (p) => {
    await p.toolResult(textResult(view()));
    await btn(p, "Keep forever").click();
    await waitText(p, "Never expires");
    assert.deepEqual(p.calls[0].args, { token: TOKEN, expires_in_days: 0 });
    const ctx = await p.waitFor("ui/update-model-context");
    assert.equal(ctx[0].params.content[0].text, "Release " + TOKEN + " now never expires");
    assert.equal(await btn(p, "Keep forever").count(), 0);
  }),

  "buttons are disabled while set_expiry runs": () => {
    let release;
    const gate = new Promise((r) => { release = r; });
    return withPanel({ onCall: async () => { await gate; return textResult(view({ label: "done" })); } }, async (p) => {
      await p.toolResult(textResult(view()));
      await btn(p, "Keep 30 days").click();
      await p.frame.locator("button:disabled").first().waitFor();
      for (const n of ["Keep 30 days", "Keep 1 year", "Keep forever"]) {
        assert.equal(await btn(p, n).isDisabled(), true, n);
      }
      release();
      await waitText(p, "Saved");
      assert.equal(await btn(p, "Keep 30 days").isDisabled(), false);
    });
  },

  "set_expiry error shows the hint and re-enables the buttons": () => withPanel({
    onCall: () => textResult({ error: "release not found", hint: "List releases and use a current token." }, true),
  }, async (p) => {
    await p.toolResult(textResult(view({ label: "keepme" })));
    await btn(p, "Keep 30 days").click();
    await waitText(p, "release not found");
    const t = await text(p);
    assert.ok(t.includes("List releases and use a current token."));
    assert.ok(t.includes("keepme"), "the release stays visible");
    assert.ok(!t.includes("Saved"));
    assert.equal(await btn(p, "Keep 30 days").isDisabled(), false);
    assert.equal((await p.messages("ui/update-model-context")).length, 0);
  }),

  "Open sends ui/open-link with the URL": () => withPanel({}, async (p) => {
    const v = view();
    await p.toolResult(textResult(v));
    await btn(p, "Open").click();
    const msgs = await p.waitFor("ui/open-link");
    assert.equal(msgs.length, 1);
    assert.deepEqual(msgs[0].params, { url: v.url });
  }),

  "Copy writes the URL and shows Copied": () => withPanel({}, async (p) => {
    const v = view();
    await p.toolResult(textResult(v));
    await waitText(p, "Public");
    await p.frame.evaluate(() => { window.__copied = null; Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText: (t) => { window.__copied = t; return Promise.resolve(); } } }); });
    await btn(p, "Copy").click();
    await waitText(p, "Copied");
    assert.equal(await p.frame.evaluate(() => window.__copied), v.url);
  }),

  "failed copy selects the URL text": () => withPanel({}, async (p) => {
    const v = view();
    await p.toolResult(textResult(v));
    await waitText(p, "Public");
    await p.frame.evaluate(() => { Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText: () => Promise.reject(new Error("denied")) } }); });
    await btn(p, "Copy").click();
    await waitText(p, "Copy failed");
    assert.ok(!(await text(p)).includes("Copied"));
    assert.equal(await p.frame.evaluate(() => String(window.getSelection())), v.url);
  }),

  "copy without a clipboard API selects the URL text": () => withPanel({}, async (p) => {
    const v = view();
    await p.toolResult(textResult(v));
    await waitText(p, "Public");
    await p.frame.evaluate(() => { Object.defineProperty(navigator, "clipboard", { configurable: true, value: undefined }); });
    await btn(p, "Copy").click();
    await waitText(p, "Copy failed");
    assert.equal(await p.frame.evaluate(() => String(window.getSelection())), v.url);
  }),

  "a label with markup is rendered as text": () => withPanel({}, async (p) => {
    const label = "<img src=x onerror=alert(1)>";
    await p.toolResult(textResult(view({ label })));
    await waitText(p, label);
    assert.equal(await p.frame.locator("img").count(), 0);
    assert.ok((await text(p)).includes(label));
  }),

  "dark theme sets data-theme": () => withPanel({ hostContext: { theme: "dark" } }, async (p) => {
    await p.toolResult(textResult(view()));
    await waitText(p, "Public");
    assert.equal(await p.frame.evaluate(() => document.documentElement.dataset.theme), "dark");
  }),

  "a flat archive without a label is titled Website, not the server temp name": () => withPanel({}, async (p) => {
    await p.toolResult(textResult(view({ label: "", original_filename: undefined, source_basename: "api-extract-123456" })));
    await waitText(p, "Website");
    assert.ok(!(await text(p)).includes("api-extract"));
    const names = await p.frame.evaluate(() => [
      fserver.releaseName({ source_basename: "site" }),
      fserver.releaseName({ label: "Demo", original_filename: "a.pdf" }),
      fserver.releaseName({ original_filename: "a.pdf", source_basename: "a.pdf" }),
    ]);
    assert.deepEqual(names, ["site", "Demo", "a.pdf"]);
  }),
});
