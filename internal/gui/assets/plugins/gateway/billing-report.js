import { formatMoney, pricingDetails } from "./billing.js";
import { renderTrend } from "./trend.js";

// The shared chart stylesheet is served by the billing routes. Load it
// once with this module, keeping the regular desktop shell independent.
const style = document.createElement("link");
style.rel = "stylesheet";
style.href = new URL("./trend.css", import.meta.url).href;
document.head.append(style);

// Only applied filters survive a change of page. Keep the two reports
// separate, and never put key names, masks or dates in browser history.
const filters = { charge: {}, credit: {} };
const trendState = {};
const active = new WeakMap();

export function leaveReport(box) {
  active.get(box)?.();
  active.delete(box);
}

function button(cls, label, click) {
  const b = el("button", "text " + cls, label);
  b.type = "button";
  b.onclick = click;
  return b;
}

function field(title, control) {
  const label = el("label", "br-field", el("span", "", title));
  label.append(control);
  // WebKit paints today's date even when the field has no value.
  if (control.type === "date") {
    const hint = el("span", "br-any", t("Any date"));
    hint.setAttribute("aria-hidden", "true");
    label.append(hint);
  }
  return label;
}

function dateInput(name, value) {
  const input = el("input");
  input.type = "date";
  input.name = name;
  input.max = "9999-12-31";
  input.value = value || "";
  return input;
}

