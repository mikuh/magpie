// The prepaid ledger is read only while its section is open. Each write
// gets a new snapshot. The client's totals never decide the next balance.
let data, selected, read = 0, writing = false, tab = "orgs";
let revealing;

// Servers predating the currency field only wrote USD. An explicit
// unknown currency must never label amounts or authorize an edit.
function ledgerCurrency(snapshot, expected) {
  const code = snapshot && (snapshot.currency === undefined ? "USD" : snapshot.currency);
  if ((code !== "CNY" && code !== "USD") || (expected && code !== expected)) {
    throw new Error(t("The billing currency changed or is unknown. Refresh before continuing."));
  }
  return code;
}

export function formatMoney(value, currency) {
  const [whole, fraction = ""] = value.split(".");
  return (currency === "CNY" ? "¥" : "$") + whole.replace(/\B(?=(\d{3})+(?!\d))/g, ",") + "." + fraction.replace(/0+$/, "").padEnd(2, "0");
}
const money = (value) => formatMoney(value, data.currency);
const count = (value) => value.toLocaleString(intlLang());

function button(label, cls, fn) {
  const b = el("button", "text " + cls, label);
  b.type = "button";
  b.onclick = fn;
  return b;
}

// Platform navigation and the non-dedicated Gateway section share the
// dialogs, mutation path and currency checks, never an organization token.
let panel, drill;
const lists = new Map();
const glyphs = {
  refresh: "M13 6A5.5 5.5 0 1 0 13 10M13 2.5V6H9.5",
  add: "M2 8h12M8 2v12",
  find: "M11.5 6.5a5 5 0 1 1-10 0 5 5 0 1 1 10 0ZM10.2 10.2l4.3 4.3",
  organizations: "M1 14.5h14M2.5 14.5v-13h7v13M9.5 5h4v9.5M5.5 5h1m-1 3h1m-1 3h1",
  pricing: "M1.5 1.5h6.2l6.8 6.8-6.2 6.2-6.8-6.8Zm5 3.6a1.4 1.4 0 1 1-2.8 0 1.4 1.4 0 1 1 2.8 0",
  keys: "M14.5 5.7a4.2 4.2 0 0 1-5.6 4L4 14.5H1.5V12l4.8-4.9a4.2 4.2 0 1 1 8.2-1.4ZM11 5h.1",
  balance: "M2 3h12a.5.5 0 0 1 .5.5v9a.5.5 0 0 1-.5.5H2a.5.5 0 0 1-.5-.5v-9A.5.5 0 0 1 2 3ZM14.5 6H10a2 2 0 0 0 0 4h4.5M11 8h.1",
  charge: "M1.5 14h13M3 10.5V7M8 10.5V2M13 10.5V5",
};

function action(label, cls, shape, fn) {
  const b = button(t(label), cls, fn);
  if (shape) b.prepend(svg(glyphs[shape], 15, 1.45));
  return b;
}

export function leavePanel(key) {
  if (panel?.key !== key) return;
  revealing?.abort();
  read++;
  panel.reports?.leaveReport(panel.body);
  panel.box.replaceChildren();
  panel = null;
}

export async function openPanel(key, box) {
  if (panel) leavePanel(panel.key);
  const title = magpie.page(key).title;
  const header = el("div", "bp-heading"), body = el("div", "bp-body");
  const reload = action("Refresh", "bill-refresh", "refresh", loadBilling);
  header.append(el("h1", "", t(title)), el("span", "grow"), reload);
  if (key === "organizations") header.append(action("Add organization", "bill-add primary", "add", () => orgEditor()));
  if (key === "pricing") header.append(action("Add price", "bill-add primary", "add", () => priceEditor()));
  box.replaceChildren(header, body);
  const kind = { "billing-usage": "charge", credits: "credit" }[key];
  panel = { key, box, body, kind, filter: drill?.key === key ? drill.filter : undefined };
  drill = null;
  const current = panel;
  // Load model suggestions and the canonical portal address on demand.
  if (!kind && !providers) loadProviders().catch(statusErr);
  if (kind) current.reports = await import("./billing-report.js");
  if (panel === current) return loadBilling();
}

async function detailsFor(key, orgID, keyID) {
  drill = { key, filter: { orgID, keyID: keyID || "" } };
  if (!await show(key)) drill = null;
}

// Sum decimal strings in millionths. A display total must never round a
// large balance or decide whether another call may be authorized.
function totalMoney(field) {
  let units = 0n;
  for (const org of data.orgs) {
    const [whole, fraction = ""] = org[field].split(".");
    units += BigInt(whole + fraction.padEnd(6, "0"));
  }
  const digits = units.toString().padStart(7, "0");
  return money(digits.slice(0, -6) + "." + digits.slice(-6));
}

function summary() {
  const wrap = el("div", "bp-summary");
  const metric = (shape, label, value) => {
    const block = el("div", "bp-metric");
    block.append(el("span", "bp-symbol", svg(glyphs[shape], 18, 1.35)), el("span", "", t(label)), el("strong", "", value));
    wrap.append(block);
  };
  const enabled = new Set(data.orgs.filter((o) => !o.off).map((o) => o.id));
  metric("organizations", "Organizations", count(data.orgs.length));
  metric("keys", "Active API keys", count(data.keys.filter((k) => !k.archived && !k.off && enabled.has(k.orgID)).length));
  metric("balance", "Total available", totalMoney("balance"));
  metric("charge", "Charged", totalMoney("spent"));
  return wrap;
}

