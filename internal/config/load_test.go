package config

import _ "embed"

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func env(values map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		v, ok := values[name]
		return v, ok
	}
}

var fullEnv = map[string]string{
	"ATQ_HOME":         "/srv/atq",
	"ATQ_TOKEN":        "secret-token",
	"DEEPSEEK_API_KEY": "sk-real",
}

func TestParseFullDocument(t *testing.T) {
	data, err := os.ReadFile("testdata/full.xml")
	require.NoError(t, err)
	cfg, err := Parse(data, env(fullEnv))
	require.NoError(t, err)

	assert.Equal(t, "/srv/atq/state", cfg.StateDir)
	assert.Equal(t, API{Listen: "0.0.0.0:7070", Token: "secret-token"}, cfg.API)
	assert.Equal(t, Sandbox{Docker: "podman", ShimBinary: "/srv/atq/shim", DockerArgs: []string{"--memory=4g", "--cpus=2"}}, cfg.Sandbox)
	assert.Equal(t, Limits{Wall: 90 * time.Minute, Iterations: 3, LLMRequests: 0, Tokens: 2_000_000}, cfg.Limits)

	require.Len(t, cfg.Providers, 2)
	assert.Equal(t, Provider{
		Name:     "deepseek",
		Upstream: "https://api.deepseek.com",
		Headers:  []Header{{Name: "Authorization", Value: "Bearer sk-real"}, {Name: "X-Extra", Value: "plain"}},
	}, cfg.Providers[0])
	assert.Equal(t, "http://127.0.0.1:8080", cfg.Providers[1].Upstream)

	assert.Equal(t, []Repo{
		{Name: "api-cli", Upstream: "https://github.com/wow-look-at-my/api-cli.git", Base: "master", Depth: 50},
		{Name: "scratch"},
	}, cfg.Repos)

	require.Len(t, cfg.Agents, 2)
	slh := cfg.Agents[0]
	assert.Equal(t, "slh", slh.Name)
	assert.Equal(t, "atq-agent:latest", slh.Image)
	assert.True(t, slh.Default)
	assert.Equal(t, "linux/amd64", slh.Platform)
	assert.Equal(t, "/src", slh.Workdir)
	assert.Equal(t, []Header{{Name: "FOO", Value: "bar"}}, slh.Env)
	assert.Equal(t, []File{{Path: "/home/agent/config.xml", Content: testParseFullDocumentXml}}, slh.Files)
	assert.Equal(t, `slh -p "$(cat "$ATQ_PROMPT_FILE")"`, slh.Run)
	assert.Equal(t, "slh -c \\\n\t-p \"$(cat \"$ATQ_PROMPT_FILE\")\"", slh.Continue)
	other := cfg.Agents[1]
	assert.False(t, other.Default)
	assert.Equal(t, "/work", other.Workdir)
	assert.Equal(t, "other-agent", other.Run)
	assert.Empty(t, other.Continue)

	assert.Equal(t, []string{"proxy.golang.org", "*.npmjs.org"}, cfg.Egress)
	assert.Equal(t, []Source{{
		Name:     "jira",
		Interval: 5 * time.Minute,
		Argv:     []string{"api-cli", "--config", "jira.xml"},
		Repo:     "api-cli",
		Agent:    "other",
		Priority: -2,
		OnFinish: [][]string{{"notify", "jira"}},
	}}, cfg.Sources)
	assert.Equal(t, [][]string{{"notify-send", "task finished"}, {"true"}}, cfg.OnFinish)
}

func TestLookups(t *testing.T) {
	data, err := os.ReadFile("testdata/full.xml")
	require.NoError(t, err)
	cfg, err := Parse(data, env(fullEnv))
	require.NoError(t, err)

	repo, ok := cfg.Repo("scratch")
	assert.True(t, ok)
	assert.Equal(t, "scratch", repo.Name)
	_, ok = cfg.Repo("missing")
	assert.False(t, ok)

	agent, ok := cfg.Agent("")
	assert.True(t, ok)
	assert.Equal(t, "slh", agent.Name, "an empty name selects the default agent")
	agent, ok = cfg.Agent("other")
	assert.True(t, ok)
	assert.Equal(t, "other", agent.Name)
	_, ok = cfg.Agent("missing")
	assert.False(t, ok)

	provider, ok := cfg.Provider("local")
	assert.True(t, ok)
	assert.Equal(t, "local", provider.Name)
	_, ok = cfg.Provider("missing")
	assert.False(t, ok)

	source, ok := cfg.Source("jira")
	assert.True(t, ok)
	assert.Equal(t, "jira", source.Name)
	_, ok = cfg.Source("missing")
	assert.False(t, ok)
}

