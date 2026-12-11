package config

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"

	"github.com/podcd/podcd/internal/subprocess"
	"github.com/podcd/podcd/pkg/secrets"
)

// The struct tags are the single source for agent.yaml: yaml is the key, doc
// the rendered comment, example a commented sample for unset optional sections.

// RepositorySpec is one Git repository the agent pulls.
type RepositorySpec struct {
	Name     string    `yaml:"name,omitempty" default:"infrastructure" doc:"A short name for this repository. It appears in logs and status."`
	URL      string    `yaml:"url" doc:"Where podcd fetches the repository from: an https:// URL, an SSH address such as git@host:path, or a local path."`
	Revision string    `yaml:"revision" doc:"The branch, tag or commit to check out. A tag or a commit pins the host to that version."`
	Path     string    `yaml:"path,omitempty" doc:"Read only this subdirectory of the repository."`
	Values   []string  `yaml:"values,omitempty" doc:"Values files for {{ .Values }} templating of *.tpl files, relative to this repository's tree (or to path, if set). They are a host-local fallback: values that Host, Group and Environment documents declare take precedence. When several files set the same key, the later file wins."`
	Insecure bool      `yaml:"insecure,omitempty" doc:"Turns off SSH host key checking and TLS certificate verification for this repository. This setting lives here on purpose, where everyone sees it, rather than in an environment variable nobody sees."`
	Auth     *RepoAuth `yaml:"auth,omitempty" doc:"The read credential for a private repository. token and sshKey are secret references (env:, file:, or vault: with a vault block), never literals in this file. podcd resolves them on every fetch. GitLab deploy tokens need their own username."`
}

// RepoAuth is a repository's read credential. The token must be a secret
// reference (env:NAME, file:path), resolved on every fetch.
type RepoAuth struct {
	Username          string `yaml:"username,omitempty" example:"gitlab+deploy-token-42" doc:"The username for HTTPS. GitLab deploy tokens need it. Access tokens work with the default: x-access-token on github.com, oauth2 elsewhere."`
	Token             string `yaml:"token,omitempty" example:"env:GITOPS_TOKEN" doc:"A secret reference to the token. podcd resolves it at fetch time."`
	SSHKeyPath        string `yaml:"sshKeyPath,omitempty" example:"~/.ssh/deploy_key" doc:"A private key on this host, used instead of a token. podcd passes it to ssh with IdentitiesOnly, so ssh offers no other key."`
	SSHKey            string `yaml:"sshKey,omitempty" example:"vault:secret/nodes/host-a/git/private_key" doc:"A secret reference to the private key, used instead of sshKeyPath. podcd resolves it at fetch time and writes it to a private temporary file for that fetch only."`
	SSHKnownHostsPath string `yaml:"sshKnownHostsPath,omitempty" example:"~/.ssh/known_hosts" doc:"A known_hosts file that podcd uses instead of ~/.ssh/known_hosts for host key checks."`
}

