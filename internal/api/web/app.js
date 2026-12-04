// app.js holds fragment.

const $ = (selector) => document.querySelector(selector);
const form = $("#task-form");
const rows = $("#tasks tbody");
const detail = $("#detail");
const transcript = $("#transcript");

// A daemon that listens beyond this machine needs a token. It comes in the URL fragment one time.
const fragment = new URLSearchParams(location.hash.slice(1));
if (fragment.has("token")) {
	sessionStorage.setItem("token", fragment.get("token"));
	history.replaceState(null, "", location.pathname);
}

function headers() {
	const token = sessionStorage.getItem("token");
	return token ? { Authorization: `Bearer ${token}` } : {};
}

async function api(method, path, body) {
	const response = await fetch(path, {
		method,
		headers: { ...headers(), ...(body ? { "Content-Type": "application/json" } : {}) },
		body: body ? JSON.stringify(body) : undefined,
	});
	const data = await response.json();
	if (!response.ok) {
		throw new Error(data.error ?? response.statusText);
	}
	return data;
}

let tasks = [];
let selected = 0;
let editing = 0;
let stream = null;

function element(tag, text, attributes = {}) {
	const node = document.createElement(tag);
	node.textContent = text ?? "";
	for (const [name, value] of Object.entries(attributes)) {
		node.setAttribute(name, value);
	}
	return node;
}

function resultText(task) {
	if (task.status === "queued" && task.note) {
		return `waiting: ${task.note}`;
	}
	const result = task.result;
	if (!result) {
		return "";
	}
	const parts = [result.outcome, `${result.commits} commits`];
	if (result.salvaged) {
		parts.push("salvaged");
	}
	if (result.llm_requests) {
		parts.push(`${result.llm_requests} model requests`);
	}
	return parts.join(", ");
}

// actions lists what a person can do with a task in its present status.
function actions(task) {
	const waiting = task.status === "queued" || task.status === "held";
	const ended = ["done", "gave_up", "failed", "cancelled"].includes(task.status);
	const list = [];
	if (waiting) {
		list.push(["Top", () => api("POST", `/api/tasks/${task.id}/top`)]);
		list.push(["Bottom", () => api("POST", `/api/tasks/${task.id}/bottom`)]);
		list.push([task.status === "held" ? "Release" : "Hold", () => api("PATCH", `/api/tasks/${task.id}`, { hold: task.status !== "held" })]);
		list.push(["Edit", () => startEdit(task)]);
	}
	if (waiting || task.status === "running") {
		list.push(["Cancel", () => api("POST", `/api/tasks/${task.id}/cancel`)]);
	}
	if (ended) {
		list.push(["Retry", () => api("POST", `/api/tasks/${task.id}/retry`, {})]);
		list.push(["Retry from base", () => api("POST", `/api/tasks/${task.id}/retry`, { reset: true })]);
	}
	if (task.status !== "running") {
		list.push(["Delete", () => api("DELETE", `/api/tasks/${task.id}`)]);
	}
	return list;
}

function renderTasks() {
	rows.replaceChildren(...tasks.map((task) => {
		const row = element("tr", "", { "aria-selected": String(task.id === selected) });
		row.append(
			element("td", task.id),
			element("td", task.status, { "data-status": task.status }),
			element("td", task.title),
			element("td", repoText(task)),
			element("td", resultText(task)),
		);
		const cell = element("td");
		for (const [label, run] of actions(task)) {
			const button = element("button", label, { type: "button" });
			button.addEventListener("click", async (event) => {
				event.stopPropagation();
				await act(run);
			});
			cell.append(button, " ");
		}
		row.append(cell);
		row.addEventListener("click", () => select(task.id));
		return row;
	}));
}

async function act(run) {
	try {
		await run();
		$("#form-error").textContent = "";
	} catch (error) {
		$("#form-error").textContent = error.message;
	}
	await refresh();
}

function fill(select, names, chosen) {
	if (select.options.length === names.length) {
		return;
	}
	select.replaceChildren(...names.map((name) => element("option", name, { value: name })));
	select.value = chosen ?? names[0] ?? "";
}

const workspace = $("#workspace");

// fillWorkspace makes one checkbox for each repository. The checked boxes are kept when the list is drawn again.
function fillWorkspace(names) {
	const boxes = [...workspace.querySelectorAll("input")];
	if (boxes.map((box) => box.value).join("\n") === names.join("\n")) {
		return;
	}
	const checked = extraRepos();
	workspace.replaceChildren(workspace.querySelector("legend"), ...names.map((name) => {
		const label = element("label");
		const box = element("input", "", { type: "checkbox", value: name });
		box.checked = checked.includes(name);
		label.append(box, ` ${name}`);
		return label;
	}));
	workspace.hidden = names.length < 2;
	showWorkspace();
}

function extraRepos() {
	return [...workspace.querySelectorAll("input:checked")].map((box) => box.value).filter((name) => name !== form.elements.repo.value);
}

// showWorkspace hides the box of the repository that gets the task branch, because that one is always in the workspace.
function showWorkspace() {
	for (const box of workspace.querySelectorAll("input")) {
		box.parentElement.hidden = box.value === form.elements.repo.value;
	}
}

function setExtraRepos(names) {
	for (const box of workspace.querySelectorAll("input")) {
		box.checked = names.includes(box.value);
	}
}

function repoText(task) {
	return [task.repo, ...(task.repos ?? [])].join(" + ");
}

form.elements.repo.addEventListener("change", showWorkspace);