export function renderReport(box, kind, data, preset) {
  leaveReport(box);
  const charge = kind === "charge", initial = preset || filters[kind];
  const orgs = new Map(data.orgs.map(o => [o.id, o.name]));
  const keys = new Map(data.keys.map(k => [k.id, k]));
  const keyLabel = k => [k.name, k.masked].filter(Boolean).join(" · ");
  let orgID = initial.orgID || "", keyID = charge ? initial.keyID || "" : "";
  let read, download, applied, pending, cursors = [], next;

  const root = el("section", "billing-report");
  root.dataset.kind = kind;
  const form = el("form", "br-filters"), actions = el("div", "br-actions");
  const org = button("br-org br-pick", "", () => {
    const items = [{ v: "", name: t("All organizations"), always: true }];
    for (const [v, name] of orgs) items.push({ v, name, literalName: true, title: name });
    openProtoMenu(org, items, orgID, id => {
      if (orgID !== id) keyID = "";
      orgID = id;
      update();
    }, "Organization", "sess-menu", "left", false, "Search organizations…");
  });
  const key = button("br-key br-pick", "", () => {
    const items = [{ v: "", name: t("All API keys"), always: true }];
    for (const k of keys.values()) {
      if (orgID && k.orgID !== orgID) continue;
      const name = keyLabel(k) + (orgID ? "" : " · " + orgs.get(k.orgID));
      items.push({ v: k.id, name, literalName: true, title: name });
    }
    openProtoMenu(key, items, keyID, id => { keyID = id; update(); },
      "API key", "sess-menu", "left", false, "Search API keys…");
  });
  for (const pick of [org, key]) {
    pick.setAttribute("aria-haspopup", "menu");
    pick.setAttribute("aria-expanded", "false");
    pick.append(el("span"), svg(CHEV, 15));
  }
  const from = dateInput("from", initial.from), to = dateInput("to", initial.to);
  const apply = button("br-apply primary", t("Apply filters"));
  apply.type = "submit";
  const reset = button("br-reset", t("Reset filters"), () => {
    orgID = keyID = from.value = to.value = "";
    load([]);
  });
  const csv = button("br-export action", t("Export CSV"), exportCSV);
  actions.append(apply, reset);
  form.append(field(t("Organization"), org));
  if (charge) form.append(field(t("API key"), key));
  form.append(field(t("Start date"), from), field(t("End date"), to), actions);
  form.oninput = update;
  form.onsubmit = ev => { ev.preventDefault(); load([]); };
  const message = el("div", "br-message");
  message.setAttribute("role", "status");
  const results = el("div", "br-results"), pager = el("div", "br-pager");
  const prev = button("br-prev action", t("Previous page"), () => load(cursors.slice(0, -1)));
  const page = el("span");
  const more = button("br-next action", t("Next page"), () => load([...cursors, next]));
  pager.append(prev, page, more);
  root.append(form, message, results, pager);
  box.replaceChildren(root);
  active.set(box, () => {
    read?.abort();
    download?.abort();
    if (root.querySelector(".br-pick.open")) closeProtoMenu();
  });

  function query() {
    const params = new URLSearchParams({ kind });
    if (orgID) params.set("orgID", orgID);
    if (keyID) params.set("keyID", keyID);
    if (from.value) params.set("from", from.value);
    if (to.value) params.set("to", to.value);
    return params.toString();
  }

  const inverted = () => from.value && to.value && from.value > to.value;

  function update() {
    const current = query(), selected = keys.get(keyID);
    org.title = org.firstChild.textContent = orgs.get(orgID) || orgID || t("All organizations");
    key.title = key.firstChild.textContent = selected ? keyLabel(selected) : keyID || t("All API keys");
    for (const input of [from, to]) input.classList.toggle("br-unset", !input.value && input.validity.valid);
    const dirty = current !== applied || !from.validity.valid || !to.validity.valid;
    if (dirty && download) {
      download.abort();
      download = null;
    }
    apply.disabled = pending === current;
    prev.disabled = dirty || !cursors.length;
    more.disabled = dirty || !next;
    pager.hidden = !applied || (!cursors.length && !next);
    csv.disabled = dirty || !!download;
    csv.textContent = download ? t("Exporting…") : t("Export CSV");
    message.classList.remove("br-error");
    message.textContent = dirty && applied ? t("Apply the filters to update the results.") : "";
    if (inverted()) fail(t("The start date must be on or before the end date."));
  }

  function fail(text) {
    message.classList.add("br-error");
    message.textContent = text;
  }

  async function load(stack) {
    if (inverted()) return update();
    if ((orgID && !orgs.has(orgID)) || (keyID && (!keys.has(keyID) || orgID && keys.get(keyID).orgID !== orgID))) {
      update();
      return fail(t("Billing record not found"));
    }
    const filter = query();
    const target = stack.length ? filter + "&beforeID=" + encodeURIComponent(stack.at(-1)) : filter;
    if (pending === target) return update();
    const saved = { orgID, keyID, from: from.value, to: to.value };
    filters[kind] = saved;
    read?.abort();
    applied = null;
    read = new AbortController();
    const { signal } = read;
    pending = target;
    update();
    results.replaceChildren(el("div", "br-loading", t("Loading…")));
    results.setAttribute("aria-busy", "true");
    try {
      const report = await api("billing/report?" + target, undefined, undefined, signal);
      if (signal.aborted || !root.isConnected) return;
      if (report.currency !== data.currency) throw new Error(t("The billing currency changed or is unknown. Refresh before continuing."));
      if (report.entries.some(e => e.kind !== kind || saved.orgID && e.orgID !== saved.orgID || saved.keyID && e.keyID !== saved.keyID)) {
        throw new Error(t("Billing is unavailable. Try again later."));
      }
      const summary = totals(report, charge);
      const rows = report.entries.length ? ledger(report, charge)
        : el("div", "br-empty", charge ? t("No matching charges") : t("No matching credits"));
      summary.append(csv);
      results.replaceChildren(summary, rows);
      if (charge) {
        const host = el("div");
        rows.before(host);
        // Bind the chart to the returned snapshot, even if the reader
        // changed a date while waiting. A new page aborts this read too.
        const dispose = renderTrend(host, report, {
          from: saved.from, to: saved.to, state: trendState,
          money: value => formatMoney(value, report.currency), labels: trendLabels(),
        });
        if (dispose) signal.addEventListener("abort", dispose, { once: true });
      }
      cursors = stack;
      next = report.more && report.entries.at(-1)?.id;
      page.textContent = t("Page {n}", { n: cursors.length + 1 });
      applied = filter;
      pending = null;
      update();
    } catch (err) {
      if (signal.aborted) return;
      results.replaceChildren();
      pending = null;
      update();
      fail(t(err.message));
    } finally {
      if (!signal.aborted) results.removeAttribute("aria-busy");
    }
  }

  // An export has the same filters as the figures, never the page cursor.
  async function exportCSV() {
    if (csv.disabled || query() !== applied) return;
    download = new AbortController();
    const { signal } = download;
    update();
    let error;
    try {
      const response = await fetch("/api/billing/export.csv?" + applied, {
        signal, cache: "no-store", mode: "same-origin", redirect: "error",
      });
      if (response.status === 413) error = t("Too many records to export. Narrow the date range or select an organization.");
      if (!response.ok || !/^text\/csv(?:\s*;|$)/i.test(response.headers.get("Content-Type"))) throw new Error();
      const blob = await response.blob();
      if (signal.aborted || !root.isConnected || query() !== applied) return;
      const link = el("a");
      link.href = URL.createObjectURL(blob);
      link.download = "magpie-" + kind + "-" + data.currency + ".csv";
      link.click();
      setTimeout(() => URL.revokeObjectURL(link.href), 1000);
    } catch {
      error ||= t("The report could not be exported. Try again.");
    } finally {
      if (!signal.aborted) {
        download = null;
        update();
        if (error && query() === applied) fail(error);
      }
    }
  }
  return load([]);
}