function billingSearch(pricing, value) {
  const field = el("label", "bp-field"), find = el("input", "bill-search");
  find.type = "search";
  find.placeholder = pricing ? t("Search by model ID or alias") : t("Search organizations or API keys");
  find.setAttribute("aria-label", find.placeholder);
  find.value = value;
  field.append(svg(glyphs.find, 15), find);
  return { field, find };
}

function matchesPrice(price, query) {
  return price.model.toLowerCase().includes(query) || price.alias?.toLowerCase().includes(query);
}

function aliasLine(alias) {
  const line = el("div", "bill-alias");
  line.append(el("span", "", t("Alias")), el("code", "", alias));
  return line;
}

function drawPanel() {
  const { key, body, kind, reports } = panel;
  if (kind) {
    const filter = panel.filter;
    panel.filter = undefined;
    return reports.renderReport(body, kind, data, filter);
  }
  const pricing = key === "pricing";
  const rows = pricing ? data.prices : data.orgs;
  const state = lists.get(key) || { search: "", status: "all", limit: 50 };
  lists.set(key, state);
  if (state.created) {
    // A new row can sort past the visible page, including when another
    // operator added rows since the last read. Check the new snapshot.
    const name = row => pricing ? row.model : row.name;
    const index = rows.findIndex(row => name(row) === state.created);
    state.search = index >= state.limit ? state.created : "";
    state.status = "all";
    delete state.created;
  }
  const card = el("section", "bp-card"), tools = el("div", "bp-tools");
  const records = el("div", "bp-records");
  const { field, find } = billingSearch(pricing, state.search);
  const byOrg = new Map();
  if (!pricing) for (const k of data.keys) {
    if (!byOrg.has(k.orgID)) byOrg.set(k.orgID, []);
    byOrg.get(k.orgID).push(k);
  }
  function render() {
    const q = state.search.trim().toLowerCase();
    const matches = rows.filter((r) => {
      if (state.status !== "all" && !!r.off !== (state.status === "off")) return false;
      if (pricing) return matchesPrice(r, q);
      return r.name.toLowerCase().includes(q) || byOrg.get(r.id)?.some((k) => (k.name + " " + k.masked).toLowerCase().includes(q));
    });
    if (!matches.length) {
      const empty = el("div", "bp-empty");
      empty.append(svg(rows.length ? glyphs.find : glyphs[key], 32, 1.1),
        el("strong", "", rows.length ? t("No matching records") : pricing ? t("No prices yet") : t("No organizations yet")),
        el("p", "", rows.length ? t("Try another name or status.") : pricing ? priceHint() : t("Each organization's API keys share its prepaid balance. Set model prices and add funds before use.")));
      records.replaceChildren(empty);
      return;
    }
    const cols = pricing ? ["Model id", "Input", "Output", "Cost factor", "Status", ""] :
      ["Organizations", "Balance", "Calls", "Tokens", "Charged", ""];
    const head = el("div", "bp-columns bp-grid");
    for (const col of cols) head.append(el("span", "", col ? t(col) : ""));
    const nodes = [head];
    const shown = matches.slice(0, state.limit);
    for (const r of shown) {
      if (pricing) nodes.push(priceRow(r));
      else {
        const row = organizationRow(r, byOrg.get(r.id) || [], render);
        nodes.push(row);
        if (selected === r.id) nodes.push(orgDetails(r, byOrg.get(r.id) || []));
      }
    }
    if (matches.length > shown.length) nodes.push(button(t("Load more"), "bill-more", () => { state.limit += 50; render(); }));
    records.replaceChildren(...nodes);
  }
  find.oninput = () => { state.search = find.value; state.limit = 50; render(); };
  const choices = [["all", t("All")], ["on", t("Enabled")], ["off", t("disabled")]];
  const filter = segs(choices, state.status, (value) => { state.status = value; state.limit = 50; render(); });
  tools.append(field, el("span", "grow"), filter);
  card.append(tools, records);
  body.replaceChildren();
  if (!pricing) body.append(summary());
  else body.append(el("p", "bp-tip", priceHint()));
  body.append(card);
  const backend = data.backend === "postgres" ? "PostgreSQL" : data.backend === "sqlite" ? "SQLite" : t("Unknown");
  body.append(el("p", "bp-source", [t("Billing database"), backend, data.currency].join(" · ")));
  render();
}

function cell(label, value, cls = "") {
  const c = el("span", "bp-cell " + cls);
  c.append(el("small", "", t(label)), el("span", "", value));
  return c;
}

// An absent override tracks the base price even when it changes later.
// An explicit zero stays free.
function extraRates(p) {
  return [
    [t("Cache read"), p.cachedInput ? money(p.cachedInput) : t("Same as input")],
    [t("Reasoning"), p.reasoning ? money(p.reasoning) : t("Same as output")],
  ];
}

