// run.go holds Options.

package shim

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/wow-look-at-my/agentic-task-queue/internal/config"
	"github.com/wow-look-at-my/agentic-task-queue/internal/gateway"
	"github.com/wow-look-at-my/agentic-task-queue/internal/transcript"
	"github.com/wow-look-at-my/agentic-task-queue/internal/tunnel"
)

//go:embed task-command.sh
var taskCommand string

// Options configures one shim run.
type Options struct {
	// In and Out are both halves of the tunnel to the daemon.
	In  io.ReadCloser
	Out io.WriteCloser
	// Log gets the output of the agent, line by line as the agent writes it.
	Log io.Writer
	// Listen is the local address that leads to the gateway. Empty means config.GatewayAddr.
	Listen string
	// Self is the path of this program, for the task-done and task-giveup commands.
	Self string
	// Home is the directory for the prompt files and the commands. Empty means a new temporary directory.
	Home string
	// Pause is the wait between iterations.
	Pause time.Duration
}

// Run does the whole work of one sandbox. It returns an error when the shim itself failed, not when the agent did.
func Run(ctx context.Context, o Options) error {
	if o.Listen == "" {
		o.Listen = config.GatewayAddr
	}
	client, err := tunnel.NewClient(o.In, o.Out)
	if err != nil {
		return err
	}
	defer client.Close()
	ln, err := net.Listen("tcp", o.Listen)
	if err != nil {
		return fmt.Errorf("shim: cannot listen on %s: %w", o.Listen, err)
	}
	defer ln.Close()
	go func() { _ = client.Forward(ln, "gateway") }()

	s := &session{base: "http://" + ln.Addr().String(), http: newClient(), out: o.Log, home: o.Home, self: o.Self}
	// The work stops when the daemon asks for it, or when the tunnel is gone.
	work, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		_, _ = call(work, s.http, http.MethodGet, s.base+"/stop", nil, nil)
		stop()
	}()

	var spec gateway.Spec
	if _, err := call(work, s.http, http.MethodGet, s.base+"/task", nil, &spec); err != nil {
		return fmt.Errorf("shim: cannot read the task: %w", err)
	}
	report := s.work(work, spec, o.Pause)

	// The last steps run after a stop request too, so they get a context of their own.
	final, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	for _, c := range spec.Checkouts {
		salvaged, err := s.salvage(final, filepath.Join(spec.Workdir, c.Repo), spec.Branch)
		report.Salvaged = report.Salvaged || salvaged
		if err != nil {
			err = fmt.Errorf("repository %s: %w", c.Repo, err)
			s.note(final, transcript.KindError, err.Error())
			if report.Error == "" {
				report.Error = err.Error()
			}
		}
	}
	if _, err := call(final, s.http, http.MethodPost, s.base+"/report", report, nil); err != nil {
		return fmt.Errorf("shim: cannot send the report: %w", err)
	}
	if report.Error != "" {
		return errors.New("shim: " + report.Error)
	}
	return nil
}

// The author of each commit that an agent makes.
const (
	agentName  = "atq agent"
	agentEmail = "atq-agent@localhost"
)

var placeholder = regexp.MustCompile(`\$\{(ATQ_[A-Z_]+|HOME)\}`)

// expand fills the sandbox placeholders of a configured value. It leaves every other ${...} alone.
func expand(text string, vars map[string]string) string {
	return placeholder.ReplaceAllStringFunc(text, func(ref string) string {
		if v, ok := vars[ref[2:len(ref)-1]]; ok {
			return v
		}
		return ref
	})
}

// work prepares the sandbox and runs the agent. A failure of the preparation is in the report.
func (s *session) work(ctx context.Context, spec gateway.Spec, pause time.Duration) gateway.Report {
	vars, err := s.prepare(ctx, spec)
	if err != nil {
		s.note(ctx, transcript.KindError, "the shim cannot prepare the sandbox: "+err.Error())
		return gateway.Report{Error: err.Error()}
	}
	repoDir := filepath.Join(spec.Workdir, spec.Repo)
	report := gateway.Report{}
	for spec.Iterations <= 0 || report.Iterations < spec.Iterations {
		report.Iterations++
		command, prompt := spec.Run, filepath.Join(s.home, "prompt.md")
		if report.Iterations > 1 {
			prompt = filepath.Join(s.home, "continue.md")
			if spec.ContinueRun != "" {
				command = spec.ContinueRun
			}
		}
		s.note(ctx, transcript.KindSystem, fmt.Sprintf("iteration %d: the agent starts", report.Iterations))
		report.ExitCode = s.agent(ctx, repoDir, command, vars, prompt, report.Iterations)
		if ctx.Err() != nil {
			s.note(context.WithoutCancel(ctx), transcript.KindSystem, "the daemon stopped the agent")
			return report
		}
		s.note(ctx, transcript.KindSystem, fmt.Sprintf("iteration %d: the agent exited with code %d", report.Iterations, report.ExitCode))
		done, err := s.declared(ctx)
		if err != nil {
			report.Error = err.Error()
			return report
		}
		if done {
			return report
		}
		if report.ExitCode == 126 || report.ExitCode == 127 {
			report.Error = fmt.Sprintf("the agent command cannot start (exit code %d); check <run> and the image", report.ExitCode)
			s.note(ctx, transcript.KindError, report.Error)
			return report
		}
		select {
		case <-ctx.Done():
			return report
		case <-time.After(pause):
		}
	}
	s.note(ctx, transcript.KindSystem, fmt.Sprintf("the agent made no declaration in %d iterations", report.Iterations))
	return report
}

