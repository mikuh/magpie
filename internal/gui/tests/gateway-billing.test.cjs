// Gateway › Organization billing. Only the signed-in administrator's panel
// should ask for the ledger. API keys can be copied on demand, sign-in
// tokens appear only when issued or rotated.
const assert = require("node:assert/strict");
const { test } = require("node:test");
const { chromium, webkit } = require("playwright");
const { fixture } = require("./fixtures/caller-keys.cjs");
const { formRows } = require("./form-align.cjs");
const { reach } = require("./reader.cjs");

const keySecret = "sk-org-" + "abcd".repeat(16);

function ledger(events) {
  const orgs = [], prices = [], keys = [], holds = [], entries = [];
  let issued = 0;
  const counts = { calls: 0, input: 0, output: 0, spent: "0.000000" };
  return async (route) => {
    const req = route.request(), action = new URL(req.url()).pathname.slice("/api/billing".length);
    const json = (data) => route.fulfill({ json: data });
    const b = req.postDataJSON();
    events.push({ action, ...b });
    const org = orgs[0];
    switch (action) {
      case "": return json({ currency: "CNY", backend: "postgres", orgs, prices, keys, holds, entries });
      case "/price":
        prices[0] = { ...prices[0], ...b };
        break;
      case "/org":
        orgs[0] = { ...counts, id: "org", balance: "0", held: "0", debt: "0", adminEnabled: false, ...org, ...b };
        return json({ org: orgs[0] });
      case "/admin-rotate":
        org.adminEnabled = true;
        return json({ secret: "fixture-admin-token-" + ++issued });
      case "/admin-revoke":
        org.adminEnabled = false;
        break;
      case "/credit":
        if (!entries.length) {
          // The first reply is lost after the credit. A retry must use
          // exactly the same id even if the UI was redrawn by a poll.
          entries.push({ ...b, id: "topup", kind: "credit", at: new Date().toISOString() });
          org.balance = b.amount;
          return route.fulfill({ status: 503, json: { error: "Lost reply" } });
        }
        break;
      case "/key":
        keys[0] = { id: "key", ...b, ...counts, off: false, copyable: true, masked: "sk-org-…cdabcd" };
        return json({ key: keys[0], secret: keySecret });
      case "/key-reveal":
        assert.equal(req.method(), "POST");
        assert.equal(new URL(req.url()).search, "");
        assert.deepEqual(b, { id: "key" });
        return json({ secret: keySecret });
      case "/key-state":
        keys[0].off = b.off;
        break;
      default: throw new Error(action);
    }
    return json({ ok: true });
  };
}

