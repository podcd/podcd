package reconciler

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/podcd/podcd/pkg/config"
	"github.com/podcd/podcd/pkg/model"
)

// hostPathFixture is an agent whose every protected file sits in a folder of its own under root, so a
// test that passes proves that one protection.
func hostPathFixture(t *testing.T) (config.AgentConfig, string) {
	root := t.TempDir()
	for _, dir := range []string{"conf", "env", "state", "units", "keys", "token", "secrets", "ca", "home/.ssh", "run", "sock", "data/sub"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{"env/agent.env", "keys/id", "token/git", "secrets/secret-id", "secrets/registry", "secrets/other", "ca/ca.pem"} {
		if err := os.WriteFile(filepath.Join(root, file), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// agent.yaml names envFile through a link; the pod names the real folder.
	if err := os.Symlink(filepath.Join(root, "env"), filepath.Join(root, "env-link")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(root, "run"))
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(root, "sock", "docker.sock"))
	t.Setenv("CONTAINER_HOST", "")

	cfg := config.DefaultAgentConfig()
	cfg.Path = filepath.Join(root, "conf", "agent.yaml")
	cfg.EnvFile = filepath.Join(root, "env-link", "agent.env")
	cfg.StateDir = filepath.Join(root, "state")
	cfg.UnitDir = filepath.Join(root, "units")
	cfg.SecretsDir = filepath.Join(root, "secrets")
	cfg.Repository.Auth = &config.RepoAuth{SSHKeyPath: filepath.Join(root, "keys", "id"), Token: "file:" + filepath.Join(root, "token", "git")}
	cfg.Registries = []config.RegistryAuth{{Server: "registry.example.com", Username: "robot", Password: "file:registry"}}
	cfg.Vault = &config.VaultSpec{CACert: filepath.Join(root, "ca", "ca.pem"), AppRole: config.VaultAppRole{RoleID: "env:R", SecretID: "file:secret-id"}} //nolint:gosec // secret references, not credentials
	return cfg, root
}

func mount(cfg config.AgentConfig, path string) error {
	return checkPodPolicy(cfg, []model.Application{{Name: "web", HostPaths: []model.HostPath{{Path: path}}}})["web"]
}

// With no allow-list every host path is open except what reaches the agent: its files, a folder holding
// one, a path inside one, or a symlink to any of them.
func TestPodsCannotMountTheAgentsFiles(t *testing.T) {
	cfg, root := hostPathFixture(t)
	in := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }
	link := in("data", "innocent")
	if err := os.Symlink(in("env", "agent.env"), link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		in("conf", "agent.yaml"), in("env", "agent.env"), in("env"), in("state", "repos"), in("units"),
		in("keys", "id"), in("token", "git"), in("secrets", "secret-id"), in("secrets", "registry"), in("secrets"), in("ca", "ca.pem"),
		in("home"), in("home", ".ssh"), in("home", ".docker", "config.json"), in("home", ".config", "systemd", "user"),
		in("run", "bus"), in("run", "containers", "auth.json"), in("run", "podman", "podman.sock"), in("sock", "docker.sock"),
		"/proc", "/var/run/docker.sock", "/run/podman/podman.sock", root, "/", in("data", "..", "env"),
	} {
		if err := mount(cfg, path); err == nil || !strings.Contains(err.Error(), "can take over the agent's access") {
			t.Errorf("host path %s was allowed: %v", path, err)
		}
	}
	for _, path := range []string{in("data"), in("data", "sub"), in("secrets", "other"), in("not-there-yet"), "/var/log/journal", "/etc/machine-id"} {
		if err := mount(cfg, path); err != nil {
			t.Errorf("host path %s: %v", path, err)
		}
	}
	if err := mount(cfg, link); err == nil || !strings.Contains(err.Error(), "passes through the symlink "+link) {
		t.Errorf("a link to the agent's envFile: %v", err)
	}
}

// A symlink a pod could have made is never followed on trust: it may point at a file that does not exist
// yet, for the runtime to create, or be changed after the check. Links root owns are out of a rootless
// pod's reach; with docker, or a root agent, no link is.
func TestAHostPathDoesNotPassThroughAPlantedLink(t *testing.T) {
	cfg, root := hostPathFixture(t)
	in := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }
	for link, target := range map[string]string{
		in("data", "dangling"): in("home", ".ssh", "authorized_keys"), // the target does not exist
		in("data", "dir"):      in("data", "sub"),
		in("data", "loop"):     in("data", "loop"),
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{in("data", "dangling"), in("data", "dir"), in("data", "dir", "file"), in("data", "loop")} {
		if err := mount(cfg, path); err == nil || !strings.Contains(err.Error(), "passes through the symlink") {
			t.Errorf("host path %s through a link a pod could have made: %v", path, err)
		}
	}
	// The dangling link is resolved all the same: it leads into the agent's home.
	if real, links, planted := resolvePath(in("data", "dangling"), false); real != in("home", ".ssh", "authorized_keys") || len(links) != 1 || planted != links[0] {
		t.Errorf("dangling link resolved to %s through %v (planted %s)", real, links, planted)
	}
	// Naming the real path is the way out, and it is in the message.
	if err := mount(cfg, in("data", "dir")); err == nil || !strings.Contains(err.Error(), "use the real path "+in("data", "sub")+" instead") {
		t.Errorf("the message does not name the real path: %v", err)
	}

	// A link root owns, such as /var/run on most hosts, is trusted with rootless podman only.
	if fi, err := os.Lstat("/var/run"); err == nil && fi.Mode()&os.ModeSymlink != 0 && ownedByRoot(fi) && os.Getuid() != 0 {
		if _, _, planted := resolvePath("/var/run/x", false); planted != "" {
			t.Errorf("root's own link %s counted as planted under rootless podman", planted)
		}
		if _, _, planted := resolvePath("/var/run/x", true); planted != "/var/run" {
			t.Errorf("with pods running as root, /var/run is not beyond them: planted %q", planted)
		}
		cfg.Runtime = "docker"
		if err := mount(cfg, "/var/run/some-app"); err == nil || !strings.Contains(err.Error(), "passes through the symlink /var/run") {
			t.Errorf("docker: a path through root's link: %v", err)
		}
	}
}

// allowHostPaths closes every path outside its folders and never opens a protected one; allowAgentPaths
// opens a protected path named exactly, and nothing beneath or above it.
func TestTheAllowListsDecideWhatPodsMount(t *testing.T) {
	cfg, root := hostPathFixture(t)
	in := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }
	// The administrator's own link in allowHostPaths is followed.
	if err := os.Symlink(in("data"), in("data-link")); err != nil {
		t.Fatal(err)
	}
	// A list of / is the same as no list: everything but the agent's files.
	cfg.PodPolicy = &config.PodPolicy{AllowHostPaths: []string{"/", root}}
	for _, path := range []string{"/", root, in("env"), in("home"), "/proc"} {
		if err := mount(cfg, path); err == nil || !strings.Contains(err.Error(), "podPolicy.allowAgentPaths") {
			t.Errorf("allowHostPaths opened the protected path %s: %v", path, err)
		}
	}
	if err := mount(cfg, "/etc/machine-id"); err != nil {
		t.Errorf("allowHostPaths of /: %v", err)
	}

	cfg.PodPolicy = &config.PodPolicy{AllowHostPaths: []string{in("data-link") + "/"}, AllowAgentPaths: []string{in("env") + "/", "/"}}
	for _, path := range []string{in("data"), in("data", "sub"), in("data", "new"), in("env"), in("env") + "/", "/"} {
		if err := mount(cfg, path); err != nil {
			t.Errorf("host path %s: %v", path, err)
		}
	}
	for _, path := range []string{in("env", "agent.env"), root, in("home")} {
		if err := mount(cfg, path); err == nil {
			t.Errorf("host path %s was allowed by an entry for another path", path)
		}
	}
	for _, path := range []string{"/etc/machine-id", in("secrets", "other")} {
		if err := mount(cfg, path); err == nil || !strings.Contains(err.Error(), "is not inside a folder listed") {
			t.Errorf("host path %s outside the allow-list: %v", path, err)
		}
	}
}

