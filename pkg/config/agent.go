package config

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/podcd/podcd/pkg/secrets"
)

// The struct tags are the single source for agent.yaml: yaml is the key, doc
// the rendered comment, example a commented sample for unset optional sections.

// RepositorySpec is one Git repository the agent pulls.
type RepositorySpec struct {
	Name     string    `yaml:"name,omitempty" default:"infrastructure" doc:"A short name for this repository; it appears in logs and status."`
	URL      string    `yaml:"url" doc:"Where to fetch from: https://, ssh (git@host:path) or a local path."`
	Revision string    `yaml:"revision" doc:"A branch, a tag or a commit. A tag or commit pins the host."`
	Path     string    `yaml:"path,omitempty" doc:"Read only this subdirectory of the repository."`
	Values   []string  `yaml:"values,omitempty" doc:"Values file(s), relative to this repository's tree (path, if set), for {{ .Values }} templating of *.tpl files - a host-local fallback beneath what Host, Group and Environment documents declare. Repeated files merge, later ones winning per key."`
	Insecure bool      `yaml:"insecure,omitempty" doc:"Disable host key / TLS verification. Visible here on purpose, rather than an environment variable nobody sees."`
	Auth     *RepoAuth `yaml:"auth,omitempty" doc:"A private repository needs a read credential. The token is a secret reference (env: or file:), never a literal in this file; it is resolved on every fetch. GitLab deploy tokens have their own username."`
}

// RepoAuth is a repository's read credential. The token must be a secret
// reference (env:NAME, file:path), resolved on every fetch.
type RepoAuth struct {
	Username          string `yaml:"username,omitempty" example:"gitlab+deploy-token-42" doc:"Username for HTTPS. Needed for GitLab deploy tokens; access tokens work with the default (x-access-token on github.com, oauth2 elsewhere)."`
	Token             string `yaml:"token,omitempty" example:"env:GITOPS_TOKEN" doc:"A secret reference to the token, resolved at fetch time."`
	SSHKeyPath        string `yaml:"sshKeyPath,omitempty" example:"~/.ssh/deploy_key" doc:"Instead of a token: a private key on this host, used with IdentitiesOnly."`
	SSHKnownHostsPath string `yaml:"sshKnownHostsPath,omitempty" example:"~/.ssh/known_hosts" doc:"Overrides ~/.ssh/known_hosts for host key checks."`
}

// RegistryAuth is a container registry the agent logs in to before it pulls:
// username and password (a secret reference), or a Secret in Git.
type RegistryAuth struct {
	Server    string `yaml:"server" example:"registry.example.com"`
	Username  string `yaml:"username,omitempty" example:"robot-pull"`
	Password  string `yaml:"password,omitempty" example:"env:REGISTRY_PASSWORD"`
	SecretRef string `yaml:"secretRef,omitempty"`
}

