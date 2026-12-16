// Platform-only pages. Use the same boot flag as a private administrator
// opening the dedicated billing instance, with all requests served here.
const assert = require("node:assert/strict");
const fs = require("node:fs/promises");
const { test } = require("node:test");
const { chromium, webkit } = require("playwright");
const { fixture } = require("./fixtures/caller-keys.cjs");
const { openPage, reach, recordNavigationErrors } = require("./reader.cjs");

const views = ["organizations", "pricing", "billing-usage", "credits"];
const base = "http://magpie.test/?view=";
const csv = "\uFEFF流水号,组织,金额\r\n" + Array.from({ length: 101 }, (_, i) => `charge-${i + 1},Acme,0.000001\r\n`).join("");
const date = "2026-07-01";
const period = { from: date, to: date };
const apiSecret = "sk-org-" + "b".repeat(58) + "abcd12";

function billing(events) {
  const stats = { spent: "0.000101", input: 1010, output: 202, calls: 101 };
  const acme = { id: "acme", name: "Acme", balance: "25", held: "0", debt: "0", off: false, factor: "1.2", ...stats };
  const other = { ...acme, id: "other", name: "Bravo", spent: "0", input: 0, output: 0, calls: 0 };
  const key = { id: "dev", orgID: acme.id, name: "Project Alpha", masked: "sk-org-…abcd12", copyable: true, off: false, ...stats };
  const keys = [key, { ...key, orgID: other.id, id: "ops", name: "Ops", masked: "sk-magpie-org-…cdef34", copyable: false, spent: "0", input: 0, output: 0, calls: 0 }];
  const view = { backend: "postgres", currency: "CNY", orgs: [acme, other], keys, entries: [], holds: [], prices: [] };
  const info = { orgID: acme.id, orgName: acme.name, at: "2026-06-30T16:40:02Z" };
  const charge = { ...info, kind: "charge", keyID: key.id, keyName: key.name, masked: key.masked, model: "relay/m",
    input: 10, output: 2, amount: "0.000001", inputRate: "0.025", outputRate: "0.125", orgFactor: "1.2", modelFactor: "0.75" };
  const charges = Array.from({ length: 101 }, (_, i) => ({ ...charge, id: "charge-" + (i + 1) }));
  Object.assign(charges[0], { cachedTokens: 6, reasoningTokens: 1, cachedInputRate: "0", reasoningRate: "0.000033" });
  const credit = { ...info, id: "credit-1", kind: "credit", amount: "125.000001", note: "入账 <invoice>" };
  return async route => {
    const request = route.request(), url = new URL(request.url());
    const query = Object.fromEntries(url.searchParams), action = url.pathname.slice("/api/billing".length);
    const body = request.postDataJSON();
    events.push({ action, query, body });
    const json = result => route.fulfill({ json: result });
    switch (action) {
      case "": return json(view);
      case "/key-reveal":
        assert.equal(request.method(), "POST");
        assert.deepEqual(body, { id: "dev" });
        assert.equal(url.search, "");
        return json({ secret: apiSecret });
      case "/org": {
        const org = { ...other, ...body, id: "new" };
        // Concurrent additions put the new organization past the first 50.
        for (let i = 0; i < 50; i++) view.orgs.push({ ...other, id: "id-" + i, name: "Group " + i });
        view.orgs.push(org);
        return json({ org });
      }
      case "/price": {
        const price = view.prices.find(p => p.model === body.model);
        if (price) Object.assign(price, body);
        else view.prices.push({ alias: "", ...body });
        return json({ ok: true });
      }
      case "/report": {
        const creditOnly = query.kind === "credit";
        const empty = query.orgID === other.id;
        const rows = empty ? [] : creditOnly ? [credit] : charges;
        const start = query.beforeID ? rows.findIndex(e => e.id === query.beforeID) + 1 : 0;
        const totals = { count: rows.length, calls: 0, spent: "0", input: 0, output: 0, credited: "0" };
        if (!empty) Object.assign(totals, creditOnly ? { credited: credit.amount } : stats);
        const report = { currency: view.currency, totals, entries: rows.slice(start, start + 100), more: rows.length > start + 100 };
        if (!creditOnly) {
          report.daily = empty ? [] : [{ date, ...stats }];
          report.monthly = empty ? [] : [{ date: date.slice(0, 7), ...stats }];
        }
        return json(report);
      }
      case "/export.csv":
        if (query.kind === "credit") return route.fulfill({ status: 413, json: { code: "billing_export_size", error: "Narrow the export range" } });
        return route.fulfill({ contentType: "text/csv; charset=utf-8", body: csv });
      default: throw new Error(action);
    }
  };
}

