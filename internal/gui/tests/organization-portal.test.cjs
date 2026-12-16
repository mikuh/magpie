// The organization console runs on the gateway, without the app shell.
// Exercise its own CSP, credentials, and separate API with no network.
const assert = require("node:assert/strict");
const fs = require("node:fs/promises");
const path = require("node:path");
const { test } = require("node:test");
const { chromium, webkit } = require("playwright");

const assets = path.join(__dirname, "../../gateway/organization_portal");
const origin = "https://magpie.test";
const admin = "sk-magpie-org-admin-" + "a".repeat(64), secret = "sk-magpie-org-" + "c".repeat(64);
const csp = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; form-action 'none'; base-uri 'none'; frame-ancestors 'none'";
const csv = "\uFEFF流水号,金额\r\nbill_001,0.000001\r\n";

async function fixture(t, engine, width) {
  const browser = await (engine === "webkit" ? webkit.launch() : chromium.launch({ channel: "chromium" }));
  t.after(() => browser.close());
  const page = await browser.newPage({ viewport: { width, height: 840 }, timezoneId: "America/New_York" });
  page.setDefaultTimeout(5000);
  page.setDefaultNavigationTimeout(60000);
  const errors = [], events = [];
  page.on("pageerror", e => errors.push(e.message));
  page.on("console", msg => { if (/security policy/i.test(msg.text())) errors.push(msg.text()); });
  const org = { id: "org-a", name: "星海科技", balance: "1234.567891", held: "3.2", debt: "0", factor: "0.9", spent: "91.4", calls: 267, input: 512390, output: 132070 };
  const key = { id: "key-a", orgID: org.id, name: "生产服务", masked: "sk-magpie-org-…78ef24", off: false, spent: "90.9", calls: 252, input: 500000, output: 120000 };
  const keys = [key, { ...key, name: "研发测试", id: "key-b", masked: "sk-magpie-org-…a37542", off: true, spent: "0.5", calls: 15, input: 12390, output: 12070 }];
  const state = { currency: "CNY", expired: false };
  await page.context().addCookies([{ name: "unrelated", value: "private", url: origin }]);
  await page.route("**/*", async route => {
    const req = route.request(), url = new URL(req.url());
    const json = (data, status = 200) => route.fulfill({ json: data, status });
    if (url.origin !== origin || !url.pathname.startsWith("/organization/")) return route.abort();
    const file = url.pathname.slice("/organization/".length) || "index.html";
    const types = { "index.html": "text/html; charset=utf-8", "portal.css": "text/css", "portal.js": "text/javascript" };
    if (types[file]) return route.fulfill({ contentType: types[file], headers: { "Content-Security-Policy": csp }, body: await fs.readFile(path.join(assets, file)) });
    const headers = await req.allHeaders(), args = Object.fromEntries(url.searchParams), body = req.postDataJSON();
    events.push({ file, args, body, headers });
    if (state.expired || headers.authorization !== "Bearer " + admin) return json({ error: "组织管理凭证无效" }, 401);
    switch (file) {
      case "api/overview": return json({ currency: state.currency, org, keys });
      case "api/key": {
        const item = { ...key, id: "key-c", masked: "sk-magpie-org-…cccccc", name: body.name, spent: "0", input: 0, output: 0, calls: 0 };
        keys.push(item);
        return json({ key: item, secret });
      }
      case "api/key-state":
        keys.find(k => k.id === body.id).off = body.off;
        return json({ ok: true });
      case "api/history": {
        const credit = args.kind === "credit";
        const tx = { id: "bill_001", kind: args.kind, at: "2026-06-30T18:40:02Z", orgID: org.id, amount: credit ? "300" : "0.000001" };
        const entry = credit ? { ...tx, note: "六月充值 <test>" } : { ...tx, model: "relay/conversation", keyID: key.id,
          keyName: key.name, masked: key.masked, input: 10, output: 2, inputRate: "0.025", outputRate: "0.125", orgFactor: "1.2", modelFactor: "0.75" };
        const entries = credit || args.beforeID ? [{ ...entry, id: credit ? "credit-1" : "bill_101" }] :
          Array.from({ length: 100 }, (_, i) => ({ ...entry, id: "bill_" + String(i + 1).padStart(3, "0") }));
        const totals = { credited: credit ? "300" : "0", spent: credit ? "0" : "0.000101", calls: 101, input: 1010, output: 202 };
        return json({ entries, totals, currency: state.currency, more: entries.length === 100 });
      }
      case "api/export.csv":
        return route.fulfill({ contentType: "text/csv; charset=utf-8", body: csv });
      default: return json({ error: "未找到操作" }, 404);
    }
  });
  await page.goto(origin + "/organization/");
  const login = async (value = admin) => {
    await page.getByLabel("管理凭证").fill(value);
    await page.locator("#enter").click();
  };
  const fits = () => page.evaluate(() => document.documentElement.scrollWidth <= innerWidth);
  return { page, login, errors, events, state, fits };
}

