// Both consoles use the report snapshot. Only the geometry uses floating
// point amounts. The readout always formats the ledger's decimal string.
const chinese = {
  title: "消费趋势", day: "日线", month: "月线", spent: "消费金额", tokens: "Token", calls: "调用次数",
  empty: "这段时间暂无消费记录", zone: "北京时间", previous: "上一期", next: "下一期",
};
const zero = { spent: "0", input: 0, output: 0, calls: 0 };
const dayMS = 86400000;
let serial = 0;

function element(tag, cls, text) {
  const node = document.createElement(tag);
  node.className = cls;
  if (text != null) node.textContent = text;
  return node;
}

function svg(tag, attributes, text) {
  const node = document.createElementNS("http://www.w3.org/2000/svg", tag);
  for (const [key, value] of Object.entries(attributes)) node.setAttribute(key, value);
  if (text != null) node.textContent = text;
  return node;
}

// Dates are already Beijing civil dates. Treat them as calendar ordinals
// so neither browser timezone nor a daylight-saving change moves a point.
function ordinal(date, monthly) {
  if (monthly) return Number(date.slice(0, 4)) * 12 + Number(date.slice(5, 7)) - 1;
  return Date.parse(date + "T00:00:00Z") / dayMS;
}

function caption(i, monthly) {
  if (monthly) return String(Math.floor(i / 12)).padStart(4, "0") + "-" + String(i % 12 + 1).padStart(2, "0");
  return new Date(i * dayMS).toISOString().slice(0, 10);
}

function value(point, metric) {
  return metric === "tokens" ? point.input + point.output : Number(point[metric]);
}

// End each run of missing periods at zero. A multi-year gap needs only
// its first and last zero on the path, but every date can be inspected.
function series(rows, monthly, from, to) {
  const points = new Map(rows.map(p => [ordinal(p.date, monthly), p]));
  const first = ordinal(from || rows[0].date, monthly);
  const last = ordinal(to || rows.at(-1).date, monthly);
  const path = [];
  let next = first;
  for (const i of points.keys()) {
    if (i > next) path.push(next);
    if (i > next + 1) path.push(i - 1);
    path.push(i);
    next = i + 1;
  }
  if (last >= next) path.push(next);
  if (last > next) path.push(last);
  return { first, last, path, at: i => points.get(i) || zero };
}

function scale(peak, metric) {
  if (!peak) return { step: 1, ticks: 1 };
  const base = 10 ** Math.floor(Math.log10(peak / 4));
  const unit = metric === "spent" ? 0.000001 : 1;
  const options = base <= unit ? [1, 2, 5, 10] : [1, 2, 2.5, 5, 10];
  const step = Math.max(unit, base * (options.find(n => n * base >= peak / 4) || 10));
  return { step, ticks: Math.ceil(peak / step) };
}

function draw(plot, data, monthly, metric, gradientID) {
  const { first, last, path, at } = data;
  const width = plot.clientWidth, height = plot.clientHeight;
  const peak = path.reduce((top, i) => Math.max(top, value(at(i), metric)), 0);
  const { step, ticks } = scale(peak, metric);
  const fmt = new Intl.NumberFormat("en-US", {
    notation: peak >= 1000000 ? "compact" : "standard", maximumFractionDigits: peak >= 1000000 ? 2 : 6,
  });
  const labels = Array.from({ length: ticks + 1 }, (_, i) => fmt.format(i * step));
  const left = Math.min(width / 3, 12 + Math.max(...labels.map(s => s.length)) * 7);
  const right = width - 10, bottom = height - 26, top = 12;
  const x = i => first === last ? (left + right) / 2 : left + (i - first) / (last - first) * (right - left);
  const y = i => bottom - value(at(i), metric) / (ticks * step) * (bottom - top);
  const canvas = svg("svg", { "aria-hidden": true, width: "100%", height: "100%" });
  for (let i = 0; i <= ticks; i++) {
    const row = bottom - i * (bottom - top) / ticks;
    canvas.append(svg("line", { class: "bt-grid", x1: left, x2: right, y1: row, y2: row }),
      svg("text", { x: left - 9, y: row + 4, "text-anchor": "end" }, labels[i]));
  }
  // Anchor the endpoints to the edges. Interior labels need an extra
  // half-label of room on both ends, especially across New Year on mobile.
  const span = right - left;
  const short = !monthly && (span < 165 || caption(first, false).slice(0, 4) === caption(last, false).slice(0, 4));
  const labelWidth = monthly ? 52 : short ? 38 : 74;
  function tick(i, anchor) {
    const label = caption(i, monthly);
    canvas.append(svg("text", { x: x(i), y: height - 5, "text-anchor": anchor }, short ? label.slice(5) : label));
  }
  tick(first, first === last ? "middle" : "start");
  if (last > first && span >= labelWidth * 2 + 8) {
    const interval = Math.ceil((last - first) * (labelWidth + 34) / span);
    for (let i = first + interval; i < last; i += interval) {
      if (Math.min(x(i) - left, right - x(i)) >= 1.5 * labelWidth + 8) tick(i, "middle");
    }
    tick(last, "end");
  }
  const gradient = svg("linearGradient", { id: gradientID, x1: 0, x2: 0, y1: 0, y2: 1 });
  gradient.append(svg("stop", { offset: 0, "stop-color": "currentColor", "stop-opacity": 0.18 }),
    svg("stop", { offset: 1, "stop-color": "currentColor", "stop-opacity": 0.015 }));
  const d = "M" + path.map(i => x(i) + "," + y(i)).join(" L");
  canvas.append(gradient,
    svg("path", { d: d + " V" + bottom + " H" + left + " Z", fill: "url(#" + gradientID + ")" }),
    svg("path", { class: "bt-line", d }));
  if (last - first <= 15) {
    for (const i of path) canvas.append(svg("circle", { cx: x(i), cy: y(i), r: 2.8, class: "bt-point" }));
  }
  const guide = svg("line", { class: "bt-guide", y1: top, y2: bottom });
  const dot = svg("circle", { class: "bt-dot", r: 5 });
  canvas.append(guide, dot);
  plot.replaceChildren(canvas);
  return {
    index: pos => first + Math.round((pos - left) / (right - left) * (last - first)),
    mark(i) {
      guide.setAttribute("x1", x(i));
      guide.setAttribute("x2", x(i));
      dot.setAttribute("cx", x(i));
      dot.setAttribute("cy", y(i));
    },
  };
}