// A pod that mounts a folder read-write can swap what lies beneath it for a link to the agent's files, so
// nothing on the host may mount a path beneath it, in the same pod or another.
func TestNoPodMountsBeneathAWritableMount(t *testing.T) {
	cfg, root := hostPathFixture(t)
	data, sub := filepath.Join(root, "data"), filepath.Join(root, "data", "sub")
	check := func(writer, reader []model.HostPath) map[string]error {
		return checkPodPolicy(cfg, []model.Application{{Name: "writer", HostPaths: writer}, {Name: "reader", HostPaths: reader}})
	}
	rw, ro := []model.HostPath{{Path: data, Writable: true}}, []model.HostPath{{Path: data}}
	if got := check(rw, []model.HostPath{{Path: sub}}); got["reader"] == nil || !strings.Contains(got["reader"].Error(), "mounts read-write") || got["writer"] != nil {
		t.Errorf("a path beneath another pod's writable mount: %v", got)
	}
	if got := check(append(rw, model.HostPath{Path: sub}), nil); got["writer"] == nil {
		t.Errorf("a path beneath the pod's own writable mount was allowed")
	}
	if got := check(rw, rw); len(got) != 0 {
		t.Errorf("two pods sharing one writable folder: %v", got)
	}
	if got := check(ro, []model.HostPath{{Path: sub, Writable: true}}); len(got) != 0 {
		t.Errorf("a path beneath a read-only mount: %v", got)
	}
	// A path that only passes through a link inside the writable folder is as open to the swap, wherever
	// the link leads today. Tested as docker would see it, since the link here is not root's.
	if err := os.Symlink(filepath.Join(root, "token"), filepath.Join(data, "elsewhere")); err != nil {
		t.Fatal(err)
	}
	real, links, _ := resolvePath(filepath.Join(data, "elsewhere", "x"), false)
	if within(data, real) || len(links) != 1 {
		t.Fatalf("fixture: resolved to %s through %v", real, links)
	}
	if swappable([]string{data}, []string{real}) >= 0 || swappable([]string{data}, append(links, real)) != 0 || swappable([]string{data}, []string{data}) >= 0 {
		t.Errorf("a link inside a writable mount must count, where it leads must not, and neither must the mount's own root")
	}
	// allowAgentPaths does not lift it: the link could lead anywhere.
	cfg.PodPolicy = &config.PodPolicy{AllowAgentPaths: []string{sub}}
	if got := check(rw, []model.HostPath{{Path: sub}}); got["reader"] == nil {
		t.Errorf("allowAgentPaths lifted the writable-mount rule")
	}
	// allowNestedPaths does, for the path exactly as the pod writes it and no other. The refusal names the setting.
	if got := check(rw, []model.HostPath{{Path: sub}}); got["reader"] == nil || !strings.Contains(got["reader"].Error(), "add exactly "+sub+" to podPolicy.allowNestedPaths") {
		t.Errorf("the refusal does not name allowNestedPaths: %v", got)
	}
	cfg.PodPolicy = &config.PodPolicy{AllowNestedPaths: []string{sub + "/"}}
	if got := check(rw, []model.HostPath{{Path: sub}}); len(got) != 0 {
		t.Errorf("allowNestedPaths did not open the path it lists: %v", got)
	}
	if got := check(rw, []model.HostPath{{Path: filepath.Join(sub, "deeper")}, {Path: filepath.Join(data, "other")}}); got["reader"] == nil || strings.Count(got["reader"].Error(), "mounts read-write") != 2 {
		t.Errorf("allowNestedPaths opened a path it does not list: %v", got)
	}
	// It opens nothing else: the agent's own files stay closed, and allowHostPaths still decides the folders.
	conf := filepath.Join(root, "conf")
	cfg.PodPolicy = &config.PodPolicy{AllowNestedPaths: []string{conf, sub}, AllowHostPaths: []string{filepath.Join(root, "elsewhere")}}
	got := check(rw, []model.HostPath{{Path: conf}, {Path: sub}})
	if got["reader"] == nil || !strings.Contains(got["reader"].Error(), "podPolicy.allowAgentPaths") || !strings.Contains(got["reader"].Error(), sub+" is not inside a folder listed") {
		t.Errorf("allowNestedPaths opened an agent path or a folder outside allowHostPaths: %v", got)
	}
	// The same for a path the entry does exempt: beneath a writable mount, listed, and still one of the agent's files
	// or reached through a link a pod could have made.
	whole := []model.HostPath{{Path: root, Writable: true}}
	through := filepath.Join(data, "elsewhere", "x")
	cfg.PodPolicy = &config.PodPolicy{AllowNestedPaths: []string{conf, through}}
	if got := check(whole, []model.HostPath{{Path: conf}}); got["reader"] == nil || !strings.Contains(got["reader"].Error(), "podPolicy.allowAgentPaths") || strings.Contains(got["reader"].Error(), "mounts read-write") {
		t.Errorf("a listed path beneath a writable mount that is the agent's own: %v", got)
	}
	if got := check(rw, []model.HostPath{{Path: through}}); got["reader"] == nil || !strings.Contains(got["reader"].Error(), "passes through the symlink") {
		t.Errorf("a listed path through a link a pod could have made: %v", got)
	}
}