async function refresh() {
	let status;
	try {
		[status, tasks] = await Promise.all([api("GET", "/api/status"), api("GET", "/api/tasks")]);
	} catch (error) {
		$("#runner").textContent = `cannot reach the daemon: ${error.message}`;
		return;
	}
	const runner = status.runner;
	const state = [];
	if (runner.running) {
		state.push(`running task ${runner.running}`);
	}
	if (runner.paused) {
		state.push("paused");
	}
	if (runner.blocked) {
		state.push(`blocked: ${runner.blocked}`);
	}
	for (const source of status.sources) {
		if (source.last_error) {
			state.push(`source ${source.name} failed: ${source.last_error}`);
		}
	}
	$("#runner").textContent = state.join("; ") || "idle";
	$("#pause").textContent = runner.paused ? "Resume" : "Pause";
	$("#pause").dataset.paused = String(runner.paused);
	fill(form.elements.repo, status.repos);
	fillWorkspace(status.repos);
	showWorkspace();
	fill(form.elements.agent, status.agents, status.default_agent);
	renderTasks();
	renderDetail();
}

function startEdit(task) {
	editing = task.id;
	form.elements.title.value = task.title;
	form.elements.body.value = task.body ?? "";
	form.elements.repo.value = task.repo;
	setExtraRepos(task.repos ?? []);
	showWorkspace();
	form.elements.agent.value = task.agent || form.elements.agent.value;
	form.elements.base.value = task.base ?? "";
	form.elements.priority.value = task.priority;
	form.elements.hold.checked = task.status === "held";
	form.querySelector("[type=submit]").textContent = `Save task ${task.id}`;
	form.querySelector("[type=reset]").hidden = false;
}

form.addEventListener("reset", () => {
	editing = 0;
	// The reset event comes before the fields go back to their defaults.
	setTimeout(showWorkspace);
	form.querySelector("[type=submit]").textContent = "Add task";
	form.querySelector("[type=reset]").hidden = true;
});

form.addEventListener("submit", async (event) => {
	event.preventDefault();
	const fields = form.elements;
	const body = {
		title: fields.title.value,
		body: fields.body.value,
		repo: fields.repo.value,
		repos: extraRepos(),
		agent: fields.agent.value,
		base: fields.base.value,
		priority: Number(fields.priority.value),
		hold: fields.hold.checked,
	};
	const id = editing;
	await act(async () => {
		await (id ? api("PATCH", `/api/tasks/${id}`, body) : api("POST", "/api/tasks", body));
		form.reset();
	});
});

$("#pause").addEventListener("click", () => act(() => api("POST", $("#pause").dataset.paused === "true" ? "/api/resume" : "/api/pause")));

function renderDetail() {
	const task = tasks.find((candidate) => candidate.id === selected);
	detail.hidden = !task;
	if (!task) {
		return;
	}
	detail.querySelector("h2").textContent = `Task ${task.id}: ${task.title}`;
	const facts = {
		Status: task.status,
		Repo: task.repo,
		"Also": task.repos?.join(", "),
		Branch: task.branch,
		Attempts: task.attempts,
		Source: task.source && `${task.source} ${task.external_id}`,
		Link: task.url,
		Waiting: task.note,
		Result: resultText(task),
		Summary: task.result?.summary,
		Detail: task.result?.detail,
		Tokens: task.result && `${task.result.input_tokens} in, ${task.result.output_tokens} out`,
	};
	const list = detail.querySelector("dl");
	list.replaceChildren();
	for (const [name, value] of Object.entries(facts)) {
		if (value !== undefined && value !== null && value !== "") {
			list.append(element("dt", name), element("dd", value));
		}
	}
}

async function showReview(id) {
	const box = $("#review");
	box.textContent = "";
	try {
		const reviews = await api("GET", `/api/tasks/${id}/review`);
		if (id === selected) {
			box.textContent = reviews.map((review) => `# ${review.repo}\n${review.changes}\n\nReview it:\n  ${review.fetch}\n  git -C ${review.store} log ${review.base}..${review.branch}`).join("\n\n");
		}
	} catch {
		// A task that has not run has no branch, and then there is nothing to show.
	}
}

function showEvent(event) {
	const item = element("li", "", { "data-kind": event.kind });
	const label = event.name ? `${event.kind} ${event.name}` : event.kind;
	item.append(element("b", `${event.time.slice(11, 19)} ${label}`), element("pre", event.text));
	const atEnd = transcript.scrollTop + transcript.clientHeight >= transcript.scrollHeight - 30;
	transcript.append(item);
	if (atEnd) {
		transcript.scrollTop = transcript.scrollHeight;
	}
}

// follow reads the transcript stream of one task. The stream ends when the run ends, and a later run opens a new one.
async function follow(id, signal) {
	let after = 0;
	while (!signal.aborted) {
		try {
			const response = await fetch(`/api/tasks/${id}/transcript?follow=1&after=${after}`, { headers: headers(), signal });
			const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
			let pending = "";
			for (;;) {
				const { value, done } = await reader.read();
				if (done) {
					break;
				}
				pending += value;
				const lines = pending.split("\n");
				pending = lines.pop();
				for (const line of lines.filter(Boolean)) {
					const event = JSON.parse(line);
					after = event.seq;
					showEvent(event);
				}
			}
		} catch {
			// The wait below covers a lost connection and a stopped daemon the same way.
		}
		await new Promise((resolve) => setTimeout(resolve, 2000));
	}
}

function select(id) {
	stream?.abort();
	selected = id;
	transcript.replaceChildren();
	stream = new AbortController();
	follow(id, stream.signal);
	showReview(id);
	renderTasks();
	renderDetail();
}

await refresh();
setInterval(refresh, 2000);