function priceRow(p) {
  const row = el("div", "bp-grid bill-price");
  const model = el("div", "bp-model", el("code", "", p.model));
  if (p.alias) model.append(aliasLine(p.alias));
  const rate = (name, base, [label, value]) => {
    const part = cell(name, money(base));
    const special = el("div", "bill-special-rate");
    special.append(el("span", "", label), el("span", "", value));
    part.append(special);
    return part;
  };
  const [cache, reasoning] = extraRates(p);
  row.append(model, rate("Input", p.input, cache), rate("Output", p.output, reasoning),
    cell("Cost factor", "×" + p.factor), stateLabel(p.off), button(t("Edit"), "", () => priceEditor(p)));
  return row;
}

function stateLabel(off) {
  return el("span", "bp-status" + (off ? " off" : ""), off ? t("disabled") : t("Enabled"));
}

function organizationRow(org, keys, render) {
  const open = selected === org.id;
  const row = el("div", "bp-grid bp-org-row" + (open ? " is-open" : ""));
  const who = el("button", "bill-org");
  who.type = "button";
  who.setAttribute("aria-expanded", String(open));
  const identity = el("span", "bp-identity");
  const label = el("strong", "own-name", org.name);
  const info = [t("API keys") + " " + count(keys.length), "×" + org.factor];
  identity.append(label, el("small", "", info.join(" · ")));
  if (org.off) identity.append(stateLabel(true));
  who.append(svg(CHEV_R, 12), identity);
  who.onclick = () => {
    const index = [...row.parentNode.querySelectorAll(".bill-org")].indexOf(who);
    selected = open ? null : org.id;
    render();
    panel.body.querySelectorAll(".bill-org")[index]?.focus(NO_SCROLL);
  };
  const actions = el("div", "bp-actions");
  actions.append(button(t("Add funds"), "bill-credit", () => creditEditor(org)),
    button(t("Create key"), "bill-issue", () => keyEditor(org)),
    button(t("Show usage"), "bill-open-usage", () => detailsFor("billing-usage", org.id)));
  const tokens = cell("Tokens", count(org.input + org.output));
  tokens.title = t("Input tokens") + " " + count(org.input) + " · " + t("Output tokens") + " " + count(org.output);
  row.append(who, cell("Balance", money(org.balance), "bill-balance"), cell("Calls", count(org.calls)), tokens,
    cell("Charged", money(org.spent)), actions);
  return row;
}

export async function loadBilling() {
  if (writing) return;
  revealing?.abort();
  const current = panel, box = current?.body || $("#billing"), n = ++read;
  if (current?.kind && !current.reports) return;
  if (!box || box.hidden) return;
  const add = current?.box.querySelector(".bill-add");
  if (add) add.disabled = true;
  box.setAttribute("aria-busy", "true");
  if (!box.childElementCount) box.append(el("p", "bill-note", t("Loading…")));
  try {
    const result = await api("billing");
    if (n !== read) return;
    data = null;
    data = { ...result, currency: ledgerCurrency(result) };
    if (current) {
      drawPanel();
      if (add) add.disabled = false;
    } else draw();
  } catch (err) {
    if (n !== read) return;
    const why = el("div", "bill-bar bill-err", t(err.message));
    why.setAttribute("role", "alert");
    why.append(button(t("Try again"), "", loadBilling));
    current?.reports?.leaveReport(box);
    box.replaceChildren(why);
  } finally {
    if (n === read) box.removeAttribute("aria-busy");
  }
}

async function change(action, body) {
  if (writing) return;
  writing = true;
  read++;
  try {
    const result = await api("billing/" + action, body);
    if (result.org) selected = result.org.id;
    if (result.org && lists.has("organizations")) lists.get("organizations").created = result.org.name;
    if (action === "price" && lists.has("pricing")) {
      const state = lists.get("pricing");
      if (!data.prices.some(p => p.model === body.model)) state.created = body.model;
      // Keep a row found by its old alias in view after renaming it.
      else if (body.alias !== undefined && !matchesPrice(body, state.search.trim().toLowerCase())) state.search = body.model;
    }
    return result;
  } finally {
    writing = false;
    loadBilling();
  }
}

