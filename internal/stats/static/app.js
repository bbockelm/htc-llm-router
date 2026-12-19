"use strict";

(function () {
	const REFRESH_MS = 30000;
	const SVG = "http://www.w3.org/2000/svg";
	const $ = (id) => document.getElementById(id);

	// --- formatting ---

	function num(v, digits) {
		if (v === null || v === undefined || !isFinite(v)) return "—";
		return v.toLocaleString(undefined, { maximumFractionDigits: digits === undefined ? 1 : digits });
	}
	// sig keeps two significant digits of small numbers, down to 0.001.
	function sig(v) {
		if (v === null || v === undefined || !isFinite(v)) return "—";
		if (v === 0 || Math.abs(v) >= 1) return num(v, 2);
		if (Math.abs(v) < 0.001) return (v < 0 ? "> −" : "< ") + num(0.001, 3);
		return v.toLocaleString(undefined, { maximumSignificantDigits: 2 });
	}
	function compact(v) {
		if (v === null || v === undefined || !isFinite(v)) return "—";
		return v.toLocaleString(undefined, { notation: "compact", maximumFractionDigits: 1 });
	}
	function secs(v) {
		if (v === null || v === undefined || !isFinite(v)) return "—";
		if (v < 1) return num(v, 2) + " s";
		if (v < 60) return num(v, 1) + " s";
		if (v < 3600) return num(v / 60, 1) + " min";
		return num(v / 3600, 1) + " h";
	}
	function pct(v) {
		if (v === null || v === undefined || !isFinite(v)) return "—";
		return num(v * 100, 0) + "%";
	}
	function when(iso) {
		if (!iso) return "—";
		const d = new Date(iso);
		const now = new Date();
		const time = d.toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" });
		if (d.toDateString() === now.toDateString()) return time;
		return d.toLocaleDateString(undefined, { month: "short", day: "numeric" }) + " " + time;
	}
	function el(tag, cls, text) {
		const e = document.createElement(tag);
		if (cls) e.className = cls;
		if (text !== undefined) e.textContent = text;
		return e;
	}
	function svg(tag, attrs) {
		const e = document.createElementNS(SVG, tag);
		for (const k in attrs) e.setAttribute(k, attrs[k]);
		return e;
	}

	// --- tables: every column sorts, the filters above narrow the rows ---

	// columns: [{label, value(row), text(row)?, cell(row)?, num?, wrap?}]
	function Table(container, columns, opts) {
		this.container = container;
		this.columns = columns;
		this.opts = opts || {};
		this.sortCol = this.opts.sort === undefined ? 0 : this.opts.sort;
		this.sortDir = this.opts.desc ? -1 : 1;
		this.rows = [];
	}
	Table.prototype.text = function (c, r) {
		if (c.text) return c.text(r);
		const v = c.value(r);
		return v === null || v === undefined ? "—" : String(v);
	};
	Table.prototype.render = function (rows, filter) {
		if (rows) this.rows = rows;
		if (filter !== undefined) this.filter = filter;
		const cols = this.columns;
		let shown = this.rows;
		if (this.filter) shown = shown.filter(this.filter);
		const q = this.opts.search ? this.opts.search.value.trim().toLowerCase() : "";
		if (q) shown = shown.filter((r) => cols.some((c) => this.text(c, r).toLowerCase().includes(q)));
		const c = cols[this.sortCol];
		const dir = this.sortDir;
		shown = shown.slice().sort((a, b) => {
			const x = c.value(a), y = c.value(b);
			const xn = x === null || x === undefined, yn = y === null || y === undefined;
			if (xn || yn) return xn === yn ? 0 : xn ? 1 : -1; // blanks last
			if (typeof x === "number" && typeof y === "number") return (x - y) * dir;
			return String(x).localeCompare(String(y), undefined, { numeric: true }) * dir;
		});

		const table = el("table");
		const thead = table.createTHead();
		const hr = thead.insertRow();
		cols.forEach((col, i) => {
			const th = el("th", col.num ? "num" : "");
			th.scope = "col";
			if (i === this.sortCol) th.setAttribute("aria-sort", dir > 0 ? "ascending" : "descending");
			const b = el("button", "", col.label);
			b.type = "button";
			b.addEventListener("click", () => {
				if (this.sortCol === i) this.sortDir = -this.sortDir;
				else { this.sortCol = i; this.sortDir = col.num ? -1 : 1; }
				this.render();
			});
			th.appendChild(b);
			hr.appendChild(th);
		});
		const tbody = table.createTBody();
		for (const r of shown) {
			const tr = tbody.insertRow();
			for (const col of cols) {
				const td = tr.insertCell();
				if (col.num) td.className = "num";
				else if (col.wrap) td.className = "wrap";
				if (col.cell) td.appendChild(col.cell(r));
				else td.textContent = this.text(col, r);
			}
		}
		if (shown.length === 0) {
			const td = tbody.insertRow().insertCell();
			td.colSpan = cols.length;
			td.className = "empty";
			td.textContent = this.rows.length ? "No rows match the filter." : (this.opts.empty || "Nothing yet.");
		}
		const wrap = el("div", "table-wrap");
		wrap.appendChild(table);
		const parts = [wrap];
		if (this.opts.search && this.rows.length) {
			parts.push(el("p", "count", shown.length === this.rows.length ? this.rows.length + " rows" : shown.length + " of " + this.rows.length + " rows"));
		}
		this.container.replaceChildren(...parts);
	};

	// --- the one chart: a value over time ---

	function niceMax(v) {
		if (!(v > 0)) return 1;
		const p = Math.pow(10, Math.floor(Math.log10(v)));
		for (const m of [1, 2, 2.5, 5, 10]) if (m * p >= v) return m * p;
		return 10 * p;
	}

	// lineChart draws points [{t, v}] (v may be null) between from and to; points
	// further apart than gap are not joined. Call draw() on the result once it
	// is in the page.
	function lineChart(title, points, from, to, gap, fmt, label) {
		const box = el("div", "chart");
		const head = el("div", "title");
		head.appendChild(document.createTextNode(title + " "));
		let last = null;
		for (let i = points.length - 1; i >= 0; i--) if (points[i].v !== null) { last = points[i]; break; }
		head.appendChild(el("span", "now", last ? fmt(last.v) : "—"));
		box.appendChild(head);
		box.draw = () => drawLine(box, points, from, to, gap, fmt, label, last);
		return box;
	}

	function drawLine(box, points, from, to, gap, fmt, label, last) {
		const W = Math.max(160, box.clientWidth), H = 110, L = 40, R = 8, T = 8, B = 18;
		const s = svg("svg", { viewBox: `0 0 ${W} ${H}`, role: "img", tabindex: "0" });
		s.setAttribute("aria-label", label);
		const vals = points.map((p) => p.v).filter((v) => v !== null);
		const ymax = niceMax(Math.max(0, ...vals));
		const x = (t) => L + (W - L - R) * (t - from) / Math.max(1, to - from);
		const y = (v) => T + (H - T - B) * (1 - v / ymax);

		for (const g of [0, 0.5, 1]) {
			const gy = y(ymax * g);
			s.appendChild(svg("line", { x1: L, x2: W - R, y1: gy, y2: gy, class: g === 0 ? "axis" : "grid" }));
			// A midpoint that rounds to an end, as 0.5 of a count of 1 does, is left unlabelled.
			if (g === 0.5 && (fmt(ymax * g) === fmt(0) || fmt(ymax * g) === fmt(ymax))) continue;
			const t = svg("text", { x: L - 4, y: gy + 3, "text-anchor": "end" });
			t.textContent = fmt(ymax * g);
			s.appendChild(t);
		}
		for (const [t, anchor] of [[from, "start"], [to, "end"]]) {
			const tx = svg("text", { x: x(t), y: H - 4, "text-anchor": anchor });
			tx.textContent = when(new Date(t).toISOString());
			s.appendChild(tx);
		}
		// Each run of points without a gap is one line over its wash.
		let run = [];
		const flush = () => {
			if (run.length === 0) return;
			const d = run.map((p, i) => (i ? "L" : "M") + x(p.t).toFixed(1) + " " + y(p.v).toFixed(1)).join(" ");
			const base = y(0).toFixed(1);
			s.appendChild(svg("path", { d: d + ` L${x(run[run.length - 1].t).toFixed(1)} ${base} L${x(run[0].t).toFixed(1)} ${base} Z`, class: "area" }));
			s.appendChild(svg("path", { d: d, class: "line" }));
			run = [];
		};
		for (const p of points) {
			if (run.length && p.t - run[run.length - 1].t > gap) flush();
			if (p.v === null) flush(); else run.push(p);
		}
		flush();
		if (last) s.appendChild(svg("circle", { cx: x(last.t), cy: y(last.v), r: 4, class: "dot" }));

		// Hover and arrow keys pick the nearest time.
		const cross = svg("line", { y1: T, y2: H - B, class: "cross", visibility: "hidden" });
		const mark = svg("circle", { r: 4, class: "dot", visibility: "hidden" });
		s.append(cross, mark);
		const tip = el("div", "tooltip");
		tip.hidden = true;
		box.appendChild(s);
		box.appendChild(tip);
		let sel = -1;
		const show = (i) => {
			if (i < 0 || i >= points.length) return;
			sel = i;
			const p = points[i];
			const px = x(p.t);
			cross.setAttribute("x1", px);
			cross.setAttribute("x2", px);
			cross.setAttribute("visibility", "visible");
			if (p.v !== null) {
				mark.setAttribute("cx", px);
				mark.setAttribute("cy", y(p.v));
				mark.setAttribute("visibility", "visible");
			} else mark.setAttribute("visibility", "hidden");
			tip.replaceChildren(el("strong", "", p.v === null ? "No data" : fmt(p.v)), el("span", "", when(new Date(p.t).toISOString())));
			tip.hidden = false;
			const r = s.getBoundingClientRect();
			const left = px / W * r.width;
			tip.style.left = Math.min(Math.max(0, left - tip.offsetWidth / 2), r.width - tip.offsetWidth) + "px";
			tip.style.top = (s.offsetTop - tip.offsetHeight - 4) + "px";
		};
		const hide = () => {
			cross.setAttribute("visibility", "hidden");
			mark.setAttribute("visibility", "hidden");
			tip.hidden = true;
		};
		const nearest = (clientX) => {
			const r = s.getBoundingClientRect();
			const t = from + ((clientX - r.left) / r.width * W - L) / (W - L - R) * (to - from);
			let best = -1, bd = Infinity;
			points.forEach((p, i) => { const d = Math.abs(p.t - t); if (d < bd) { bd = d; best = i; } });
			return best;
		};
		s.addEventListener("pointermove", (e) => show(nearest(e.clientX)));
		s.addEventListener("pointerleave", hide);
		s.addEventListener("blur", hide);
		s.addEventListener("focus", () => show(sel >= 0 ? sel : points.length - 1));
		s.addEventListener("keydown", (e) => {
			if (e.key === "ArrowLeft") { show(Math.max(0, sel - 1)); e.preventDefault(); }
			if (e.key === "ArrowRight") { show(Math.min(points.length - 1, sel + 1)); e.preventDefault(); }
		});
	}

	function howToRead() {
		const d = el("details", "how");
		d.appendChild(el("summary", "", "How to read"));
		const ul = el("ul");
		for (const [cls, text] of [
			["area", "Line: the value over each interval, shaded down to zero."],
			["gap", "A break in the line: no data for that time."],
			["cross", "Pointing at a chart shows the value at that time."],
		]) {
			const li = el("li");
			li.appendChild(el("span", "swatch " + cls));
			li.appendChild(document.createTextNode(text));
			ul.appendChild(li);
		}
		d.appendChild(ul);
		return d;
	}

	// --- state ---

	const state = { data: null, tab: "models", tables: {}, numbers: {} };

	function option(sel, values, all) {
		const cur = sel.value;
		const opts = [el("option", "", all)];
		opts[0].value = "";
		for (const v of values) {
			const o = el("option", "", v);
			o.value = v;
			opts.push(o);
		}
		sel.replaceChildren(...opts);
		if (values.includes(cur)) sel.value = cur;
	}

	function tile(label, value) {
		const t = el("div", "tile");
		t.append(el("div", "label", label), el("div", "value", value));
		return t;
	}

	function renderTiles(d) {
		let inService = 0, queued = 0, rate = 0, gpu = 0;
		for (const m of d.models) {
			inService += m.workers.in_service;
			queued += m.queued.interactive + m.queued.batch;
			rate += m.recent_requests_per_minute;
		}
		for (const u of d.usage.rows) gpu += u.gpu_seconds;
		$("tiles").replaceChildren(
			tile("Workers in service", num(inService, 0)),
			tile("Requests waiting", num(queued, 0)),
			tile("Requests per minute, last 5 minutes", num(rate, 1)),
			tile("GPU time in the time range", secs(gpu)),
		);
	}

	function sinceNote(iso, d, what) {
		const from = new Date(iso).getTime(), start = new Date(d.window_start).getTime();
		if (from > start + 60000) return what + " since " + when(iso) + ", the earliest data the router has.";
		return what + " from " + when(d.window_start) + " to now.";
	}

	function status(text) {
		const s = el("span", "status", text);
		if (text === "In service") s.classList.add("good");
		else if (text === "Failing requests" || text === "Failed" || text === "Held") s.classList.add("critical");
		else if (text === "Waiting for a machine" || text === "Being removed") s.classList.add("warning");
		return s;
	}

	function meter(share) {
		const m = el("span", "meter");
		const track = el("span", "track");
		const fill = el("span", "fill");
		fill.style.width = Math.max(0, Math.min(1, share || 0)) * 100 + "%";
		track.appendChild(fill);
		m.append(track, document.createTextNode(pct(share)));
		return m;
	}

	function setup() {
		const t = state.tables;
		const p = (o, k) => (o ? o[k] : null);
		t.models = new Table($("models-table"), [
			{ label: "Model", value: (m) => m.name },
			{ label: "In service", value: (m) => m.workers.in_service, num: true },
			{ label: "Starting", value: (m) => m.workers.starting, num: true },
			{ label: "Waiting for a machine", value: (m) => m.workers.idle, num: true },
			{ label: "Busy slots", value: (m) => m.running, text: (m) => m.running + " of " + m.slots, num: true },
			{ label: "Waiting, interactive", value: (m) => m.queued.interactive, num: true },
			{ label: "Waiting, batch", value: (m) => m.queued.batch, num: true },
			{ label: "Demand (GPUs)", value: (m) => m.demand_gpus.interactive + m.demand_gpus.batch, text: (m) => sig(m.demand_gpus.interactive + m.demand_gpus.batch), num: true },
			{ label: "Capacity (GPUs)", value: (m) => m.capacity_gpus, text: (m) => sig(m.capacity_gpus), num: true },
			{ label: "Requests per minute, last 5 min", value: (m) => m.recent_requests_per_minute, text: (m) => num(m.recent_requests_per_minute, 1), num: true },
			{ label: "Requests", value: (m) => m.requests, text: (m) => compact(m.requests), num: true },
			{ label: "Failed", value: (m) => m.failed, text: (m) => compact(m.failed), num: true },
			{ label: "First token p50", value: (m) => p(m.time_to_first_token, "p50"), text: (m) => secs(m.time_to_first_token.p50), num: true },
			{ label: "First token p90", value: (m) => p(m.time_to_first_token, "p90"), text: (m) => secs(m.time_to_first_token.p90), num: true },
			{ label: "Queue wait p50", value: (m) => p(m.queue_wait, "p50"), text: (m) => secs(m.queue_wait.p50), num: true },
			{ label: "Queue wait p90", value: (m) => p(m.queue_wait, "p90"), text: (m) => secs(m.queue_wait.p90), num: true },
			{ label: "Startup p50", value: (m) => p(m.startup, "p50"), text: (m) => secs(m.startup.p50), num: true },
			{ label: "Startups", value: (m) => m.startup.count, num: true },
		], { search: $("models-filter"), empty: "No models are configured." });
		t.deps = new Table($("deps-table"), [
			{ label: "Model", value: (d) => d.model },
			{ label: "Deployment", value: (d) => d.name },
			{ label: "Hardware", value: (d) => d.hardware || null, wrap: true },
			{ label: "In service", value: (d) => d.workers.in_service, num: true },
			{ label: "Starting", value: (d) => d.workers.starting, num: true },
			{ label: "Waiting for a machine", value: (d) => d.workers.idle, num: true },
			{ label: "Being removed", value: (d) => d.workers.removing, num: true },
			{ label: "Most workers", value: (d) => d.max_workers, num: true },
			{ label: "Slots each", value: (d) => d.slots, num: true },
			{ label: "Usual startup", value: (d) => d.usual_startup_seconds, text: (d) => secs(d.usual_startup_seconds) + (d.startup_measured ? "" : " (not measured yet)"), num: true },
		], { search: $("deps-filter") });
		t.workers = new Table($("workers-table"), [
			{ label: "Worker", value: (w) => w.id },
			{ label: "Job", value: (w) => w.job || null },
			{ label: "Model", value: (w) => w.model },
			{ label: "Deployment", value: (w) => w.deployment },
			{ label: "Machine", value: (w) => w.machine || null },
			{ label: "Hardware", value: (w) => w.hardware || null, wrap: true },
			{ label: "Status", value: (w) => w.status, cell: (w) => status(w.status) },
			{ label: "In service since", value: (w) => w.in_service_since || null, text: (w) => when(w.in_service_since) },
			{ label: "Slots", value: (w) => w.slots, num: true },
			{ label: "Running", value: (w) => w.running, num: true },
			{ label: "Prompt speed (tokens/s)", value: (w) => w.prefill_tps, text: (w) => num(w.prefill_tps, 0), num: true },
			{ label: "Output, one request (tokens/s)", value: (w) => w.decode_tps, text: (w) => num(w.decode_tps, 1), num: true },
			{ label: "Output, all slots (tokens/s)", value: (w) => w.decode_total_tps, text: (w) => num(w.decode_total_tps, 0), num: true },
			{ label: "Speed vs expected", value: (w) => w.speed_ratio, text: (w) => pct(w.speed_ratio), num: true },
		], { search: $("workers-filter"), sort: 2, empty: "No workers." });
		t.usage = new Table($("usage-table"), [
			{ label: "User", value: (u) => u.user },
			{ label: "Model", value: (u) => u.model },
			{ label: "GPU time", value: (u) => u.gpu_seconds, text: (u) => secs(u.gpu_seconds), num: true },
			{ label: "Share of the model", value: (u) => u.share, cell: (u) => meter(u.share) },
			{ label: "Prompt tokens", value: (u) => u.prompt_tokens, text: (u) => compact(u.prompt_tokens), num: true },
			{ label: "Cached prompt tokens", value: (u) => u.cached_tokens, text: (u) => compact(u.cached_tokens), num: true },
			{ label: "Output tokens", value: (u) => u.output_tokens, text: (u) => compact(u.output_tokens), num: true },
			{ label: "Weight", value: (u) => u.weight, num: true },
			{ label: "Recent use (GPUs)", value: (u) => u.recent_gpus, text: (u) => sig(u.recent_gpus), num: true },
			{ label: "Received vs fair share", value: (u) => (u.fair_gpu_seconds > 0 ? u.received_gpu_seconds / u.fair_gpu_seconds : null),
				text: (u) => (u.fair_gpu_seconds > 0 ? pct(u.received_gpu_seconds / u.fair_gpu_seconds) : "—"), num: true },
			{ label: "Running", value: (u) => u.running, num: true },
			{ label: "Waiting", value: (u) => u.queued, num: true },
		], { search: $("usage-filter"), sort: 2, desc: true, empty: "Nobody has used a model in this time range." });

		for (const [input, table] of [["models-filter", "models"], ["deps-filter", "deps"], ["workers-filter", "workers"], ["usage-filter", "usage"]]) {
			$(input).addEventListener("input", () => t[table].render());
		}
		for (const id of ["workers-model", "workers-status"]) $(id).addEventListener("change", renderWorkers);
		$("usage-model").addEventListener("change", renderUsage);
		$("window").addEventListener("change", () => {
			localStorage.setItem("window", $("window").value);
			load();
		});
		const saved = localStorage.getItem("window");
		if (saved && [...$("window").options].some((o) => o.value === saved)) $("window").value = saved;

		document.querySelectorAll("nav button").forEach((b) => {
			b.addEventListener("click", () => selectTab(b.getAttribute("aria-controls")));
		});
		window.addEventListener("hashchange", () => selectTab(location.hash.slice(1), true));
		selectTab(location.hash.slice(1) || "models", true);
	}

	function selectTab(name, fromHash) {
		if (!["models", "workers", "usage"].includes(name)) name = "models";
		state.tab = name;
		document.querySelectorAll("nav button").forEach((b) => b.setAttribute("aria-selected", String(b.getAttribute("aria-controls") === name)));
		document.querySelectorAll(".panel").forEach((p) => { p.hidden = p.id !== name; });
		if (!fromHash) history.replaceState(null, "", "#" + name);
		if (name === "models" && state.data) renderCharts(state.data);
	}

	function renderWorkers() {
		const model = $("workers-model").value, st = $("workers-status").value;
		state.tables.workers.render(undefined, (w) => (!model || w.model === model) && (!st || w.status === st));
	}

	function renderUsage() {
		const model = $("usage-model").value;
		state.tables.usage.render(undefined, (u) => !model || u.model === model);
	}

	function renderCharts(d) {
		const from = new Date(d.window_start).getTime(), to = new Date(d.generated_at).getTime();
		const cards = [];
		for (const m of d.models) {
			const s = m.series;
			const card = el("div", "card");
			const head = el("div", "card-head");
			head.append(el("h3", "", m.name), el("span", "muted", m.description || ""));
			card.appendChild(head);
			const charts = el("div", "charts");
			const pts = (arr) => s.t.map((t, i) => ({ t: t, v: arr[i] }));
			const gap = 2.5 * s.step_seconds * 1000;
			charts.append(
				lineChart("Requests per minute", pts(s.requests_per_minute), from, to, gap, (v) => num(v, 1), m.name + ": requests per minute over time"),
				lineChart("First token, median", pts(s.ttft_p50_seconds), from, to, gap, secs, m.name + ": median time to first token over time"),
				lineChart("Requests waiting", pts(s.queued), from, to, gap, (v) => num(v, 0), m.name + ": requests waiting over time"),
			);
			card.appendChild(charts);
			card.appendChild(howToRead());
			// The same numbers as a table.
			const details = el("details", "numbers");
			details.appendChild(el("summary", "", "Show the numbers"));
			const holder = el("div");
			details.appendChild(holder);
			if (state.numbers[m.name]) details.open = true;
			details.addEventListener("toggle", () => { state.numbers[m.name] = details.open; });
			const rows = s.t.map((t, i) => ({ t: t, r: s.requests_per_minute[i], f: s.ttft_p50_seconds[i], q: s.queued[i] }));
			new Table(holder, [
				{ label: "Time", value: (r) => r.t, text: (r) => when(new Date(r.t).toISOString()) },
				{ label: "Requests per minute", value: (r) => r.r, text: (r) => num(r.r, 1), num: true },
				{ label: "First token, median", value: (r) => r.f, text: (r) => secs(r.f), num: true },
				{ label: "Requests waiting", value: (r) => r.q, num: true },
			], { desc: true, empty: "No samples yet." }).render(rows);
			card.appendChild(details);
			cards.push(card);
		}
		$("charts").replaceChildren(...cards);
		document.querySelectorAll("#charts .chart").forEach((c) => c.draw());
	}

	function render(d) {
		state.data = d;
		$("updated").textContent = "Updated " + new Date(d.generated_at).toLocaleTimeString();
		renderTiles(d);
		$("models-since").textContent = sinceNote(d.models.length ? d.models[0].since : d.window_start, d, "Requests and times");
		$("usage-since").textContent = sinceNote(d.usage.since, d, "GPU time");
		const hl = d.half_life_seconds;
		$("usage-how-recent").textContent = "Recent use: average GPUs in use, with use " + secs(hl) + " ago counting half as much as use now. Users with less recent use for their weight go first.";
		const t = state.tables;
		t.models.render(d.models);
		t.deps.render(d.deployments);
		option($("workers-model"), d.models.map((m) => m.name), "All models");
		option($("workers-status"), [...new Set(d.workers.map((w) => w.status))].sort(), "All");
		t.workers.rows = d.workers;
		renderWorkers();
		option($("usage-model"), d.models.map((m) => m.name), "All models");
		t.usage.rows = d.usage.rows;
		renderUsage();
		if (state.tab === "models") renderCharts(d);
	}

	let timer = null, seq = 0;
	async function load() {
		clearTimeout(timer);
		const mine = ++seq;
		$("main").classList.add("loading");
		try {
			const r = await fetch("api/stats?window=" + encodeURIComponent($("window").value), { cache: "no-store" });
			if (!r.ok) throw new Error((await r.text()).trim() || r.statusText);
			const d = await r.json();
			if (mine !== seq) return;
			render(d);
			$("error").textContent = "";
		} catch (e) {
			if (mine === seq) $("error").textContent = "Cannot load: " + e.message;
		} finally {
			if (mine === seq) {
				$("main").classList.remove("loading");
				timer = setTimeout(load, REFRESH_MS);
			}
		}
	}

	let resize = null;
	window.addEventListener("resize", () => {
		clearTimeout(resize);
		resize = setTimeout(() => { if (state.data && state.tab === "models") renderCharts(state.data); }, 200);
	});

	setup();
	load();
})();