// hostPID and privileged containers reach the agent without a mount; each needs its switch in agent.yaml.
func TestHostPIDAndPrivilegedNeedTheHostsConsent(t *testing.T) {
	cfg, _ := hostPathFixture(t)
	apps := []model.Application{{Name: "pid", HostPID: true}, {Name: "priv", Privileged: true}, {Name: "plain"}}
	got := checkPodPolicy(cfg, apps)
	if got["pid"] == nil || !strings.Contains(got["pid"].Error(), "podPolicy.allowHostPID") ||
		got["priv"] == nil || !strings.Contains(got["priv"].Error(), "podPolicy.allowPrivileged") || got["plain"] != nil {
		t.Errorf("without consent: %v", got)
	}
	cfg.PodPolicy = &config.PodPolicy{AllowHostPID: true}
	if got := checkPodPolicy(cfg, apps); got["pid"] != nil || got["priv"] == nil {
		t.Errorf("allowHostPID alone: %v", got)
	}
	cfg.PodPolicy = &config.PodPolicy{AllowPrivileged: true}
	if got := checkPodPolicy(cfg, apps); got["priv"] != nil || got["pid"] == nil {
		t.Errorf("allowPrivileged alone: %v", got)
	}
}

// hostNetwork, hostIPC and capabilities beyond the baseline each need their switch; allowPrivileged covers every capability.
func TestHostNamespacesAndCapabilitiesNeedTheHostsConsent(t *testing.T) {
	cfg, _ := hostPathFixture(t)
	apps := []model.Application{{Name: "net", HostNetwork: true}, {Name: "ipc", HostIPC: true},
		{Name: "caps", Capabilities: []string{"NET_ADMIN", "SYS_MODULE"}}, {Name: "baseline", Capabilities: []string{"NET_BIND_SERVICE", "CHOWN"}}}
	got := checkPodPolicy(cfg, apps)
	for app, want := range map[string]string{"net": "podPolicy.allowHostNetwork", "ipc": "podPolicy.allowHostIPC", "caps": "NET_ADMIN, SYS_MODULE"} {
		if got[app] == nil || !strings.Contains(got[app].Error(), want) {
			t.Errorf("%s without consent: %v", app, got[app])
		}
	}
	if got["baseline"] != nil {
		t.Errorf("baseline capabilities refused: %v", got["baseline"])
	}
	cfg.PodPolicy = &config.PodPolicy{AllowHostNetwork: true, AllowHostIPC: true, AllowCapabilities: []string{"cap_net_admin"}}
	got = checkPodPolicy(cfg, apps)
	if got["net"] != nil || got["ipc"] != nil || got["caps"] == nil || !strings.Contains(got["caps"].Error(), "SYS_MODULE") || strings.Contains(got["caps"].Error(), "NET_ADMIN") {
		t.Errorf("with consent: %v", got)
	}
	cfg.PodPolicy = &config.PodPolicy{AllowPrivileged: true}
	if got := checkPodPolicy(cfg, apps); got["caps"] != nil {
		t.Errorf("allowPrivileged does not cover capabilities: %v", got["caps"])
	}
}