// PodPolicy is the host's own say over pods from Git; nothing in Git changes it.
type PodPolicy struct {
	AllowHostPaths    []string `yaml:"allowHostPaths,omitempty" example:"[/srv, /var/log/journal]" doc:"Folders that pods may mount from. A hostPath volume must lie inside one of them. If unset, pods may mount any path. This list never opens a path that reaches the agent's own files."`
	AllowAgentPaths   []string `yaml:"allowAgentPaths,omitempty" example:"[/run/user/1001/podman/podman.sock]" doc:"Paths that reach the agent's own files but that pods may mount anyway. Write each path exactly as the pod writes it. An entry applies to every pod on this host, so to anyone who can push to Git. A pod with such a mount can take over the agent's access."`
	AllowNestedPaths  []string `yaml:"allowNestedPaths,omitempty" example:"[/srv/media/music]" doc:"Paths that pods may mount although they lie inside a folder that some pod mounts read-write. Write each path as the refusal prints it: the hostPath, joined with the subPath if the mount has one. Any pod that mounts a folder above such a path read-write can replace the path, or a link on the way to it, with a link to any file the runtime can reach: the agent user's files with podman, every file on the host with docker. The pod that mounts the path then reads that file, and writes it if its mount is read-write. An entry applies to every pod on this host, so to anyone who can push to Git."`
	AllowHostPID      bool     `yaml:"allowHostPID,omitempty" example:"true" doc:"Lets pods set hostPID. Such a pod sees every process on the host and can send signals to them."`
	AllowPrivileged   bool     `yaml:"allowPrivileged,omitempty" example:"true" doc:"Lets containers run privileged. With docker, that makes the container root on the host. With rootless podman, the container gets every device and no confinement, as the agent's user."`
	AllowHostNetwork  bool     `yaml:"allowHostNetwork,omitempty" example:"true" doc:"Lets pods set hostNetwork. Such a pod shares the host's network, so it reaches every service that listens on the host's loopback."`
	AllowHostIPC      bool     `yaml:"allowHostIPC,omitempty" example:"true" doc:"Lets pods set hostIPC. Such a pod shares the host's shared memory and message queues."`
	AllowCapabilities []string `yaml:"allowCapabilities,omitempty" example:"[NET_ADMIN]" doc:"Capabilities that containers may add beyond the Kubernetes baseline set. SYS_ADMIN, SYS_MODULE or ALL make a docker container root on the host. allowPrivileged allows every capability."`
}

// VaultSpec is the server behind vault: references in agent.yaml, logged in to with AppRole.
type VaultSpec struct {
	Server    string       `yaml:"server" example:"https://bao.example.internal:8200" doc:"The address of the Vault or OpenBao server."`
	Namespace string       `yaml:"namespace,omitempty" example:"team-a" doc:"The namespace to log in to and read from, for Vault Enterprise or an OpenBao namespace."`
	CACert    string       `yaml:"caCert,omitempty" example:"/etc/pki/vault-ca.pem" doc:"A PEM bundle of a private CA. It replaces the system store for this server. Leave it unset to trust the system store."`
	AppRole   VaultAppRole `yaml:"appRole" doc:"The AppRole login. roleId and secretId are env: or file: references, which podcd resolves at each login."`
}

// VaultAppRole holds the references to an AppRole's role and secret IDs.
type VaultAppRole struct {
	RoleID   string `yaml:"roleId" example:"env:BAO_ROLE_ID" doc:"An env: or file: reference to the AppRole role ID."`
	SecretID string `yaml:"secretId" example:"env:BAO_SECRET_ID" doc:"An env: or file: reference to the AppRole secret ID."`
}

// RegistryAuth is a container registry the agent logs in to before it pulls:
// username and password (a secret reference), or a Secret in Git.
type RegistryAuth struct {
	Server    string `yaml:"server" example:"registry.example.com" doc:"The registry, as host or host:port."`
	Username  string `yaml:"username,omitempty" example:"robot-pull" doc:"The login name: a literal or a secret reference."`
	Password  string `yaml:"password,omitempty" example:"env:REGISTRY_PASSWORD" doc:"A secret reference to the password, never a literal."`
	SecretRef string `yaml:"secretRef,omitempty" doc:"Instead of username and password: the name of a Secret the agent provisions, such as an ExternalSecret target or a plain Secret in Git, holding the login."`
}

