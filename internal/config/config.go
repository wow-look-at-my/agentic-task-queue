// Package config loads and checks the daemon configuration document.
package config

import "time"

// GatewayAddr is the address the shim listens on inside a sandbox.
const GatewayAddr = "127.0.0.1:4170"

// BranchPrefix starts the name of each task branch.
const BranchPrefix = "atq/"

// Config is the whole configuration document.
type Config struct {
	// StateDir holds the queue file, the store repositories and the transcripts.
	StateDir  string
	API       API
	Sandbox   Sandbox
	Limits    Limits
	Providers []Provider
	Repos     []Repo
	Agents    []Agent
	// Egress lists the hosts a sandbox can reach through the proxy. Empty means none.
	Egress  []string
	Sources []Source
	// OnFinish holds one command per entry. Each runs on the host after a task ends.
	OnFinish [][]string
}

// API configures the HTTP listener for people and other services.
type API struct {
	Listen string
	// Token is the bearer token. A listener that is not loopback needs one.
	Token string
}

// Sandbox configures how the daemon makes containers.
type Sandbox struct {
	// Docker is the docker client program.
	Docker string
	// ShimBinary is the daemon binary copied into each container. Empty means the running binary.
	ShimBinary string
	// DockerArgs are more arguments for docker create.
	DockerArgs []string
}

// Limits bounds one task run. A zero value means no limit of that kind.
type Limits struct {
	Wall        time.Duration
	Iterations  int
	LLMRequests int
	Tokens      int64
}

// Provider is one model API the sandbox reaches through the gateway.
type Provider struct {
	Name     string
	Upstream string
	// Headers replace the same headers of the agent request. The credentials live here.
	Headers []Header
}

// Header is one HTTP header.
type Header struct {
	Name  string
	Value string
}

// Repo is one repository the daemon mirrors into its store.
type Repo struct {
	Name string
	// Upstream is the URL or path the daemon fetches from. Empty means the store copy is the origin.
	Upstream string
	// Base is the branch a task branch starts from.
	Base string
	// Depth limits the history of the clone in a sandbox to this many commits. Zero means the whole history.
	Depth int
}

// MirrorPrefix starts the store name of a submodule that no <repo> names. The daemon makes such a mirror itself.
const MirrorPrefix = "sub-"

// Agent is one way to run a coding agent in a container.
type Agent struct {
	Name     string
	Image    string
	Default  bool
	Platform string
	Workdir  string
	Env      []Header
	Files    []File
	// Run is the shell command for the first iteration.
	Run string
	// Continue is the shell command for each later iteration. Empty means Run again.
	Continue string
}

// File is a file the shim writes before the agent starts.
type File struct {
	Path    string
	Content string
}

// Source is one external list the daemon polls for new tasks.
type Source struct {
	Name     string
	Interval time.Duration
	// Argv is the command. It prints a JSON array of task records.
	Argv []string
	// Repo, Agent and Priority are the defaults for a record that names none.
	Repo     string
	Agent    string
	Priority int
	// OnFinish runs on the host after a task from this source ends.
	OnFinish [][]string
}

// Repo returns the repository with this name.
func (c *Config) Repo(name string) (Repo, bool) {
	for _, r := range c.Repos {
		if r.Name == name {
			return r, true
		}
	}
	return Repo{}, false
}

// Agent returns the agent with this name. An empty name selects the default agent.
func (c *Config) Agent(name string) (Agent, bool) {
	for _, a := range c.Agents {
		if (name == "" && a.Default) || (name != "" && a.Name == name) {
			return a, true
		}
	}
	return Agent{}, false
}

// Provider returns the provider with this name.
func (c *Config) Provider(name string) (Provider, bool) {
	for _, p := range c.Providers {
		if p.Name == name {
			return p, true
		}
	}
	return Provider{}, false
}

// Source returns the source with this name.
func (c *Config) Source(name string) (Source, bool) {
	for _, s := range c.Sources {
		if s.Name == name {
			return s, true
		}
	}
	return Source{}, false
}