function draw() {
  const box = $("#billing"), bar = el("div", "bill-bar");
  const prices = tab === "prices";
  bar.append(segs([["orgs", t("Organizations")], ["prices", t("Model prices")]], tab, (next) => { tab = next; draw(); }),
    el("span", "grow"), button(t("Refresh"), "bill-refresh", loadBilling),
    button(prices ? t("Add price") : t("Add organization"), "bill-add primary", () => prices ? priceEditor() : orgEditor()));
  box.replaceChildren(bar);
  const backend = data.backend === "postgres" ? "PostgreSQL" : data.backend === "sqlite" || data.backend === undefined ? "SQLite" : t("Unknown");
  const ledger = [t("Billing database") + " · " + backend];
  if (data.currency === "USD") ledger.push(t("This legacy ledger uses US dollars (USD). No amounts are converted."));
  else if (!prices) ledger.push(t("This ledger uses Chinese yuan (CNY)."));
  box.append(el("p", "bill-note", ledger.join(" · ")));
  if (prices) {
    box.append(el("p", "bill-note", priceHint()));
    if (!data.prices.length) return;
    const state = lists.get("pricing") || { search: "" };
    lists.set("pricing", state);
    if (state.created) { state.search = ""; delete state.created; }
    const { field, find } = billingSearch(true, state.search);
    const rows = el("div");
    box.append(el("div", "bill-bar", field), rows);
    for (const p of data.prices) {
      const r = el("div", "row bill-price"), who = el("div", "who");
      who.append(el("div", "name", p.model));
      if (p.alias) who.append(aliasLine(p.alias));
      who.append(el("div", "sub", [
        t("Input") + " " + money(p.input), t("Output") + " " + money(p.output), "×" + p.factor,
      ].join(" · ")), el("div", "sub bill-special-rate", extraRates(p).map(parts => parts.join(" ")).join(" · ")));
      r.append(who);
      if (p.off) r.append(el("span", "bill-off", t("disabled")));
      r.append(button(t("Edit"), "", () => priceEditor(p)));
      rows.append(r);
    }
    const empty = el("p", "bill-note", t("No matching records"));
    box.append(empty);
    find.oninput = () => {
      state.search = find.value;
      const q = state.search.trim().toLowerCase();
      data.prices.forEach((p, i) => { rows.children[i].hidden = !matchesPrice(p, q); });
      empty.hidden = !!rows.querySelector(":not([hidden]).bill-price");
    };
    find.oninput();
    return;
  }
  box.append(el("p", "bill-note", t("Each organization's API keys share its prepaid balance. Set model prices and add funds before use.")));
  for (const org of data.orgs) {
    const open = selected === org.id;
    const head = el("button", "row bill-org");
    head.setAttribute("aria-expanded", String(open));
    const name = el("span", "name own-name", org.name);
    head.append(name, el("span", "bill-factor", "×" + org.factor));
    if (org.off) head.append(el("span", "bill-off", t("disabled")));
    head.append(el("span", "grow"), el("span", "bill-balance", t("{amount} available", { amount: money(org.balance) })), svg(CHEV_R));
    head.onclick = () => {
      selected = open ? null : org.id;
      draw();
      box.querySelectorAll(".bill-org")[data.orgs.indexOf(org)].focus(NO_SCROLL);
    };
    box.append(head, stats(org));
    if (open) box.append(orgDetails(org));
  }
}

function stats(item) {
  const totals = el("dl", "bill-stats");
  const metric = (name, value) => {
    const part = el("div");
    part.append(el("dt", "", name), el("dd", "", value));
    totals.append(part);
  };
  metric(t("Calls"), count(item.calls));
  metric(t("Input tokens"), count(item.input));
  metric(t("Output tokens"), count(item.output));
  metric(t("Charged"), money(item.spent));
  return totals;
}

function orgDetails(org, matchingKeys) {
  const panel = el("div", "bill-details"), actions = el("div", "bill-bar");
  const own = (x) => x.orgID === org.id;
  const keys = matchingKeys || data.keys.filter(own);
  const keyNames = new Map(keys.map((k) => [k.id, [k.name, k.masked].filter(Boolean).join(" · ")]));
  const pending = el("span", "grow", t("{amount} reserved", { amount: money(org.held) }));
  if (Number(org.debt) > 0) pending.append(el("span", "bill-off", " · " + t("{amount} outstanding", { amount: money(org.debt) })));
  actions.append(pending, button(t("Edit"), "bill-edit-org", () => orgEditor(org)));
  if (matchingKeys) {
    actions.append(button(t("Top-up history"), "bill-open-credits", () => detailsFor("credits", org.id)));
    panel.append(actions, stats(org));
  } else actions.append(button(t("Add funds"), "bill-credit", () => creditEditor(org)), button(t("Create key"), "bill-issue", () => keyEditor(org)));
  if (!matchingKeys) panel.append(actions, el("p", "bill-note", t("Chat Completions, Responses and Messages support stateless text and client-side functions over HTTP. Subscription accounts are excluded. Input includes cached tokens.")));
  for (const key of keys) {
    const row = el("div", "row bill-key" + (key.off ? " off" : ""));
    const info = el("div", "bill-key-info"), badge = el("span", "bill-key-value", el("code", "", key.masked));
    info.append(el("span", "name own-name", key.name), badge);
    if (key.archived) {
      info.append(el("span", "bill-archived", t("Historical usage only")));
    } else if (key.copyable === true) {
      const copy = secretButton(t("API key") + " · " + key.name, b => revealKey(key, b));
      copy.classList.add("bill-copy-key");
      badge.append(copy);
    } else {
      info.append(el("span", "bill-legacy", t("This older key cannot be recovered. Create a replacement.")));
    }
    const tools = el("div", "bill-key-tools");
    if (matchingKeys) tools.append(button(t("Show usage"), "bill-open-usage", () => detailsFor("billing-usage", org.id, key.id)));
    if (key.off && !key.archived) tools.append(el("span", "bill-off", t("disabled")));
    if (!key.archived) tools.append(button(key.off ? t("Enable") : t("Disable"), "bill-key-state", async (ev) => {
      const b = ev.currentTarget;
      b.disabled = true;
      try { await change("key-state", { id: key.id, off: !key.off }); }
      catch (err) { statusTErr(err); }
      finally { b.disabled = false; }
    }));
    row.append(info, tools);
    panel.append(row, stats(key));
  }
  const admin = el("div", "bill-bar bill-admin");
  admin.append(el("b", "", t("Organization administrator")), el("span", "grow"),
    button(org.adminEnabled ? t("Rotate token") : t("Issue token"), "bill-admin-rotate", () => adminEditor(org, false)));
  if (org.adminEnabled) admin.append(button(t("Revoke"), "bill-admin-revoke", () => adminEditor(org, true)));
  panel.append(admin, el("p", "bill-note", t("The administrator signs in here to manage this organization's API keys and view usage and transactions.")), portalAddress());
  const holds = data.holds.filter(own), entries = data.entries.filter(own);
  if (holds.length) panel.append(el("h4", "bill-caption", t("Reserved funds")),
    el("p", "bill-note", t("If usage is missing, funds stay reserved. After 24 hours, verify the token counts and settle manually.")));
  for (const entry of holds) panel.append(transaction(entry, keyNames, org));
  // The snapshot's recent transactions are shared across organizations.
  // A full page can have none of this one's, even with years of history.
  if (entries.length || data.entries.length === 100) {
    panel.append(el("h4", "bill-caption", t("Recent transactions")));
    const recent = entries.slice(0, 5);
    for (const entry of recent) panel.append(transaction(entry, keyNames, org));
    if (entries.length > recent.length || data.entries.length === 100) {
      panel.append(historyButton(org, keyNames, recent.at(-1)?.id));
    }
  }
  return panel;
}