const count = value => value.toLocaleString(intlLang());

function trendLabels() {
  // Like winWord, give "Daily" a separate sense from the update channel.
  const period = s => I18N[locale]?.["trend: " + s] ?? t(s);
  return {
    title: t("Spending trend"), day: period("Daily"), month: period("Monthly"),
    spent: t("Spend"), tokens: t("Tokens"), calls: t("Calls"),
    empty: t("No usage in this period"), zone: t("Beijing time"),
    previous: t("Previous period"), next: t("Next period"),
  };
}

function totals({ currency, totals: sum }, charge) {
  const bar = el("div", "br-summary"), list = el("dl");
  function metric(name, title, value) {
    const part = el("div", "br-total");
    part.dataset.field = name;
    part.append(el("dt", "", title), el("dd", "", value));
    list.append(part);
  }
  if (charge) {
    metric("spent", t("Total charged"), formatMoney(sum.spent, currency));
    metric("calls", t("Calls"), count(sum.calls));
    metric("input", t("Input tokens"), count(sum.input));
    metric("output", t("Output tokens"), count(sum.output));
  } else {
    metric("credited", t("Total credited"), formatMoney(sum.credited, currency));
    metric("count", t("Credit count"), count(sum.count));
  }
  bar.append(list);
  return bar;
}

function ledger({ currency, entries }, charge) {
  const table = el("table", "br-table"), head = table.createTHead().insertRow();
  const columns = [t("Time (UTC+8)"), t("Organization")];
  if (charge) columns.push(t("Model") + " / " + t("API key"), t("Input tokens"), t("Output tokens"));
  else columns.push(t("Transaction ID"), t("Note"));
  columns.push(t("Amount ({currency})", { currency }));
  for (const label of columns) head.append(el("th", "", label));
  const date = dateFmt({ timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit" });
  const time = dateFmt({ timeZone: "Asia/Shanghai", hour: "2-digit", minute: "2-digit", second: "2-digit", ...hourClock() });
  for (const e of entries) {
    const group = table.createTBody(), row = group.insertRow();
    row.className = "br-entry";
    function cell(cls, ...items) {
      const td = row.insertCell();
      td.className = cls;
      td.dataset.label = columns[td.cellIndex];
      td.append(...items);
      return td;
    }
    const at = new Date(e.at);
    const when = cell("br-time", date.format(at), el("small", "", time.format(at)));
    if (charge) {
      const ref = el("code", "br-ref", e.id);
      ref.title = t("Transaction ID") + " · " + e.id;
      when.append(ref);
    }
    cell("br-name", e.orgName || e.orgID);
    if (charge) {
      const key = el("small", "", e.keyName || e.keyID);
      if (e.masked) key.append(" · ", el("span", "br-mask", e.masked));
      cell("br-model", el("strong", "", e.model), key);
      cell("br-num", count(e.input));
      cell("br-num", count(e.output));
    } else {
      cell("br-id", el("code", "", e.id));
      cell("br-note", e.note || "—");
    }
    const amount = cell("br-amount", el("strong", "", (charge ? "−" : "+") + formatMoney(e.amount, currency)));
    if (!charge) continue;
    const info = group.insertRow(), detail = info.insertCell();
    info.hidden = true;
    detail.colSpan = columns.length;
    detail.append(el("span", "", t("Transaction ID") + " "), el("code", "", e.id));
    const rates = el("div", "br-rates");
    for (const line of pricingDetails(e, currency)) rates.append(el("div", "", line));
    if (e.note) rates.append(el("div", "br-charge-note", t("Note") + " · " + e.note));
    detail.append(rates);
    const toggle = button("br-details", svg(CHEV, 16), () => {
      info.hidden = !info.hidden;
      toggle.setAttribute("aria-expanded", String(!info.hidden));
    });
    toggle.title = t("Details");
    toggle.setAttribute("aria-label", toggle.title + " · " + e.id);
    toggle.setAttribute("aria-expanded", "false");
    amount.append(toggle);
  }
  return table;
}