// HOME unset falls back to the user database; with no home to be found at all, host paths cannot be judged,
// so every pod with one is refused.
func TestAnUnknownHomeRefusesHostPaths(t *testing.T) {
	cfg, root := hostPathFixture(t)
	t.Setenv("HOME", "")
	if home, err := agentHome(); err == nil && home != "/" && mount(cfg, filepath.Join(home, ".ssh")) == nil {
		t.Errorf("%s/.ssh was allowed with HOME unset", home)
	}
	lookup := agentHome
	t.Cleanup(func() { agentHome = lookup })
	agentHome = func() (string, error) { return "", os.ErrNotExist }
	if err := mount(cfg, filepath.Join(root, "data")); err == nil || !strings.Contains(err.Error(), "cannot find the agent's home folder") {
		t.Errorf("a host path was judged although the agent's home is unknown: %v", err)
	}
	if got := checkPodPolicy(cfg, []model.Application{{Name: "plain"}}); len(got) != 0 {
		t.Errorf("a pod without host paths was refused: %v", got)
	}
	// The checks that need no path still hold.
	got := checkPodPolicy(cfg, []model.Application{{Name: "caps", Capabilities: []string{"SYS_ADMIN"}}, {Name: "net", HostNetwork: true},
		{Name: "ipc", HostIPC: true}, {Name: "pid", HostPID: true}, {Name: "priv", Privileged: true}})
	if len(got) != 5 {
		t.Errorf("an unknown home let pods past the other checks: %v", got)
	}
}