async function open(t, engine, view, compact = false) {
  const browser = await (engine === "webkit" ? webkit.launch() : chromium.launch({ channel: "chromium" }));
  t.after(() => browser.close());
  const errors = [], events = [];
  const page = await browser.newPage({
    viewport: { width: compact ? 390 : 1200, height: 880 }, reducedMotion: "reduce",
    timezoneId: "America/New_York", colorScheme: compact ? "dark" : "light", hasTouch: compact,
  });
  page.setDefaultTimeout(5000);
  page.setDefaultNavigationTimeout(60000);
  recordNavigationErrors(page, engine, errors);
  await page.route("**/*", fixture(compact ? "zh" : "en", compact ? "dark" : "light", [], { web: true, billingAdmin: true }));
  await page.route("**/api/billing**", billing(events));
  await page.goto(base + view);
  await page.locator("#view-" + view).waitFor();
  const last = action => events.filter(e => e.action === "/" + action).at(-1);
  return { page, errors, events, last };
}

async function click(page, button) {
  await reach(page, button);
  await button.click();
}

async function pick(page, report, field, name) {
  await click(page, report.locator(".br-" + field));
  await page.locator(".proto-menu .pm-item").filter({ hasText: name }).click();
}

async function narrowFits(page, report) {
  assert.ok(await report.evaluate(e => e.scrollWidth <= e.clientWidth + 1 && e.closest(".view").scrollWidth <= e.closest(".view").clientWidth + 1));
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1));
}