function historyButton(org, keyNames, beforeID) {
  const more = button(t("Load more"), "bill-more", async () => {
    more.disabled = true;
    const query = new URLSearchParams({ orgID: org.id });
    if (beforeID) query.set("beforeID", beforeID);
    try {
      const page = await api("billing/history?" + query);
      if (!more.isConnected) return;
      ledgerCurrency(page, data.currency);
      const { entries } = page;
      // Replace the button itself. Moving the clicked button below the
      // new rows would make the page's click guard scroll past them.
      const next = entries.length < 100 ? el("p", "bill-end", t("No earlier transactions"))
        : historyButton(org, keyNames, entries.at(-1).id);
      more.replaceWith(...entries.map((e) => transaction(e, keyNames, org)), next);
    } catch (err) {
      statusTErr(err);
    } finally {
      more.disabled = false;
    }
  });
  return more;
}

// A charge must use its frozen rates, never today's pricing table.
// Historical imports can have a known amount without a rate snapshot.
export function pricingDetails(e, currency) {
  const lines = [];
  const priced = Number(e.inputRate) > 0 && Number(e.outputRate) > 0;
  if (e.kind === "charge" && (priced || e.cachedTokens || e.reasoningTokens)) {
    lines.push(t("Cached tokens in input ({c}) · Reasoning tokens in output ({r})", {
      c: count(e.cachedTokens || 0), r: count(e.reasoningTokens || 0),
    }));
  }
  if (priced) {
    lines.push(t("Per 1M tokens · {i} in · {o} out · model ×{m} · organization ×{g}", {
      i: formatMoney(e.inputRate, currency), o: formatMoney(e.outputRate, currency), m: e.modelFactor, g: e.orgFactor,
    }), t("Per 1M tokens · cache read {c} · reasoning {r}", {
      c: formatMoney(e.cachedInputRate || e.inputRate, currency), r: formatMoney(e.reasoningRate || e.outputRate, currency),
    }));
  } else if (e.kind === "charge") {
    lines.push(t("Historical charge. The original amount was imported without a price breakdown."));
  }
  return lines;
}

function transaction(e, keyNames, org) {
  const row = el("div", "row bill-entry"), who = el("div", "who");
  const credit = e.kind === "credit", hold = e.kind === "hold";
  const line = [new Date(e.at).toLocaleString(intlLang()), keyNames.get(e.keyID), e.note];
  if (e.kind === "charge") line.push(t("{i} in · {o} out", { i: count(e.input), o: count(e.output) }));
  who.append(el("div", "name", credit ? t("Funds added") : e.model), el("div", "sub", line.filter(Boolean).join(" · ")));
  if (!credit) for (const detail of pricingDetails(e, data.currency)) who.append(el("div", "sub", detail));
  // The X-Magpie-Billing-ID identifies both the hold and the settled charge.
  if (!credit) who.append(el("code", "sub", e.id));
  row.append(who, el("span", credit ? "bill-plus" : "", (credit ? "+" : hold ? "" : "−") + money(e.amount)));
  if (hold && Date.now() - Date.parse(e.at) >= 86400000) row.append(button(t("Resolve"), "bill-resolve", () => resolveEditor(org, e)));
  return row;
}