const minimal = `<atq><agent name="a" image="img"><run>go</run></agent></atq>`

func TestDefaults(t *testing.T) {
	cfg, err := Parse([]byte(minimal), env(map[string]string{"HOME": "/home/me"}))
	require.NoError(t, err)
	assert.Equal(t, "/home/me/.local/state/agentic-task-queue", cfg.StateDir)
	assert.Equal(t, "127.0.0.1:7070", cfg.API.Listen)
	assert.Equal(t, "docker", cfg.Sandbox.Docker)
	assert.Equal(t, Limits{Wall: time.Hour, Iterations: 5, LLMRequests: 400}, cfg.Limits)
	assert.True(t, cfg.Agents[0].Default, "a single agent is the default")

	cfg, err = Parse([]byte(minimal), env(map[string]string{"HOME": "/home/me", "XDG_STATE_HOME": "/state"}))
	require.NoError(t, err)
	assert.Equal(t, "/state/agentic-task-queue", cfg.StateDir)

	_, err = Parse([]byte(minimal), env(nil))
	require.ErrorContains(t, err, "neither XDG_STATE_HOME nor HOME")
}

// doc wraps fragments in a document that has a state directory.
func doc(body string) string {
	return `<atq><state dir="/s"/>` + body + `</atq>`
}

const agent = `<agent name="a" image="img"><run>go</run></agent>`

