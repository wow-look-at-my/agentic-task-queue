// load.go holds DefaultPath.

package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	secretRef = regexp.MustCompile(`\$\{(?:env:([A-Za-z_][A-Za-z0-9_]*)|file:([^}]+))\}`)
	// networkArg matches a docker argument that names the network of a container.
	networkArg = regexp.MustCompile(`^--(network|net)(=|$)`)
)

// DefaultPath is the configuration file the daemon reads when no flag names one.
func DefaultPath() string {
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
		return filepath.Join(dir, "agentic-task-queue", "config.xml")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "agentic-task-queue", "config.xml")
}

// Load reads and checks the document at a path, with the environment of the process.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read the configuration: %w; pass --config, or create %s", err, path)
	}
	cfg, err := Parse(data, os.LookupEnv)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// loader carries the environment lookup through one parse.
type loader struct {
	getenv func(string) (string, bool)
}

// expand fills each ${env:NAME} and ${file:PATH} in a value that is allowed to hold host secrets.
func (l loader) expand(where *node, value string) (string, error) {
	var problem error
	out := secretRef.ReplaceAllStringFunc(value, func(ref string) string {
		m := secretRef.FindStringSubmatch(ref)
		v, err := l.secret(m[1], m[2])
		if err != nil && problem == nil {
			problem = fmt.Errorf("%s: %w", where, err)
		}
		return v
	})
	if problem != nil {
		return "", problem
	}
	return out, nil
}

// secret reads the variable when name is set, and the file at path otherwise. A file gives its content without the white space around it.
func (l loader) secret(name, path string) (string, error) {
	if name != "" {
		v, ok := l.getenv(name)
		if !ok {
			return "", fmt.Errorf("the environment variable %s is not set", name)
		}
		return v, nil
	}
	ref := "${file:" + path + "}"
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		home, _ := l.getenv("HOME")
		if home == "" {
			return "", fmt.Errorf("%s needs HOME, and HOME is not set", ref)
		}
		path = filepath.Join(home, rest)
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%s must be an absolute path, or start with ~/", ref)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%s: %w", ref, err)
	}
	v := strings.TrimSpace(string(data))
	if v == "" {
		return "", fmt.Errorf("%s: the file is empty", ref)
	}
	return v, nil
}

// plain refuses ${env:...} and ${file:...} in a value that can reach a sandbox, so a host secret cannot leak by accident.
func plain(where *node, value string) error {
	for _, kind := range []string{"env", "file"} {
		if strings.Contains(value, "${"+kind+":") {
			return fmt.Errorf("%s: ${%s:...} is not expanded here; only <state>, <api>, <sandbox> and a provider <header> read the host", where, kind)
		}
	}
	return nil
}

