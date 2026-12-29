"use strict";

// The Access tab: API tokens and warm leases, from the admin API.
window.access = (function () {
	const $ = (id) => document.getElementById(id);
	let tokens = null, leases = null;

	function list(v) {
		return v.split(/[\s,]+/).filter((x) => x);
	}

	async function call(method, path, body) {
		const opts = { method: method, cache: "no-store", headers: {} };
		if (body !== undefined) {
			opts.headers["Content-Type"] = "application/json";
			opts.body = JSON.stringify(body);
		}
		const r = await fetch("../admin/" + path, opts);
		const d = await r.json().catch(() => ({}));
		if (!r.ok) throw new Error(d.error || r.statusText);
		return d;
	}

	function revokeButton(t) {
		const { el } = window.ui;
		if (t.state !== "active") return document.createTextNode("");
		const b = el("button", "action", "Revoke");
		b.type = "button";
		b.addEventListener("click", async () => {
			const who = t.user || t.gateway;
			if (!confirm("Revoke token " + t.id + " (" + who + ")? Requests with it will fail at once.")) return;
			try {
				await call("DELETE", "tokens/" + encodeURIComponent(t.id));
				load();
			} catch (e) {
				$("access-error").textContent = "Cannot revoke: " + e.message;
			}
		});
		return b;
	}

	function setup() {
		const { when, Table } = window.ui;
		tokens = new Table($("tokens-table"), [
			{ label: "Token", value: (t) => t.id },
			{ label: "Kind", value: (t) => t.kind },
			{ label: "User or gateway", value: (t) => t.user || t.gateway },
			{ label: "Models", value: (t) => t.models.join(" ") || null, wrap: true },
			{ label: "May warm", value: (t) => t.warm.join(" ") || null, wrap: true },
			{ label: "Note", value: (t) => t.note || null, wrap: true },
			{ label: "State", value: (t) => t.state },
			{ label: "Created", value: (t) => t.created_at, text: (t) => when(t.created_at) },
			{ label: "Created by", value: (t) => t.created_by || null },
			{ label: "Expires", value: (t) => t.expires_at || null, text: (t) => (t.expires_at ? when(t.expires_at) : "Never") },
			{ label: "Last used", value: (t) => t.last_used || null, text: (t) => when(t.last_used) },
			{ label: "Revoked by", value: (t) => t.revoked_by || null },
			{ label: "", value: () => null, cell: revokeButton },
		], { search: $("tokens-filter"), sort: 7, desc: true, empty: "No tokens." });
		leases = new Table($("leases-table"), [
			{ label: "Model", value: (l) => l.model },
			{ label: "User", value: (l) => l.user },
			{ label: "Gateway", value: (l) => l.gateway || null },
			{ label: "Token", value: (l) => l.token || null },
			{ label: "Since", value: (l) => l.since, text: (l) => when(l.since) },
			{ label: "Ends", value: (l) => l.until, text: (l) => when(l.until) },
		], { search: $("leases-filter"), empty: "No warm leases." });
		$("tokens-filter").addEventListener("input", () => renderTokens());
		$("tokens-state").addEventListener("change", () => renderTokens());
		$("leases-filter").addEventListener("input", () => leases.render());
		$("token-kind").addEventListener("change", () => {
			$("token-name-label").textContent = $("token-kind").value === "user" ? "User" : "Gateway name";
		});
		$("token-form").addEventListener("submit", async (e) => {
			e.preventDefault();
			const kind = $("token-kind").value;
			const spec = { kind: kind, models: list($("token-models").value), warm: list($("token-warm").value), note: $("token-note").value.trim() };
			spec[kind] = $("token-name").value.trim();
			const days = parseFloat($("token-days").value);
			if (days > 0) spec.expires_in = Math.round(days * 86400);
			try {
				const d = await call("POST", "tokens", spec);
				$("token-secret-value").textContent = d.secret;
				$("token-secret").hidden = false;
				$("access-error").textContent = "";
				$("token-name").value = "";
				$("token-note").value = "";
				load();
			} catch (err) {
				$("access-error").textContent = "Cannot create: " + err.message;
			}
		});
	}

	function renderTokens(rows) {
		const st = $("tokens-state").value;
		tokens.render(rows, (t) => !st || t.state === st);
	}

	async function load() {
		if (!tokens) setup();
		try {
			const [t, l] = await Promise.all([call("GET", "tokens"), call("GET", "leases")]);
			renderTokens(t.tokens);
			leases.render(l.leases);
			$("access-error").textContent = "";
		} catch (e) {
			$("access-error").textContent = "Cannot load: " + e.message;
		}
	}

	return { load: load };
})();
