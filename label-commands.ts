// Adds a <tui label=> line under each command that changes something, in internal/cli/assets/atq.xml.
import { readFileSync, writeFileSync } from "node:fs";

const path = "internal/cli/assets/atq.xml";
const labels: Record<string, string> = {
	pause: "Pause the daemon",
	resume: "Resume the daemon",
	add: "Add a task",
	edit: "Edit a task",
	hold: "Hold a task",
	release: "Release a held task",
	top: "Run a task next",
	bottom: "Run a task last",
	cancel: "Cancel a task",
	retry: "Retry a task",
	rm: "Delete a task",
};

const lines = readFileSync(path, "utf8").split("\n");
const out: string[] = [];
const seen = new Set<string>();
for (const line of lines) {
	out.push(line);
	const match = line.match(/^\t<command name="([a-z]+)" /);
	if (!match || !(match[1] in labels)) continue;
	out.push(`\t\t<tui label="${labels[match[1]]}"/>`);
	seen.add(match[1]);
}
for (const name of Object.keys(labels)) {
	if (!seen.has(name)) throw new Error(`no command named ${name}`);
}
writeFileSync(path, out.join("\n"));
