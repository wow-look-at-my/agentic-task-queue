// dom.js holds element.

// element makes one node with text and attributes.
export function element(tag, text, attributes = {}) {
	const node = document.createElement(tag);
	node.textContent = text ?? "";
	for (const [name, value] of Object.entries(attributes)) {
		node.setAttribute(name, value);
	}
	return node;
}