// Keep decimals as text all the way to the server. A comma from a
// decimal keyboard is accepted too. No rounding or exponent notation.
function decimal(control, digits = 6, allowZero = false) {
  const value = control.value.trim().replace(",", ".").replace(/^\./, "0.");
  if (!/^\d+(\.\d+)?$/.test(value) || (value.split(".")[1]?.length || 0) > digits || (!allowZero && !/[1-9]/.test(value))) {
    control.focus(NO_SCROLL);
    if (allowZero) throw new Error(t("Enter zero or a positive number with up to {n} decimal places", { n: digits }));
    throw new Error(t("Enter a positive number with up to {n} decimal places", { n: digits }));
  }
  return value;
}

function editor(title, action, label, prepare) {
  revealing?.abort();
  const { currency } = data;
  const ed = el("div", "editor bill-edit"), bar = el("div", "bar"), err = el("p", "lib-confirm bill-err");
  err.setAttribute("role", "alert");
  err.hidden = true;
  ed.append(el("div", "ehead", el("b", "", title)));
  const add = (name, title, initial, mode, hint) => {
    const i = input(initial, "");
    i.name = name;
    if (mode) i.inputMode = mode;
    // Reject overlong aliases on save instead of silently truncating a paste.
    if (name !== "alias") i.maxLength = name === "model" ? 512 : name === "note" ? 256 : 100;
    i.onkeydown = (e) => {
      e.stopPropagation();
      if (e.key === "Enter" && !e.isComposing) save.click();
    };
    ed.append(...field(title, i, hint));
    return i;
  };
  const submit = prepare(ed, add);
  const cancel = button(t("Cancel"), "", cancelAsk);
  const save = button(label, "primary", async () => {
    if (save.disabled || writing) return;
    save.disabled = true;
    err.hidden = true;
    try {
      ledgerCurrency(data, currency);
      const body = await submit();
      if (!body || confirmAsk !== ed) return;
      // A refresh during confirmation must never change the unit of a
      // price or a credit. The server checks it again at write time.
      ledgerCurrency(data, currency);
      if (action === "credit" || action === "price") body.currency = currency;
      cancel.disabled = true;
      // Keep the form in place until issuance finishes. A sign-in token
      // cannot be retrieved again.
      if (action === "key" || action === "admin-rotate") ed.back = () => { confirmAsk = ed; };
      const out = await change(action, body);
      if (confirmAsk !== ed) return;
      if (out.secret) showSecret(out, action === "admin-rotate" ? title : "");
      else { closeConfirmAsk(); status(t("Saved"), "ok", 1500); }
    } catch (e) {
      if (confirmAsk !== ed) return statusTErr(e);
      const priceConflict = action === "price" && e.message === "This billing change conflicts with an existing record. Refresh and check the details.";
      err.textContent = priceConflict ? t("This price conflicts with another change. Check the model ID, alias and currency.") : t(e.message);
      err.hidden = false;
    } finally {
      ed.back = null;
      cancel.disabled = save.disabled = false;
    }
  });
  // Keep validation visible beside Save on forms taller than the viewport.
  (action === "price" || action === "resolve" ? bar : ed).append(err);
  bar.append(el("span", "grow"), cancel, save);
  ed.append(bar);
  confirmAsk = ed;
  openModal(ed);
  ed.querySelector("input:not([readonly])")?.focus(NO_SCROLL);
}

function orgEditor(org) {
  editor(org ? t("Edit organization") : t("Add organization"), "org", org ? t("Save") : t("Create"), (ed, add) => {
    const name = add("name", t("Name"), org?.name);
    const factor = add("factor", t("Cost factor"), org?.factor || "1", "decimal", factorHint());
    const [label, off] = tick(t("Disable this organization's portal and API keys"), !!org?.off);
    if (org) ed.append(label);
    return () => ({ id: org?.id, name: name.value.trim(), factor: decimal(factor, 4), off: off.checked });
  });
}

const factorHint = () => t("The model and organization factors multiply. Use 1 for the base price.");
const priceHint = () => t("Prices in {currency} per million tokens apply to all organizations. Enabled models accept the original ID and the alias at the same price.", { currency: data.currency });