// Parse checks one document. getenv supplies the values for ${env:NAME}, and HOME for ${file:~/...}.
func Parse(data []byte, getenv func(string) (string, bool)) (*Config, error) {
	root, err := parseXML(data)
	if err != nil {
		return nil, err
	}
	if root.name != "atq" {
		return nil, fmt.Errorf("the root element is <%s>; it must be <atq>", root.name)
	}
	if err := root.check(nil, []string{"state", "api", "sandbox", "limits", "provider", "repo", "agent", "egress", "source", "on-finish"}); err != nil {
		return nil, err
	}
	l := loader{getenv: getenv}
	cfg := &Config{}
	steps := []func(*node, *Config) error{
		l.state, l.api, l.sandbox, limits, l.providers, repos, agents, egress, sources,
	}
	for _, step := range steps {
		if err := step(root, cfg); err != nil {
			return nil, err
		}
	}
	if cfg.OnFinish, err = commands(root); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (l loader) state(root *node, cfg *Config) error {
	n, err := root.one("state")
	if err != nil {
		return err
	}
	if n != nil {
		if err := n.check([]string{"dir"}, nil); err != nil {
			return err
		}
		dir, err := n.required("dir")
		if err != nil {
			return err
		}
		cfg.StateDir, err = l.expand(n, dir)
		return err
	}
	if dir, ok := l.getenv("XDG_STATE_HOME"); ok && dir != "" {
		cfg.StateDir = filepath.Join(dir, "agentic-task-queue")
		return nil
	}
	home, ok := l.getenv("HOME")
	if !ok || home == "" {
		return errors.New("no <state dir=...>, and neither XDG_STATE_HOME nor HOME is set to derive one")
	}
	cfg.StateDir = filepath.Join(home, ".local", "state", "agentic-task-queue")
	return nil
}

func (l loader) api(root *node, cfg *Config) error {
	cfg.API.Listen = "127.0.0.1:7070"
	n, err := root.one("api")
	if err != nil {
		return err
	}
	if n != nil {
		if err := n.check([]string{"listen", "token"}, nil); err != nil {
			return err
		}
		cfg.API.Listen = n.value("listen", cfg.API.Listen)
		if cfg.API.Token, err = l.expand(n, n.value("token", "")); err != nil {
			return err
		}
	}
	return checkListen(cfg.API)
}

func (l loader) sandbox(root *node, cfg *Config) error {
	cfg.Sandbox.Docker = "docker"
	n, err := root.one("sandbox")
	if err != nil || n == nil {
		return err
	}
	if err := n.check([]string{"docker", "shim-binary"}, []string{"docker-arg"}); err != nil {
		return err
	}
	cfg.Sandbox.Docker = n.value("docker", cfg.Sandbox.Docker)
	if cfg.Sandbox.ShimBinary, err = l.expand(n, n.value("shim-binary", "")); err != nil {
		return err
	}
	for _, arg := range n.all("docker-arg") {
		if err := arg.check(nil, nil); err != nil {
			return err
		}
		if err := plain(arg, arg.text); err != nil {
			return err
		}
		value := strings.TrimSpace(arg.text)
		if networkArg.MatchString(value) {
			return fmt.Errorf("%s: %q changes the network of the sandbox; a sandbox always has no network, and <egress> lists the hosts it reaches", arg, value)
		}
		cfg.Sandbox.DockerArgs = append(cfg.Sandbox.DockerArgs, value)
	}
	return nil
}

func limits(root *node, cfg *Config) error {
	n, err := root.one("limits")
	if err != nil {
		return err
	}
	if n == nil {
		n = &node{name: "limits"}
	}
	if err := n.check([]string{"wall", "iterations", "llm-requests", "tokens"}, nil); err != nil {
		return err
	}
	if cfg.Limits.Wall, err = n.duration("wall", time.Hour); err != nil {
		return err
	}
	iterations, err := n.count("iterations", 5)
	if err != nil {
		return err
	}
	requests, err := n.count("llm-requests", 400)
	if err != nil {
		return err
	}
	cfg.Limits.Iterations, cfg.Limits.LLMRequests = int(iterations), int(requests)
	cfg.Limits.Tokens, err = n.count("tokens", 0)
	return err
}

func (l loader) providers(root *node, cfg *Config) error {
	for _, n := range root.all("provider") {
		if err := n.check([]string{"name", "upstream"}, []string{"header"}); err != nil {
			return err
		}
		p := Provider{Name: n.value("name", "")}
		upstream, err := n.required("upstream")
		if err != nil {
			return err
		}
		if p.Upstream, err = checkUpstream(n, upstream); err != nil {
			return err
		}
		for _, h := range n.all("header") {
			if err := h.check([]string{"name"}, nil); err != nil {
				return err
			}
			name, err := h.required("name")
			if err != nil {
				return err
			}
			value, err := l.expand(h, strings.TrimSpace(h.text))
			if err != nil {
				return fmt.Errorf("%s: %w", n, err)
			}
			p.Headers = append(p.Headers, Header{Name: name, Value: value})
		}
		cfg.Providers = append(cfg.Providers, p)
	}
	return uniqueNames("provider", root)
}

func repos(root *node, cfg *Config) error {
	for _, n := range root.all("repo") {
		if err := n.check([]string{"name", "upstream", "base", "depth"}, nil); err != nil {
			return err
		}
		r := Repo{Name: n.value("name", ""), Upstream: n.value("upstream", ""), Base: n.value("base", "")}
		if err := plain(n, r.Upstream); err != nil {
			return err
		}
		if strings.HasPrefix(r.Name, MirrorPrefix) {
			return fmt.Errorf("%s: a name that starts with %q is kept for the mirrors of submodules", n, MirrorPrefix)
		}
		if raw := n.value("depth", ""); raw != "" {
			depth, err := strconv.Atoi(raw)
			if err != nil || depth < 0 {
				return fmt.Errorf("%s: depth=%q must be a whole number of commits, 0 or more", n, raw)
			}
			r.Depth = depth
		}
		cfg.Repos = append(cfg.Repos, r)
	}
	return uniqueNames("repo", root)
}

func egress(root *node, cfg *Config) error {
	n, err := root.one("egress")
	if err != nil || n == nil {
		return err
	}
	if err := n.check(nil, []string{"allow"}); err != nil {
		return err
	}
	for _, a := range n.all("allow") {
		if err := a.check([]string{"host"}, nil); err != nil {
			return err
		}
		host, err := a.required("host")
		if err != nil {
			return err
		}
		if err := checkHost(a, host); err != nil {
			return err
		}
		cfg.Egress = append(cfg.Egress, host)
	}
	return nil
}

// commands reads the <on-finish> children of an element.
func commands(parent *node) ([][]string, error) {
	var out [][]string
	for _, n := range parent.all("on-finish") {
		if err := n.check(nil, []string{"argv"}); err != nil {
			return nil, err
		}
		argv, err := n.argv()
		if err != nil {
			return nil, err
		}
		out = append(out, argv)
	}
	return out, nil
}