for (const engine of process.env.BROWSER ? [process.env.BROWSER] : ["chromium", "webkit"]) {
  for (const lang of ["zh", "en", "zh-TW", "ja", "de"]) {
    test(`${engine} ${lang}: set prices, create an organization, retry a credit and copy its API key on demand`, async (t) => {
      const browser = await (engine === "webkit" ? webkit.launch() : chromium.launch({ channel: "chromium" }));
      t.after(() => browser.close());
      const width = lang === "en" ? 1120 : 390;
      const page = await browser.newPage({ viewport: { width, height: 810 }, reducedMotion: "reduce" });
      page.setDefaultTimeout(5000);
      page.setDefaultNavigationTimeout(60000);
      const events = [], errors = [], clipboard = [];
      await page.addInitScript(() => {
        window.secretCopies = [];
        Object.defineProperty(navigator, "clipboard", { value: { writeText: async text => window.secretCopies.push(text) } });
      });
      page.on("pageerror", (e) => errors.push(e.message));
      await page.route("**/*", fixture(lang, lang === "zh" ? "dark" : "light", clipboard));
      const relay = { id: "relay", name: "Relay", icon: "generic", key: { set: true, masked: "sk-…1234" }, models: [{ id: "m", name: "Model", on: true }], agents: [] };
      await page.route("**/api/providers*", (route) => route.fulfill({ json: {
        presets: [], excluded: [],
        providers: [relay, { ...relay, id: "plan", name: "Plan", account: { agent: "plan", user: "me" } }],
        gateway: { running: true, mine: true, window: true, url: "http://127.0.0.1:3999", publicURL: "https://gateway.test/prefix", calls: [],
          groups: [{ id: "group/fast", name: "Fast", members: ["relay/m"] }] },
      } }));
      await page.route("**/api/billing**", ledger(events));
      await page.goto("http://magpie.test/?view=gateway");
      await page.locator("#gatewayKeysOff").waitFor();
      for (const view of ["organizations", "pricing", "billing-usage", "credits"]) {
        assert.ok(!await page.locator(`#nav button[data-view="${view}"]`).isVisible(), "regular installations keep the Gateway panel");
      }
      assert.equal(events.length, 0);
      const box = page.locator("#billing"), ed = page.locator("#modal .bill-edit");
      const click = async (selector) => {
        const btn = box.locator(selector);
        await reach(page, btn);
        await btn.click();
      };
      const fill = (name, value) => ed.locator(`input[name="${name}"]`).fill(value);
      const save = async (confirm) => {
        assert.deepEqual((await formRows(page, ".bill-edit")).filter((row) => Math.abs(row.off) > 2), []);
        await ed.locator(".bar .primary").click();
        if (confirm) await page.locator("dialog.action-confirm .primary").click();
      };
      const closed = () => page.locator("#modal").waitFor({ state: "hidden" });
      await page.locator("#foldBilling").click();
      if (lang !== "en") assert.doesNotMatch(await page.locator("#foldBilling").textContent(), /Organization billing/);
      await click('[data-seg="prices"]');
      assert.match(await box.textContent(), /CNY/);
      assert.match(await box.textContent(), /PostgreSQL/);
      await click(".bill-add");
      assert.match(await ed.locator(".hint").first().textContent(), /CNY/);
      await ed.locator(".bill-pick").click();
      const options = page.locator(".proto-menu .pm-item");
      await options.getByText("group/fast", { exact: true }).waitFor();
      assert.equal(await options.getByText("plan/m", { exact: true }).count(), 0);
      await options.getByText("relay/m", { exact: true }).click();
      if (lang !== "en") assert.doesNotMatch(await ed.textContent(), /Model alias|One case-sensitive alias/);
      await fill("alias", "Studio.v2");
      await fill("input", "1,2");
      await fill("output", "2.000005");
      await fill("cachedInput", "0");
      await fill("reasoning", ",000123");
      await fill("factor", "0.00001");
      await save();
      await ed.locator(".bill-err").waitFor();
      assert.ok(!events.some((x) => x.action === "/price"));
      await fill("factor", "1.05");
      await save();
      await closed();
      await box.locator(".bill-price").waitFor();
      assert.deepEqual(events.find((x) => x.action === "/price"), { action: "/price", currency: "CNY", model: "relay/m", alias: "Studio.v2",
        input: "1.2", output: "2.000005", cachedInput: "0", reasoning: "0.000123", factor: "1.05", off: false });
      assert.match(await box.locator(".bill-special-rate").textContent(), /¥0\.00 · .*¥0\.000123/);
      const search = box.locator(".bill-search");
      await search.fill("unknown");
      await box.locator(".bill-price").waitFor({ state: "hidden" });
      await search.fill("STUDIO");
      await box.locator(".bill-alias code").waitFor();
      assert.equal(await box.locator(".bill-alias code").textContent(), "Studio.v2");
      await click(".bill-price button");
      assert.equal(await ed.locator('[name="alias"]').inputValue(), "Studio.v2");
      assert.equal(await ed.locator('[name="cachedInput"]').inputValue(), "0");
      assert.equal(await ed.locator('[name="reasoning"]').inputValue(), "0.000123");
      await fill("output", ".000001");
      await save();
      await closed();
      await box.locator(".bill-price").getByText("¥0.000001", { exact: false }).waitFor();
      const update = events.filter((x) => x.action === "/price").at(-1);
      assert.equal(update.currency, "CNY");
      for (const field of ["alias", "cachedInput", "reasoning"]) {
        assert.ok(!Object.hasOwn(update, field), "a price-only edit preserves concurrent changes to " + field);
      }
      assert.equal(await box.locator(".bill-alias code").textContent(), "Studio.v2");
      await click('[data-seg="orgs"]');
      await click(".bill-add");
      await fill("name", "Acme");
      await fill("factor", "0.95");
      await save();
      await closed();
      assert.deepEqual(events.find((x) => x.action === "/org"), { action: "/org", name: "Acme", factor: "0.95", off: false });
      await click(".bill-credit");
      assert.match(await ed.locator('[name="amount"]').getAttribute("aria-label"), /CNY/);
      await fill("amount", "12.000005");
      await fill("note", "<invoice>");
      await save(true);
      await ed.getByText("Lost reply").waitFor();
      await page.evaluate(() => renderGatewayView());
      await save(true);
      await closed();
      const credits = events.filter((x) => x.action === "/credit");
      assert.equal(credits.length, 2);
      assert.ok(credits[0].requestID);
      assert.deepEqual(credits[0], credits[1]);
      assert.equal(credits[0].orgID, "org");
      assert.equal(credits[0].currency, "CNY");
      await box.getByText("<invoice>", { exact: false }).waitFor();
      assert.match(await box.locator(".bill-balance").textContent(), /¥12\.000005/);
      assert.equal(await box.locator(".bill-plus").textContent(), "+¥12.000005");
      assert.doesNotMatch(await box.textContent(), /\$|USD/);
      await click(".bill-issue");
      await fill("name", "Finance");
      await save();
      await page.locator("#modal .bill-secret .copy").click();
      await page.locator("#modal .bill-secret .done").waitFor();
      assert.equal(await page.evaluate(() => window.secretCopies.at(-1)), keySecret);
      if (lang === "en") assert.match(await ed.textContent(), /copy it again/);
      await page.locator("#modal .bar .primary").click();
      await closed();
      const reveals = () => events.filter(e => e.action === "/key-reveal").length;
      assert.equal(reveals(), 0);
      assert.ok(!(await page.locator("body").textContent()).includes(keySecret));
      await click(".bill-copy-key");
      await box.locator(".bill-copy-key.done").waitFor();
      assert.equal(reveals(), 1);
      assert.deepEqual(await page.evaluate(() => window.secretCopies), [keySecret, keySecret]);
      assert.ok(!(await page.locator("body").textContent()).includes(keySecret));
      assert.ok(await page.locator("#modal").isHidden());
      const portal = "https://gateway.test/prefix/organization/";
      assert.equal(await box.locator(".bill-portal code").textContent(), portal);
      assert.equal(await box.locator(".bill-admin-revoke").count(), 0);
      const adminChanges = () => events.filter((x) => x.action.startsWith("/admin-"));
      for (let i = 1; i <= 2; i++) {
        await click(".bill-admin-rotate");
        if (lang !== "en") assert.doesNotMatch(await ed.textContent(), /sign-in token|organization administrator/i);
        assert.equal(adminChanges().length, i - 1);
        if (i === 2) {
          if (lang === "en") assert.match(await ed.textContent(), /previous.*immediately/i);
          await ed.locator(".bar button:not(.primary)").click();
          await closed();
          assert.equal(adminChanges().length, 1, "cancelling rotation must keep the token");
          await click(".bill-admin-rotate");
        }
        await save();
        await ed.locator(".bill-secret .copy").click();
        await ed.locator(".bill-secret .done").waitFor();
        assert.equal(await page.evaluate(() => window.secretCopies.at(-1)), "fixture-admin-token-" + i);
        if (lang === "en") assert.match(await ed.textContent(), /appears only once/);
        await ed.locator(".bill-portal .copy").click();
        await ed.locator(".bill-portal .done").waitFor();
        assert.equal(clipboard.at(-1).body.text, portal);
        assert.equal(await ed.evaluate((e) => e.scrollWidth <= e.clientWidth + 1), true);
        await ed.locator(".bar .primary").click();
        await closed();
        await box.locator(".bill-admin-revoke").waitFor();
        assert.doesNotMatch(await page.locator("body").textContent(), /fixture-admin-token/);
      }
      await click(".bill-admin-revoke");
      assert.equal(adminChanges().length, 2);
      await save();
      await closed();
      await box.locator(".bill-admin-revoke").waitFor({ state: "detached" });
      assert.deepEqual(adminChanges(), ["/admin-rotate", "/admin-rotate", "/admin-revoke"].map((action) => ({ action, orgID: "org" })));
      assert.equal(await box.locator(".bill-key:not(.off)").count(), 1);
      await click(".bill-key-state");
      await box.locator(".bill-key.off").waitFor();
      assert.deepEqual(events.find((x) => x.action === "/key-state"), { action: "/key-state", id: "key", off: true });
      assert.equal(reveals(), 1);
      await click(".bill-key.off .bill-copy-key");
      await box.locator(".bill-key.off .bill-copy-key.done").waitFor();
      assert.equal(reveals(), 2);
      assert.equal(await page.evaluate(() => window.secretCopies.at(-1)), keySecret);
      assert.ok(clipboard.filter(e => e.action === "clipboard").every(e => e.body.text === portal), "never post secrets to /api/copy");
      await click(".bill-edit-org");
      await fill("factor", "1.15");
      await ed.getByRole("checkbox").check();
      await save();
      await closed();
      assert.deepEqual(events.filter((x) => x.action === "/org").at(-1), { action: "/org", id: "org", name: "Acme", factor: "1.15", off: true });
      assert.equal(await box.evaluate((b) => b.scrollWidth <= b.clientWidth + 1 && document.documentElement.scrollWidth <= innerWidth + 1), true);
      assert.deepEqual(errors, []);
    });
  }

  test(`${engine}: old ledgers stay in USD, a changed or unknown currency blocks stale writes`, async (t) => {
    const browser = await (engine === "webkit" ? webkit.launch() : chromium.launch({ channel: "chromium" }));
    t.after(() => browser.close());
    const page = await browser.newPage({ viewport: { width: 1100, height: 900 }, reducedMotion: "reduce" });
    page.setDefaultTimeout(5000);
    page.setDefaultNavigationTimeout(60000);
    await page.route("**/*", fixture("en", "light", []));
    const org = { id: "team", name: "Team", balance: "0.000001", spent: "0", held: "0", debt: "0", factor: "1", calls: 0, input: 0, output: 0 };
    const writes = [];
    let currency = null;
    await page.route("**/api/billing", (route) => route.fulfill({ json: { currency, orgs: [org], keys: [], prices: [], entries: [], holds: [] } }));
    await page.route("**/api/billing/credit", (route) => {
      writes.push(route.request().postDataJSON());
      currency = "CNY";
      return route.fulfill({ status: 409, json: { error: "Ledger replaced" } });
    });
    await page.goto("http://magpie.test/?view=gateway");
    await page.locator("#foldBilling").click();
    const box = page.locator("#billing"), ed = page.locator("#modal .bill-edit");
    await box.locator(".bill-err").filter({ hasText: /currency/ }).waitFor();
    assert.equal(await box.locator(".bill-add").count(), 0);
    currency = undefined; // A server predating currency support always used USD.
    await box.locator(".bill-err button").click();
    await box.locator(".bill-org").click();
    assert.match(await box.textContent(), /legacy.*USD/);
    assert.match(await box.textContent(), /SQLite/);
    assert.equal(await box.locator(".bill-portal code").textContent(), "http://127.0.0.1:3999/organization/");
    assert.match(await box.locator(".bill-balance").textContent(), /\$0\.000001/);
    await box.locator(".bill-credit").click();
    const amount = ed.locator('[name="amount"]');
    assert.match(await amount.getAttribute("aria-label"), /USD/);
    await amount.fill("0.000001");
    await ed.locator(".bar .primary").click();
    const question = page.locator("dialog.action-confirm");
    assert.match(await question.textContent(), /\$0\.000001/);
    await question.locator(".primary").click();
    await ed.getByText("Ledger replaced").waitFor();
    await box.locator(".bill-balance").filter({ hasText: "¥0.000001" }).waitFor();
    await ed.locator(".bar .primary").click();
    await ed.locator(".bill-err").filter({ hasText: /currency/ }).waitFor();
    assert.equal(writes.length, 1);
    assert.equal(writes[0].currency, "USD");
    assert.equal(writes[0].amount, "0.000001");
  });

  test(`${engine}: manual settlement requires each separately priced subset and still allows a release`, async (t) => {
    const browser = await (engine === "webkit" ? webkit.launch() : chromium.launch({ channel: "chromium" }));
    t.after(() => browser.close());
    const page = await browser.newPage({ viewport: { width: 390, height: 810 }, reducedMotion: "reduce" });
    page.setDefaultTimeout(5000);
    page.setDefaultNavigationTimeout(60000);
    const resolutions = [];
    const org = { id: "acme", name: "Acme", factor: "1", balance: "1", held: "3", debt: "0", spent: "0", input: 0, output: 0, calls: 0 };
    const hold = { orgID: org.id, kind: "hold", model: "relay/m", at: new Date(Date.now() - 48 * 3600000).toISOString(),
      amount: "1", inputRate: "1", outputRate: "3", cachedInputRate: "0", reasoningRate: "0.5", modelFactor: "1", orgFactor: "1" };
    const holds = [{ ...hold, id: "split" }, { ...hold, id: "same", reasoningRate: "3.00" }, { ...hold, id: "release" }];
    await page.route("**/*", fixture("zh", "dark", [], { lan: true, keys: [] }));
    await page.route("**/api/billing", (route) => route.fulfill({ json: { currency: "CNY", orgs: [org], prices: [], keys: [], entries: [], holds } }));
    await page.route("**/api/billing/resolve", (route) => {
      resolutions.push(route.request().postDataJSON());
      holds.shift();
      return route.fulfill({ json: { ok: true } });
    });
    await page.goto("http://magpie.test/?view=gateway");
    const click = async (btn) => { await reach(page, btn); await btn.click(); };
    await click(page.locator("#foldBilling"));
    await click(page.locator("#billing .bill-org"));
    const ed = page.locator("#modal .bill-edit"), submit = ed.locator(".bar .primary");
    const fill = (name, value) => ed.locator(`input[name="${name}"]`).fill(value);
    const open = async (id, input, output) => {
      await click(page.locator("#billing .bill-entry").filter({ hasText: id }).locator(".bill-resolve"));
      await fill("input", input);
      await fill("output", output);
    };
    const invalid = async (reason) => {
      await submit.click();
      await ed.locator(".bill-err").filter({ hasText: reason }).waitFor();
      assert.equal(await page.locator("dialog.action-confirm").count(), 0);
    };
    const settle = async (summary) => {
      await submit.click();
      assert.match(await page.locator("#actionConfirmMessage").textContent(), summary);
      await page.locator("dialog.action-confirm .primary").click();
      await page.locator("#modal").waitFor({ state: "hidden" });
    };
    await open("split", "7", "3");
    await invalid(/缓存读取/);
    for (const n of ["-1", "1.5", "9007199254740992"]) {
      await fill("cachedTokens", n);
      await invalid(/非负整数/);
    }
    await fill("cachedTokens", "8");
    await invalid(/不能超过 7/);
    await fill("cachedTokens", "0");
    await invalid(/推理/);
    await fill("reasoningTokens", "4");
    await invalid(/不能超过 3/);
    assert.equal(resolutions.length, 0);
    await fill("reasoningTokens", "3");
    await settle(/缓存读取 Token 0.*推理 token 3/i);
    await open("same", "0", "3");
    await settle(/3/);
    await open("release", "0", "0");
    await settle(/释放预扣/);
    assert.deepEqual(resolutions, [
      { id: "split", input: 7, output: 3, cachedTokens: 0, reasoningTokens: 3 },
      { id: "same", input: 0, output: 3 },
      { id: "release", input: 0, output: 0 },
    ]);
  });

  test(`${engine}: usage, outstanding charges, previous prices and recovery belong to the selected organization`, async (t) => {
    const browser = await (engine === "webkit" ? webkit.launch() : chromium.launch({ channel: "chromium" }));
    t.after(() => browser.close());
    const page = await browser.newPage({ viewport: { width: 1100, height: 900 }, reducedMotion: "reduce" });
    page.setDefaultTimeout(5000);
    page.setDefaultNavigationTimeout(60000);
    const errors = [], queries = [], resolutions = [];
    page.on("pageerror", (e) => errors.push(e.message));
    await page.route("**/*", fixture("en", "light", [], { lan: true, keys: [] }));
    const org = { id: "acme", name: "Acme", factor: "1.5", balance: "0", held: "0.5", debt: "0.1", spent: "20.1", input: 980, output: 72, calls: 4 };
    const key = { id: "one", orgID: org.id, name: "Dev", masked: "sk-magpie-org-…abcd", input: 810, output: 41, calls: 3, spent: "16" };
    const keys = [key, { ...key, id: "two", name: "Ops", copyable: false, input: 170, output: 31, calls: 1, spent: "4.1" }, { ...key, orgID: "other", name: "Other key" }];
    const tx = { orgID: org.id, keyID: key.id, model: "relay/m", kind: "charge", at: new Date(Date.now() - 48 * 3600000).toISOString(),
      input: 77, output: 30, amount: "0.000521", inputRate: "1.22", outputRate: "3", modelFactor: "1.3", orgFactor: "0.95" };
    const holds = [{ ...tx, kind: "hold", id: "old" }, { ...tx, kind: "hold", id: "new", at: new Date().toISOString() }];
    // Another organization filled the entire recent window.
    const entries = Array.from({ length: 100 }, (_, i) => ({ ...tx, orgID: "other", id: "tx-" + i }));
    await page.route("**/api/billing", (route) => route.fulfill({ json: { currency: "USD", orgs: [org], prices: [], keys, entries, holds } }));
    let wrongCurrency = true;
    await page.route("**/api/billing/history?*", (route) => {
      if (wrongCurrency) {
        wrongCurrency = false;
        return route.fulfill({ json: { currency: "CNY", entries: [{ ...tx, id: "wrong" }] } });
      }
      queries.push(Object.fromEntries(new URL(route.request().url()).searchParams));
      const entries = queries.length === 1 ? Array.from({ length: 100 }, (_, i) => ({ ...tx, id: String(i) })) : [{ ...tx, id: "100" }];
      return route.fulfill({ json: { currency: "USD", entries } });
    });
    await page.route("**/api/billing/resolve", (route) => {
      resolutions.push(route.request().postDataJSON());
      holds.shift();
      return route.fulfill({ json: { ok: true } });
    });
    await page.goto("http://magpie.test/?view=gateway");
    await page.locator("#foldBilling").click();
    const box = page.locator("#billing");
    await box.locator(".bill-org").click();
    assert.match(await box.textContent(), /legacy.*USD/);
    assert.deepEqual(await box.locator(".bill-stats dd").allTextContents(), ["4", "980", "72", "$20.10", "3", "810", "41", "$16.00", "1", "170", "31", "$4.10"]);
    assert.match(await box.textContent(), /\$0\.10 outstanding/);
    assert.doesNotMatch(await box.textContent(), /Other key/);
    assert.equal(await box.locator(".bill-copy-key").count(), 0);
    assert.equal(await box.locator(".bill-legacy").count(), 2, "both absent and false copyable are legacy keys");
    assert.match(await box.locator(".bill-legacy").first().textContent(), /cannot be recovered.*replacement/);
    assert.deepEqual(await box.locator(".bill-entry code").allTextContents(), ["old", "new"]);
    const resolve = box.locator(".bill-resolve");
    assert.equal(await resolve.count(), 1);
    await reach(page, resolve);
    await resolve.click();
    const ed = page.locator("#modal .bill-edit");
    await ed.locator(".bar .primary").click();
    await ed.locator(".bill-err").waitFor();
    assert.equal(resolutions.length, 0, "blank counts never release funds");
    await ed.locator('input[name="input"]').fill("7");
    await ed.locator('input[name="output"]').fill("3");
    await ed.locator(".bar .primary").click();
    await page.locator("dialog.action-confirm .primary").click();
    await page.locator("#modal").waitFor({ state: "hidden" });
    assert.deepEqual(resolutions, [{ id: "old", input: 7, output: 3 }]);
    const more = box.locator(".bill-more");
    await reach(page, more);
    await more.click();
    await page.locator("#status.err").filter({ hasText: /currency/ }).waitFor();
    assert.doesNotMatch(await box.textContent(), /wrong/);
    const view = page.locator("#view-gateway");
    const top = await view.evaluate((v) => v.scrollTop);
    await more.click();
    await box.getByText("77 in", { exact: false }).first().waitFor();
    assert.deepEqual(await box.locator(".bill-entry").last().locator("code").allTextContents(), ["99"]);
    assert.match(await box.locator(".bill-entry").last().textContent(), /\$1\.22 in · \$3\.00 out · model ×1\.3 · organization ×0\.95/);
    assert.equal(await view.evaluate((v) => v.scrollTop), top);
    await page.mouse.wheel(0, 20000);
    await reach(page, more);
    await more.click();
    await box.locator(".bill-end").waitFor();
    assert.deepEqual(queries, [{ orgID: org.id }, { orgID: org.id, beforeID: "99" }]);
    assert.equal(await box.locator(".bill-entry").count(), 102);
    assert.deepEqual(errors, []);
  });
}