func TestParseErrors(t *testing.T) {
	cases := []struct {
		name string
		doc  string
		want string
	}{
		{"not xml", `<atq`, "not well-formed"},
		{"empty", ``, "no root element"},
		{"wrong root", `<queue/>`, "must be <atq>"},
		{"unknown element", doc(agent + `<bogus/>`), "unknown element <bogus>"},
		{"unknown attribute", doc(`<agent name="a" image="img" colour="red"><run>go</run></agent>`), `unknown attribute "colour"`},
		{"stray text", doc(agent + `words`), "unexpected text"},
		{"repeated state", `<atq><state dir="/a"/><state dir="/b"/>` + agent + `</atq>`, "<state> appears 2 times"},
		{"empty state dir", `<atq><state dir=""/>` + agent + `</atq>`, `attribute "dir" is required`},
		{"state unknown attribute", `<atq><state dir="/a" x="1"/>` + agent + `</atq>`, `unknown attribute "x"`},
		{"unset variable", `<atq><state dir="${env:NOPE}"/>` + agent + `</atq>`, "environment variable NOPE is not set"},
		{"no agent", doc(``), "at least one <agent>"},
		{"agent without image", doc(`<agent name="a"><run>go</run></agent>`), `attribute "image" is required`},
		{"agent without run", doc(`<agent name="a" image="img"/>`), "non-empty <run> is required"},
		{"agent blank run", doc(`<agent name="a" image="img"><run> </run></agent>`), "non-empty <run> is required"},
		{"agent two runs", doc(`<agent name="a" image="img"><run>a</run><run>b</run></agent>`), "<run> appears 2 times"},
		{"agent two continues", doc(`<agent name="a" image="img"><run>a</run><continue>b</continue><continue>c</continue></agent>`), "<continue> appears 2 times"},
		{"run with child", doc(`<agent name="a" image="img"><run><b/></run></agent>`), "unknown element <b>"},
		{"bad default", doc(`<agent name="a" image="img" default="yes"><run>go</run></agent>`), "must be true or false"},
		{"relative workdir", doc(`<agent name="a" image="img" workdir="work"><run>go</run></agent>`), "must be an absolute path"},
		{"bad name", doc(`<agent name="-a" image="img"><run>go</run></agent>`), "must start with a letter or a digit"},
		{"missing name", doc(`<agent image="img"><run>go</run></agent>`), "must start with a letter or a digit"},
		{"duplicate agent", doc(agent + agent), "appears more than once"},
		{"no default", doc(agent + `<agent name="b" image="img"><run>go</run></agent>`), "0 agents say default"},
		{"two defaults", doc(`<agent name="a" image="i" default="true"><run>go</run></agent><agent name="b" image="i" default="true"><run>go</run></agent>`), "2 agents say default"},
		{"env without name", doc(`<agent name="a" image="img"><env>v</env><run>go</run></agent>`), `attribute "name" is required`},
		{"env unknown attribute", doc(`<agent name="a" image="img"><env name="A" x="1">v</env><run>go</run></agent>`), `unknown attribute "x"`},
		{"secret in env", doc(`<agent name="a" image="img"><env name="K">${env:KEY}</env><run>go</run></agent>`), "is not expanded here"},
		{"secret in file", doc(`<agent name="a" image="img"><file path="/f">${env:KEY}</file><run>go</run></agent>`), "is not expanded here"},
		{"secret in run", doc(`<agent name="a" image="img"><run>echo ${env:KEY}</run></agent>`), "is not expanded here"},
		{"file without path", doc(`<agent name="a" image="img"><file>x</file><run>go</run></agent>`), `attribute "path" is required`},
		{"file relative path", doc(`<agent name="a" image="img"><file path="f">x</file><run>go</run></agent>`), "must be an absolute path"},
		{"file unknown attribute", doc(`<agent name="a" image="img"><file path="/f" mode="7">x</file><run>go</run></agent>`), `unknown attribute "mode"`},
		{"provider without upstream", doc(agent + `<provider name="p"/>`), `attribute "upstream" is required`},
		{"provider bad upstream", doc(agent + `<provider name="p" upstream="ftp://x"/>`), "must be an http or https URL"},
		{"provider unknown child", doc(agent + `<provider name="p" upstream="https://x"><key/></provider>`), "unknown element <key>"},
		{"header without name", doc(agent + `<provider name="p" upstream="https://x"><header>v</header></provider>`), `attribute "name" is required`},
		{"header unknown attribute", doc(agent + `<provider name="p" upstream="https://x"><header name="A" b="c">v</header></provider>`), `unknown attribute "b"`},
		{"header unset variable", doc(agent + `<provider name="p" upstream="https://x"><header name="A">${env:NOPE}</header></provider>`), "NOPE is not set"},
		{"duplicate provider", doc(agent + `<provider name="p" upstream="https://x"/><provider name="p" upstream="https://y"/>`), "appears more than once"},
		{"repo unknown attribute", doc(agent + `<repo name="r" url="x"/>`), `unknown attribute "url"`},
		{"repo bad name", doc(agent + `<repo name="a/b"/>`), "must start with a letter or a digit"},
		{"repo mirror name", doc(agent + `<repo name="sub-x"/>`), "kept for the mirrors of submodules"},
		{"repo bad depth", doc(agent + `<repo name="r" depth="-1"/>`), "must be a whole number of commits"},
		{"repo word depth", doc(agent + `<repo name="r" depth="all"/>`), "must be a whole number of commits"},
		{"secret in repo", doc(agent + `<repo name="r" upstream="https://${env:TOKEN}@host/r.git"/>`), "is not expanded here"},
		{"bad wall", doc(agent + `<limits wall="soon"/>`), "is not a duration"},
		{"negative wall", doc(agent + `<limits wall="-1m"/>`), "must not be negative"},
		{"bad iterations", doc(agent + `<limits iterations="many"/>`), "is not an integer"},
		{"negative requests", doc(agent + `<limits llm-requests="-1"/>`), "must not be negative"},
		{"bad tokens", doc(agent + `<limits tokens="1.5"/>`), "is not an integer"},
		{"limits unknown attribute", doc(agent + `<limits hours="1"/>`), `unknown attribute "hours"`},
		{"two limits", doc(agent + `<limits/><limits/>`), "<limits> appears 2 times"},
		{"bad listen", doc(agent + `<api listen="nope"/>`), "is not host:port"},
		{"public without token", doc(agent + `<api listen="0.0.0.0:7070"/>`), "token is required"},
		{"public name without token", doc(agent + `<api listen="example.org:7070"/>`), "token is required"},
		{"api unknown attribute", doc(agent + `<api port="1"/>`), `unknown attribute "port"`},
		{"two apis", doc(agent + `<api/><api/>`), "<api> appears 2 times"},
		{"api unset token", doc(agent + `<api token="${env:NOPE}"/>`), "NOPE is not set"},
		{"sandbox unknown child", doc(agent + `<sandbox><arg/></sandbox>`), "unknown element <arg>"},
		{"two sandboxes", doc(agent + `<sandbox/><sandbox/>`), "<sandbox> appears 2 times"},
		{"sandbox unset variable", doc(agent + `<sandbox shim-binary="${env:NOPE}"/>`), "NOPE is not set"},
		{"docker-arg attribute", doc(agent + `<sandbox><docker-arg x="1">a</docker-arg></sandbox>`), `unknown attribute "x"`},
		{"secret in docker-arg", doc(agent + `<sandbox><docker-arg>-e=K=${env:K}</docker-arg></sandbox>`), "is not expanded here"},
		{"network in docker-arg", doc(agent + `<sandbox><docker-arg>--network=host</docker-arg></sandbox>`), "changes the network of the sandbox"},
		{"network as two docker-args", doc(agent + `<sandbox><docker-arg>--network</docker-arg><docker-arg>bridge</docker-arg></sandbox>`), "changes the network of the sandbox"},
		{"net in docker-arg", doc(agent + `<sandbox><docker-arg> --net=host </docker-arg></sandbox>`), "changes the network of the sandbox"},
		{"file secret in run", doc(`<agent name="a" image="img"><run>echo ${file:/etc/key}</run></agent>`), "${file:...} is not expanded here"},
		{"file secret missing", doc(agent + `<api token="${file:/nonexistent/atq-key}"/>`), "${file:/nonexistent/atq-key}: open"},
		{"file secret relative", doc(agent + `<api token="${file:key}"/>`), "must be an absolute path, or start with ~/"},
		{"egress bad host", doc(agent + `<egress><allow host="https://x.org"/></egress>`), "must be a lower-case host name"},
		{"egress upper case", doc(agent + `<egress><allow host="X.org"/></egress>`), "must be a lower-case host name"},
		{"egress with port", doc(agent + `<egress><allow host="x.org:443"/></egress>`), "must be a lower-case host name"},
		{"egress empty host", doc(agent + `<egress><allow host=""/></egress>`), `attribute "host" is required`},
		{"egress unknown child", doc(agent + `<egress><deny host="x"/></egress>`), "unknown element <deny>"},
		{"egress unknown attribute", doc(agent + `<egress><allow host="x.org" port="1"/></egress>`), `unknown attribute "port"`},
		{"two egress", doc(agent + `<egress/><egress/>`), "<egress> appears 2 times"},
		{"source without interval", doc(agent + `<source name="s"><argv>x</argv></source>`), `attribute "interval" is required`},
		{"source bad interval", doc(agent + `<source name="s" interval="x"><argv>x</argv></source>`), "is not a duration"},
		{"source short interval", doc(agent + `<source name="s" interval="5s"><argv>x</argv></source>`), "the minimum is 10s"},
		{"source without argv", doc(agent + `<source name="s" interval="1m"/>`), "at least one <argv>"},
		{"source bad priority", doc(agent + `<source name="s" interval="1m" priority="high"><argv>x</argv></source>`), "is not an integer"},
		{"source unknown repo", doc(agent + `<source name="s" interval="1m" repo="nope"><argv>x</argv></source>`), `repo="nope" names no <repo>`},
		{"source unknown agent", doc(agent + `<source name="s" interval="1m" agent="nope"><argv>x</argv></source>`), `agent="nope" names no <agent>`},
		{"source unknown attribute", doc(agent + `<source name="s" interval="1m" every="1"><argv>x</argv></source>`), `unknown attribute "every"`},
		{"source bad name", doc(agent + `<source name="" interval="1m"><argv>x</argv></source>`), "must start with a letter or a digit"},
		{"argv with attribute", doc(agent + `<source name="s" interval="1m"><argv x="1">x</argv></source>`), `unknown attribute "x"`},
		{"source hook without argv", doc(agent + `<source name="s" interval="1m"><argv>x</argv><on-finish/></source>`), "at least one <argv>"},
		{"hook without argv", doc(agent + `<on-finish/>`), "at least one <argv>"},
		{"hook unknown child", doc(agent + `<on-finish><run>x</run></on-finish>`), "unknown element <run>"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Parse([]byte(c.doc), env(map[string]string{"HOME": "/h"}))
			require.ErrorContains(t, err, c.want)
		})
	}
}

