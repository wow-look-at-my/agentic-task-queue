// validate.go holds uniqueNames.

package config

import (
	"errors"
	"fmt"
	"github.com/wow-look-at-my/go-containers/set"
	"net"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	nameRule = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	hostRule = regexp.MustCompile(`^(\*\.)?[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)
)

// uniqueNames checks the name attribute of each element of one kind.
func uniqueNames(kind string, root *node) error {
	seen := set.New[string]()
	for _, n := range root.all(kind) {
		name := n.value("name", "")
		if !nameRule.MatchString(name) {
			return fmt.Errorf("<%s>: name=%q must start with a letter or a digit, and hold only letters, digits, dots, dashes and underscores", kind, name)
		}
		if seen.Contains(name) {
			return fmt.Errorf("%s: the name appears more than once", n)
		}
		seen.Add(name)
	}
	return nil
}

func checkListen(api API) error {
	host, _, err := net.SplitHostPort(api.Listen)
	if err != nil {
		return fmt.Errorf("<api>: listen=%q is not host:port: %w", api.Listen, err)
	}
	loopback := host == "localhost"
	if ip := net.ParseIP(host); ip != nil {
		loopback = ip.IsLoopback()
	}
	if !loopback && api.Token == "" {
		return fmt.Errorf("<api>: listen=%q is reachable from other machines, so the attribute token is required", api.Listen)
	}
	return nil
}

func checkUpstream(n *node, raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("%s: upstream=%q must be an http or https URL with a host", n, raw)
	}
	return strings.TrimSuffix(raw, "/"), nil
}

func checkHost(n *node, host string) error {
	if !hostRule.MatchString(host) {
		return fmt.Errorf("%s: host=%q must be a lower-case host name, or *. and a host name; no scheme, port or path", n, host)
	}
	return nil
}

func agents(root *node, cfg *Config) error {
	nodes := root.all("agent")
	if len(nodes) == 0 {
		return errors.New("<atq>: at least one <agent> is required")
	}
	defaults := 0
	for _, n := range nodes {
		if err := n.check([]string{"name", "image", "default", "platform", "workdir"}, []string{"env", "file", "run", "continue"}); err != nil {
			return err
		}
		a := Agent{Name: n.value("name", ""), Platform: n.value("platform", ""), Workdir: n.value("workdir", "/work")}
		var err error
		if a.Image, err = n.required("image"); err != nil {
			return err
		}
		switch n.value("default", "false") {
		case "true":
			a.Default = true
			defaults++
		case "false":
		default:
			return fmt.Errorf("%s: default=%q must be true or false", n, n.value("default", ""))
		}
		if !path.IsAbs(a.Workdir) {
			return fmt.Errorf("%s: workdir=%q must be an absolute path", n, a.Workdir)
		}
		if err := agentBody(n, &a); err != nil {
			return err
		}
		cfg.Agents = append(cfg.Agents, a)
	}
	if err := uniqueNames("agent", root); err != nil {
		return err
	}
	if len(cfg.Agents) == 1 {
		cfg.Agents[0].Default = true
		return nil
	}
	if defaults != 1 {
		return fmt.Errorf("<atq>: %d agents say default=\"true\"; with more than one agent, exactly one must", defaults)
	}
	return nil
}

// agentBody reads the children of an agent. Each of them reaches the sandbox, so none reads the host environment.
func agentBody(n *node, a *Agent) error {
	for _, e := range n.all("env") {
		if err := e.check([]string{"name"}, nil); err != nil {
			return err
		}
		name, err := e.required("name")
		if err != nil {
			return err
		}
		if err := plain(e, e.text); err != nil {
			return err
		}
		a.Env = append(a.Env, Header{Name: name, Value: strings.TrimSpace(e.text)})
	}
	for _, f := range n.all("file") {
		if err := f.check([]string{"path"}, nil); err != nil {
			return err
		}
		p, err := f.required("path")
		if err != nil {
			return err
		}
		// The shim fills these placeholders with absolute paths of the sandbox.
		rooted := path.IsAbs(p) || strings.HasPrefix(p, "${ATQ_HOME}/") || strings.HasPrefix(p, "${HOME}/")
		if !rooted {
			return fmt.Errorf("%s: file path=%q must be an absolute path, or start with ${ATQ_HOME}/ or ${HOME}/", n, p)
		}
		if err := plain(f, f.text); err != nil {
			return err
		}
		a.Files = append(a.Files, File{Path: p, Content: f.block()})
	}
	run, err := n.one("run")
	if err != nil {
		return err
	}
	cont, err := n.one("continue")
	if err != nil {
		return err
	}
	for _, c := range []*node{run, cont} {
		if c == nil {
			continue
		}
		if err := c.check(nil, nil); err != nil {
			return err
		}
		if err := plain(c, c.text); err != nil {
			return err
		}
	}
	if run == nil || strings.TrimSpace(run.text) == "" {
		return fmt.Errorf("%s: a non-empty <run> is required", n)
	}
	a.Run = run.block()
	if cont != nil {
		a.Continue = cont.block()
	}
	return nil
}

func sources(root *node, cfg *Config) error {
	for _, n := range root.all("source") {
		if err := n.check([]string{"name", "interval", "repo", "agent", "priority"}, []string{"argv", "on-finish"}); err != nil {
			return err
		}
		s := Source{Name: n.value("name", ""), Repo: n.value("repo", ""), Agent: n.value("agent", "")}
		if _, ok := n.attrs["interval"]; !ok {
			return fmt.Errorf("%s: the attribute \"interval\" is required", n)
		}
		var err error
		if s.Interval, err = n.duration("interval", 0); err != nil {
			return err
		}
		if s.Interval < 10*time.Second {
			return fmt.Errorf("%s: interval=%q is too short; the minimum is 10s", n, n.attrs["interval"])
		}
		if raw, ok := n.attrs["priority"]; ok {
			if s.Priority, err = strconv.Atoi(strings.TrimSpace(raw)); err != nil {
				return fmt.Errorf("%s: priority=%q is not an integer", n, raw)
			}
		}
		if s.Argv, err = n.argv(); err != nil {
			return err
		}
		if s.OnFinish, err = commands(n); err != nil {
			return err
		}
		if _, ok := cfg.Repo(s.Repo); s.Repo != "" && !ok {
			return fmt.Errorf("%s: repo=%q names no <repo>", n, s.Repo)
		}
		if _, ok := cfg.Agent(s.Agent); s.Agent != "" && !ok {
			return fmt.Errorf("%s: agent=%q names no <agent>", n, s.Agent)
		}
		cfg.Sources = append(cfg.Sources, s)
	}
	return uniqueNames("source", root)
}