// prepare makes the directories, the checkouts, the prompt files and the commands. It returns the placeholder values.
func (s *session) prepare(ctx context.Context, spec gateway.Spec) (map[string]string, error) {
	if s.home == "" {
		home, err := os.MkdirTemp("", "atq-")
		if err != nil {
			return nil, err
		}
		s.home = home
	}
	bin := filepath.Join(s.home, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		return nil, err
	}
	repoDir := filepath.Join(spec.Workdir, spec.Repo)
	vars := map[string]string{
		"ATQ_GATEWAY": s.base,
		"ATQ_HOME":    s.home,
		"ATQ_TASK_ID": strconv.Itoa(spec.TaskID),
		"ATQ_REPO":    spec.Repo,
		"ATQ_BRANCH":  spec.Branch,
		"ATQ_BASE":    spec.Base,
		"ATQ_WORKDIR": repoDir,
		"HOME":        os.Getenv("HOME"),
	}
	gitconfig := filepath.Join(s.home, "gitconfig")
	files := map[string]string{
		filepath.Join(s.home, "prompt.md"):   expand(spec.Prompt, vars),
		filepath.Join(s.home, "continue.md"): expand(spec.Continue, vars),
		gitconfig:                            gitConfig(s.base, spec.Rewrites),
	}
	for _, f := range spec.Files {
		files[expand(f.Path, vars)] = expand(f.Content, vars)
	}
	for path, content := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			return nil, err
		}
	}
	for name, status := range map[string]string{"task-done": "done", "task-giveup": "gave_up"} {
		script := strings.NewReplacer("@SELF@", s.self, "@STATUS@", status, "@GATEWAY@", s.base).Replace(taskCommand)
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			return nil, err
		}
	}

	s.env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+gitconfig,
		"GIT_TERMINAL_PROMPT=0",
		"NO_PROXY=127.0.0.1,localhost",
		"no_proxy=127.0.0.1,localhost",
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
	)
	for name, value := range vars {
		if name != "HOME" {
			s.env = append(s.env, name+"="+value)
		}
	}
	if spec.Proxy {
		for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
			s.env = append(s.env, name+"="+s.base)
		}
	}
	for name, value := range spec.Env {
		s.env = append(s.env, name+"="+expand(value, vars))
	}

	if err := os.MkdirAll(spec.Workdir, 0o755); err != nil {
		return nil, fmt.Errorf("the work directory %s: %w", spec.Workdir, err)
	}
	for _, c := range spec.Checkouts {
		if err := s.checkout(ctx, spec, c); err != nil {
			return nil, err
		}
	}
	return vars, nil
}

// gitConfig is the global git config of the sandbox. Each rewrite rule leads an outside URL to the gateway, so a submodule URL and the origin of a checkout work with no network.
func gitConfig(gateway string, rewrites []gateway.Rewrite) string {
	var b strings.Builder
	b.WriteString("[user]\n\tname = " + agentName + "\n\temail = " + agentEmail + "\n[safe]\n\tdirectory = *\n[push]\n\tautoSetupRemote = true\n")
	byRepo := map[string][]string{}
	var order []string
	for _, rw := range rewrites {
		if _, ok := byRepo[rw.Repo]; !ok {
			order = append(order, rw.Repo)
		}
		byRepo[rw.Repo] = append(byRepo[rw.Repo], rw.URL)
	}
	for _, repo := range order {
		b.WriteString("[url " + strconv.Quote(gateway+"/git/"+repo+".git") + "]\n")
		for _, url := range byRepo[repo] {
			b.WriteString("\tinsteadOf = " + strconv.Quote(url) + "\n")
		}
	}
	return b.String()
}