function priceEditor(price) {
  editor(price ? t("Edit price") : t("Add price"), "price", t("Save"), (ed, add) => {
    const model = add("model", t("Model id"), price?.model, "", priceHint());
    model.readOnly = !!price;
    const options = providers && !price ? gatewayModels().filter((m) => !m.provider?.account && !decideEntry(m)) : [];
    if (options.length) {
      const pick = button(t("Models"), "bill-pick", () => {
        openProtoMenu(pick, options.map((m) => ({ v: m.id, name: m.id, literalName: true, note: "" })),
          model.value, (id) => { model.value = id; }, "Model id", "sess-menu", "right", false, "Find a model…");
      });
      const group = el("div", "bill-model");
      model.replaceWith(group);
      group.append(model, pick);
    }
    const original = price?.alias || "";
    const alias = add("alias", t("Model alias (optional)"), original, "",
      t("One case-sensitive alias per model. Clear the field and save to remove it."));
    alias.autocapitalize = "off";
    const incoming = add("input", t("Input"), price?.input, "decimal");
    const outgoing = add("output", t("Output"), price?.output, "decimal");
    const cache = add("cachedInput", t("Cache read"), price?.cachedInput, "decimal");
    const reasoning = add("reasoning", t("Reasoning"), price?.reasoning, "decimal",
      t("Leave blank to follow the input or output price. Enter 0 for free cache reads or reasoning."));
    cache.placeholder = t("Same as input");
    reasoning.placeholder = t("Same as output");
    const factor = add("factor", t("Cost factor"), price?.factor || "1", "decimal", factorHint());
    const [label, off] = tick(t("Disable this model for organization keys"), !!price?.off);
    ed.append(label);
    return () => {
      const id = model.value.trim();
      if (!id || id.startsWith("/") || id.endsWith("/")) {
        model.focus(NO_SCROLL);
        throw new Error(t("Enter a model ID without a leading or trailing slash."));
      }
      if (!price && data.prices.some((p) => p.model === id)) throw new Error(t("This model already has a price. Edit it in the list."));
      if (!price && data.prices.some(p => p.alias && p.alias === id)) {
        model.focus(NO_SCROLL);
        throw new Error(t("This model ID is already an alias. Change or remove that alias first."));
      }
      const name = alias.value;
      if (name && (!/^[A-Za-z0-9][A-Za-z0-9_.:/-]{0,127}$/.test(name) || name.endsWith("/"))) {
        alias.focus(NO_SCROLL);
        throw new Error(t("Use 1–128 characters (A–Z, a–z, 0–9, _, ., :, /, -). Start with a letter or digit and do not end with a slash."));
      }
      if (name && (name === id || data.prices.some(p => p.model === name || p.model !== id && p.alias === name))) {
        alias.focus(NO_SCROLL);
        throw new Error(t("This alias is already in use as a model ID or alias. Choose another alias."));
      }
      const body = { model: id, input: decimal(incoming), output: decimal(outgoing), factor: decimal(factor, 4), off: off.checked };
      // Omitting an unchanged alias preserves a concurrent edit. Only an
      // explicit empty string removes a previously assigned alias.
      if (name !== original) body.alias = name;
      for (const field of [cache, reasoning]) {
        const value = field.value.trim() ? decimal(field, 6, true) : "";
        if (value !== (price?.[field.name] ?? "")) body[field.name] = value;
      }
      return body;
    };
  });
}

function creditEditor(org) {
  // A new identifier per form, not per submission. A retry after a lost
  // response must not apply the same credit twice.
  const requestID = Array.from(crypto.getRandomValues(new Uint8Array(16)), (n) => n.toString(16).padStart(2, "0")).join("");
  editor(t("Add funds") + " · " + org.name, "credit", t("Add funds"), (ed, add) => {
    const amount = add("amount", t("Amount ({currency})", { currency: data.currency }), "", "decimal");
    const note = add("note", t("Note (optional)"));
    return async () => {
      const body = { orgID: org.id, amount: decimal(amount), requestID, note: note.value.trim() };
      const question = t("Add {amount} to {name}?", { amount: money(body.amount), name: org.name });
      if (await confirmAction(question, t("This credit applies immediately and covers any outstanding charges first."), t("Add funds"))) return body;
    };
  });
}

function keyEditor(org) {
  editor(t("Create key") + " · " + org.name, "key", t("Create"), (_, add) => {
    const name = add("name", t("Name"));
    return () => ({ orgID: org.id, name: name.value.trim() });
  });
}

// Use the configured gateway, including a public proxy's path prefix.
// The operator's page may be on a different port and has a private URL.
function portalAddress() {
  const g = providers?.gateway;
  const url = (g?.publicURL || (location.pathname === "/admin/" ? location.origin : g?.url || "")) + "/organization/";
  const row = el("div", "bill-portal");
  row.append(el("code", "", url), copyBtn(url, t("Organization portal")));
  return row;
}

function adminEditor(org, revoke) {
  const label = revoke ? t("Revoke") : org.adminEnabled ? t("Rotate token") : t("Issue token");
  editor(t("Organization administrator") + " · " + org.name, revoke ? "admin-revoke" : "admin-rotate", label, (ed) => {
    ed.append(el("p", "lib-confirm", revoke
      ? t("Revoke access to the organization portal immediately? The organization's API keys stay unchanged.")
      : t("This token grants access to the organization's portal. Any previous sign-in token stops working immediately.")));
    return () => ({ orgID: org.id });
  });
}

// The general copy helper posts text to the host and includes it in an
// error toast. Keep billing credentials on this device and out of toasts.
function secretButton(what, run) {
  const b = el("button", "copy", svg(COPY_ICON, 12, 1.5));
  b.type = "button";
  b.title = t("Copy");
  b.setAttribute("aria-label", b.title + " · " + what);
  b.onclick = async ev => {
    ev.stopPropagation();
    b.disabled = true;
    try { await run(b); }
    finally { b.disabled = false; }
  };
  return b;
}

async function copySecret(secret, what, button, current, manual) {
  try {
    await navigator.clipboard.writeText(secret);
  } catch {
    if (!current()) return;
    if (web || !copyByCommand(secret)) return manual();
  }
  if (!current()) return;
  flashCopied(button);
  status(t("{what} copied", { what }), "ok");
}

