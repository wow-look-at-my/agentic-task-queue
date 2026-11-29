// xml.go holds node.

package config

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
)

// node is one element of the document.
type node struct {
	name     string
	attrs    map[string]string
	children []*node
	text     string
}

// parseXML reads the whole document into a tree.
func parseXML(data []byte) (*node, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	var stack []*node
	var root *node
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("the document is not well-formed XML: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			n := &node{name: t.Name.Local, attrs: map[string]string{}}
			for _, a := range t.Attr {
				n.attrs[a.Name.Local] = a.Value
			}
			if len(stack) > 0 {
				parent := stack[len(stack)-1]
				parent.children = append(parent.children, n)
			} else {
				root = n
			}
			stack = append(stack, n)
		case xml.EndElement:
			stack = stack[:len(stack)-1]
		case xml.CharData:
			if len(stack) > 0 {
				stack[len(stack)-1].text += string(t)
			}
		}
	}
	if root == nil {
		return nil, errors.New("the document has no root element")
	}
	return root, nil
}

// String names the element the way a person finds it in the document.
func (n *node) String() string {
	if name, ok := n.attrs["name"]; ok {
		return fmt.Sprintf("<%s name=%q>", n.name, name)
	}
	return "<" + n.name + ">"
}

// check refuses an attribute or a child the element does not define, so a typing error cannot pass in silence.
func (n *node) check(attrs, children []string) error {
	for name := range n.attrs {
		if !slices.Contains(attrs, name) {
			return fmt.Errorf("%s: unknown attribute %q", n, name)
		}
	}
	for _, c := range n.children {
		if !slices.Contains(children, c.name) {
			return fmt.Errorf("%s: unknown element <%s>", n, c.name)
		}
	}
	if len(children) > 0 && strings.TrimSpace(n.text) != "" {
		return fmt.Errorf("%s: unexpected text %q", n, strings.TrimSpace(n.text))
	}
	return nil
}

func (n *node) all(name string) []*node {
	var out []*node
	for _, c := range n.children {
		if c.name == name {
			out = append(out, c)
		}
	}
	return out
}

// one returns the child with a name, or nil when there is none.
func (n *node) one(name string) (*node, error) {
	found := n.all(name)
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		return found[0], nil
	}
	return nil, fmt.Errorf("%s: <%s> appears %d times; one is the limit", n, name, len(found))
}

// value returns a trimmed attribute, or the fallback when the attribute is absent.
func (n *node) value(attr, fallback string) string {
	v, ok := n.attrs[attr]
	if !ok {
		return fallback
	}
	return strings.TrimSpace(v)
}

func (n *node) required(attr string) (string, error) {
	v := n.value(attr, "")
	if v == "" {
		return "", fmt.Errorf("%s: the attribute %q is required", n, attr)
	}
	return v, nil
}

// count parses an integer attribute that must not be negative. An absent attribute gives the fallback.
func (n *node) count(attr string, fallback int64) (int64, error) {
	raw, ok := n.attrs[attr]
	if !ok {
		return fallback, nil
	}
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %s=%q is not an integer", n, attr, raw)
	}
	if v < 0 {
		return 0, fmt.Errorf("%s: %s=%q must not be negative", n, attr, raw)
	}
	return v, nil
}

// duration parses a duration attribute that must not be negative. An absent attribute gives the fallback.
func (n *node) duration(attr string, fallback time.Duration) (time.Duration, error) {
	raw, ok := n.attrs[attr]
	if !ok {
		return fallback, nil
	}
	v, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("%s: %s=%q is not a duration such as 90s or 45m", n, attr, raw)
	}
	if v < 0 {
		return 0, fmt.Errorf("%s: %s=%q must not be negative", n, attr, raw)
	}
	return v, nil
}

// argv returns the trimmed text of each <argv> child.
func (n *node) argv() ([]string, error) {
	var out []string
	for _, a := range n.all("argv") {
		if err := a.check(nil, nil); err != nil {
			return nil, err
		}
		out = append(out, strings.TrimSpace(a.text))
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s: at least one <argv> is required", n)
	}
	return out, nil
}

// block returns multi-line text with the document indentation removed.
func (n *node) block() string {
	text := strings.TrimPrefix(n.text, "\r\n")
	text = strings.TrimPrefix(text, "\n")
	text = strings.TrimRight(text, " \t\r\n")
	lines := strings.Split(text, "\n")
	indent := -1
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		tabs := len(line) - len(strings.TrimLeft(line, "\t"))
		if indent < 0 || tabs < indent {
			indent = tabs
		}
	}
	for i, line := range lines {
		if len(line) >= indent && indent > 0 {
			lines[i] = line[indent:]
		} else if strings.TrimSpace(line) == "" {
			lines[i] = ""
		}
	}
	return strings.Join(lines, "\n")
}