func TestSecretFromAFile(t *testing.T) {
	home := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(home, "key"), []byte("  sk-file\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(home, "empty"), []byte("\n"), 0o600))
	header := func(value string) string {
		return doc(`<agent name="a" image="img"><run>go</run></agent><provider name="p" upstream="https://x"><header name="Authorization">` + value + `</header></provider>`)
	}
	for _, ref := range []string{"${file:~/key}", "${file:" + filepath.Join(home, "key") + "}"} {
		cfg, err := Parse([]byte(header("Bearer "+ref)), env(map[string]string{"HOME": home}))
		require.NoError(t, err, ref)
		assert.Equal(t, "Bearer sk-file", cfg.Providers[0].Headers[0].Value, ref)
	}
	_, err := Parse([]byte(header("${file:~/empty}")), env(map[string]string{"HOME": home}))
	require.ErrorContains(t, err, "the file is empty")
	_, err = Parse([]byte(header("${file:~/key}")), env(nil))
	require.ErrorContains(t, err, "HOME is not set")
}

func TestFilePathPlaceholders(t *testing.T) {
	for _, path := range []string{"/etc/agent.conf", "${ATQ_HOME}/agent.xml", "${HOME}/.config/agent/config.xml"} {
		cfg, err := Parse([]byte(doc(`<agent name="a" image="img"><file path="`+path+`">x</file><run>go</run></agent>`)), env(nil))
		require.NoError(t, err, path)
		assert.Equal(t, path, cfg.Agents[0].Files[0].Path)
	}
}

// The example config at the root of the repository must stay a config that the daemon accepts.
func TestExampleConfig(t *testing.T) {
	data, err := os.ReadFile("../../config.example.xml")
	require.NoError(t, err)
	cfg, err := Parse(data, env(map[string]string{"HOME": "/home/me", "DEEPSEEK_API_KEY": "sk-real"}))
	require.NoError(t, err)

	assert.Equal(t, "/home/me/.local/state/agentic-task-queue", cfg.StateDir)
	provider, ok := cfg.Provider("deepseek")
	require.True(t, ok)
	assert.Equal(t, []Header{{Name: "Authorization", Value: "Bearer sk-real"}}, provider.Headers)

	agent, ok := cfg.Agent("")
	require.True(t, ok)
	assert.Equal(t, "slh", agent.Name)
	require.Len(t, agent.Files, 1)
	assert.Equal(t, "${ATQ_HOME}/slh.xml", agent.Files[0].Path)
	assert.True(t, strings.HasPrefix(agent.Files[0].Content, "<?xml"), "the XML declaration must be the first bytes of the file")
	assert.Contains(t, agent.Files[0].Content, "<base-url>${ATQ_GATEWAY}/llm/deepseek/v1</base-url>")
	assert.NotContains(t, agent.Files[0].Content, "sk-real")
	assert.Contains(t, agent.Continue, " -c ")
	assert.Empty(t, cfg.Egress)
	assert.Empty(t, cfg.Sources)
}

func TestLoopbackNeedsNoToken(t *testing.T) {
	for _, listen := range []string{"127.0.0.1:1", "localhost:1", "[::1]:1"} {
		_, err := Parse([]byte(doc(agent+`<api listen="`+listen+`"/>`)), env(nil))
		require.NoError(t, err, listen)
	}
}

func TestBlock(t *testing.T) {
	n := &node{text: "\n\t\tfirst\n\n\t\t\tsecond\n\t\t  \n\t\tthird\n\t"}
	assert.Equal(t, "first\n\n\tsecond\n\nthird", n.block())
	assert.Equal(t, "one line", (&node{text: "one line"}).block())
	assert.Empty(t, (&node{text: "\n\t\n"}).block())
}

func TestLoad(t *testing.T) {
	t.Setenv("HOME", "/home/me")
	t.Setenv("XDG_STATE_HOME", "")
	path := filepath.Join(t.TempDir(), "config.xml")
	require.NoError(t, os.WriteFile(path, []byte(minimal), 0o644))
	cfg, err := Load(path)
	require.NoError(t, err)
	assert.Equal(t, "a", cfg.Agents[0].Name)

	require.NoError(t, os.WriteFile(path, []byte(`<nope/>`), 0o644))
	_, err = Load(path)
	require.ErrorContains(t, err, path, "a parse error names the file")

	missing := filepath.Join(t.TempDir(), "missing.xml")
	_, err = Load(missing)
	require.ErrorContains(t, err, "pass --config, or create "+missing)
}

func TestDefaultPath(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/cfg")
	assert.Equal(t, "/cfg/agentic-task-queue/config.xml", DefaultPath())
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "/home/me")
	assert.True(t, strings.HasSuffix(DefaultPath(), "/home/me/.config/agentic-task-queue/config.xml"))
}

//go:embed testdata/test-parse-full-document.xml
var testParseFullDocumentXml string
