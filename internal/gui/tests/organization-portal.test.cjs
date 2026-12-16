// The organization console runs on the gateway, without the app shell.
// Exercise its own CSP, credentials, and separate API with no network.
const assert = require("node:assert/strict");
const fs = require("node:fs/promises");
const path = require("node:path");
const { test } = require("node:test");
const { chromium, webkit } = require("playwright");

const assets = path.join(__dirname, "../../gateway/organization_portal");
const charts = path.join(__dirname, "../../billing/chart");
const origin = "https://magpie.test";
const admin = "sk-magpie-org-admin-" + "a".repeat(64), secret = "sk-org-" + "c".repeat(64);
const production = "sk-org-" + "b".repeat(58) + "78ef24";
const csp = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; form-action 'none'; base-uri 'none'; frame-ancestors 'none'";
const csv = "\uFEFF流水号,金额\r\nbill_001,0.000001\r\n";

async function fixture(t, engine, width) {
  const browser = await (engine === "webkit" ? webkit.launch() : chromium.launch({ channel: "chromium" }));
  t.after(() => browser.close());
  const page = await browser.newPage({ viewport: { width, height: 840 }, timezoneId: "America/New_York" });
  page.setDefaultTimeout(5000);
  page.setDefaultNavigationTimeout(60000);
  const errors = [], events = [], clipboard = [];
  page.on("pageerror", e => errors.push(e.message));
  page.on("console", msg => {
    if (/security policy/i.test(msg.text())) errors.push(msg.text());
    if ([admin, secret, production].some(value => msg.text().includes(value))) errors.push("credential in console");
  });
  const org = { id: "org-a", name: "星海科技", balance: "1234.567891", held: "3.2", debt: "0", factor: "0.9", spent: "91.4", calls: 267, input: 512390, output: 132070 };
  const key = { id: "key-a", orgID: org.id, name: "生产服务", masked: "sk-org-…78ef24", copyable: true, off: false, spent: "90.9", calls: 252, input: 500000, output: 120000 };
  const keys = [key, { ...key, name: "研发测试", id: "key-b", masked: "sk-magpie-org-…a37542", copyable: false, off: true, spent: "0.5", calls: 15, input: 12390, output: 12070 }];
  const state = { currency: "CNY", expired: false };
  await page.exposeFunction("writeClipboard", text => {
    if (state.denyCopy) throw new Error("Clipboard permission denied");
    clipboard.push(text);
  });
  await page.addInitScript(() => {
    Object.defineProperty(navigator, "clipboard", { value: { writeText: text => window.writeClipboard(text) } });
  });
  await page.context().addCookies([{ name: "unrelated", value: "private", url: origin }]);
  await page.route("**/*", async route => {
    const req = route.request(), url = new URL(req.url());
    const json = (data, status = 200) => route.fulfill({ json: data, status });
    if (url.origin !== origin || !url.pathname.startsWith("/organization/")) return route.abort();
    const file = url.pathname.slice("/organization/".length) || "index.html";
    const types = { "index.html": "text/html; charset=utf-8", "portal.css": "text/css", "portal.js": "text/javascript",
      "trend.css": "text/css", "trend.js": "text/javascript" };
    const dir = file.startsWith("trend.") ? charts : assets;
    if (types[file]) return route.fulfill({ contentType: types[file], headers: { "Content-Security-Policy": csp }, body: await fs.readFile(path.join(dir, file)) });
    const headers = await req.allHeaders(), args = Object.fromEntries(url.searchParams), body = req.postDataJSON();
    events.push({ file, args, body, headers });
    if (state.expired || headers.authorization !== "Bearer " + admin) return json({ error: "组织管理凭证无效" }, 401);
    switch (file) {
      case "api/overview": return json({ currency: state.currency, org, keys, models: state.models, apiRoot: state.apiRoot });
      case "api/key": {
        const item = { ...key, id: "key-c", masked: "sk-org-…cccccc", name: body.name, spent: "0", input: 0, output: 0, calls: 0 };
        keys.push(item);
        return json({ key: item, secret });
      }
      case "api/key-reveal":
        if (req.method() !== "POST" || headers["content-type"] !== "application/json") return json({ error: "格式错误" }, 400);
        if (!keys.some(k => k.copyable && k.id === body.id)) return json({ error: "未找到密钥" }, 404);
        return json({ secret: body.id === key.id ? production : secret });
      case "api/key-state":
        keys.find(k => k.id === body.id).off = body.off;
        return json({ ok: true });
      case "api/history": {
        const credit = args.kind === "credit";
        if (!credit && state.charges) return json({ currency: state.currency, ...state.charges });
        const tx = { id: "bill_001", kind: args.kind, at: "2026-06-30T18:40:02Z", orgID: org.id, amount: credit ? "300" : "0.000001" };
        const entry = credit ? { ...tx, note: "六月充值 <test>" } : { ...tx, model: "relay/conversation", keyID: key.id,
          keyName: key.name, masked: key.masked, input: 10, output: 2, inputRate: "0.025", outputRate: "0.125", orgFactor: "1.2", modelFactor: "0.75" };
        if (!credit && state.history) Object.assign(entry, state.history);
        const entries = credit || args.beforeID ? [{ ...entry, id: credit ? "credit-1" : "bill_101" }] :
          Array.from({ length: 100 }, (_, i) => ({ ...entry, id: "bill_" + String(i + 1).padStart(3, "0") }));
        const use = { spent: "0.000101", calls: 101, input: 1010, output: 202 };
        const totals = credit ? { credited: "300", spent: "0", calls: 0, input: 0, output: 0 } : { ...use, credited: "0" };
        const trend = credit ? {} : { daily: [{ date: "2026-07-01", ...use }], monthly: [{ date: "2026-07", ...use }] };
        return json({ entries, totals, currency: state.currency, more: entries.length === 100, ...trend });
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
  return { page, login, errors, events, state, fits, clipboard, keys };
}

for (const engine of process.env.BROWSER ? [process.env.BROWSER] : ["webkit", "chromium"]) {
  test(`${engine}: connection guide copies the public base and safe examples without fetching a key`, async t => {
    const { page, login, state, events, clipboard, errors, fits } = await fixture(t, engine, 1180);
    state.apiRoot = "https://api.example.test/relay";
    state.models = ["relay/conversation", "chat-fast"];
    await login();
    const base = state.apiRoot + "/v1";
    await page.locator("#base-url").waitFor();
    assert.equal(await page.locator("#base-url").textContent(), base);
    assert.ok(await page.locator("#guide").isHidden());
    await page.locator("#copy-base").click();
    await page.locator("#guide-toggle").click();
    await page.locator("#copy-example").click();
    await page.locator("#copy-example:text-is('已复制')").waitFor();
    assert.equal(clipboard[0], base);
    assert.ok(clipboard[1].includes(base + "/models"));
    assert.match(clipboard[1], /Authorization: Bearer \$ORG_API_KEY/);
    assert.doesNotMatch(clipboard[1], /-d /);
    await page.locator("#model").click();
    await page.locator("#model-options").getByText("chat-fast").click();
    await page.locator("#copy-model").click();
    await page.locator("#copy-model:text-is('已复制')").waitFor();
    assert.equal(clipboard.at(-1), "chat-fast");
    for (const [path, limit] of [["chat/completions", "max_tokens"], ["responses", "max_output_tokens"], ["messages", "max_tokens"]]) {
      await page.locator(`[data-endpoint="${path}"]`).click();
      await page.locator("#copy-example").click();
      await page.locator("#copy-example:text-is('已复制')").waitFor();
      const command = clipboard.at(-1);
      assert.equal(command, await page.locator("#example").textContent());
      assert.ok(command.includes(base + "/" + path));
      assert.ok(command.includes(path === "messages" ? "x-api-key: $ORG_API_KEY" : "Authorization: Bearer $ORG_API_KEY"));
      const payload = JSON.parse(command.split("-d '")[1].slice(0, -1));
      assert.equal(payload.model, "chat-fast");
      assert.ok(payload[limit] > 0);
      assert.ok(path === "responses" ? payload.input : payload.messages[0].content);
    }
    assert.equal(events.length, 1);
    assert.ok(clipboard.every(value => ![admin, secret, production].some(token => value.includes(token))));
    assert.ok(await fits());
    await page.locator("#logout").click();
    assert.doesNotMatch(await page.content(), /api\.example\.test|chat-fast|relay\/conversation/);
    assert.deepEqual(errors, []);
  });

  test(`${engine}: mobile guide handles a missing model list, blocked clipboard and a changed catalog`, async t => {
    const { page, login, state, events, errors, fits } = await fixture(t, engine, 320);
    state.denyCopy = true;
    await login();
    await page.locator("#guide-toggle").click();
    await page.locator("#copy-base").click();
    await page.locator('#guide-status:has-text("手动复制")').waitFor();
    assert.equal(await page.evaluate(() => getSelection().toString()), origin + "/v1");
    assert.ok(await page.locator('[data-endpoint="responses"]').isDisabled());
    assert.ok(await page.locator("#copy-model").isDisabled());
    assert.ok(await fits());
    state.models = ["relay/" + "a".repeat(120) + "'$(echo example)<test>"];
    await page.locator("#refresh").click();
    await page.locator('[data-endpoint="responses"]').click();
    const example = await page.locator("#example").textContent();
    assert.ok(example.includes("'\\''$(echo example)<test>"));
    assert.equal(await page.locator("#guide test").count(), 0);
    await page.locator("#copy-model").click();
    await page.locator('#guide-status:has-text("手动复制")').waitFor();
    assert.equal(await page.evaluate(() => getSelection().toString()), state.models[0]);
    assert.ok(await fits());
    state.models = [];
    await page.locator("#refresh").click();
    await page.locator('#endpoints [aria-pressed=true][data-endpoint="models"]').waitFor();
    assert.doesNotMatch(await page.content(), /echo example/);
    assert.ok(events.every(event => event.file === "api/overview"));
    assert.deepEqual(errors, []);
  });

  test(`${engine}: organization login and key lifecycle keep credentials in memory and clear them on logout`, async t => {
    const { page, login, errors, events, state, fits, clipboard } = await fixture(t, engine, 1152);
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
    assert.match(await page.locator("#detail").textContent(), /再次复制/);
    await page.locator("#copy").click();
    await page.getByText("已复制").waitFor();
    assert.deepEqual(clipboard, [secret]);
    await page.keyboard.press("Escape");
    await page.locator("#secret").filter({ hasText: secret }).waitFor({ state: "detached" });
    const row = page.locator("#key-list tr").filter({ hasText: "部署 <widget>" });
    await row.getByText("复制密钥").click();
    await row.getByText("已复制").waitFor();
    assert.deepEqual(clipboard, [secret, secret]);
    assert.equal(events.at(-1).file, "api/key-reveal");
    assert.deepEqual(events.at(-1).body, { id: "key-c" });
    assert.ok(!(await page.content()).includes(secret));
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

  test(`${engine}: mobile key recovery is on demand with a manual fallback and clear legacy guidance`, async t => {
    const { page, login, events, state, clipboard, keys, errors, fits } = await fixture(t, engine, 360);
    await login();
    const row = page.locator("#key-list tr").filter({ hasText: "生产服务" });
    const legacy = page.locator("#key-list tr").filter({ hasText: "研发测试" });
    await legacy.getByText(/无法恢复.*新建/).waitFor();
    assert.equal(await legacy.getByText("复制密钥").count(), 0);
    delete keys[1].copyable;
    await page.locator("#refresh").click();
    await page.locator("#refresh:enabled").waitFor();
    assert.match(await legacy.textContent(), /无法恢复.*新建/);
    await legacy.getByRole("button", { name: "新建替代密钥" }).click();
    assert.match(await page.locator("#detail").textContent(), /仍为停用/);
    await page.locator("#cancel").click();
    assert.deepEqual(events.map(e => e.file), ["api/overview", "api/overview"]);
    assert.equal(await fits(), true);
    assert.ok(!(await page.content()).includes(production));
    state.denyCopy = true;
    await row.getByText("复制密钥").click();
    await page.getByText(production, { exact: true }).waitFor();
    assert.match(await page.locator("#edit-error").textContent(), /手动复制/);
    assert.equal(await page.evaluate(() => getSelection().toString()), production);
    assert.equal(await fits(), true);
    assert.deepEqual(events.at(-1).body, { id: "key-a" });
    await page.locator("#confirm").click();
    await page.locator("#secret:empty").waitFor({ state: "attached" });
    assert.ok(!(await page.evaluate(() => getSelection().toString())).includes(production));
    state.denyCopy = false;
    await row.getByText("复制密钥").click();
    await row.getByText("已复制").waitFor();
    assert.deepEqual(clipboard, [production]);
    assert.equal(events.filter(e => e.file === "api/key-reveal").length, 2);
    assert.ok(!(await page.content()).includes(production));
    assert.deepEqual(await page.evaluate(() => [localStorage.length, sessionStorage.length]), [0, 0]);
    assert.deepEqual(errors, []);
  });

  test(`${engine}: a repeat copy fetches the selected key again and leaves disabled keys disabled`, async t => {
    const { page, login, events, keys, clipboard, errors } = await fixture(t, engine, 950);
    keys.unshift({ ...keys[0], name: "备用", id: "key-c", masked: "sk-org-…cccccc", off: true });
    await login();
    const rows = page.locator("#key-list tbody tr");
    const live = rows.filter({ hasText: "生产服务" });
    const copy = live.getByRole("button", { name: "复制密钥" });
    await copy.click();
    await live.getByText("已复制").waitFor();
    assert.equal(await copy.count(), 1, "copy remains available during success feedback");
    await copy.click();
    await live.getByText("已复制").waitFor();
    assert.deepEqual(clipboard, [production, production]);
    assert.match(await rows.first().textContent(), /生产服务/);
    const disabled = rows.filter({ hasText: "备用" });
    await disabled.getByRole("button", { name: "复制密钥" }).click();
    await disabled.getByText("已复制").waitFor();
    assert.deepEqual(clipboard, [production, production, secret]);
    assert.deepEqual(events.slice(1).map(e => [e.file, e.body.id]), [
      ["api/key-reveal", "key-a"], ["api/key-reveal", "key-a"], ["api/key-reveal", "key-c"],
    ]);
    assert.match(await disabled.textContent(), /已停用/);
    const html = await page.content();
    assert.ok(!html.includes(production) && !html.includes(secret));
    assert.deepEqual(errors, []);
  });

  test(`${engine}: replacing a legacy key requires confirmation and never disables its original`, async t => {
    const { page, login, events, keys, errors, fits, state } = await fixture(t, engine, 320);
    const old = keys[1];
    old.off = false;
    old.name = "研发组" + "🚀".repeat(50);
    await login();
    const rows = page.locator("#key-list tbody tr");
    const legacy = rows.filter({ hasText: "a37542" });
    await legacy.waitFor();
    const replace = legacy.getByRole("button", { name: "新建替代密钥" });
    assert.equal(await replace.count(), 1);
    assert.doesNotMatch(await legacy.textContent(), /magpie|复制密钥/);
    await replace.click();
    const suggested = await page.getByLabel("密钥名称").inputValue();
    assert.match(suggested, /^研发组🚀+（替代）$/u);
    assert.ok(suggested.length <= 100);
    assert.match(await page.locator("#detail").textContent(), /更新客户端.*停用旧密钥/);
    assert.equal(await fits(), true);
    await page.locator("#cancel").click();
    await page.locator("#create").click();
    assert.equal(await page.locator("#name").inputValue(), "");
    await page.locator("#cancel").click();
    await replace.click();
    assert.deepEqual(events.map(e => e.file), ["api/overview"]);
    await page.locator("#confirm").click();
    await page.getByText(secret, { exact: true }).waitFor();
    assert.match(await page.locator("#detail").textContent(), /更新客户端.*停用旧密钥/);
    await page.locator("#confirm").click();
    assert.deepEqual(events.slice(1).map(e => [e.file, e.body]), [["api/key", { name: suggested }]]);
    assert.match(await rows.first().textContent(), /替代.*复制密钥/);
    assert.match(await legacy.textContent(), /使用中/);
    assert.equal(old.off, false);
    assert.equal(await fits(), true);
    state.history = { keyID: old.id, keyName: old.name, masked: old.masked };
    await legacy.getByText("明细").click();
    await page.locator("#entries tr").first().waitFor({ state: "attached" });
    for (const id of ["pick", "options", "entries"]) {
      const text = await page.locator("#" + id).textContent();
      assert.match(text, /a37542/);
      assert.doesNotMatch(text, /magpie/);
    }
    assert.deepEqual(errors, []);
  });

  test(`${engine}: mismatched replacement and incomplete key masks cannot disclose a secret`, async t => {
    const { page, login, clipboard, keys, errors } = await fixture(t, engine, 960);
    keys[0].masked = "";
    await login();
    const row = page.locator("#key-list tr").filter({ hasText: "生产服务" });
    await row.getByText("复制密钥").click();
    await row.getByText(/密钥信息不一致/).waitFor();
    assert.ok(!(await page.content()).includes(production));
    await page.route("**/api/key", route => route.fulfill({
      json: { key: { ...keys[0], orgID: "other", masked: "sk-org-…cccccc" }, secret },
    }));
    await page.getByRole("button", { name: "新建替代密钥" }).click();
    await page.locator("#confirm").click();
    await page.locator("#enter").waitFor();
    assert.match(await page.locator("#login-error").textContent(), /重新登录/);
    assert.deepEqual(clipboard, []);
    const html = await page.content();
    assert.ok(!html.includes(secret) && !html.includes(production));
    assert.deepEqual(errors, []);
  });

  test(`${engine}: copying the base URL cancels a pending key reveal`, async t => {
    const { page, login, clipboard, errors } = await fixture(t, engine, 950);
    await login();
    await page.evaluate(() => {
      const send = window.fetch;
      window.fetch = async (url, options) => {
        const response = await send(url, options);
        if (url.endsWith("key-reveal")) {
          window.fetch = send;
          window.reveal = options.signal;
          await new Promise(resolve => { window.release = resolve; });
        }
        return response;
      };
    });
    const copy = page.locator("#key-list").getByText("复制密钥");
    await copy.click();
    await page.waitForFunction(() => !!window.release);
    await page.locator("#copy-base").click();
    await page.locator("#copy-base:text-is('已复制')").waitFor();
    assert.ok(await page.evaluate(() => { window.release(); return window.reveal.aborted; }));
    await copy.click();
    await page.locator("#key-list").getByText("已复制").waitFor();
    assert.deepEqual(clipboard, [origin + "/v1", production]);
    assert.deepEqual(errors, []);
  });

  test(`${engine}: switching tabs discards a pending reveal and expired credentials cannot copy`, async t => {
    const { page, login, state, clipboard, errors } = await fixture(t, engine, 950);
    await login();
    const path = "**/api/key-reveal";
    const copy = page.locator("#key-list").getByText("复制密钥");
    // Deliver this response even after the controller aborts the request.
    await page.evaluate(() => {
      const send = window.fetch;
      window.fetch = (url, options) => {
        if (!url.endsWith("key-reveal")) return send(url, options);
        window.fetch = send;
        window.reveal = options.signal;
        return send(url, { ...options, signal: undefined });
      };
    });
    let release;
    const wait = new Promise(resolve => { release = resolve; });
    await page.route(path, async route => { await wait; await route.fallback(); }, { times: 1 });
    const pending = page.waitForRequest(path);
    await copy.click();
    await pending;
    await page.locator("#credit-tab").click();
    await page.getByText("六月充值 <test>").waitFor();
    assert.ok(await page.evaluate(() => window.reveal.aborted));
    const done = page.waitForResponse(path);
    release();
    await (await done).finished();
    await page.locator("#keys-tab").click();
    await copy.waitFor();
    assert.deepEqual(clipboard, []);
    assert.ok(!(await page.content()).includes(production));
    state.expired = true;
    await copy.click();
    await page.getByText("组织管理凭证无效").waitFor();
    assert.deepEqual(clipboard, []);
    assert.doesNotMatch(await page.content(), /星海科技|生产服务/);
    assert.deepEqual(errors, []);
  });

  test(`${engine}: a wrong key or delayed clipboard refusal cannot reveal a secret in another session`, async t => {
    const { page, login, clipboard, errors } = await fixture(t, engine, 821);
    await login();
    const copy = page.locator("#key-list").getByText("复制密钥");
    await page.route("**/api/key-reveal", route => route.fulfill({ status: 503, json: { error: secret } }), { times: 1 });
    await copy.click();
    await page.getByText("暂时无法复制此密钥，请刷新后重试。").waitFor();
    assert.ok(!(await page.content()).includes(secret));
    await page.route("**/api/key-reveal", route => route.fulfill({ json: { secret } }), { times: 1 });
    await copy.click();
    await page.getByText("密钥信息不一致，请刷新后重试。").waitFor();
    assert.deepEqual(clipboard, []);
    assert.ok(!(await page.content()).includes(secret));
    await page.evaluate(() => {
      navigator.clipboard.writeText = () => new Promise((_, reject) => { window.deny = reject; });
    });
    await copy.click();
    await page.waitForFunction(() => typeof window.deny === "function");
    await page.locator("#logout").click();
    await login();
    await copy.waitFor();
    await page.evaluate(() => window.deny());
    assert.ok(!await page.locator("#editor").isVisible());
    assert.ok(!(await page.content()).includes(production));
    assert.deepEqual(errors, []);
  });

  test(`${engine}: archived keys have statements without recovery, activation or invented rates`, async t => {
    const { page, login, state, keys, fits, errors } = await fixture(t, engine, 375);
    Object.assign(keys[0], { archived: true, off: true, copyable: false });
    state.history = { inputRate: "", outputRate: "", cachedTokens: 8, reasoningTokens: 1 };
    await login();
    const row = page.locator("#key-list tr").filter({ hasText: "已归档" });
    await row.getByText("仅历史用量").waitFor();
    assert.equal(await row.getByRole("button").count(), 1);
    await row.getByText("明细").click();
    const first = page.locator("#entries tbody tr").first();
    await first.getByText("按原始账单入账").waitFor();
    assert.match(await first.textContent(), /其中缓存读取 8.*其中推理 1/);
    assert.equal(await fits(), true);
    assert.deepEqual(errors, []);
  });

  test(`${engine}: mobile ledger filters, totals across pages, CSV and separate credits`, async t => {
    const { page, login, errors, events, fits } = await fixture(t, engine, 375);
    assert.equal(await fits(), true);
    await login();
    await page.locator("#key-list tr").filter({ hasText: "生产服务" }).getByText("明细").click();
    await page.locator("#totals").getByText("¥0.000101").waitFor();
    assert.deepEqual(events.at(-1).args, { kind: "charge", keyID: "key-a" });
    const chart = page.locator("#trend .bt-chart");
    await chart.locator(".bt-readout").filter({ hasText: "¥0.000101" }).waitFor();
    assert.ok(await chart.evaluate(e => e.scrollWidth <= e.clientWidth + 1));
    await chart.locator('button[data-period="month"]').click();
    await chart.locator('button[data-metric="calls"]').click();
    assert.equal(events.length, 2, "switching period and metric uses the same report");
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
    assert.equal(await chart.locator('[data-period="month"]').getAttribute("aria-pressed"), "true");
    assert.equal(await chart.locator('[data-metric="calls"]').getAttribute("aria-pressed"), "true");
    assert.match(await chart.locator(".bt-readout").textContent(), /¥0\.000101/);
    assert.equal(await fits(), true);
    const [download] = await Promise.all([page.waitForEvent("download"), page.locator("#export").click()]);
    assert.equal(await fs.readFile(await download.path(), "utf8"), csv);
    assert.equal(events.at(-1).file, "api/export.csv");
    assert.deepEqual(events.at(-1).args, filters);
    await page.locator("#prev").click();
    await page.getByText("bill_001").waitFor();
    await page.locator("#credit-tab").click();
    await page.getByText("六月充值 <test>").waitFor();
    assert.deepEqual(events.at(-1).args, { kind: "credit" });
    assert.equal(await page.locator("#trend > *").count(), 0);
    assert.equal(await page.locator("#totals").textContent(), "充值合计¥300.00");
    assert.equal(await fits(), true);
    for (const request of events) {
      assert.equal(request.headers.authorization, "Bearer " + admin);
      assert.equal(request.headers.cookie, undefined);
      assert.equal(request.args.orgID, undefined);
    }
    assert.deepEqual(errors, []);
  });

  test(`${engine}: organization trends follow applied key and dates and clear on sign-out`, async t => {
    const { page, login, errors, events, state } = await fixture(t, engine, 1100);
    await login();
    await page.locator("#charge-tab").click();
    const chart = page.locator("#trend .bt-chart"), readout = chart.locator(".bt-readout");
    await readout.filter({ hasText: "¥0.000101" }).waitFor();
    await page.locator("#pick").click();
    await page.locator("#options").getByText(/研发测试/).click();
    await page.locator("#from").fill("2026-07-31");
    await page.locator("#to").fill("2026-08-04");
    assert.equal(events.length, 2);
    assert.match(await readout.textContent(), /¥0\.000101/);
    const perCall = { input: 19, output: 4, calls: 1 };
    const daily = [
      { date: "2026-07-31", spent: "0.5", ...perCall },
      { date: "2026-08-01", spent: "1.25", ...perCall },
      { date: "2026-08-03", spent: "2.5", ...perCall },
    ];
    state.charges = {
      more: false, daily,
      monthly: [{ date: "2026-07", spent: "0.5", ...perCall }, { date: "2026-08", spent: "3.75", calls: 2, input: 38, output: 8 }],
      totals: { credited: "0", spent: "4.25", input: 57, output: 12, calls: 3 },
      entries: daily.map(({ date, spent }, i) => ({
        id: "tx_" + i, kind: "charge", orgID: "org-a", keyID: "key-b", model: "relay/m",
        at: date + "T12:00:00+08:00", amount: spent, input: 19, output: 4,
      })).reverse(),
    };
    await page.locator("#apply").click();
    await readout.filter({ hasText: "¥2.50" }).waitFor();
    assert.deepEqual(events.at(-1).args, { kind: "charge", keyID: "key-b", from: "2026-07-31", to: "2026-08-04" });
    assert.match(await readout.textContent(), /2026-08-03/);
    const plot = chart.getByRole("slider");
    await plot.hover({ position: { x: 2, y: 30 } });
    assert.match(await readout.textContent(), /2026-07-31.*¥0\.50/);
    await chart.getByRole("button", { name: "下一期" }).click();
    assert.match(await readout.textContent(), /2026-08-01.*¥1\.25/);
    // The chart covers the entire applied range, even dates with no rows.
    await chart.getByRole("slider").press("End");
    assert.match(await readout.textContent(), /2026-08-04.*¥0\.00/);
    await chart.getByRole("slider").press("ArrowLeft");
    await chart.getByRole("slider").press("ArrowLeft");
    assert.match(await readout.textContent(), /2026-08-02.*¥0\.00/);
    await chart.locator('button[data-period="month"]').click();
    await readout.filter({ hasText: "¥3.75" }).waitFor();
    await chart.locator('button[data-metric="tokens"]').click();
    assert.match(await readout.textContent(), /46/);
    assert.equal(events.length, 3);
    await page.locator("#keys-tab").click();
    assert.equal(await page.locator("#trend > *").count(), 0);
    await page.locator("#charge-tab").click();
    await readout.filter({ hasText: "¥3.75" }).waitFor();
    assert.equal(await chart.locator('[data-metric="tokens"]').getAttribute("aria-pressed"), "true");
    await page.locator("#logout").click();
    await page.locator("#enter").waitFor();
    assert.doesNotMatch(await page.content(), /¥3\.75|tx_2|bt-chart/);
    state.currency = "USD";
    await login();
    await page.locator("#charge-tab").click();
    await readout.filter({ hasText: "$2.50" }).waitFor();
    assert.equal(await chart.locator('[data-metric="spent"]').getAttribute("aria-pressed"), "true");
    // An older gateway can still serve the table and CSV without series.
    delete state.charges.daily;
    delete state.charges.monthly;
    await page.locator("#clear-filters").click();
    await page.locator("#entries").getByText("tx_2").waitFor();
    assert.equal(await chart.count(), 0);
    assert.ok(await page.locator("#export").isEnabled());
    state.charges = { more: false, daily: [], monthly: [], entries: [], totals: { spent: "0", calls: 0, input: 0, output: 0 } };
    await page.locator("#apply").click();
    await chart.locator(".bt-empty").waitFor();
    assert.equal(await readout.count(), 0);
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
    assert.equal(await page.locator("#trend > *").count(), 0);
    state.currency = "USD";
    await page.locator("#charge-tab").click();
    await page.getByText("账单信息不一致，请重新登录。").waitFor();
    assert.doesNotMatch(await page.content(), /星海科技|六月充值|生产服务/);
    assert.deepEqual(errors, []);
  });
}