// Only the two presentation choices survive a new query. Never retain
// amounts, labels or the selected date after a report is disposed.
export function renderTrend(host, report, { from, to, state, money, labels = chinese }) {
  host.replaceChildren();
  // Older servers return only the current page of transactions.
  if (!report.daily || !report.monthly) return;
  const box = element("section", "bt-chart");
  box.setAttribute("aria-label", labels.title);
  const header = element("div", "bt-toolbar");
  const heading = element("div", "bt-heading");
  heading.append(element("strong", "", labels.title), element("span", "bt-zone", labels.zone));
  header.append(heading);
  box.append(header);
  host.append(box);
  if (!report.daily.length) {
    box.append(element("div", "bt-empty", labels.empty));
    return () => box.remove();
  }

  const gradientID = "bt-fill-" + (++serial);
  const metrics = ["spent", "tokens", "calls"];
  const readout = element("div", "bt-readout");
  const date = element("time", "bt-date");
  const plot = element("div", "bt-plot");
  plot.tabIndex = 0;
  plot.setAttribute("role", "slider");
  const fields = new Map();
  let data, index, drawing;
  state.period ||= "day";
  state.metric ||= "spent";

  function control(label, onClick) {
    const b = element("button", "bt-button", label);
    b.type = "button";
    b.onclick = onClick;
    return b;
  }

  function switches(key, names) {
    const group = element("div", "bt-group");
    for (const name of names) {
      const b = control(labels[name], () => {
        if (name === state[key]) return;
        state[key] = name;
        if (key === "period") setPeriod();
        repaint();
      });
      b.dataset[key] = name;
      group.append(b);
    }
    return group;
  }

  function arrow(delta, label) {
    const b = control("", () => select(index + delta));
    b.setAttribute("aria-label", label);
    b.append(svg("svg", { viewBox: "0 0 16 16", "aria-hidden": true }));
    b.firstChild.append(svg("path", { d: delta < 0 ? "M10 3 5 8l5 5" : "M6 3l5 5-5 5" }));
    return b;
  }

  const prev = arrow(-1, labels.previous), next = arrow(1, labels.next);
  const navigation = element("div", "bt-navigation");
  navigation.append(prev, date, next);
  readout.append(navigation);
  for (const key of metrics) {
    const item = element("div", "bt-stat");
    const amount = element("strong", "");
    item.append(element("span", "", labels[key]), amount);
    fields.set(key, amount);
    readout.append(item);
  }
  header.append(switches("metric", metrics), switches("period", ["day", "month"]));
  box.append(plot, readout);

  function setPeriod() {
    const monthly = state.period === "month";
    const rows = monthly ? report.monthly : report.daily;
    data = series(rows, monthly, from, to);
    index = ordinal(rows.at(-1).date, monthly);
    plot.setAttribute("aria-valuemin", 1);
    plot.setAttribute("aria-valuemax", data.last - data.first + 1);
  }

  function select(i) {
    index = Math.max(data.first, Math.min(data.last, i));
    const point = data.at(index);
    date.dateTime = date.textContent = caption(index, state.period === "month");
    prev.disabled = index === data.first;
    next.disabled = index === data.last;
    const description = [date.textContent];
    for (const [key, node] of fields) {
      node.textContent = key === "spent" ? money(point.spent) : value(point, key).toLocaleString();
      node.parentElement.classList.toggle("bt-active", key === state.metric);
      description.push(labels[key] + " " + node.textContent);
    }
    plot.setAttribute("aria-valuenow", index - data.first + 1);
    plot.setAttribute("aria-valuetext", description.join(" · "));
    drawing?.mark(index);
  }

  function repaint() {
    for (const b of header.querySelectorAll("button")) {
      b.setAttribute("aria-pressed", b.dataset.period === state.period || b.dataset.metric === state.metric);
    }
    plot.setAttribute("aria-label", [labels.title, labels[state.period], labels[state.metric]].join(" · "));
    if (plot.clientWidth) drawing = draw(plot, data, state.period === "month", state.metric, gradientID);
    select(index);
  }

  function inspect(event) {
    if (!drawing) return;
    const i = drawing.index(event.clientX - plot.getBoundingClientRect().left);
    if (i !== index) select(i);
  }
  plot.onpointerdown = inspect;
  plot.onpointermove = e => { if (e.pointerType === "mouse" || e.buttons) inspect(e); };
  plot.onkeydown = e => {
    const positions = { ArrowLeft: index - 1, ArrowDown: index - 1, ArrowRight: index + 1,
      ArrowUp: index + 1, Home: data.first, End: data.last };
    if (!Object.hasOwn(positions, e.key)) return;
    e.preventDefault();
    select(positions[e.key]);
  };
  setPeriod();
  repaint();
  const observer = new ResizeObserver(repaint);
  observer.observe(plot);
  return () => {
    observer.disconnect();
    box.remove();
  };
}
