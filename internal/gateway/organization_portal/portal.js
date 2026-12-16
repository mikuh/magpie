// A standalone gateway page. Only this module holds the organization
// credential. An old request must never redraw the page after sign-out.
import { renderTrend } from "./trend.js";

const byID = id => document.getElementById(id);
const el = (tag, text, className) => {
  const node = document.createElement(tag);
  if (text != null) node.textContent = text;
  if (className) node.className = className;
  return node;
};
const count = n => n.toLocaleString("zh-CN");
const time = new Intl.DateTimeFormat("zh-CN", {
  timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit",
  hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23",
});
const stamp = at => time.format(new Date(at));
const editor = byID("editor");

let session, editing, copying, exporting = false;
let mode = "keys", keyID = "", historyRead = 0, cursors = [], nextID = "", applied;
let disposeTrend;
const money = value => {
  // Preserve fractional units down to 0.000001 without a float conversion.
  const [whole, fraction = ""] = value.split(".");
  return (session.currency === "CNY" ? "¥" : "$") +
    whole.replace(/\B(?=(\d{3})+(?!\d))/g, ",") + "." + fraction.replace(/0+$/, "").padEnd(2, "0");
};

function clearTrend() {
  disposeTrend?.();
  disposeTrend = undefined;
  byID("trend").replaceChildren();
}

function logout(reason = "") {
  clearTrend();
  clearGuideCopy();
  toggleGuide(false);
  session?.controller.abort();
  session = null;
  exporting = false;
  historyRead++;
  applied = editing = null;
  keyID = nextID = "";
  cursors = [];
  closeEditor();
  for (const id of ["edit", "login", "filters"]) byID(id).reset();
  for (const id of ["org-name", "org-factor", "updated", "metrics", "warning", "message", "key-list",
    "options", "pick", "scope", "ledger-error", "entries", "totals", "page", "detail", "secret", "edit-error",
    "base-url", "model", "model-options", "model-hint", "example", "example-note"]) {
    byID(id).replaceChildren();
  }
  byID("console").hidden = byID("actions").hidden = true;
  byID("welcome").hidden = false;
  byID("enter").disabled = byID("credential").disabled = byID("refresh").disabled = false;
  byID("pick").removeAttribute("title");
  byID("login-error").textContent = reason;
  byID("credential").focus({ preventScroll: true });
}
byID("logout").onclick = () => logout();
window.addEventListener("pagehide", () => logout());
document.addEventListener("visibilitychange", () => {
  if (!document.hidden) return;
  if (editor.open && !byID("secret").hidden) closeEditor();
  else clearCopy();
});

async function request(path, body, { csv = false, signal = session.controller.signal } = {}) {
  const headers = { Authorization: "Bearer " + session.token };
  if (body) headers["Content-Type"] = "application/json";
  let response, value;
  try {
    response = await fetch("./api/" + path, {
      method: body ? "POST" : "GET", body: body ? JSON.stringify(body) : undefined,
      headers, signal, credentials: "omit", mode: "same-origin", redirect: "error", cache: "no-store",
    });
    const file = csv && response.ok && response.headers.get("Content-Type")?.startsWith("text/csv");
    value = file ? await response.blob() : await response.json();
  } catch {
    if (!signal.aborted && response?.status !== 401) throw new Error("请求失败，请检查网络后重试。");
  }
  if (!signal.aborted && response.status === 401) logout(value?.error || "管理凭证无效，请重新登录。");
  if (signal.aborted) throw new DOMException("", "AbortError");
  if (!response.ok && path === "key-reveal") throw new Error("暂时无法复制此密钥，请刷新后重试。");
  if (!response.ok || (csv && !(value instanceof Blob))) throw new Error(value?.error || "无法完成操作，请稍后重试。");
  return value;
}

