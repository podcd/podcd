package reconciler

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/podcd/podcd/pkg/config"
	"github.com/podcd/podcd/pkg/model"
	"github.com/podcd/podcd/pkg/secrets"
)

// agentPaths lists what a pod must not mount: the agent's configuration, its credentials and state,
// the sockets and logins of the container runtime, and /proc, where the agent's environment is readable.
// Any of them hands a pod the agent's access.
func agentPaths(cfg config.AgentConfig) []string {
	paths := []string{cfg.Path, cfg.EnvFile, cfg.StateDir, cfg.UnitDir, "/proc", "/run/podman/podman.sock", "/run/docker.sock", "/var/run/docker.sock"}
	refs := []string{}
	if a := cfg.Repository.Auth; a != nil {
		paths = append(paths, a.SSHKeyPath)
		refs = append(refs, a.Token, a.SSHKey)
	}
	for _, reg := range cfg.Registries {
		refs = append(refs, reg.Username, reg.Password)
	}
	if v := cfg.Vault; v != nil {
		refs = append(refs, v.AppRole.RoleID, v.AppRole.SecretID)
	}
	for _, ref := range refs {
		scheme, locator, ok := secrets.SplitRef(ref)
		switch {
		case !ok || scheme != "file":
		case filepath.IsAbs(locator):
			paths = append(paths, locator)
		case cfg.SecretsDir != "":
			paths = append(paths, filepath.Join(cfg.SecretsDir, locator))
		}
	}
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		paths = append(paths, filepath.Join(dir, "podman", "podman.sock"), filepath.Join(dir, "containers", "auth.json"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		paths = append(paths, filepath.Join(home, ".docker", "config.json"))
	}
	return slices.DeleteFunc(paths, func(p string) bool { return p == "" })
}

// realPath follows symlinks as far as the path exists, so a link to a protected file is the file.
func realPath(path string) string {
	path = filepath.Clean(path)
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	rest := ""
	for dir := path; ; dir = filepath.Dir(dir) {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(real, rest)
		}
		if dir == filepath.Dir(dir) {
			return path
		}
		rest = filepath.Join(filepath.Base(dir), rest)
	}
}

// reaches reports whether mounting a exposes b or the reverse: the same path, or one inside the other.
func reaches(a, b string) bool {
	within := func(dir, path string) bool {
		rel, err := filepath.Rel(dir, path)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	return within(a, b) || within(b, a)
}

// checkHostPaths refuses pods whose hostPath volumes reach the agent's own files, unless agent.yaml's
// podPolicy.allowHostPaths names the volume's path exactly as the pod writes it.
// shortcut: checked at reconcile time only, so a symlink made after the pod started is not seen until the next reconcile.
func checkHostPaths(cfg config.AgentConfig, apps []model.Application) error {
	var allowed []string
	if cfg.PodPolicy != nil {
		for _, p := range cfg.PodPolicy.AllowHostPaths {
			allowed = append(allowed, filepath.Clean(p))
		}
	}
	var protected []string
	for _, p := range agentPaths(cfg) {
		protected = append(protected, realPath(p))
	}
	var errs []error
	for _, app := range apps {
		for _, hostPath := range app.HostPaths {
			if slices.Contains(allowed, filepath.Clean(hostPath)) {
				continue
			}
			real := realPath(hostPath)
			if slices.ContainsFunc(protected, func(p string) bool { return reaches(real, p) }) {
				errs = append(errs, fmt.Errorf("application %s: hostPath %s reaches the agent's own files, the container runtime's socket or /proc; a pod with it can take the agent's access. To allow it on this host, add it to podPolicy.allowHostPaths in agent.yaml", app.Name, hostPath))
			}
		}
	}
	return errors.Join(errs...)
}
