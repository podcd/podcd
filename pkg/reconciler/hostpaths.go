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

// resolvePath follows the symlinks in path one component at a time, a dangling one too, as the kernel would
// when the runtime mounts it. It returns where the path leads, every link it passed through, and the first of
// those a pod could have made: with rootless podman a pod cannot make a link root owns, otherwise it can
// make any.
func resolvePath(path string, podsRunAsRoot bool) (real string, links []string, planted string) {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	todo := strings.Split(filepath.Clean(path), "/")
	real = "/"
	for hops := 0; len(todo) > 0; {
		name := todo[0]
		todo = todo[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			real = filepath.Dir(real)
			continue
		}
		next := filepath.Join(real, name)
		fi, err := os.Lstat(next)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			real = next
			continue
		}
		links = append(links, next)
		if planted == "" && (podsRunAsRoot || !ownedByRoot(fi)) {
			planted = next
		}
		target, err := os.Readlink(next)
		if hops++; err != nil || hops > 40 {
			// Unreadable or a loop: nothing to trust.
			return next, links, cmp.Or(planted, next)
		}
		if filepath.IsAbs(target) {
			real = "/"
		}
		todo = append(strings.Split(filepath.Clean(target), "/"), todo...)
	}
	return real, links, planted
}

// realPath is where path leads, for the agent's own and the administrator's paths.
func realPath(path string) string {
	real, _, _ := resolvePath(path, false)
	return real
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
//   - A path that passes through a symlink a pod could have made is refused: the link can be changed, or
//     point at a file that does not exist yet for the runtime to create.
//   - A path inside a folder any pod on the host mounts read-write is refused, and so is one that passes
//     through a link inside such a folder: that pod can replace it with a link to anywhere, and the runtime
//     follows the link at the next start. allowNestedPaths opens it when it names the path exactly as the pod
//     writes it; the other rules still hold for it.
//
// shortcut: checked at reconcile time only. A pod that makes a link after the check is caught at the next
// reconcile, which refuses the pod's next version but leaves it running; upgrade to a check at container start.
func checkPodPolicy(cfg config.AgentConfig, apps []model.Application) map[string]error {
	refused := map[string]error{}
	// Fail closed: without the home folder the agent's own files cannot be told apart, so every host path is
	// refused; the checks that need no path still run.
	home, homeErr := agentHome()
	granted, nested, folders := map[string]bool{}, map[string]bool{}, []string{"/"}
	if p := cfg.PodPolicy; p != nil {
		for _, path := range p.AllowAgentPaths {
			granted[filepath.Clean(path)] = true
		}
		for _, path := range p.AllowNestedPaths {
			nested[filepath.Clean(path)] = true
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
	// Docker's containers and a root agent's pods run as root on the host: no link is beyond them.
	podsRunAsRoot := cfg.Runtime == "docker" || os.Getuid() == 0
	for _, app := range apps {
		var errs []error
		if app.HostPID && !policy.AllowHostPID {
			errs = append(errs, errors.New("hostPID shows the pod every process on the host and lets it signal them. To allow it for every pod on this host, set podPolicy.allowHostPID in agent.yaml"))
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
			errs = append(errs, fmt.Errorf("the pod adds capabilities %s beyond the Kubernetes baseline set. With docker, SYS_ADMIN, SYS_MODULE or ALL give the pod root on the host. To allow them for every pod on this host, list them in podPolicy.allowCapabilities in agent.yaml", strings.Join(extra, ", ")))
		}
		if homeErr != nil && len(app.HostPaths) > 0 {
			errs = append(errs, fmt.Errorf("podcd cannot check host paths because it cannot find the agent's home folder: %w", homeErr))
		}
		for _, hp := range app.HostPaths {
			if homeErr != nil {
				break
			}
			real, links, planted := resolvePath(hp.Path, podsRunAsRoot)
			if planted != "" {
				errs = append(errs, fmt.Errorf("host path %s passes through the symlink %s, which a pod could have made and can change; use the real path %s instead", hp.Path, planted, real))
				continue
			}
			// The path itself, and every link on the way to it, must lie outside what pods can rewrite.
			if i := swappable(writable, append(links, real)); i >= 0 && !nested[filepath.Clean(hp.Path)] {
				errs = append(errs, fmt.Errorf("host path %s lies inside %s, which a pod on this host mounts read-write and could replace with a link; mount that folder read-only or move this path out of it. To allow it for every pod on this host, add exactly %s to podPolicy.allowNestedPaths in agent.yaml", hp.Path, writable[i], filepath.Clean(hp.Path)))
				continue
			}
			if granted[filepath.Clean(hp.Path)] {
				continue
			}
			if i := slices.IndexFunc(protected, func(p string) bool { return within(real, p) || within(p, real) }); i >= 0 {
				errs = append(errs, fmt.Errorf("host path %s reaches %s, which belongs to the agent or the container runtime. A pod that mounts it can take over the agent's access. To allow it for every pod on this host, add exactly %s to podPolicy.allowAgentPaths in agent.yaml", hp.Path, protected[i], filepath.Clean(hp.Path)))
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

// swappable returns the index of the writable mount that holds one of paths beneath it, or -1. What lies
// beneath a writable mount, its pod can replace; the mount's own root it cannot.
func swappable(writable, paths []string) int {
	return slices.IndexFunc(writable, func(w string) bool {
		return slices.ContainsFunc(paths, func(p string) bool { return w != p && within(w, p) })
	})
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