function overview(data) {
  if (!["CNY", "USD"].includes(data.currency) || !data.org || !Array.isArray(data.keys) ||
    data.keys.some(key => key.orgID !== data.org.id) ||
    (session.org && (session.org.id !== data.org.id || session.currency !== data.currency))) {
    logout("组织或账本信息不一致，请重新登录。");
    return false;
  }
  session.org = data.org;
  session.currency = data.currency;
  session.keys = data.keys;
  updateGuide(data);
  byID("updated").textContent = "更新于 " + stamp(Date.now()) + "（北京时间）";
  drawOverview();
  return true;
}

byID("login").onsubmit = async event => {
  event.preventDefault();
  if (session) return;
  const token = byID("credential").value.trim();
  byID("credential").value = "";
  if (!token) return;
  session = { token, controller: new AbortController(), trend: {} };
  byID("enter").disabled = byID("credential").disabled = true;
  byID("login-error").textContent = "";
  try {
    if (!overview(await request("overview"))) return;
    byID("welcome").hidden = true;
    byID("console").hidden = byID("actions").hidden = false;
    show("keys");
  } catch (err) {
    if (err.name !== "AbortError") logout(err.message);
  }
};

byID("refresh").onclick = async () => {
  const current = session;
  clearCopy();
  // A refresh replaces the key objects that a confirmation refers to.
  const actions = byID("key-list").querySelectorAll("button:enabled");
  for (const action of actions) action.disabled = true;
  byID("refresh").disabled = byID("create").disabled = true;
  byID("message").textContent = "";
  try {
    if (!overview(await request("overview"))) return;
    if (mode !== "keys") {
      pickKey(keyID);
      loadPage([]);
    }
  } catch (err) {
    if (err.name !== "AbortError") byID("message").textContent = err.message;
  } finally {
    if (current === session) {
      for (const action of actions) action.disabled = false;
      byID("refresh").disabled = false;
      byID("create").disabled = session.org.off;
    }
  }
};

function metric(label, value, detail) {
  const card = el("div", null, "metric");
  card.append(el("span", label, "hint"), el("strong", value), el("span", detail, "hint"));
  return card;
}

function table(columns, rows, kind, empty) {
  if (!rows.length) return el("p", empty, "empty");
  const list = el("table", null, kind);
  const head = list.createTHead().insertRow();
  for (const label of columns) {
    const cell = el("th", label);
    cell.scope = "col";
    head.append(cell);
  }
  const body = list.createTBody();
  for (const row of rows) {
    const tr = body.insertRow();
    row.forEach((content, index) => {
      const cell = tr.insertCell();
      cell.dataset.label = columns[index];
      cell.append(...[content].flat());
    });
  }
  return list;
}

function displayMask(masked) {
  // Identify older keys by their suffix without advertising the retired prefix.
  return typeof masked === "string" ? masked.match(/(?:^sk-org-)?…[0-9a-f]{4,6}$/)?.[0] || "" : "";
}

function keyPriority(key) {
  if (key.archived) return 2;
  return !key.off && key.copyable === true ? 0 : 1;
}

function keyAccess(key, disabled) {
  const access = el("div", null, "key-access");
  const label = el("div");
  label.append(el("strong", key.name));
  access.append(label);
  if (key.archived) {
    label.append(el("small", "仅历史用量"));
    return access;
  }
  if (key.copyable === true) {
    const status = el("small", null, "key-feedback");
    status.setAttribute("role", "status");
    label.append(status);
    const copy = el("button", "复制密钥", "key-copy");
    copy.disabled = disabled;
    copy.onclick = () => copySecret(copy, key, status);
    access.append(copy);
  } else {
    const replace = el("button", "新建替代密钥");
    replace.disabled = disabled;
    replace.onclick = () => openEditor(null, key);
    access.append(replace, el("small", "旧密钥无法恢复原文，新建后需更新客户端。"));
  }
  label.append(el("code", displayMask(key.masked)));
  return access;
}