async function revealKey(key, button) {
  revealing?.abort();
  const op = revealing = new AbortController();
  const revision = read;
  // While the reply is in flight the user can switch organizations,
  // collapse the gateway section, open another dialog or leave this page.
  const current = () => !op.signal.aborted && revision === read && !document.hidden &&
    button.isConnected && !button.closest("[hidden]") && $("#modal").hidden;
  document.addEventListener("visibilitychange", () => op.abort(), { once: true, signal: op.signal });
  try {
    const { secret } = await api("billing/key-reveal", { id: key.id }, undefined, op.signal);
    if (!current()) return;
    if (typeof secret !== "string" || !/^sk-org-[0-9a-f]{64}$/.test(secret) || !secret.endsWith(key.masked.slice(-6))) throw new Error();
    await copySecret(secret, t("API key"), button, current, () => showSecret({ key, secret }, "", true));
  } catch {
    if (current()) status(t("Could not retrieve this API key. Refresh and try again."), "err");
  } finally {
    op.abort();
    if (revealing === op) revealing = null;
  }
}

function showSecret({ key, secret }, adminTitle, manual = false) {
  const ed = el("div", "editor bill-edit"), bar = el("div", "bar");
  const code = el("code", "", secret), value = el("div", "bill-secret", code);
  const what = adminTitle ? t("Sign-in token") : t("API key");
  const hint = el("p", "lib-confirm bill-manual", t("Automatic copy is unavailable. Select the text below and copy it manually."));
  hint.hidden = true;
  const select = () => {
    hint.hidden = false;
    window.getSelection()?.selectAllChildren(code);
  };
  value.append(secretButton(what, b => copySecret(code.textContent, what, b, () => confirmAsk === ed, select)));
  bar.append(el("span", "grow"), button(t("Done"), "primary", cancelAsk));
  ed.append(el("div", "ehead", el("b", "own-name", adminTitle || key.name)));
  if (adminTitle) ed.append(el("p", "lib-confirm", t("Copy this sign-in token now. It appears only once. Share it securely with the organization administrator.")));
  else if (!manual) ed.append(el("p", "lib-confirm", key.copyable
    ? t("Keep this API key private. You can copy it again from the organization's key list.")
    : t("Store this API key securely.")));
  ed.append(hint, value);
  if (adminTitle) {
    ed.append(el("p", "lib-confirm", t("Organization portal")), portalAddress());
    if (!providers?.gateway?.publicURL && location.pathname !== "/admin/") ed.append(el("p", "lib-confirm", t("For remote access, use your public HTTPS gateway address with /organization/.")));
  }
  ed.append(bar);
  confirmAsk = ed;
  openModal(ed);
  if (manual) select();
}

function tokenCount(control, total, separateRate) {
  const raw = control.value.trim(), field = control.getAttribute("aria-label");
  if (!raw && total !== undefined) {
    if (!total || !separateRate) return undefined;
    control.focus(NO_SCROLL);
    throw new Error(t("Enter a count for {field}. Use 0 if none.", { field }));
  }
  const n = Number(raw);
  if (!/^\d+$/.test(raw) || !Number.isSafeInteger(n)) {
    control.focus(NO_SCROLL);
    throw new Error(t("Enter whole token counts of zero or more"));
  }
  if (total !== undefined && n > total) {
    control.focus(NO_SCROLL);
    throw new Error(t("{field} cannot exceed {n}.", { field, n: count(total) }));
  }
  return n;
}

function resolveEditor(org, hold) {
  editor(t("Resolve") + " · " + org.name, "resolve", t("Resolve"), (ed, add) => {
    const hint = t("Input includes cached tokens. Output includes reasoning tokens. Enter 0 for both totals to release the reservation without charging.");
    ed.append(el("p", "lib-confirm", [hold.model, money(hold.amount), stamp(hold.at), hold.id].join(" · ")), el("p", "lib-confirm", hint));
    // Compare the frozen decimal rates exactly. A missing rate inherits
    // its base rate, while an explicit "0" makes this part free.
    const differs = (rate, base) => !!rate && (!base || money(rate) !== money(base));
    const cache = differs(hold.cachedInputRate, hold.inputRate);
    const reasoning = differs(hold.reasoningRate, hold.outputRate);
    const required = t("Separate rate. Enter a count or 0 when the total is positive.");
    const i = add("input", t("Input tokens"), "", "numeric");
    const c = add("cachedTokens", t("Cached input tokens"), "", "numeric", cache && required);
    const o = add("output", t("Output tokens"), "", "numeric");
    const r = add("reasoningTokens", t("Reasoning tokens"), "", "numeric", reasoning && required);
    return async () => {
      const input = tokenCount(i), output = tokenCount(o);
      const cachedTokens = tokenCount(c, input, cache), reasoningTokens = tokenCount(r, output, reasoning);
      const details = [t("{i} in · {o} out", { i: count(input), o: count(output) })];
      if (cachedTokens !== undefined) details.push(t("Cached input tokens") + " " + count(cachedTokens));
      if (reasoningTokens !== undefined) details.push(t("Reasoning tokens") + " " + count(reasoningTokens));
      const message = input || output ? details.join(" · ") : t("Release the reservation without charging the organization?");
      if (await confirmAction(org.name + " · " + hold.model, message, t("Resolve"))) {
        return { id: hold.id, input, output, cachedTokens, reasoningTokens };
      }
    };
  });
}
