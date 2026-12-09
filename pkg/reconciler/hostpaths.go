package reconciler

import (
	"cmp"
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

// agentPaths lists what a pod must not mount, because any of it hands the pod the agent's access.
// Rootless pods run as the agent's user, so that is the whole of the agent's home and runtime folders
// (configuration, credentials, units, SSH keys, registry logins, the systemd and container sockets),
// the files agent.yaml names wherever they are, the runtime's sockets, and /proc for its environment.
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
		paths = append(paths, v.CACert)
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
	paths = append(paths, cmp.Or(os.Getenv("XDG_RUNTIME_DIR"), fmt.Sprintf("/run/user/%d", os.Getuid())))
	// A home of / would protect the whole host; such an agent names its files in agent.yaml.
	if home, err := os.UserHomeDir(); err == nil && home != "/" {
		paths = append(paths, home)
	}
	for _, env := range []string{"DOCKER_HOST", "CONTAINER_HOST"} {
		if socket, ok := strings.CutPrefix(os.Getenv(env), "unix://"); ok {
			paths = append(paths, socket)
		}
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

// within reports whether path is dir or lies inside it.
func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// checkHostPaths applies agent.yaml's podPolicy to the host paths pods reach. A path must lie inside an
// allowHostPaths folder; with no list every path does. A path that is, holds or lies inside one of the
// agent's own files is refused whatever the list says, unless an entry names it exactly as the pod writes it.
// shortcut: checked at reconcile time only. A symlink a container makes later is caught at the next
// reconcile, which then fails for the host while that pod keeps running; upgrade to a check at container start.
func checkHostPaths(cfg config.AgentConfig, apps []model.Application) error {
	exact, folders := map[string]bool{}, []string{"/"}
	if cfg.PodPolicy != nil && len(cfg.PodPolicy.AllowHostPaths) > 0 {
		folders = nil
		for _, p := range cfg.PodPolicy.AllowHostPaths {
			exact[filepath.Clean(p)] = true
			folders = append(folders, realPath(p))
		}
	}
	var protected []string
	for _, p := range agentPaths(cfg) {
		protected = append(protected, realPath(p))
	}
	var errs []error
	for _, app := range apps {
		for _, hostPath := range app.HostPaths {
			if exact[filepath.Clean(hostPath)] {
				continue
			}
			real := realPath(hostPath)
			if i := slices.IndexFunc(protected, func(p string) bool { return within(real, p) || within(p, real) }); i >= 0 {
				errs = append(errs, fmt.Errorf("application %s: host path %s reaches %s, which belongs to the agent or the container runtime; a pod with it can take the agent's access. To allow it on this host, add exactly %s to podPolicy.allowHostPaths in agent.yaml", app.Name, hostPath, protected[i], filepath.Clean(hostPath)))
				continue
			}
			if !slices.ContainsFunc(folders, func(dir string) bool { return within(dir, real) }) {
				errs = append(errs, fmt.Errorf("application %s: host path %s is not inside a folder listed in podPolicy.allowHostPaths in agent.yaml", app.Name, hostPath))
			}
		}
	}
	return errors.Join(errs...)
}
