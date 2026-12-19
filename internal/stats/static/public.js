"use strict";

(function () {
	const REFRESH_MS = 30000;
	const $ = (id) => document.getElementById(id);
	const { num, compact, secs, when, el, Table } = window.ui;

	const RANK = { ready: 0, starting: 1, asleep: 2, unavailable: 3 };

	function about(v) {
		return "about " + secs(Math.max(60, Math.round(v / 60) * 60));
	}

	function stateText(m) {
		if (m.state === "ready") return "Ready";
		if (m.state === "starting") {
			if (m.starts_in_seconds === null) return "Starting";
			if (m.waiting_for_gpu) return "Waiting for a GPU, then " + about(m.starts_in_seconds);
			if (m.starts_in_seconds < 30) return "Starting, any moment now";
			return "Starting, " + about(m.starts_in_seconds) + " left";
		}
		if (m.state === "unavailable") return "Unavailable";
		const usual = m.usual_startup_seconds === null ? "" : " (takes " + about(m.usual_startup_seconds) + ")";
		return "Asleep: starts on the first request" + usual;
	}

	function stateCell(m) {
		const s = el("span", "status", stateText(m));
		if (m.state === "ready") s.classList.add("good");
		else if (m.state === "starting") s.classList.add("warning");
		return s;
	}

	function tile(label, value) {
		const t = el("div", "tile");
		t.append(el("div", "label", label), el("div", "value", value));
		return t;
	}

	const win = () => $("window").value;

	const models = new Table($("models-table"), [
		{ label: "Model", value: (m) => m.name },
		{ label: "Description", value: (m) => m.description || null, wrap: true },
		{ label: "Status", value: (m) => RANK[m.state] * 1e9 + (m.starts_in_seconds || 0), text: stateText, cell: stateCell, wrap: true },
		{ label: "Copies ready", value: (m) => m.copies_ready, num: true },
		{ label: "Copies starting", value: (m) => m.copies_starting, num: true },
		{ label: "GPU", value: (m) => m.gpus.join(", ") || null, wrap: true },
		{ label: "Context (tokens)", value: (m) => m.context_length, text: (m) => num(m.context_length, 0), num: true },
		{ label: "Requests running", value: (m) => m.requests_running, num: true },
		{ label: "Waiting, interactive", value: (m) => m.requests_waiting.interactive, num: true },
		{ label: "Waiting, batch", value: (m) => m.requests_waiting.batch, num: true },
	], { search: $("models-filter"), empty: "No models are offered." });

	const use = new Table($("use-table"), [
		{ label: "Model", value: (m) => m.name },
		{ label: "Requests", value: (m) => m[win()].requests, text: (m) => compact(m[win()].requests), num: true },
		{ label: "Prompt tokens", value: (m) => m[win()].prompt_tokens, text: (m) => compact(m[win()].prompt_tokens), num: true },
		{ label: "Output tokens", value: (m) => m[win()].output_tokens, text: (m) => compact(m[win()].output_tokens), num: true },
		{ label: "GPU-hours", value: (m) => m[win()].gpu_hours, text: (m) => num(m[win()].gpu_hours, 1), num: true },
		{ label: "First token, median", value: (m) => m[win()].median_time_to_first_token_seconds,
			text: (m) => secs(m[win()].median_time_to_first_token_seconds), num: true },
		{ label: "Output speed, median (tokens/s)", value: (m) => m[win()].median_output_tokens_per_second,
			text: (m) => num(m[win()].median_output_tokens_per_second, 0), num: true },
	], { search: $("use-filter"), sort: 1, desc: true, empty: "No models are offered." });

	let data = null;

	function sinceNote() {
		if (!data || !data.models.length) return "";
		const w = data.models[0][win()];
		const start = new Date(data.generated_at).getTime() - (win() === "last_7_days" ? 7 : 1) * 86400000;
		const parts = [];
		if (new Date(w.measured_since).getTime() > start + 60000) parts.push("Requests, first token and output speed count from " + when(w.measured_since) + ".");
		if (new Date(w.usage_since).getTime() > start + 60000) parts.push("Tokens and GPU-hours count from " + when(w.usage_since) + ".");
		return parts.join(" ");
	}

	function renderUse() {
		$("use-since").textContent = sinceNote();
		use.render(data ? data.models : []);
	}

	function render(d) {
		data = d;
		$("updated").textContent = "Updated " + new Date(d.generated_at).toLocaleTimeString();
		let ready = 0, running = 0, waiting = 0, day = 0;
		for (const m of d.models) {
			if (m.state === "ready") ready++;
			running += m.requests_running;
			waiting += m.requests_waiting.interactive + m.requests_waiting.batch;
			day += m.last_24_hours.requests;
		}
		$("tiles").replaceChildren(
			tile("Models ready", num(ready, 0) + " of " + num(d.models.length, 0)),
			tile("Requests running", num(running, 0)),
			tile("Requests waiting", num(waiting, 0)),
			tile("Requests, last 24 hours", compact(day)),
		);
		models.render(d.models);
		renderUse();
	}

	$("models-filter").addEventListener("input", () => models.render());
	$("use-filter").addEventListener("input", () => use.render());
	$("window").addEventListener("change", renderUse);

	let timer = null;
	async function load() {
		clearTimeout(timer);
		$("main").classList.add("loading");
		try {
			const r = await fetch("api/status", { cache: "no-store" });
			if (!r.ok) throw new Error(r.status === 503 ? "the status is not available right now" : r.statusText);
			render(await r.json());
			$("error").textContent = "";
		} catch (e) {
			$("error").textContent = "Cannot load: " + e.message;
		} finally {
			$("main").classList.remove("loading");
			timer = setTimeout(load, REFRESH_MS);
		}
	}
	load();
})();