for (const engine of process.env.BROWSER ? [process.env.BROWSER] : ["chromium", "webkit"]) {
  test(`${engine} zh: copying a key by hand is confined to the open dialog`, async t => {
    const { page, errors, last } = await open(t, engine, "organizations", true);
    const box = page.locator("#billing"), modal = page.locator("#modal");
    const copy = box.locator(".bill-copy-key");
    const exposures = [];
    page.on("request", r => { if (r.postData()?.includes(apiSecret) || r.url().includes(apiSecret)) exposures.push("request"); });
    page.on("console", m => { if (m.text().includes(apiSecret)) exposures.push("console"); });
    await page.evaluate(() => {
      window.attempts = 0;
      Object.defineProperty(navigator, "clipboard", { value: { writeText: async () => {
        window.attempts++;
        throw new Error("copy denied");
      } } });
    });
    const hidden = async () => {
      assert.ok(await modal.isHidden());
      assert.equal(await page.evaluate(s => [document.body.innerHTML, JSON.stringify(localStorage), JSON.stringify(sessionStorage)]
        .some(text => text.includes(s)), apiSecret), false);
    };
    await click(page, box.locator(".bill-org").first());
    await copy.waitFor();
    assert.equal(last("key-reveal"), undefined);
    await hidden();
    await click(page, copy);
    await modal.locator(".bill-manual").waitFor();
    assert.match(await modal.locator(".bill-manual").textContent(), /手动复制/);
    assert.equal(await modal.locator(".bill-secret code").textContent(), apiSecret);
    assert.equal(await page.evaluate(() => window.attempts), 1);
    assert.equal(await modal.locator(".bill-edit").evaluate(e => e.scrollWidth <= e.clientWidth + 1), true);
    await page.keyboard.press("Escape");
    await modal.waitFor({ state: "hidden" });
    await hidden();
    assert.deepEqual(exposures, []);
    assert.deepEqual(errors, []);
  });

  test(`${engine}: switching organizations discards late key replies and errors never echo a secret`, async t => {
    const { page, errors } = await open(t, engine, "organizations");
    const box = page.locator("#billing"), copy = box.locator(".bill-copy-key");
    const acme = box.locator(".bill-org").first(), bravo = box.locator(".bill-org").last();
    await page.evaluate(() => {
      window.attempts = 0;
      Object.defineProperty(navigator, "clipboard", { value: { writeText: async () => window.attempts++ } });
    });
    await click(page, acme);
    const original = await copy.elementHandle();
    let reply;
    const delay = new Promise(resolve => { reply = resolve; });
    await page.route("**/api/billing/key-reveal", async route => {
      await delay;
      await route.fulfill({ json: { secret: apiSecret } });
    }, { times: 1 });
    const requested = page.waitForRequest("**/api/billing/key-reveal");
    try {
      await click(page, copy);
      await requested;
      assert.ok(await copy.isDisabled());
      await click(page, bravo);
      await box.locator(".bill-legacy").waitFor();
      assert.equal(await copy.count(), 0);
    } finally {
      reply();
    }
    await page.waitForFunction(b => !b.disabled, original);
    assert.equal(await page.evaluate(() => window.attempts), 0);
    assert.ok(await page.locator("#modal").isHidden());
    await click(page, acme);
    await page.route("**/api/billing/key-reveal", route => route.fulfill({ status: 404, json: { error: apiSecret } }), { times: 1 });
    await click(page, copy);
    await page.locator("#status.err").waitFor();
    assert.match(await page.locator("#status").textContent(), /could not retrieve/i);
    assert.ok(!(await page.locator("body").textContent()).includes(apiSecret));
    assert.equal(await page.evaluate(() => window.attempts), 0);
    await click(page, copy);
    await box.locator(".bill-copy-key.done").waitFor();
    assert.equal(await page.evaluate(() => window.attempts), 1);
    assert.deepEqual(errors, []);
  });

  test(`${engine} zh: archived keys provide usage only, and imported amounts have no invented price`, async t => {
    const { page, errors } = await open(t, engine, "pricing", true);
    const stats = { calls: 1, input: 50, output: 15, spent: "85" };
    const org = { ...stats, id: "historic", name: "旧账单", balance: "0", debt: "0", held: "0", factor: "1" };
    const key = { ...stats, id: "old", orgID: org.id, name: "Archive", archived: true, masked: "", off: false, copyable: true };
    const data = { orgs: [org], keys: [key], prices: [], entries: [], holds: [], currency: "CNY", backend: "postgres" };
    await page.route("**/api/billing", route => route.fulfill({ json: data }));
    const tx = { kind: "charge", id: "charge-old", orgID: org.id, orgName: org.name, keyID: key.id, keyName: key.name,
      model: "relay/m", at: "2026-07-01T04:30:00Z", input: 50, output: 15, amount: "85", note: "图片用量 <image> × 2" };
    await page.route("**/api/billing/report?*", route => {
      assert.deepEqual(Object.fromEntries(new URL(route.request().url()).searchParams), { kind: "charge", orgID: org.id, keyID: key.id });
      return route.fulfill({ json: { currency: "CNY", totals: stats, entries: [tx], more: false } });
    });
    await openPage(page, "organizations");
    const box = page.locator("#billing");
    await click(page, box.locator(".bill-org"));
    assert.equal(await box.locator(".bp-metric strong").nth(1).textContent(), "0");
    assert.equal(await box.locator(".bill-archived").textContent(), "仅历史用量");
    assert.equal(await box.locator(".bill-key .bill-copy-key, .bill-key-state, .bill-legacy").count(), 0);
    await narrowFits(page, box);
    await click(page, box.locator(".bill-key .bill-open-usage"));
    const report = page.locator(".billing-report");
    await click(page, report.locator(".br-details"));
    assert.equal(await report.locator(".bt-chart").count(), 0, "older responses without series do not claim zero usage");
    assert.equal(await report.locator(".br-amount").textContent(), "−¥85.00");
    const detail = await report.locator(".br-rates").textContent();
    assert.match(detail, /历史消费按原始金额入账/);
    assert.match(detail, /图片用量 <image> × 2/);
    assert.doesNotMatch(detail, /¥|每百万|undefined/);
    await narrowFits(page, report);
    assert.deepEqual(errors, []);
  });

  test(`${engine} zh: narrow pricing supports model aliases, overrides, zero and inherited rates`, async t => {
    const { page, errors, last, events } = await open(t, engine, "pricing", true);
    await page.setViewportSize({ width: 390, height: 680 });
    const prices = page.locator("#billingPrices"), editor = page.locator("#modal .bill-edit");
    const find = prices.locator(".bill-search"), row = prices.locator(".bill-price");
    const field = name => editor.locator(`input[name="${name}"]`);
    const save = () => editor.locator(".bar .primary").click();
    const error = editor.locator(".bill-err");
    const writes = () => events.filter(e => e.action === "/price").length;
    await click(page, prices.locator(".bill-add"));
    assert.match(await editor.textContent(), /原模型 ID.*别名.*价格相同/);
    assert.match(await editor.textContent(), /区分大小写/);
    const body = { model: "relay/m", input: "1.25", output: "2", factor: "1.1", currency: "CNY", off: true };
    for (const name of ["model", "input", "output", "factor"]) await field(name).fill(body[name]);
    await editor.getByRole("checkbox").check();
    for (const bad of ["bad name", "a".repeat(129), "name/", "_bad", " "]) {
      await field("alias").fill(bad);
      await save();
      await error.waitFor();
      assert.match(await error.textContent(), /1–128/);
    }
    await field("alias").fill(body.model);
    await save();
    await error.getByText(/重复/).waitFor();
    assert.ok(await error.evaluate(e => {
      const r = e.getBoundingClientRect();
      return r.top >= 0 && r.bottom <= innerHeight && e.contains(document.elementFromPoint(r.left + 10, r.top + 8));
    }), "the alias error stays in view above Save");
    assert.equal(writes(), 0);
    await field("alias").fill("Studio-1");
    for (const [name, value] of [["cachedInput", "-1"], ["reasoning", "0.1000001"]]) {
      await field(name).fill(value);
      await save();
      await error.getByText(/最多保留 6 位小数/).waitFor();
      await field(name).fill("");
    }
    assert.equal(writes(), 0);
    await field("cachedInput").fill("0");
    await field("reasoning").fill("0.000009");
    await page.route("**/api/billing/price", route => route.fulfill({
      status: 409, json: { code: "billing_conflict", error: "This billing change conflicts with an existing record. Refresh and check the details." },
    }), { times: 1 });
    await save();
    await error.getByText(/模型 ID、别名和币种/).waitFor();
    assert.equal(await field("alias").inputValue(), "Studio-1");
    await save();
    await row.locator(".bill-alias code").waitFor();
    assert.deepEqual(last("price").body, { ...body, alias: "Studio-1", cachedInput: "0", reasoning: "0.000009" });
    const rates = row.locator(".bill-special-rate > span:last-child");
    assert.deepEqual(await rates.allTextContents(), ["¥0.00", "¥0.000009"]);
    await find.fill("studio");
    await row.waitFor();
    assert.match(await row.textContent(), /relay\/m/);
    await narrowFits(page, prices);

    // Disabled prices still own both their ID and their alias.
    await click(page, prices.locator(".bill-add"));
    await field("model").fill("Studio-1");
    await save();
    await error.getByText(/已用作别名/).waitFor();
    await field("model").fill("other/m");
    for (const conflict of [body.model, "Studio-1"]) {
      await field("alias").fill(conflict);
      await save();
      await error.getByText(/重复/).waitFor();
    }
    assert.equal(writes(), 1);
    await page.keyboard.press("Escape");
    await page.locator("#modal").waitFor({ state: "hidden" });
    await click(page, row.locator("button"));
    assert.equal(await field("alias").inputValue(), "Studio-1");
    const alias = "A-1_2.3:group/" + "x".repeat(114);
    await field("alias").fill(alias);
    await save();
    await row.locator(".bill-alias code").getByText(alias, { exact: true }).waitFor();
    assert.deepEqual(last("price").body, { ...body, alias });
    assert.deepEqual(await rates.allTextContents(), ["¥0.00", "¥0.000009"]);
    await narrowFits(page, prices);
    await find.fill("group/");
    await click(page, row.locator("button"));
    await field("alias").fill("");
    await field("cachedInput").fill("");
    await field("reasoning").fill("");
    await save();
    await row.locator(".bill-alias").waitFor({ state: "detached" });
    await row.waitFor();
    assert.deepEqual(last("price").body, { ...body, alias: "", cachedInput: "", reasoning: "" });
    assert.deepEqual(await rates.allTextContents(), ["跟随输入价", "跟随输出价"]);
    await find.fill("group/");
    await row.waitFor({ state: "hidden" });
    await find.fill("relay/m");
    await row.waitFor();
    assert.deepEqual(errors, []);
  });

  test(`${engine}: the platform sidebar leads to independent pricing and organization pages`, async t => {
    const { page, last, errors } = await open(t, engine, "organizations");
    const orgs = page.locator("#billing"), prices = page.locator("#billingPrices"), editor = page.locator("#modal .bill-edit");
    await orgs.locator(".bill-org").first().waitFor();
    const links = page.locator("#side #nav button[data-view]:visible");
    assert.deepEqual(await links.evaluateAll(items => items.slice(0, 4).map(b => b.dataset.view)), views);
    assert.deepEqual(await orgs.locator(".bp-metric strong").allTextContents(), ["2", "2", "¥50.00", "¥0.000101"]);
    assert.equal(await page.locator("#status.err").count(), 0);
    await openPage(page, "pricing");
    assert.equal(new URL(page.url()).searchParams.get("view"), "pricing");
    assert.ok(!await orgs.isVisible());
    await click(page, prices.locator(".bill-add"));
    await editor.locator(".bill-pick").click();
    await page.locator(".proto-menu .pm-item").getByText("relay/m", { exact: true }).click();
    await editor.locator('[name="input"]').fill("0.000001");
    await editor.locator('[name="output"]').fill("4.05");
    await editor.locator('[name="factor"]').fill("0.75");
    await editor.locator(".bar .primary").click();
    await prices.locator(".bill-price").filter({ hasText: "relay/m" }).waitFor();
    assert.deepEqual(last("price").body, { model: "relay/m", input: "0.000001", output: "4.05", factor: "0.75", currency: "CNY", off: false });
    await page.reload();
    await prices.getByText("¥0.000001", { exact: false }).first().waitFor();
    await prices.locator(".bill-search").fill("other/model");
    await prices.locator(".bill-price").waitFor({ state: "hidden" });
    await prices.locator(".bill-search").fill("relay");
    await prices.locator(".bill-price").waitFor();
    await openPage(page, "organizations");
    assert.ok(!await prices.isVisible());
    await click(page, orgs.locator(".bill-add"));
    await editor.locator('[name="name"]').fill("New team");
    await editor.locator('[name="factor"]').fill("1.1");
    await editor.locator(".bar .primary").click();
    await orgs.locator(".bill-org").filter({ hasText: "New team" }).waitFor();
    assert.equal(await orgs.locator(".bill-search").inputValue(), "New team");
    assert.deepEqual(last("org").body, { name: "New team", factor: "1.1", off: false });
    await openPage(page, "gateway");
    await page.locator("#gatewayKeysOff").waitFor();
    assert.ok(!await page.locator("#foldBilling").isVisible());
    assert.deepEqual(errors, []);
  });

  test(`${engine}: opening a statement from an organization or key replaces the previous filters`, async t => {
    const { page, last, errors } = await open(t, engine, "organizations");
    const orgs = page.locator("#billing"), usage = page.locator('.billing-report[data-kind="charge"]');
    const chooseTeam = async () => {
      await orgs.locator(".bill-search").fill("acme");
      await orgs.locator(".bill-org").nth(1).waitFor({ state: "hidden" });
      await orgs.locator(".bill-org").waitFor();
      assert.doesNotMatch(await orgs.innerText(), /Bravo/);
    };
    await chooseTeam();
    await click(page, orgs.locator(".bill-org"));
    await click(page, orgs.locator(".bill-key .bill-open-usage"));
    await usage.locator(".br-entry").first().waitFor();
    assert.deepEqual(last("report").query, { kind: "charge", orgID: "acme", keyID: "dev" });
    await usage.locator('input[name="from"]').fill(date);
    await click(page, usage.locator(".br-apply"));
    await usage.locator(".br-export:enabled").waitFor();
    assert.equal(last("report").query.from, date);
    await openPage(page, "organizations");
    await chooseTeam();
    await click(page, orgs.locator(".bill-open-usage").first());
    await usage.locator(".br-entry").first().waitFor();
    assert.deepEqual(last("report").query, { kind: "charge", orgID: "acme" });
    assert.equal(await usage.locator('input[name="from"]').inputValue(), "");
    await openPage(page, "organizations");
    await chooseTeam();
    if (!await orgs.locator(".bill-open-credits").isVisible()) await click(page, orgs.locator(".bill-org"));
    await click(page, orgs.locator(".bill-open-credits"));
    await page.locator('.billing-report[data-kind="credit"] .br-entry').waitFor();
    assert.deepEqual(last("report").query, { kind: "credit", orgID: "acme" });
    assert.deepEqual(errors, []);
  });

  test(`${engine}: charge filters, historical rates, all-page totals and full CSV from the last page`, async t => {
    const { page, last, errors, events } = await open(t, engine, "billing-usage");
    const report = page.locator('.billing-report[data-kind="charge"]');
    const first = report.locator(".br-entry").first();
    const readout = report.locator(".bt-readout"), monthly = report.locator("button[data-period=month]");
    await first.waitFor();
    assert.deepEqual(last("report").query, { kind: "charge" });
    await report.getByText("Spending trend", { exact: true }).waitFor();
    assert.match(await readout.textContent(), /¥0\.000101/);
    assert.equal(await readout.locator("time").getAttribute("datetime"), date, "the chart uses the same Beijing date as the ledger");
    assert.equal(await report.locator("button[data-period=day]").textContent(), "Daily");
    await click(page, monthly);
    assert.equal(await monthly.getAttribute("aria-pressed"), "true");
    assert.equal(events.filter(e => e.action === "/report").length, 1);
    await pick(page, report, "org", "Acme");
    await click(page, report.locator(".br-key"));
    const menu = page.locator(".proto-menu");
    assert.doesNotMatch(await menu.textContent(), /Ops/);
    await menu.locator(".pm-item").filter({ hasText: "Project Alpha" }).click();
    await report.locator('input[name="from"]').fill(date);
    await report.locator('input[name="to"]').fill(date);
    assert.ok(await report.locator(".br-export").isDisabled());
    assert.ok(await report.locator(".br-next").isDisabled());
    await click(page, report.locator(".br-apply"));
    await report.locator(".br-next:enabled").waitFor();
    const filter = { kind: "charge", orgID: "acme", keyID: "dev", ...period };
    assert.deepEqual(last("report").query, filter);
    assert.equal(await report.locator(".br-entry").count(), 100);
    assert.equal(await monthly.getAttribute("aria-pressed"), "true");
    assert.match(await first.textContent(), /Acme/);
    assert.match(await first.textContent(), /Project Alpha/);
    assert.match(await first.textContent(), /relay\/m/);
    assert.match(await first.textContent(), /−¥0\.000001/);
    assert.match(await first.locator(".br-time").textContent(), /07\/01\/2026/, "reporting date follows Shanghai even in New York");
    await click(page, first.locator(".br-details"));
    const rates = report.locator(".br-rates:visible").first();
    for (const value of ["0.025", "0.125", "1.2", "0.75"]) assert.ok((await rates.textContent()).includes(value));
    assert.match(await rates.textContent(), /Cached tokens in input \(6\).*Reasoning tokens in output \(1\)/);
    assert.match(await rates.textContent(), /cache read ¥0\.00 · reasoning ¥0\.000033/);
    await click(page, report.locator(".br-details").nth(1));
    assert.match(await report.locator(".br-rates:visible").nth(1).textContent(), /cache read ¥0\.025 · reasoning ¥0\.125/);
    // One long wheel movement brings the pager into view below all 100 rows.
    await page.mouse.wheel(0, 20000);
    await click(page, report.locator(".br-next"));
    await report.getByText("charge-101", { exact: false }).first().waitFor();
    assert.equal(await report.locator(".br-entry").count(), 1);
    assert.deepEqual(last("report").query, { ...filter, beforeID: "charge-100" });
    assert.equal(await monthly.getAttribute("aria-pressed"), "true");
    assert.match(await readout.textContent(), /¥0\.000101/, "trend includes all pages");
    const total = field => report.locator(`.br-total[data-field="${field}"] dd`).textContent();
    assert.equal(await total("calls"), "101");
    assert.equal(await total("input"), "1,010");
    assert.equal(await total("output"), "202");
    assert.match(await total("spent"), /0\.000101/);
    const exportButton = report.locator(".br-export");
    await reach(page, exportButton);
    const [download] = await Promise.all([page.waitForEvent("download"), exportButton.click()]);
    assert.equal(await fs.readFile(await download.path(), "utf8"), csv);
    assert.deepEqual(last("export.csv").query, filter, "exports must not carry a page cursor");
    await click(page, report.locator(".br-prev"));
    await report.locator(".br-next:enabled").waitFor();
    assert.deepEqual(last("report").query, filter);
    await page.mouse.wheel(0, -20000);
    await pick(page, report, "org", "Bravo");
    await click(page, report.locator(".br-apply"));
    await report.locator(".br-empty").waitFor();
    assert.deepEqual(last("report").query, { kind: "charge", orgID: "other", ...period }, "changing organizations clears the old key");
    assert.ok(!await first.isVisible());
    await report.getByText("No usage in this period").waitFor();
    assert.doesNotMatch(await report.innerText(), /0\.000101/);
    await click(page, report.locator(".br-reset"));
    await first.waitFor();
    assert.deepEqual(last("report").query, { kind: "charge" });
    assert.match(await readout.textContent(), /¥0\.000101/);
    assert.deepEqual(errors, []);
  });

  test(`${engine} zh: narrow spending trends follow applied filters and keep their period and metric`, async t => {
    const { page, errors } = await open(t, engine, "organizations", true);
    const queries = [];
    const daily = [
      { date, spent: "1.000001", input: 120, output: 6, calls: 1 },
      { date: "2026-07-03", spent: "2.50", input: 400, output: 10, calls: 1 },
    ];
    const entries = daily.map((d, i) => ({
      kind: "charge", id: "entry-" + i, orgID: "acme", orgName: "Acme", keyID: "dev", model: "relay/m",
      at: d.date + "T04:00:00Z", input: d.input, output: d.output, amount: d.spent,
    })).reverse();
    await page.route("**/api/billing/report?*", route => {
      const query = Object.fromEntries(new URL(route.request().url()).searchParams);
      if (query.kind !== "charge") return route.fallback();
      queries.push(query);
      const single = query.to === date;
      const stats = { spent: single ? "1.000001" : "3.500001", calls: single ? 1 : 2,
        input: single ? 120 : 520, output: single ? 6 : 16 };
      return route.fulfill({ json: {
        currency: "CNY", more: false, totals: { ...stats, count: stats.calls, credited: "0" },
        entries: single ? entries.slice(-1) : entries, daily: single ? daily.slice(0, 1) : daily, monthly: [{ date: "2026-07", ...stats }],
      } });
    });
    await openPage(page, "billing-usage");
    const report = page.locator('.billing-report[data-kind="charge"]');
    const readout = report.locator(".bt-readout"), month = report.locator("button[data-period=month]");
    const tokens = report.locator("button[data-metric=tokens]");
    const plot = report.getByRole("slider");
    await report.locator(".bt-chart").waitFor();
    assert.match(await report.innerText(), /消费趋势/);
    assert.equal(await report.locator("button[data-period=day]").textContent(), "日线");
    assert.equal(await month.textContent(), "月线");
    assert.equal(await report.locator("button[data-metric=spent]").textContent(), "消费金额");
    assert.match(await readout.textContent(), /¥2\.50/);
    assert.equal(await plot.getAttribute("aria-valuemax"), "3", "the day with no charge is still available");
    await narrowFits(page, report);
    await click(page, month);
    assert.match(await readout.textContent(), /¥3\.500001/);
    assert.equal(await readout.locator("time").getAttribute("datetime"), "2026-07");
    await click(page, tokens);
    assert.match(await readout.textContent(), /536/);
    await pick(page, report, "org", "Acme");
    await pick(page, report, "key", "Project Alpha");
    await report.locator('input[name="from"]').fill("2026-06-30");
    await report.locator('input[name="to"]').fill(date);
    assert.equal(await plot.getAttribute("aria-valuemax"), "1");
    assert.match(await readout.textContent(), /536/, "unapplied date does not change the graph");
    assert.deepEqual(queries, [{ kind: "charge" }]);
    await click(page, report.locator(".br-apply"));
    await report.locator(".br-export:enabled").waitFor();
    assert.deepEqual(queries[1], { kind: "charge", orgID: "acme", keyID: "dev", from: "2026-06-30", to: date });
    assert.equal(await plot.getAttribute("aria-valuemax"), "2", "the selected interval includes a month without charges");
    assert.equal(await month.getAttribute("aria-pressed"), "true");
    assert.equal(await tokens.getAttribute("aria-pressed"), "true");
    assert.match(await readout.textContent(), /126/);
    await click(page, report.locator("button[data-metric=calls]"));
    assert.equal(queries.length, 2, "the graph never fetches another statement");
    await narrowFits(page, report);
    await openPage(page, "credits");
    await page.locator('.billing-report[data-kind="credit"] .br-entry').waitFor();
    assert.equal(await page.locator(".bt-chart").count(), 0);
    assert.deepEqual(errors, []);
  });

  test(`${engine} zh: daily chart keeps both years legible on narrow screens`, async t => {
    const { page, errors } = await open(t, engine, "organizations", true);
    const daily = ["2025-12-30", "2026-01-02"].map(date => ({ date, spent: "2.32", input: 18, output: 4, calls: 1 }));
    const entries = daily.map(d => ({
      kind: "charge", id: "entry-" + d.date, at: d.date + "T02:00:00Z", orgID: "acme", keyID: "dev",
      model: "relay/m", amount: d.spent, input: d.input, output: d.output,
    })).reverse();
    await page.route("**/api/billing/report?*", route => route.fulfill({ json: {
      currency: "CNY", more: false, totals: { spent: "4.64", calls: 2, count: 2, input: 36, output: 8, credited: "0" },
      entries, daily, monthly: daily.map(d => ({ ...d, date: d.date.slice(0, 7) })),
    } }));
    await openPage(page, "billing-usage");
    const plot = page.locator(".billing-report").getByRole("slider");
    await plot.getByText("2026-01-02", { exact: true }).waitFor();
    // The middle of three days rounds toward the end. A full date at
    // that point used to overlap the last label on a phone.
    for (const width of [328, 356, 380]) {
      await page.setViewportSize({ width, height: 850 });
      await plot.evaluate(() => new Promise(done => requestAnimationFrame(() => requestAnimationFrame(done))));
      const labels = await plot.locator("svg text").evaluateAll(nodes => nodes.filter(n => n.textContent.includes("-")).map(n => {
        const { left, right } = n.getBoundingClientRect();
        return { date: n.textContent, left, right };
      }));
      assert.equal(labels[0].date, daily[0].date);
      assert.equal(labels.at(-1).date, daily[1].date);
      for (let i = 1; i < labels.length; i++) assert.ok(labels[i].left > labels[i - 1].right, width + "px: " + JSON.stringify(labels));
    }
    assert.deepEqual(errors, []);
  });

  test(`${engine} zh: narrow dark credits page keeps funding separate and explains rejected exports`, async t => {
    const { page, last, errors, events } = await open(t, engine, "credits", true);
    const report = page.locator('.billing-report[data-kind="credit"]');
    const credit = report.locator(".br-entry");
    await credit.waitFor();
    assert.equal(await page.locator("html").getAttribute("data-theme"), "dark");
    const tabs = page.locator("#nav button[data-view]:visible");
    assert.deepEqual(await tabs.evaluateAll(items => items.slice(0, 4).map(b => b.dataset.view)), views);
    assert.deepEqual(last("report").query, { kind: "credit" });
    assert.equal(await report.locator(".bt-chart, button[data-period]").count(), 0);
    assert.equal(await report.locator(".br-key:visible").count(), 0);
    assert.match(await credit.textContent(), /入账 <invoice>/);
    assert.match(await credit.textContent(), /\+¥125\.000001/);
    assert.match(await report.locator('.br-total[data-field="credited"] dd').textContent(), /125\.000001/);
    assert.doesNotMatch(await report.textContent(), /relay\/m|Project Alpha/);
    await narrowFits(page, report);
    await pick(page, report, "org", "Acme");
    await report.locator('input[name="from"]').fill("2026-07-02");
    await report.locator('input[name="to"]').fill(date);
    const before = events.length;
    await click(page, report.locator(".br-apply"));
    await report.locator(".br-error").waitFor();
    assert.match(await report.locator(".br-error").textContent(), /开始日期/);
    assert.equal(events.length, before, "an inverted date range never reaches the ledger");
    await report.locator('input[name="from"]').fill(date);
    await click(page, report.locator(".br-apply"));
    await report.locator(".br-export:enabled").waitFor();
    const filter = { kind: "credit", orgID: "acme", ...period };
    assert.deepEqual(last("report").query, filter);
    await click(page, report.locator(".br-export"));
    await report.locator(".br-error").waitFor();
    assert.match(await report.locator(".br-error").textContent(), /缩小日期范围/);
    assert.deepEqual(last("export.csv").query, filter);
    assert.ok(await credit.isVisible());
    await narrowFits(page, report);
    await openPage(page, "billing-usage");
    const usage = page.locator('.billing-report[data-kind="charge"]');
    await usage.locator(".br-entry").first().waitFor();
    await narrowFits(page, usage);
    await openPage(page, "organizations");
    const orgs = page.locator("#billing");
    await click(page, orgs.locator(".bill-org").first());
    await orgs.locator(".bill-key").waitFor();
    await narrowFits(page, orgs);
    await openPage(page, "pricing");
    const prices = page.locator("#billingPrices");
    await prices.locator(".bill-search").waitFor();
    await narrowFits(page, prices);
    assert.deepEqual(errors, []);
  });
}
