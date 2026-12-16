// A standalone gateway page. Only this module holds the organization
// credential. An old request must never redraw the page after sign-out.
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

let session, editing, exporting = false;
let mode = "keys", keyID = "", historyRead = 0, cursors = [], nextID = "", applied;
const money = value => {
  // Preserve fractional units down to 0.000001 without a float conversion.
  const [whole, fraction = ""] = value.split(".");
  return (session.currency === "CNY" ? "¥" : "$") +
    whole.replace(/\B(?=(\d{3})+(?!\d))/g, ",") + "." + fraction.replace(/0+$/, "").padEnd(2, "0");
};

function logout(reason = "") {
  session?.controller.abort();
  session = null;
  exporting = false;
  historyRead++;
  applied = editing = null;
  keyID = nextID = "";
  cursors = [];
  if (editor.open) editor.close();
  for (const id of ["edit", "login", "filters"]) byID(id).reset();
  for (const id of ["org-name", "org-factor", "updated", "metrics", "warning", "message", "key-list",
    "options", "pick", "scope", "ledger-error", "entries", "totals", "page", "detail", "secret", "edit-error"]) {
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

async function request(path, body, csv = false) {
  const { signal } = session.controller;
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
  session = { token, controller: new AbortController() };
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
    metric("累计调用", count(org.calls), "启用密钥 " + keys.filter(k => !k.off).length + " / " + keys.length),
  );
  byID("create").disabled = org.off;
  const rows = keys.map(key => {
    const details = el("button", "明细", "link");
    details.onclick = () => show("charge", key.id);
    const toggle = el("button", key.off ? "启用" : "停用", key.off ? "link" : "quiet danger");
    toggle.disabled = org.off;
    toggle.onclick = () => openEditor(key);
    return [
      [el("strong", key.name), el("code", key.masked)], el("span", key.off ? "已停用" : "使用中", key.off ? "inactive" : "active"),
      count(key.calls), count(key.input), count(key.output), el("strong", money(key.spent)), [details, toggle],
    ];
  });
  byID("key-list").replaceChildren(table(["密钥名称", "状态", "调用次数", "输入 Token", "输出 Token", "累计消费", "操作"],
    rows, "keys", "尚未创建 API 密钥。点击「新建密钥」开始使用。"));
}

function openEditor(key) {
  editing = key;
  const action = key ? (key.off ? "启用" : "停用") : "新建";
  byID("dialog-title").textContent = action + " API 密钥";
  byID("detail").textContent = key ? key.name + " · " + key.masked +
    (key.off ? " 启用后可继续使用组织余额。" : " 停用后将拒绝新请求，历史用量会保留。") :
    "新密钥可使用组织的共享余额，请按应用或使用者命名。";
  byID("naming").hidden = !!key;
  byID("name").required = !key;
  byID("name").value = "";
  byID("edit-error").textContent = "";
  byID("copy").hidden = byID("secret").hidden = true;
  byID("copy").textContent = "复制密钥";
  byID("cancel").hidden = byID("cancel").disabled = byID("confirm").disabled = false;
  byID("confirm").textContent = key ? "确认" + action : "创建密钥";
  byID("confirm").classList.toggle("danger", !!key && !key.off);
  editor.showModal();
  if (!key) byID("name").focus();
}
byID("create").onclick = () => openEditor(null);
byID("cancel").onclick = () => editor.close();
editor.oncancel = event => {
  if (byID("confirm").disabled || !byID("secret").hidden) event.preventDefault();
};
editor.onclose = () => {
  byID("secret").textContent = "";
  editing = null;
};
byID("edit").onsubmit = async event => {
  event.preventDefault();
  if (byID("confirm").disabled) return;
  if (!byID("secret").hidden) {
    editor.close();
    return;
  }
  const name = byID("name").value.trim();
  if (!editing && !name) {
    byID("edit-error").textContent = "请输入密钥名称。";
    return;
  }
  byID("confirm").disabled = byID("cancel").disabled = true;
  byID("edit-error").textContent = "";
  try {
    if (editing) {
      const off = !editing.off;
      await request("key-state", { id: editing.id, off });
      editing.off = off;
      editor.close();
    } else {
      const { key, secret } = await request("key", { name });
      session.keys.push(key);
      byID("dialog-title").textContent = "密钥已创建";
      byID("detail").textContent = "完整密钥只显示一次，请立即复制并妥善保存。";
      byID("secret").textContent = secret;
      byID("naming").hidden = byID("cancel").hidden = true;
      byID("secret").hidden = byID("copy").hidden = false;
      byID("confirm").textContent = "我已保存";
      byID("copy").focus();
    }
    drawOverview();
  } catch (err) {
    if (err.name !== "AbortError") byID("edit-error").textContent = err.message;
  } finally {
    byID("confirm").disabled = byID("cancel").disabled = false;
  }
};
byID("copy").onclick = async () => {
  try {
    await navigator.clipboard.writeText(byID("secret").textContent);
    byID("copy").textContent = "已复制";
  } catch {
    byID("edit-error").textContent = "浏览器未允许自动复制，请选中上方密钥手动复制。";
  }
};

const tabs = ["keys", "charge", "credit"];
for (const id of tabs) byID(id + "-tab").onclick = () => {
  if (mode !== id) show(id);
};
function show(tab, key = "") {
  historyRead++;
  mode = tab;
  for (const id of tabs) byID(id + "-tab").setAttribute("aria-pressed", String(tab === id));
  byID("key-panel").hidden = byID("create").hidden = tab !== "keys";
  byID("ledger").hidden = byID("export").hidden = tab === "keys";
  byID("key-picker").hidden = tab !== "charge";
  byID("filters").reset();
  if (tab === "keys") return;
  pickKey(key);
  byID("scope").textContent = "按北京时间筛选，含起止日期。汇总和导出包含全部匹配记录。";
  loadPage([]);
}

const pick = byID("pick"), options = byID("options");
function menu(open) {
  options.hidden = !open;
  pick.setAttribute("aria-expanded", String(open));
  if (open) options.querySelector('[aria-pressed="true"]')?.focus({ preventScroll: true });
}
function pickKey(id) {
  keyID = id;
  pick.textContent = "全部密钥";
  options.replaceChildren();
  for (const key of [{ id: "", name: "全部密钥" }, ...session.keys]) {
    const name = key.id ? key.name + " · " + key.masked : key.name;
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
  menu(false);
}
pick.onclick = () => menu(options.hidden);
document.addEventListener("click", event => {
  if (!byID("key-picker").contains(event.target)) menu(false);
});
byID("key-picker").onkeydown = event => {
  if (event.key === "Escape") {
    menu(false);
    pick.focus({ preventScroll: true });
  }
};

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
      el("small", "模型 ×" + e.modelFactor + " · 组织 ×" + e.orgFactor),
    ] : "—";
    return [when, [el("strong", e.model), el("small", e.keyName || key?.name || e.keyID), el("code", e.masked || key?.masked)],
      ["输入 " + count(e.input), el("small", "输出 " + count(e.output))], prices, el("strong", "−" + money(e.amount))];
  });
  byID("entries").replaceChildren(table(columns, rows, mode, credit ? "没有符合条件的充值记录。" : "没有符合条件的消费记录。"));
}

byID("export").onclick = async () => {
  if (exporting || !applied || query() !== applied) return;
  const current = session, kind = mode;
  exporting = byID("export").disabled = true;
  try {
    const blob = await request("export.csv?" + applied, null, true);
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