// AgentConfig is the host-local agent configuration.
type AgentConfig struct {
	Host string `yaml:"host,omitempty" doc:"Which Host document this machine is. Empty means the system hostname (with any domain stripped). PODCD_HOST in the environment overrides both."`

	Interval         time.Duration `yaml:"interval,omitempty" doc:"How often to pull and reconcile."`
	Jitter           time.Duration `yaml:"jitter,omitempty" doc:"Random extra delay on top of interval, so a fleet does not hit Git in lockstep."`
	RetryInterval    time.Duration `yaml:"retryInterval,omitempty" doc:"Wait after a failed reconcile; doubles on each further failure."`
	MaxRetryInterval time.Duration `yaml:"maxRetryInterval,omitempty" doc:"Cap for the retry backoff."`
	ImagePrune       time.Duration `yaml:"imagePrune,omitempty" doc:"How often to remove images no container uses, after a successful reconcile. 0s (the default) disables it. It covers every unused image of the agent user (podman) or the whole daemon (docker), not only podcd's."`

	Runtime string `yaml:"runtime,omitempty" doc:"Container runtime: podman (rootless, via Quadlet) or docker (via Compose)."`

	Repository RepositorySpec `yaml:"repository" doc:"The Git repository this host reconciles against."`

	Registries []RegistryAuth `yaml:"registries,omitempty" doc:"Container registries to log in to before applying: server (host[:port]) with username (a literal or a secret reference) and password (a secret reference), or with secretRef, the name of a Secret the agent provisions - an ExternalSecret target, typically fetched from Vault, or a plain Secret in Git - holding a .dockerconfigjson or username and password keys. Pods add their own through imagePullSecrets. The agent runs podman login (docker login) with the password on stdin, again whenever the credentials change. Rootless podman keeps the login in $XDG_RUNTIME_DIR, which a reboot clears; the restarted agent logs in again. Docker writes it to ~/.docker/config.json."`

	StateDir   string `yaml:"stateDir,omitempty" doc:"Where the agent keeps checkouts, played manifests and state.json."`
	UnitDir    string `yaml:"unitDir,omitempty" doc:"Where Quadlet units are written. Must be a directory systemd --user reads."`
	SecretsDir string `yaml:"secretsDir,omitempty" doc:"Root for relative file: secret references, and the only place file: references written in Git may read."`
	EnvFile    string `yaml:"envFile" doc:"KEY=value file read for env: references, and loaded by the systemd unit. Required: this file is where secrets live, so it is never guessed. Re-read on every lookup so rotation needs no restart."`

	Prune *bool `yaml:"prune,omitempty" doc:"Remove applications that Git no longer declares. On by default; leaving orphans running is its own kind of drift."`

	LogFormat string `yaml:"logFormat,omitempty" doc:"text or json."`

	MetricsEnabled bool   `yaml:"metricsEnabled,omitempty" doc:"Serve Prometheus metrics at http://<metricsAddress>/metrics. Off by default: the agent listens on no port unless asked to."`
	MetricsAddress string `yaml:"metricsAddress,omitempty" doc:"host:port the metrics are served on, when metricsEnabled."`

	// Path this config was read from, for diagnostics.
	Path string `yaml:"-"`
}

// DefaultAgentConfig returns the configuration used when nothing is set.
func DefaultAgentConfig() AgentConfig {
	prune := true
	return AgentConfig{
		Interval:         60 * time.Second,
		Jitter:           10 * time.Second,
		RetryInterval:    15 * time.Second,
		MaxRetryInterval: 10 * time.Minute,
		Runtime:          "podman",
		StateDir:         defaultStateDir(),
		UnitDir:          defaultUnitDir(),
		SecretsDir:       "",
		Prune:            &prune,
		LogFormat:        "text",
		MetricsAddress:   "127.0.0.1:9464",
	}
}

// PruneEnabled reports whether orphaned applications should be removed.
func (c AgentConfig) PruneEnabled() bool { return c.Prune == nil || *c.Prune }

// ReposDir is where repository checkouts live.
func (c AgentConfig) ReposDir() string { return filepath.Join(c.StateDir, "repos") }

// LockPath is the reconcile lock, so two agents (or an agent and a human running `podcd reconcile`) never apply at the same time.
func (c AgentConfig) LockPath() string { return filepath.Join(c.StateDir, "reconcile.lock") }

// StatePath is the local metadata file.
func (c AgentConfig) StatePath() string { return filepath.Join(c.StateDir, "state.json") }

// KubeDir holds the played manifests referenced by .kube units.
func (c AgentConfig) KubeDir() string { return filepath.Join(c.StateDir, "kube") }

// DockerDir holds the docker runtime's records and Compose projects.
func (c AgentConfig) DockerDir() string { return filepath.Join(c.StateDir, "docker") }

// LoadAgentConfig reads the agent configuration from path, applying defaults.
func LoadAgentConfig(path string) (AgentConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return DefaultAgentConfig(), fmt.Errorf("reading agent config %s: %w", path, err)
	}
	cfg, err := ParseAgentConfig(data)
	if err != nil {
		return cfg, fmt.Errorf("agent config %s: %w", path, err)
	}
	cfg.Path = path
	return cfg, nil
}