for (const engine of process.env.BROWSER ? [process.env.BROWSER] : ["webkit", "chromium"]) {
  test(`${engine}: organization login and key lifecycle keep credentials in memory and clear them on logout`, async t => {
    const { page, login, errors, events, state, fits } = await fixture(t, engine, 1152);
    assert.equal(events.length, 0);
    await login("not-an-admin");
    await page.getByText("组织管理凭证无效").waitFor();
    await login();
    await page.getByText("星海科技").waitFor();
    assert.match(await page.locator("#metrics").textContent(), /¥1,234\.567891/);
    assert.match(await page.locator("#metrics").textContent(), /644,460/);
    assert.match(await page.locator("#key-list").textContent(), /¥90\.90/);
    assert.equal(await page.locator("#credential").inputValue(), "");
    assert.equal(await fits(), true);
    await page.locator("#create").click();
    await page.getByLabel("密钥名称").fill("部署 <widget>");
    await page.locator("#confirm").click();
    await page.getByText(secret, { exact: true }).waitFor();
    assert.deepEqual(events.at(-1).body, { name: "部署 <widget>" });
    await page.keyboard.press("Escape");
    assert.ok(await page.locator("#secret").isVisible());
    await page.locator("#confirm").click();
    await page.locator("#secret").filter({ hasText: secret }).waitFor({ state: "detached" });
    const row = page.locator("#key-list tr").filter({ hasText: "部署 <widget>" });
    await row.getByText("停用", { exact: true }).click();
    await page.locator("#confirm").click();
    await row.getByText("已停用").waitFor();
    assert.deepEqual(events.at(-1).body, { id: "key-c", off: true });
    await row.getByText("启用", { exact: true }).click();
    await page.locator("#confirm").click();
    await row.getByText("使用中").waitFor();
    assert.deepEqual(events.at(-1).body, { id: "key-c", off: false });
    assert.deepEqual(await page.evaluate(() => [localStorage.length, sessionStorage.length]), [0, 0]);
    for (const request of events.slice(1)) {
      assert.equal(request.headers.authorization, "Bearer " + admin);
      assert.equal(request.headers.cookie, undefined);
      assert.deepEqual(request.args, {});
    }
    await page.locator("#logout").click();
    await page.locator("#enter").waitFor();
    const html = await page.content();
    assert.doesNotMatch(html, /星海科技|部署/);
    assert.ok(!html.includes(admin) && !html.includes(secret));
    state.currency = "USD";
    await login();
    await page.getByText("$1,234.567891", { exact: true }).waitFor();
    state.expired = true;
    await page.locator("#credit-tab").click();
    await page.getByText("组织管理凭证无效").waitFor();
    assert.doesNotMatch(await page.content(), /星海科技|生产服务/);
    assert.deepEqual(errors, []);
  });

  test(`${engine}: mobile ledger filters, totals across pages, CSV and separate credits`, async t => {
    const { page, login, errors, events, fits } = await fixture(t, engine, 375);
    assert.equal(await fits(), true);
    await login();
    await page.locator("#key-list tr").filter({ hasText: "生产服务" }).getByText("明细").click();
    await page.getByText("¥0.000101").waitFor();
    assert.deepEqual(events.at(-1).args, { kind: "charge", keyID: "key-a" });
    assert.equal(await fits(), true);
    const first = page.locator("#entries tbody tr").first();
    assert.match(await first.textContent(), /2026\D+0?7\D+0?1\D+02:40:02/);
    assert.match(await first.textContent(), /模型 ×0\.75 · 组织 ×1\.2/);
    assert.match(await first.textContent(), /−¥0\.000001/);
    await page.locator("#from").fill("2026-07-02");
    await page.locator("#to").fill("2026-07-01");
    await page.locator("#apply").click();
    await page.getByText("开始日期不能晚于结束日期。").waitFor();
    assert.ok(await page.locator("#export").isDisabled());
    await page.locator("#from").fill("2026-07-01");
    await page.locator("#apply").click();
    await page.locator("#next").click();
    await page.getByText("bill_101").waitFor();
    const filters = { kind: "charge", keyID: "key-a", from: "2026-07-01", to: "2026-07-01" };
    assert.deepEqual(events.at(-1).args, { ...filters, beforeID: "bill_100" });
    assert.match(await page.locator("#totals").textContent(), /1,010/);
    const [download] = await Promise.all([page.waitForEvent("download"), page.locator("#export").click()]);
    assert.equal(await fs.readFile(await download.path(), "utf8"), csv);
    assert.equal(events.at(-1).file, "api/export.csv");
    assert.deepEqual(events.at(-1).args, filters);
    await page.locator("#prev").click();
    await page.getByText("bill_001").waitFor();
    await page.locator("#credit-tab").click();
    await page.getByText("六月充值 <test>").waitFor();
    assert.deepEqual(events.at(-1).args, { kind: "credit" });
    assert.equal(await page.locator("#totals").textContent(), "充值合计¥300.00");
    assert.equal(await fits(), true);
    for (const request of events) {
      assert.equal(request.headers.authorization, "Bearer " + admin);
      assert.equal(request.headers.cookie, undefined);
      assert.equal(request.args.orgID, undefined);
    }
    assert.deepEqual(errors, []);
  });

  test(`${engine}: switching ledgers ignores a delayed response and a changed currency ends the session`, async t => {
    const { page, login, errors, state } = await fixture(t, engine, 990);
    await login();
    const charge = "**/api/history?kind=charge";
    let release;
    const delayed = new Promise(resolve => { release = resolve; });
    await page.route(charge, async route => { await delayed; await route.fallback(); }, { times: 1 });
    const pending = page.waitForRequest(charge);
    await page.locator("#charge-tab").click();
    await pending;
    await page.locator("#credit-tab").click();
    await page.getByText("六月充值 <test>").waitFor();
    const done = page.waitForResponse(charge);
    release();
    await (await done).finished();
    await page.locator("#export").focus();
    assert.equal(await page.locator("#totals").textContent(), "充值合计¥300.00");
    state.currency = "USD";
    await page.locator("#charge-tab").click();
    await page.getByText("账单信息不一致，请重新登录。").waitFor();
    assert.doesNotMatch(await page.content(), /星海科技|六月充值|生产服务/);
    assert.deepEqual(errors, []);
  });
}