function drawOverview() {
  const { org, keys, currency } = session;
  byID("org-name").textContent = org.name;
  byID("org-factor").textContent = "组织系数 ×" + org.factor;
  const debt = /[1-9]/.test(org.debt);
  byID("warning").textContent = org.off ? "组织已停用，请联系平台管理员。" :
    debt ? "当前欠费 " + money(org.debt) + "，充值会先抵扣欠款。" :
    !/[1-9]/.test(org.balance) ? "暂无可用余额，余额不足时无法调用模型。" : "";
  byID("metrics").replaceChildren(
    metric("可用余额（" + currency + "）", money(org.balance), "预扣中 " + money(org.held)),
    metric("累计消费", money(org.spent), currency === "CNY" ? "人民币结算" : "原账本以美元结算"),
    metric("累计 Token", count(org.input + org.output), "输入 " + count(org.input) + " · 输出 " + count(org.output)),
    metric("累计调用", count(org.calls), "启用密钥 " + keys.filter(k => !k.off).length + " / " + keys.filter(k => !k.archived).length),
  );
  byID("create").disabled = org.off;
  const rows = [...keys].sort((a, b) => keyPriority(a) - keyPriority(b)).map(key => {
    const details = el("button", "明细", "link");
    details.onclick = () => show("charge", key.id);
    const toggle = el("button", key.off ? "启用" : "停用", key.off ? "link" : "quiet danger");
    toggle.disabled = org.off;
    toggle.onclick = () => openEditor(key);
    return [
      keyAccess(key, org.off), el("span", key.archived ? "已归档" : key.off ? "已停用" : "使用中", key.off ? "inactive" : "active"),
      count(key.calls), count(key.input), count(key.output), el("strong", money(key.spent)), key.archived ? [details] : [details, toggle],
    ];
  });
  byID("key-list").replaceChildren(table(["密钥名称", "状态", "调用次数", "输入 Token", "输出 Token", "累计消费", "操作"],
    rows, "keys", "尚未创建 API 密钥。点击「新建密钥」开始使用。"));
}

function replacementHint(original) {
  return original.off ? "旧密钥仍为停用状态。请更新客户端并验证调用。" :
    "旧密钥仍可使用。请先更新客户端并验证调用，再按需停用旧密钥。";
}

function matchesSecret(key, secret) {
  return key?.orgID === session.org.id && !key.archived && key.copyable === true &&
    typeof secret === "string" && /^sk-org-[a-f0-9]{64}$/.test(secret) && key.masked === "sk-org-…" + secret.slice(-6);
}