// AgentConfig is the host-local agent configuration.
type AgentConfig struct {
	Host string `yaml:"host,omitempty" doc:"Which Host document this machine is. If empty, podcd uses the system hostname, in lower case and without its domain. PODCD_HOST in the environment overrides both."`

	Interval              time.Duration `yaml:"interval,omitempty" doc:"How often the agent pulls Git and runs a pass."`
	Jitter                time.Duration `yaml:"jitter,omitempty" doc:"A random extra delay on top of interval, so that a fleet of hosts does not hit Git all at once."`
	RetryInterval         time.Duration `yaml:"retryInterval,omitempty" doc:"How long podcd waits after a failed pass. The wait doubles after each further failure."`
	MaxRetryInterval      time.Duration `yaml:"maxRetryInterval,omitempty" doc:"The longest that the wait after failed passes can grow to."`
	RetryLimit            int           `yaml:"retryLimit" doc:"How many times podcd retries a version of an application after its update failed and podcd restored the previous version. After that, the application is degraded: podcd retries it only every degradedRetryInterval, until Git changes it. podcd reconcile always retries it. 0 means no retry. Failures that restore nothing (a failed pull, create or restore) don't count, and podcd retries those on every pass."`
	DegradedRetryInterval time.Duration `yaml:"degradedRetryInterval" doc:"How often podcd retries a degraded application. 0s means never: the application waits for a change in Git or for podcd reconcile. A network whose recreate failed waits the same interval."`
	ImagePrune            time.Duration `yaml:"imagePrune,omitempty" doc:"How often podcd removes images that no container uses, after a successful pass. 0s, the default, turns it off. It removes every unused image of the agent's user (podman) or of the whole daemon (docker), not only the images podcd pulled."`

	Runtime string `yaml:"runtime,omitempty" doc:"The container runtime: podman (rootless, via Quadlet) or docker (via Compose)."`

	Repository RepositorySpec `yaml:"repository" doc:"The Git repository this host reconciles against."`

	Registries []RegistryAuth `yaml:"registries,omitempty" doc:"Container registries the agent logs in to before it applies applications. Each entry has a server (host or host:port) and either a username and password or a secretRef. The username is a literal or a secret reference. The password must be a secret reference. secretRef is the name of a Secret the agent provisions, such as an ExternalSecret target fetched from Vault or a plain Secret in Git. That Secret holds a .dockerconfigjson, or username and password keys. Pods add their own registries through imagePullSecrets. The agent runs podman login (or docker login) with the password on stdin, and runs it again whenever the credentials change. Rootless podman keeps the login in $XDG_RUNTIME_DIR, which a reboot clears, so the restarted agent logs in again. Docker writes the login to ~/.docker/config.json."`

	Vault *VaultSpec `yaml:"vault,omitempty" doc:"A Vault or OpenBao server that the agent reads its own credentials from. It serves the vault: references in this file: repository.auth.token, repository.auth.sshKey, and registry usernames and passwords. Documents in Git cannot use it, because a SecretStore in Git mentions its own server and login."`

	StateDir   string `yaml:"stateDir,omitempty" doc:"Where the agent keeps checkouts, played manifests and state.json."`
	UnitDir    string `yaml:"unitDir,omitempty" doc:"Where podcd writes Quadlet units. It must be a directory that systemd --user reads."`
	SecretsDir string `yaml:"secretsDir,omitempty" doc:"The root for relative file: secret references. It is also the only place that file: references in Git may read from."`
	EnvFile    string `yaml:"envFile" doc:"A KEY=value file that holds this host's secrets. podcd reads it for env: references, and the systemd unit loads it. It is required, because podcd never guesses where secrets live. podcd re-reads it on every lookup, so rotating a secret needs no restart."`

	PodPolicy *PodPolicy `yaml:"podPolicy,omitempty" doc:"What pods from Git may reach on this host. allowHostPaths lists the folders that hostPath volumes may come from. If it is unset, every path is allowed. Whatever that list says, a pod may not mount a path that reaches the agent's own files, unless allowAgentPaths lists that exact path. The agent's own files are its home folder and runtime folder (which hold this file, envFile, stateDir, unitDir, SSH keys, registry logins, and the systemd and container sockets), the credential files this file mentions, the container runtime's sockets, and /proc. A pod also may not mount a path inside a folder that some pod mounts read-write, because that pod could swap the path for a link to anywhere, unless allowNestedPaths lists that exact path. podcd refuses hostPID, hostNetwork, hostIPC and privileged containers unless allowHostPID, allowHostNetwork, allowHostIPC or allowPrivileged is set. It also refuses capabilities beyond the Kubernetes baseline set unless allowCapabilities lists them. podcd skips a refused pod and applies the others."`

	Prune *bool `yaml:"prune,omitempty" doc:"Whether podcd removes applications that Git no longer declares. It is on by default, because leaving orphans running is its own kind of drift."`

	LogFormat string `yaml:"logFormat,omitempty" doc:"The log format: text or json."`

	MetricsEnabled bool   `yaml:"metricsEnabled,omitempty" doc:"Serves Prometheus metrics at http://<metricsAddress>/metrics. It is off by default, so the agent listens on no port unless you turn this on."`
	MetricsAddress string `yaml:"metricsAddress,omitempty" doc:"The host:port that serves the metrics when metricsEnabled is on."`

	// Path this config was read from, for diagnostics.
	Path string `yaml:"-"`
}