// checkout clones one repository of the workspace on the task branch, with its submodules.
//
// The clone reads the gateway path. A clone of an upstream that is a local path would skip the rewrite rules when that path exists. The origin then becomes the upstream, so relative submodule URLs resolve as they do outside.
func (s *session) checkout(ctx context.Context, spec gateway.Spec, c gateway.Checkout) error {
	dir := filepath.Join(spec.Workdir, c.Repo)
	args := []string{"clone", "--quiet", "--branch", spec.Branch}
	if c.Depth > 0 {
		args = append(args, "--depth", strconv.Itoa(c.Depth))
	}
	if _, err := s.git(ctx, spec.Workdir, append(args, s.base+"/git/"+c.Repo+".git", dir)...); err != nil {
		return err
	}
	targets := map[string]string{}
	for _, rw := range spec.Rewrites {
		targets[rw.URL] = s.base + "/git/" + rw.Repo + ".git"
	}
	if err := s.localConfig(ctx, dir, targets); err != nil {
		return err
	}
	if c.URL != "" {
		if _, err := s.git(ctx, dir, "config", "remote.origin.url", c.URL); err != nil {
			return err
		}
	}
	return s.submodules(ctx, dir, targets)
}

// localConfig writes the identity and the rewrite rules into the config of one repository.
//
// An agent can run git with an environment that lacks GIT_CONFIG_GLOBAL. Without these rules, that git reads the origin as the real upstream.
func (s *session) localConfig(ctx context.Context, dir string, targets map[string]string) error {
	settings := [][]string{
		{"user.name", agentName},
		{"user.email", agentEmail},
		{"push.autoSetupRemote", "true"},
	}
	for _, url := range slices.Sorted(maps.Keys(targets)) {
		settings = append(settings, []string{"--add", "url." + targets[url] + ".insteadOf", url})
	}
	for _, setting := range settings {
		if _, err := s.git(ctx, dir, append([]string{"config"}, setting...)...); err != nil {
			return err
		}
	}
	return nil
}

// submodules checks out the submodules of one checkout, and then theirs. Each submodule clones from the gateway path of its store repository. Its origin then becomes the URL that git resolved, so a submodule inside it resolves as it does outside.
//
// The submodules keep their whole history, also in a shallow checkout. A shallow fetch of a submodule asks for a commit by id, and the store refuses that.
func (s *session) submodules(ctx context.Context, dir string, targets map[string]string) error {
	if _, err := os.Stat(filepath.Join(dir, ".gitmodules")); err != nil {
		return nil
	}
	paths, err := s.git(ctx, dir, "config", "--file", ".gitmodules", "--get-regexp", `^submodule\..*\.path$`)
	if err != nil {
		return nil
	}
	if _, err := s.git(ctx, dir, "submodule", "init"); err != nil {
		return err
	}
	type module struct{ path, url string }
	var modules []module
	for line := range strings.SplitSeq(paths, "\n") {
		key, path, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(key, "submodule."), ".path")
		url, err := s.git(ctx, dir, "config", "--local", "submodule."+name+".url")
		if err != nil {
			return err
		}
		target, ok := targets[url]
		if !ok {
			return fmt.Errorf("the submodule %s of %s has the url %s, and the store serves no repository for it", name, dir, url)
		}
		if _, err := s.git(ctx, dir, "config", "submodule."+name+".url", target); err != nil {
			return err
		}
		modules = append(modules, module{path: filepath.Join(dir, path), url: url})
	}
	if _, err := s.git(ctx, dir, "submodule", "--quiet", "update"); err != nil {
		return err
	}
	for _, m := range modules {
		if err := s.localConfig(ctx, m.path, targets); err != nil {
			return err
		}
		if _, err := s.git(ctx, m.path, "config", "remote.origin.url", m.url); err != nil {
			return err
		}
		if err := s.submodules(ctx, m.path, targets); err != nil {
			return err
		}
	}
	return nil
}

// agent runs one iteration and returns the exit code of the agent.
func (s *session) agent(ctx context.Context, dir, command string, vars map[string]string, prompt string, iteration int) int {
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", expand(command, vars))
	cmd.Dir = dir
	cmd.Env = append(append([]string(nil), s.env...), "ATQ_PROMPT_FILE="+prompt, "ATQ_ITERATION="+strconv.Itoa(iteration))
	cmd.Stdout, cmd.Stderr = s.out, s.out
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit):
		return exit.ExitCode()
	}
	fmt.Fprintf(s.out, "atq shim: cannot run the agent: %v\n", err)
	return 127
}