function openEditor(key, original) {
  clearCopy();
  editing = { key, original };
  const action = key ? (key.off ? "启用" : "停用") : "新建";
  byID("dialog-title").textContent = action + " API 密钥";
  byID("detail").textContent = key ? key.name + " · " + displayMask(key.masked) +
    (key.off ? " 启用后可继续使用组织余额。" : " 停用后将拒绝新请求，历史用量会保留。") :
    "新密钥可使用组织的共享余额，请按应用或使用者命名。";
  byID("naming").hidden = !!key;
  byID("name").required = !key;
  byID("name").value = "";
  if (original) {
    byID("dialog-title").textContent = "新建替代密钥";
    byID("detail").textContent = displayMask(original.masked) + " 仅保留摘要，无法恢复原文。" + replacementHint(original);
    // maxlength counts UTF-16 units. Don't cut an emoji in half.
    const suffix = "（替代）";
    const base = original.name.slice(0, byID("name").maxLength - suffix.length).replace(/[\uD800-\uDBFF]$/, "");
    byID("name").value = base.trimEnd() + suffix;
  }
  byID("edit-error").textContent = "";
  byID("copy").hidden = byID("secret").hidden = true;
  byID("cancel").hidden = byID("cancel").disabled = byID("confirm").disabled = false;
  byID("confirm").textContent = key ? "确认" + action : "创建密钥";
  byID("confirm").classList.toggle("danger", !!key && !key.off);
  editor.showModal();
  if (!key) byID("name").focus();
}
function showSecret(key, secret, created) {
  byID("dialog-title").textContent = created ? "密钥已创建" : "手动复制密钥";
  byID("detail").textContent = key.name + (created && key.copyable === true ?
    " · 可在密钥列表中再次复制，请妥善保管。" : " · 请妥善保管，避免公开。");
  if (created && editing.original) byID("detail").textContent += replacementHint(editing.original);
  byID("secret").textContent = secret;
  byID("name").required = false;
  byID("naming").hidden = byID("cancel").hidden = true;
  byID("secret").hidden = byID("copy").hidden = false;
  byID("confirm").classList.remove("danger");
  byID("confirm").textContent = "完成";
  if (!editor.open) editor.showModal();
  byID("copy").focus();
}
function closeEditor() {
  clearCopy();
  byID("secret").textContent = "";
  editing = null;
  if (editor.open) editor.close();
}
byID("create").onclick = () => openEditor(null);
byID("cancel").onclick = closeEditor;
editor.oncancel = event => {
  event.preventDefault();
  if (!byID("confirm").disabled) closeEditor();
};
byID("edit").onsubmit = async event => {
  event.preventDefault();
  if (byID("confirm").disabled) return;
  if (!byID("secret").hidden) {
    closeEditor();
    return;
  }
  const name = byID("name").value.trim();
  const current = editing.key;
  if (!current && !name) {
    byID("edit-error").textContent = "请输入密钥名称。";
    return;
  }
  byID("confirm").disabled = byID("cancel").disabled = true;
  byID("edit-error").textContent = "";
  try {
    if (current) {
      const off = !current.off;
      await request("key-state", { id: current.id, off });
      current.off = off;
      closeEditor();
    } else {
      const { key, secret } = await request("key", { name });
      if (!matchesSecret(key, secret)) {
        logout("密钥信息不一致，请重新登录并核对密钥列表。");
        return;
      }
      session.keys.unshift(key);
      if (document.hidden) closeEditor();
      else showSecret(key, secret, true);
    }
    drawOverview();
  } catch (err) {
    if (err.name !== "AbortError") byID("edit-error").textContent = err.message;
  } finally {
    byID("confirm").disabled = byID("cancel").disabled = false;
  }
};
// An old response or clipboard prompt must not show a key after the
// operator has left this view, signed out, or chosen another key.
function clearCopy() {
  if (!copying) return;
  copying.controller.abort();
  clearTimeout(copying.timer);
  if (copying.status) copying.status.textContent = "";
  else copying.button.textContent = "复制密钥";
  copying.button.disabled = false;
  copying = null;
}
async function copySecret(button, key, status) {
  clearGuideCopy();
  clearCopy();
  const job = copying = { button, status, controller: new AbortController() };
  if (status) status.classList.remove("failed");
  else byID("edit-error").textContent = "";
  button.disabled = true;
  (status || button).textContent = "复制中…";
  let secret = byID("secret").textContent;
  if (key) {
    try {
      const result = await request("key-reveal", { id: key.id }, { signal: job.controller.signal });
      if (job !== copying) return;
      secret = result?.secret;
      if (!matchesSecret(key, secret)) {
        throw new Error("密钥信息不一致，请刷新后重试。");
      }
    } catch (err) {
      if (job !== copying) return;
      button.disabled = false;
      status.classList.add("failed");
      status.textContent = err.message;
      return;
    }
  }
  try {
    await navigator.clipboard.writeText(secret);
  } catch {
    if (job !== copying) return;
    clearCopy();
    if (key) showSecret(key, secret, false);
    byID("edit-error").textContent = "浏览器未允许自动复制，请手动复制上方密钥。";
    byID("secret").focus();
    window.getSelection()?.selectAllChildren(byID("secret"));
    return;
  }
  if (job !== copying) return;
  (status || button).textContent = "已复制";
  button.disabled = false;
  job.timer = setTimeout(clearCopy, 2000);
}
byID("copy").onclick = () => copySecret(byID("copy"));

