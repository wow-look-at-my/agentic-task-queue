// transcript.js draws the events of one task as a conversation.

import { element } from "./dom.js";

const lineCount = (text) => (text ? text.replace(/\n+$/, "").split("\n").length : 0);
const plural = (count, word) => `${count.toLocaleString()} ${word}${count === 1 ? "" : "s"}`;
const clock = (event) => event.time.slice(11, 19);

// A text with more lines than this starts folded.
const foldLines = 16;

// prose draws text with fenced code blocks and inline code. Everything else stays as the model wrote it.
function prose(text) {
	const box = element("div", "", { class: "prose" });
	text.split(/^```.*$/m).forEach((part, index) => {
		const body = part.replace(/^\n+|\n+$/g, "");
		if (!body) {
			return;
		}
		if (index % 2 === 1) {
			box.append(element("pre", body));
			return;
		}
		const paragraph = element("p");
		body.split(/(`[^`\n]+`)/).forEach((piece, at) => {
			paragraph.append(at % 2 === 1 ? element("code", piece.slice(1, -1)) : piece);
		});
		box.append(paragraph);
	});
	return box;
}

// fold puts content behind a summary line.
function fold(summary, content) {
	const details = element("details");
	details.append(element("summary", summary), content);
	return details;
}

// longText shows a short text whole, and a long text folded.
function longText(text, what) {
	const body = element("pre", text.replace(/\n+$/, ""));
	const lines = lineCount(text);
	return lines <= foldLines ? body : fold(`${what}, ${plural(lines, "line")}`, body);
}

// args draws the arguments of a tool call. A string argument keeps its line breaks, so a command or a file reads as text and not as JSON.
function args(text) {
	let value;
	try {
		value = JSON.parse(text);
	} catch {
		return element("pre", text);
	}
	if (value === null || typeof value !== "object" || Array.isArray(value)) {
		return element("pre", JSON.stringify(value, null, 2));
	}
	const list = element("dl", "", { class: "args" });
	for (const [name, item] of Object.entries(value)) {
		const shown = element("dd");
		shown.append(longText(typeof item === "string" ? item : JSON.stringify(item, null, 2), name));
		list.append(element("dt", name), shown);
	}
	return list;
}

function usage(event) {
	const data = event.data;
	if (!data) {
		return event.text;
	}
	const parts = [
		data.provider,
		`${data.input_tokens.toLocaleString()} in`,
		`${data.output_tokens.toLocaleString()} out`,
		`${(data.duration_ms / 1000).toFixed(1)}s`,
	];
	if (data.status !== 200) {
		parts.push(`status ${data.status}`);
	}
	return parts.join(" · ");
}

const titles = { prompt: "System prompt", thinking: "Thinking", user: "User", assistant: "Assistant", error: "Error" };

// createTranscript returns the operations of one transcript view.
export function createTranscript(container) {
	// calls holds the block of each tool call by its id, so a result goes under its call.
	let calls = new Map();
	// output is the open group of agent output lines.
	let output = null;

	function block(event, title) {
		const item = element("li", "", { "data-kind": event.kind });
		const head = element("header");
		head.append(element("b", title), element("time", clock(event)));
		item.append(head);
		container.append(item);
		return item;
	}

	function agentLine(event) {
		if (!output) {
			const body = element("pre");
			const details = fold("", body);
			const item = element("li", "", { "data-kind": "agent" });
			item.append(details);
			container.append(item);
			output = { summary: details.firstChild, body, lines: 0 };
		}
		output.lines++;
		output.body.append(`${event.text}\n`);
		output.summary.textContent = `Agent output, ${plural(output.lines, "line")}: ${event.text}`;
	}

	function draw(event) {
		if (event.kind === "agent") {
			agentLine(event);
			return;
		}
		output = null;
		const text = event.text ?? "";
		const title = titles[event.kind] ?? event.kind;
		switch (event.kind) {
		case "system":
		case "usage": {
			const line = element("li", "", { "data-kind": event.kind });
			line.append(element("span", event.kind === "usage" ? usage(event) : text), element("time", clock(event)));
			container.append(line);
			return;
		}
		case "prompt":
		case "thinking":
			block(event, title).append(fold(plural(lineCount(text), "line"), element("pre", text)));
			return;
		case "assistant":
			block(event, title).append(prose(text));
			return;
		case "tool_call": {
			const call = block(event, `Tool: ${event.name}`);
			call.append(args(text));
			if (event.data?.id) {
				calls.set(event.data.id, call);
			}
			return;
		}
		case "tool_result": {
			const result = element("div", "", { class: "result" });
			result.append(element("b", "Result"), text.trim() ? longText(text, "Result") : element("i", "empty"));
			const call = calls.get(event.data?.tool_call_id ?? event.data?.tool_use_id);
			(call ?? block(event, "Tool result")).append(result);
			return;
		}
		default:
			block(event, title).append(longText(text, title));
		}
	}

	return {
		// add draws one event. The view stays at the end when the reader is at the end.
		add(event) {
			const atEnd = container.scrollTop + container.clientHeight >= container.scrollHeight - 30;
			draw(event);
			if (atEnd) {
				container.scrollTop = container.scrollHeight;
			}
		},
		clear() {
			calls = new Map();
			output = null;
			container.replaceChildren();
		},
		// setFolds opens or closes every fold.
		setFolds(open) {
			for (const details of container.querySelectorAll("details")) {
				details.open = open;
			}
		},
	};
}