// EnvFileBeside is the default envFile `podcd config create` writes: agent.env beside the config.
func EnvFileBeside(configPath string) string {
	if abs, err := filepath.Abs(configPath); err == nil {
		configPath = abs
	}
	return filepath.Join(filepath.Dir(configPath), "agent.env")
}

// ParseAgentConfig decodes, defaults and validates one configuration document.
func ParseAgentConfig(data []byte) (AgentConfig, error) {
	cfg := DefaultAgentConfig()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return cfg, err
	}
	cfg.applyDefaults()
	return cfg, cfg.Validate()
}

// ConfigCandidates lists where the agent config may live, in lookup order: $PODCD_CONFIG, the user's config dir, then /etc/podcd.
func ConfigCandidates() []string {
	var candidates []string
	if p := os.Getenv("PODCD_CONFIG"); p != "" {
		candidates = append(candidates, p)
	}
	if home := userHome(); home != "" {
		candidates = append(candidates, filepath.Join(home, ".config", "podcd", "agent.yaml"))
	}
	return append(candidates, "/etc/podcd/agent.yaml")
}

// DefaultConfigPath is where `podcd config create` writes: the first candidate, whether or not it exists yet.
func DefaultConfigPath() string { return ConfigCandidates()[0] }

// FindAgentConfig returns the first configuration file that exists.
func FindAgentConfig() (string, error) {
	candidates := ConfigCandidates()
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c, nil
		}
	}
	return "", fmt.Errorf("no agent config found (looked in: %s)", strings.Join(candidates, ", "))
}

func (c *AgentConfig) applyDefaults() {
	d := DefaultAgentConfig()
	if c.Interval <= 0 {
		c.Interval = d.Interval
	}
	if c.Jitter < 0 {
		c.Jitter = 0
	}
	if c.RetryInterval <= 0 {
		c.RetryInterval = d.RetryInterval
	}
	if c.MaxRetryInterval <= 0 {
		c.MaxRetryInterval = d.MaxRetryInterval
	}
	c.Runtime = cmp.Or(c.Runtime, d.Runtime)
	c.LogFormat = cmp.Or(c.LogFormat, d.LogFormat)
	c.MetricsAddress = cmp.Or(c.MetricsAddress, d.MetricsAddress)
	c.StateDir = expandPath(cmp.Or(c.StateDir, d.StateDir))
	c.UnitDir = expandPath(cmp.Or(c.UnitDir, d.UnitDir))
	c.EnvFile = expandPath(c.EnvFile)
	c.SecretsDir = expandPath(c.SecretsDir)
	r := &c.Repository
	r.Name = cmp.Or(r.Name, "infrastructure")
	r.Revision = cmp.Or(r.Revision, "main")
	r.URL = expandPath(r.URL)
	if a := r.Auth; a != nil {
		a.SSHKeyPath = expandPath(a.SSHKeyPath)
		a.SSHKnownHostsPath = expandPath(a.SSHKnownHostsPath)
	}
}