const appMountingTheAgentsState = `apiVersion: v1
kind: Pod
metadata: {name: api}
spec:
  containers:
    - name: api
      image: registry.example.com/api@sha256:aaaa
      volumeMounts:
        - {name: PARENT, mountPath: /data, subPath: "SUB"}
  volumes:
    - name: PARENT
      hostPath: {path: HOSTPATH}
---
apiVersion: gitops.podcd.io/v1
kind: Host
metadata: {name: vm-1}
spec:
  applications: [api]
`

const otherApp = `---
apiVersion: v1
kind: Pod
metadata: {name: other}
spec:
  containers:
    - name: other
      image: registry.example.com/other@sha256:bbbb
`

// In a reconcile a subPath into the agent's state refuses that pod alone: it is not applied, the host's
// other pods are, and the error names it.
func TestAReconcileRefusesAPodMountingTheAgentsState(t *testing.T) {
	rt := newFakeRuntime()
	e, repoDir := newTestEngine(t, rt, appWithPullSecrets)
	parent, sub := filepath.Split(e.cfg.StateDir)
	docs := strings.NewReplacer("PARENT", "state", "HOSTPATH", parent, "SUB", sub, "applications: [api]", "applications: [api, other]").Replace(appMountingTheAgentsState) + otherApp
	writeRepo(t, repoDir, docs)
	_, err := e.Reconcile(context.Background(), Options{SkipHealth: true})
	if err == nil || !strings.Contains(err.Error(), "host path "+e.cfg.StateDir+" reaches") {
		t.Fatalf("want the subPath refused, got %v", err)
	}
	if !slices.Equal(rt.applied, []string{"other"}) {
		t.Fatalf("applied %v; want only the pod the policy allows", rt.applied)
	}
	// plan shows the same: the refused pod's error, and the plan for the others with it.
	planned, err := e.Plan(context.Background())
	if err == nil || !strings.Contains(err.Error(), "host path "+e.cfg.StateDir+" reaches") || !slices.Contains(planned.Desired.Names(), "other") || slices.Contains(planned.Desired.Names(), "api") {
		t.Fatalf("plan: desired %v, error %v", planned.Desired.Names(), err)
	}
	e.cfg.PodPolicy = &config.PodPolicy{AllowAgentPaths: []string{filepath.Clean(parent), e.cfg.StateDir}}
	if _, err := e.Reconcile(context.Background(), Options{SkipHealth: true}); err != nil {
		t.Fatalf("allowAgentPaths did not lift the block: %v", err)
	}
	if !slices.Contains(rt.applied, "api") {
		t.Fatalf("applied %v; want api once it is allowed", rt.applied)
	}
}