const tabs = ["keys", "charge", "credit"];
for (const id of tabs) byID(id + "-tab").onclick = () => {
  if (mode !== id) show(id);
};
function show(tab, key = "") {
  clearCopy();
  clearGuideCopy();
  toggleGuide(false);
  historyRead++;
  mode = tab;
  for (const id of tabs) byID(id + "-tab").setAttribute("aria-pressed", String(tab === id));
  byID("key-panel").hidden = byID("create").hidden = tab !== "keys";
  byID("ledger").hidden = byID("export").hidden = tab === "keys";
  byID("key-picker").hidden = tab !== "charge";
  byID("filters").reset();
  if (tab === "keys") return clearTrend();
  pickKey(key);
  byID("scope").textContent = tab === "charge" ?
    "按北京时间筛选，含起止日期。汇总、趋势图和导出包含全部匹配记录。" :
    "按北京时间筛选，含起止日期。汇总和导出包含全部匹配记录。";
  loadPage([]);
}

// The model and statement filters share one disclosure pattern.
function picker(id) {
  const container = byID(id), button = container.querySelector("button"), list = container.querySelector(".choices");
  function menu(open) {
    list.hidden = !open;
    button.setAttribute("aria-expanded", String(open));
    if (open) {
      const selected = list.querySelector('[aria-pressed="true"]');
      selected?.focus({ preventScroll: true });
      if (selected) list.scrollTop = selected.offsetTop - list.clientHeight / 2;
    }
  }
  button.onclick = () => menu(list.hidden);
  document.addEventListener("click", event => {
    if (!container.contains(event.target)) menu(false);
  });
  container.onkeydown = event => {
    if (event.key === "Escape") {
      menu(false);
      button.focus({ preventScroll: true });
    }
  };
  return () => menu(false);
}

const closeKeys = picker("key-picker"), closeModels = picker("model-picker");
const pick = byID("pick"), options = byID("options");
function pickKey(id) {
  keyID = id;
  pick.textContent = "全部密钥";
  options.replaceChildren();
  for (const key of [{ id: "", name: "全部密钥" }, ...session.keys]) {
    const name = key.id ? key.name + " · " + (key.archived ? "已归档" : displayMask(key.masked)) : key.name;
    if (key.id === keyID) pick.textContent = name;
    const option = el("button", name);
    option.type = "button";
    option.setAttribute("aria-pressed", String(key.id === keyID));
    option.onclick = () => {
      pickKey(key.id);
      pick.focus({ preventScroll: true });
      draftChanged();
    };
    options.append(option);
  }
  pick.title = pick.textContent;
  closeKeys();
}

function toggleGuide(open) {
  closeModels();
  byID("guide").hidden = !open;
  byID("guide-toggle").setAttribute("aria-expanded", String(open));
}
byID("guide-toggle").onclick = () => toggleGuide(byID("guide").hidden);

function updateGuide({ apiRoot, models = [] }) {
  clearGuideCopy();
  closeModels();
  const root = apiRoot || location.origin + location.pathname.replace(/(?:\/v1)?\/organization\/$/, "");
  byID("base-url").textContent = root + "/v1";
  const model = byID("model"), list = byID("model-options");
  model.disabled = byID("copy-model").disabled = !models.length;
  byID("model-hint").textContent = models.length ?
    "这里列出已定价的模型。若调用失败，请联系平台管理员核对上游配置。" : "请联系平台管理员启用模型。";
  list.replaceChildren();
  function select(value) {
    model.textContent = value || "暂无可选模型";
    for (const button of list.children) button.setAttribute("aria-pressed", String(button.textContent === value));
    session.model = value;
    showExample(value && session.endpoint ? session.endpoint : "models");
  }
  for (const value of models) {
    const option = el("button", value);
    option.onclick = () => {
      closeModels();
      select(value);
      model.focus({ preventScroll: true });
    };
    list.append(option);
  }
  select(models.includes(session.model) ? session.model : models[0]);
}

