"use strict";

// Formatting and tables shared by the pages.
window.ui = (function () {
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

	return { num: num, sig: sig, compact: compact, secs: secs, pct: pct, when: when, el: el, Table: Table };
})();