// Validate rejects configurations that cannot work, loudly and all at once.
func (c AgentConfig) Validate() error {
	var p problems
	if c.EnvFile == "" {
		p.add("envFile is not set: name the KEY=value file holding this host's secrets (podcd config create writes agent.env beside the config)")
	}
	r := c.Repository
	if r.URL == "" {
		p.add("no repository configured (repository.url is empty): the agent has nothing to reconcile against")
	} else {
		if !validName(r.Name) {
			p.add("repository name %q must be lowercase letters, digits and dashes", r.Name)
		}
		if filepath.IsAbs(r.Path) {
			p.add("repository %q: path %q must be relative to the repository root", r.Name, r.Path)
		}
		if strings.Contains(r.Path, "..") {
			p.add("repository %q: path %q must not escape the repository", r.Name, r.Path)
		}
		for _, v := range r.Values {
			if filepath.IsAbs(v) {
				p.add("repository %q: values file %q must be relative to the repository root", r.Name, v)
			}
			if strings.Contains(v, "..") {
				p.add("repository %q: values file %q must not escape the repository", r.Name, v)
			}
		}
		if a := r.Auth; a != nil {
			if a.Token != "" && a.SSHKeyPath != "" {
				p.add("repository %q: auth has both a token and an ssh key; pick one", r.Name)
			}
			if a.Token != "" && !secrets.IsReference(a.Token) {
				p.add("repository %q: auth.token must be a secret reference such as env:GITOPS_TOKEN, not a literal (agent.yaml is not a secret store)", r.Name)
			}
			if a.Token == "" && a.SSHKeyPath == "" {
				p.add("repository %q: auth needs a token or an sshKeyPath", r.Name)
			}
		}
	}
	seen := map[string]bool{}
	for i, reg := range c.Registries {
		if err := CheckRegistryServer(reg.Server); err != nil {
			p.add("registries[%d]: %v", i, err)
		} else if seen[reg.Server] {
			p.add("registries[%d]: server %q is listed twice", i, reg.Server)
		}
		seen[reg.Server] = true
		switch {
		case reg.SecretRef != "" && (reg.Username != "" || reg.Password != ""):
			p.add("registries[%d]: has both a secretRef and a username/password; pick one", i)
		case reg.SecretRef != "":
		case reg.Username == "":
			p.add("registries[%d]: needs a username and password, or a secretRef", i)
		case !secrets.IsReference(reg.Password):
			p.add("registries[%d]: password must be a secret reference such as env:REGISTRY_PASSWORD, not a literal (agent.yaml is not a secret store)", i)
		}
	}
	if c.SecretsDir != "" {
		home, _ := os.UserHomeDir()
		for _, d := range []struct{ what, dir string }{{"the home directory", home}, {"stateDir", c.StateDir}, {"XDG_RUNTIME_DIR", os.Getenv("XDG_RUNTIME_DIR")}} {
			if d.dir != "" && pathWithin(d.dir, c.SecretsDir) {
				p.add("secretsDir %s contains %s (%s): Git's file: references read anything inside secretsDir, so point it at a directory that holds only secrets", c.SecretsDir, d.what, d.dir)
			}
		}
	}
	if c.ImagePrune < 0 {
		p.add("imagePrune %s must not be negative (0s disables it)", c.ImagePrune)
	}
	if c.Runtime != "podman" && c.Runtime != "docker" {
		p.add("runtime %q is not known (podman, docker)", c.Runtime)
	}
	if c.LogFormat != "text" && c.LogFormat != "json" {
		p.add("logFormat %q must be text or json", c.LogFormat)
	}
	if c.MetricsAddress != "" {
		if _, port, err := net.SplitHostPort(c.MetricsAddress); err != nil || port == "" {
			p.add("metricsAddress %q must be host:port, e.g. 127.0.0.1:9464", c.MetricsAddress)
		} else if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			p.add("metricsAddress %q has no valid port (0-65535)", c.MetricsAddress)
		}
	}
	return p.err()
}

// userHome is the home directory the agent's files belong in.
func userHome() string {
	if os.Getuid() == 0 {
		if name := os.Getenv("SUDO_USER"); name != "" && name != "root" {
			if u, err := user.Lookup(name); err == nil && u.HomeDir != "" {
				return u.HomeDir
			}
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return home
}

func defaultStateDir() string {
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "podcd")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "/var/lib/podcd"
	}
	return filepath.Join(home, ".local", "state", "podcd")
}

func defaultUnitDir() string {
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "containers", "systemd")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "/etc/containers/systemd"
	}
	return filepath.Join(home, ".config", "containers", "systemd")
}

// expandPath expands a leading ~ and $VARs.
func expandPath(p string) string {
	if p == "" {
		return p
	}
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, p[2:])
		}
	}
	return os.ExpandEnv(p)
}

// pathWithin reports whether path is dir or lies under it, after resolving symlinks where the paths exist.
func pathWithin(path, dir string) bool {
	resolve := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return filepath.Clean(p)
	}
	rel, err := filepath.Rel(resolve(dir), resolve(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