// The public URL and model are data, even inside a pasted shell command.
const shellQuote = value => "'" + value.replaceAll("'", "'\\''") + "'";
const endpoints = byID("endpoints").querySelectorAll("button");
for (const button of endpoints) button.onclick = () => showExample(button.dataset.endpoint);
function showExample(endpoint) {
  clearGuideCopy();
  session.endpoint = endpoint;
  const listing = endpoint === "models", model = session.model;
  for (const button of endpoints) {
    button.disabled = !model && button.dataset.endpoint !== "models";
    button.setAttribute("aria-pressed", String(button.dataset.endpoint === endpoint));
  }
  const lines = ["curl -i " + shellQuote(byID("base-url").textContent + "/" + endpoint)];
  if (endpoint === "messages") {
    lines.push('-H "x-api-key: $ORG_API_KEY"', "-H 'anthropic-version: 2023-06-01'");
  } else {
    lines.push('-H "Authorization: Bearer $ORG_API_KEY"');
  }
  if (!listing) {
    const body = endpoint === "responses" ? { model, input: "你好", max_output_tokens: 128 } :
      { model, messages: [{ role: "user", content: "你好" }], max_tokens: 128 };
    lines.push("-H 'Content-Type: application/json'", "-d " + shellQuote(JSON.stringify(body)));
  }
  byID("example").textContent = lines.join(" \\\n  ");
  byID("example-note").textContent = listing ? "GET · 验证密钥并获取模型列表，不消耗 Token。" :
    "POST · 运行此示例会调用模型，费用从组织余额扣除。";
}

let guideCopy;
function clearGuideCopy() {
  byID("guide-status").textContent = "";
  if (!guideCopy) return;
  clearTimeout(guideCopy.timer);
  guideCopy.button.textContent = guideCopy.label;
  guideCopy = null;
}
for (const [id, target] of [["copy-base", "base-url"], ["copy-model", "model"], ["copy-example", "example"]]) {
  const button = byID(id), source = byID(target);
  button.onclick = async () => {
    clearCopy();
    clearGuideCopy();
    const job = guideCopy = { button, label: button.textContent };
    try {
      await navigator.clipboard.writeText(source.textContent);
      if (guideCopy !== job) return;
      button.textContent = "已复制";
      job.timer = setTimeout(clearGuideCopy, 2000);
    } catch {
      if (guideCopy !== job) return;
      window.getSelection()?.selectAllChildren(source);
      byID("guide-status").textContent = "浏览器未允许自动复制，请手动复制选中的内容。";
    }
  };
}

function query() {
  const params = new URLSearchParams({ kind: mode });
  if (mode === "charge" && keyID) params.set("keyID", keyID);
  for (const id of ["from", "to"]) if (byID(id).value) params.set(id, byID(id).value);
  return params.toString();
}

function draftChanged() {
  const dirty = query() !== applied;
  byID("export").disabled = dirty || exporting;
  byID("prev").disabled = dirty || !cursors.length;
  byID("next").disabled = dirty || !nextID;
  byID("ledger-error").textContent = dirty && applied ? "筛选条件已变更，点击「查询」更新结果后即可导出。" : "";
}
byID("filters").oninput = draftChanged;
byID("filters").onsubmit = event => { event.preventDefault(); loadPage([]); };
byID("clear-filters").onclick = () => show(mode);
byID("prev").onclick = () => loadPage(cursors.slice(0, -1));
byID("next").onclick = () => loadPage([...cursors, nextID]);