// DefaultAgentConfig returns the configuration used when nothing is set.
func DefaultAgentConfig() AgentConfig {
	prune := true
	return AgentConfig{
		Interval:              60 * time.Second,
		Jitter:                10 * time.Second,
		RetryInterval:         15 * time.Second,
		MaxRetryInterval:      10 * time.Minute,
		RetryLimit:            5,
		DegradedRetryInterval: time.Hour,
		Runtime:               "podman",
		StateDir:              defaultStateDir(),
		UnitDir:               defaultUnitDir(),
		SecretsDir:            "",
		Prune:                 &prune,
		LogFormat:             "text",
		MetricsAddress:        "127.0.0.1:9464",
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

// Warnings lists what is allowed but unsafe in the configuration.
func (c AgentConfig) Warnings() []string {
	var w []string
	if subprocess.RedactURLs(c.Repository.URL) != c.Repository.URL {
		w = append(w, fmt.Sprintf("repository %q: the url contains a user name or token. podcd hides it in errors and status, but agent.yaml and the checkout's .git/config keep it. Put the token in repository.auth.token as a secret reference instead", c.Repository.Name))
	}
	return w
}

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

// ConfigCandidates lists where the agent config may live, in lookup order: the user's config dir, then /etc/podcd. A set $PODCD_CONFIG is the only candidate: a typo in it must fail, not fall back to the live config.
func ConfigCandidates() []string {
	if p := os.Getenv("PODCD_CONFIG"); p != "" {
		return []string{p}
	}
	var candidates []string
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
	if c.PodPolicy != nil {
		for _, list := range [][]string{c.PodPolicy.AllowHostPaths, c.PodPolicy.AllowAgentPaths, c.PodPolicy.AllowNestedPaths} {
			for i, path := range list {
				list[i] = expandPath(path)
			}
		}
	}
	if c.Vault != nil {
		c.Vault.CACert = expandPath(c.Vault.CACert)
	}
	r := &c.Repository
	r.Name = cmp.Or(r.Name, "infrastructure")
	r.Revision = cmp.Or(r.Revision, "main")
	r.URL = expandPath(r.URL)
	if a := r.Auth; a != nil {
		a.SSHKeyPath = expandPath(a.SSHKeyPath)
		a.SSHKnownHostsPath = expandPath(a.SSHKnownHostsPath)
	}
}

// checkVault: the vault block logs in with env: or file: references only, and vault: references need it.
func (c AgentConfig) checkVault(p *problems) {
	if v := c.Vault; v != nil {
		if u, err := url.Parse(v.Server); v.Server == "" || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			p.add("vault.server %q must be an http:// or https:// address", v.Server)
		}
		if strings.ContainsFunc(v.Namespace, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
			p.add("vault.namespace %q must not contain spaces or control characters", v.Namespace)
		}
		for _, f := range []struct{ field, ref, example string }{
			{"roleId", v.AppRole.RoleID, "env:BAO_ROLE_ID"},
			{"secretId", v.AppRole.SecretID, "env:BAO_SECRET_ID"},
		} {
			if scheme, _, ok := secrets.SplitRef(f.ref); !ok || (scheme != "env" && scheme != "file") {
				p.add("vault.appRole.%s must be an env: or file: reference such as %s", f.field, f.example)
			}
		}
		return
	}
	refs := map[string]string{}
	if a := c.Repository.Auth; a != nil {
		refs["repository.auth.token"], refs["repository.auth.sshKey"] = a.Token, a.SSHKey
	}
	for i, reg := range c.Registries {
		refs[fmt.Sprintf("registries[%d].username", i)], refs[fmt.Sprintf("registries[%d].password", i)] = reg.Username, reg.Password
	}
	for _, field := range slices.Sorted(maps.Keys(refs)) {
		if scheme, _, _ := secrets.SplitRef(refs[field]); scheme == "vault" {
			p.add("%s is a vault: reference, but agent.yaml has no vault block", field)
		}
	}
}

// Validate rejects configurations that cannot work, loudly and all at once.
func (c AgentConfig) Validate() error {
	var p problems
	if c.EnvFile == "" {
		p.add("envFile is not set. Set it to the KEY=value file that holds this host's secrets (podcd config create writes agent.env beside the config)")
	}
	if c.PodPolicy != nil {
		for key, list := range map[string][]string{"allowHostPaths": c.PodPolicy.AllowHostPaths, "allowAgentPaths": c.PodPolicy.AllowAgentPaths, "allowNestedPaths": c.PodPolicy.AllowNestedPaths} {
			for _, path := range list {
				if !filepath.IsAbs(path) {
					p.add("podPolicy.%s: %q must be an absolute path", key, path)
				}
			}
		}
		for _, c := range c.PodPolicy.AllowCapabilities {
			if !validCapability(NormalizeCapability(c)) {
				p.add("podPolicy.allowCapabilities: %q is not a capability name such as NET_ADMIN", c)
			}
		}
	}
	r := c.Repository
	if r.URL == "" {
		p.add("no repository configured: repository.url is empty, so the agent has nothing to reconcile against")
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
			if a.Token == "" && a.SSHKeyPath == "" && a.SSHKey == "" {
				p.add("repository %q: auth needs a token, an sshKeyPath or an sshKey", r.Name)
			}
			if a.SSHKey != "" && (a.Token != "" || a.SSHKeyPath != "") {
				p.add("repository %q: auth.sshKey replaces token and sshKeyPath; set only one", r.Name)
			}
			if a.SSHKey != "" && !secrets.IsReference(a.SSHKey) {
				p.add("repository %q: auth.sshKey must be a secret reference such as vault:secret/nodes/host-a/git/private_key, not the key itself", r.Name)
			}
		}
	}
	c.checkVault(&p)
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
	if c.DegradedRetryInterval < 0 {
		p.add("degradedRetryInterval %s must not be negative (0s means never)", c.DegradedRetryInterval)
	}
	if c.RetryLimit < 0 {
		p.add("retryLimit %d must not be negative (0 means no retry)", c.RetryLimit)
	}
	if c.ImagePrune < 0 {
		p.add("imagePrune %s must not be negative (0s disables it)", c.ImagePrune)
	}
	if c.Runtime != "podman" && c.Runtime != "docker" {
		p.add("runtime %q is not known; use podman or docker", c.Runtime)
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

// NormalizeCapability spells a capability the way the policy compares it: upper case, without CAP_.
func NormalizeCapability(c string) string {
	return strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(c)), "CAP_")
}

func validCapability(c string) bool {
	return c != "" && !strings.ContainsFunc(c, func(r rune) bool { return (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' })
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
