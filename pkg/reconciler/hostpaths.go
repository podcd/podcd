package reconciler

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"os/user"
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
func agentPaths(cfg config.AgentConfig, home string) []string {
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
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		paths = append(paths, dir)
	} else {
		// Without it, rootless podman keeps its runtime state and logins under /tmp.
		uid := os.Getuid()
		paths = append(paths, fmt.Sprintf("/run/user/%d", uid), fmt.Sprintf("/tmp/podman-run-%d", uid), fmt.Sprintf("/tmp/containers-user-%d", uid), fmt.Sprintf("/tmp/storage-run-%d", uid))
	}
	// A home of / would protect the whole host; such an agent names its files in agent.yaml.
	if home != "/" {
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

// agentHome is the agent user's home folder, from the environment or the user database; a variable for tests.
var agentHome = func() (string, error) {
	if home, err := os.UserHomeDir(); err == nil {
		return home, nil
	}
	u, err := user.Current()
	if err != nil {
		return "", err
	}
	return u.HomeDir, nil
}

// checkPodPolicy applies agent.yaml's podPolicy to what pods reach on the host and returns why each refused
// application is refused. hostPID, hostNetwork, hostIPC, privileged containers and
// capabilities beyond the baseline need their switch; for host paths:
//   - A path must lie inside an allowHostPaths folder; with no list every path does.
//   - A path that is, holds or lies inside one of the agent's own files is refused whatever that list says,
//     unless allowAgentPaths names it exactly as the pod writes it.
//   - A path inside a folder any pod on the host mounts read-write is refused: that pod can replace it with
//     a link to anywhere, and the runtime follows the link at the next start.
//
// shortcut: checked at reconcile time only. A link made by something other than a pod, or by a pod already
// running before this policy, is caught at the next reconcile, which refuses the pod's next version but
// leaves it running; upgrade to a check at container start.
func checkPodPolicy(cfg config.AgentConfig, apps []model.Application) map[string]error {
	refused := map[string]error{}
	// Fail closed: without the home folder the agent's own files cannot be told apart, so every host path is
	// refused; the checks that need no path still run.
	home, homeErr := agentHome()
	granted, folders := map[string]bool{}, []string{"/"}
	if p := cfg.PodPolicy; p != nil {
		for _, path := range p.AllowAgentPaths {
			granted[filepath.Clean(path)] = true
		}
		if len(p.AllowHostPaths) > 0 {
			folders = nil
			for _, path := range p.AllowHostPaths {
				folders = append(folders, realPath(path))
			}
		}
	}
	var protected, writable []string
	for _, p := range agentPaths(cfg, cmp.Or(home, "/")) {
		protected = append(protected, realPath(p))
	}
	for _, app := range apps {
		for _, hp := range app.HostPaths {
			if hp.Writable {
				writable = append(writable, realPath(hp.Path))
			}
		}
	}
	policy := cmp.Or(cfg.PodPolicy, &config.PodPolicy{})
	for _, app := range apps {
		var errs []error
		if app.HostPID && !policy.AllowHostPID {
			errs = append(errs, errors.New("hostPID shows the pod every process on the host, the agent's and its environment included. To allow it for every pod on this host, set podPolicy.allowHostPID in agent.yaml"))
		}
		if app.Privileged && !policy.AllowPrivileged {
			errs = append(errs, errors.New("a privileged container is not confined to what the pod mounts. To allow it for every pod on this host, set podPolicy.allowPrivileged in agent.yaml"))
		}
		if app.HostNetwork && !policy.AllowHostNetwork {
			errs = append(errs, errors.New("hostNetwork puts the pod on the host's network, where it reaches every service listening on the host's loopback. To allow it for every pod on this host, set podPolicy.allowHostNetwork in agent.yaml"))
		}
		if app.HostIPC && !policy.AllowHostIPC {
			errs = append(errs, errors.New("hostIPC shares the host's shared memory and message queues with the pod. To allow it for every pod on this host, set podPolicy.allowHostIPC in agent.yaml"))
		}
		if extra := extraCapabilities(app.Capabilities, policy); len(extra) > 0 {
			errs = append(errs, fmt.Errorf("the pod adds capabilities %s, beyond the Kubernetes baseline set; with docker, SYS_ADMIN, SYS_MODULE or ALL are root on the host. To allow them for every pod on this host, list them in podPolicy.allowCapabilities in agent.yaml", strings.Join(extra, ", ")))
		}
		if homeErr != nil && len(app.HostPaths) > 0 {
			errs = append(errs, fmt.Errorf("host paths cannot be checked: the agent's home folder is unknown: %w", homeErr))
		}
		for _, hp := range app.HostPaths {
			if homeErr != nil {
				break
			}
			real := realPath(hp.Path)
			if i := slices.IndexFunc(writable, func(w string) bool { return w != real && within(w, real) }); i >= 0 {
				errs = append(errs, fmt.Errorf("host path %s lies inside %s, which a pod on this host mounts read-write and could replace with a link; mount that folder read-only or move this path out of it", hp.Path, writable[i]))
				continue
			}
			if granted[filepath.Clean(hp.Path)] {
				continue
			}
			if i := slices.IndexFunc(protected, func(p string) bool { return within(real, p) || within(p, real) }); i >= 0 {
				errs = append(errs, fmt.Errorf("host path %s reaches %s, which belongs to the agent or the container runtime; a pod with it can take the agent's access. To allow it for every pod on this host, add exactly %s to podPolicy.allowAgentPaths in agent.yaml", hp.Path, protected[i], filepath.Clean(hp.Path)))
				continue
			}
			if !slices.ContainsFunc(folders, func(dir string) bool { return within(dir, real) }) {
				errs = append(errs, fmt.Errorf("host path %s is not inside a folder listed in podPolicy.allowHostPaths in agent.yaml", hp.Path))
			}
		}
		if len(errs) > 0 {
			refused[app.Name] = errors.Join(errs...)
		}
	}
	return refused
}

// baselineCapabilities may be added without consent: the Kubernetes baseline Pod Security Standard,
// which the runtimes grant by default or nearly so.
var baselineCapabilities = []string{"AUDIT_WRITE", "CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "KILL", "MKNOD",
	"NET_BIND_SERVICE", "SETFCAP", "SETGID", "SETPCAP", "SETUID", "SYS_CHROOT"}

// extraCapabilities lists the added capabilities the policy does not allow; allowPrivileged allows them all.
func extraCapabilities(caps []string, policy *config.PodPolicy) []string {
	if policy.AllowPrivileged {
		return nil
	}
	var extra []string
	for _, c := range caps {
		allowed := slices.Contains(baselineCapabilities, c) ||
			slices.ContainsFunc(policy.AllowCapabilities, func(a string) bool { return config.NormalizeCapability(a) == c })
		if !allowed {
			extra = append(extra, c)
		}
	}
	return extra
}