async function loadPage(stack) {
  const from = byID("from").value, to = byID("to").value;
  if (from && to && from > to) {
    byID("ledger-error").textContent = "开始日期不能晚于结束日期。";
    return;
  }
  const read = ++historyRead, filter = query();
  const cursor = stack.length ? "&beforeID=" + encodeURIComponent(stack[stack.length - 1]) : "";
  applied = null;
  clearTrend();
  byID("entries").replaceChildren(el("p", "正在加载…", "empty"));
  byID("totals").replaceChildren();
  byID("pager").hidden = byID("export").disabled = true;
  byID("ledger-error").textContent = "";
  try {
    const page = await request("history?" + filter + cursor);
    if (read !== historyRead) return;
    if (page.currency !== session.currency || page.entries.some(e =>
      (e.orgID && e.orgID !== session.org.id) || e.kind !== mode)) {
      logout("账单信息不一致，请重新登录。");
      return;
    }
    renderLedger(page);
    if (mode === "charge") {
      // Use the dates sent with this report, even if the draft has changed.
      disposeTrend = renderTrend(byID("trend"), page, { from, to, state: session.trend, money });
    }
    cursors = stack;
    nextID = page.more && page.entries.length ? page.entries[page.entries.length - 1].id : "";
    byID("page").textContent = "第 " + (stack.length + 1) + " 页";
    byID("pager").hidden = !stack.length && !nextID;
    applied = filter;
    draftChanged();
  } catch (err) {
    if (read !== historyRead) return;
    byID("entries").replaceChildren();
    byID("ledger-error").textContent = err.message;
  }
}

function renderLedger({ entries, totals }) {
  const credit = mode === "credit";
  const summary = credit ? [["充值合计", money(totals.credited)]] : [
    ["消费合计", money(totals.spent)], ["调用次数", count(totals.calls)],
    ["输入 Token", count(totals.input)], ["输出 Token", count(totals.output)],
  ];
  for (const [name, value] of summary) {
    const item = el("span", name);
    item.append(el("strong", value));
    byID("totals").append(item);
  }
  const columns = credit ? ["入账时间 / 流水号", "充值备注", "充值金额"] :
    ["结算时间 / 流水号", "模型 / 密钥", "Token 用量", "单价 / 百万 Token", "消费金额"];
  const keys = new Map(session.keys.map(k => [k.id, k]));
  const rows = entries.map(e => {
    const when = [stamp(e.at), el("code", e.id)];
    if (credit) return [when, e.note || "—", el("strong", "+" + money(e.amount), "income")];
    const key = keys.get(e.keyID);
    const prices = e.inputRate && e.outputRate ? [
      "输入 " + money(e.inputRate), el("small", "输出 " + money(e.outputRate)),
      ...(e.cachedInputRate ? [el("small", "缓存读取 " + money(e.cachedInputRate))] : []),
      ...(e.reasoningRate ? [el("small", "推理 " + money(e.reasoningRate))] : []),
      el("small", "模型 ×" + e.modelFactor + " · 组织 ×" + e.orgFactor),
    ] : key?.archived ? "按原始账单入账" : "—";
    const tokens = ["输入 " + count(e.input), el("small", "输出 " + count(e.output))];
    if (e.cachedTokens) tokens.push(el("small", "其中缓存读取 " + count(e.cachedTokens)));
    if (e.reasoningTokens) tokens.push(el("small", "其中推理 " + count(e.reasoningTokens)));
    if (e.note) tokens.push(el("small", e.note));
    return [when, [el("strong", e.model), el("small", e.keyName || key?.name || e.keyID), el("code", displayMask(e.masked || key?.masked))],
      tokens, prices, el("strong", "−" + money(e.amount))];
  });
  byID("entries").replaceChildren(table(columns, rows, mode, credit ? "没有符合条件的充值记录。" : "没有符合条件的消费记录。"));
}

byID("export").onclick = async () => {
  if (exporting || !applied || query() !== applied) return;
  const current = session, kind = mode;
  exporting = byID("export").disabled = true;
  try {
    const blob = await request("export.csv?" + applied, null, { csv: true });
    const link = el("a");
    link.href = URL.createObjectURL(blob);
    link.download = (kind === "credit" ? "充值记录" : "消费明细") + "-" + session.currency + ".csv";
    link.click();
    setTimeout(() => URL.revokeObjectURL(link.href), 1000);
  } catch (err) {
    if (current === session && kind === mode) byID("ledger-error").textContent = err.message;
  } finally {
    if (current === session) {
      exporting = false;
      byID("export").disabled = query() !== applied;
    }
  }
};
