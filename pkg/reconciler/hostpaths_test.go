package reconciler

import (
	"context"
	"os"
	"path/filepath"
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
	return checkHostPaths(cfg, []model.Application{{Name: "web", HostPaths: []string{path}}})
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
		"/proc", "/var/run/docker.sock", "/run/podman/podman.sock", root, "/", link, in("data", "..", "env"),
	} {
		if err := mount(cfg, path); err == nil || !strings.Contains(err.Error(), "can take the agent's access") {
			t.Errorf("host path %s was allowed: %v", path, err)
		}
	}
	for _, path := range []string{in("data"), in("data", "sub"), in("secrets", "other"), in("not-there-yet"), "/var/log/journal", "/etc/machine-id"} {
		if err := mount(cfg, path); err != nil {
			t.Errorf("host path %s: %v", path, err)
		}
	}
}

// An allow-list closes every path outside its folders, and an entry naming a protected path exactly, as
// the pod writes it, opens that path and nothing beneath or above it.
func TestTheAllowListDecidesWhatPodsMount(t *testing.T) {
	cfg, root := hostPathFixture(t)
	in := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }
	if err := os.Symlink("/etc", in("data", "etc")); err != nil {
		t.Fatal(err)
	}
	cfg.PodPolicy = &config.PodPolicy{AllowHostPaths: []string{in("data") + "/", in("env") + "/", "/"}}
	for _, path := range []string{in("data"), in("data", "sub"), in("data", "new"), in("env"), in("env") + "/", "/", "/etc/machine-id"} {
		if err := mount(cfg, path); err != nil {
			t.Errorf("host path %s: %v", path, err)
		}
	}
	for _, path := range []string{in("env", "agent.env"), root, in("home"), "/proc"} {
		if err := mount(cfg, path); err == nil {
			t.Errorf("host path %s was allowed by an entry for another path", path)
		}
	}

	cfg.PodPolicy.AllowHostPaths = []string{in("data")}
	for _, path := range []string{"/etc/machine-id", in("data", "etc"), in("data", "etc", "ssh"), in("secrets", "other")} {
		if err := mount(cfg, path); err == nil || !strings.Contains(err.Error(), "is not inside a folder listed") {
			t.Errorf("host path %s outside the allow-list: %v", path, err)
		}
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

// The block holds in a reconcile: a subPath into the agent's state is refused before anything is applied.
func TestAReconcileRefusesAPodMountingTheAgentsState(t *testing.T) {
	rt := newFakeRuntime()
	e, repoDir := newTestEngine(t, rt, appWithPullSecrets)
	parent, sub := filepath.Split(e.cfg.StateDir)
	writeRepo(t, repoDir, strings.NewReplacer("PARENT", "state", "HOSTPATH", parent, "SUB", sub).Replace(appMountingTheAgentsState))
	_, err := e.Reconcile(context.Background(), Options{SkipHealth: true})
	if err == nil || !strings.Contains(err.Error(), "application api: host path "+e.cfg.StateDir+" reaches") {
		t.Fatalf("want the subPath refused, got %v", err)
	}
	if len(rt.applied) != 0 {
		t.Fatalf("applied %v before the pod was refused", rt.applied)
	}
	e.cfg.PodPolicy = &config.PodPolicy{AllowHostPaths: []string{filepath.Clean(parent), e.cfg.StateDir}}
	if _, err := e.Reconcile(context.Background(), Options{SkipHealth: true}); err != nil {
		t.Fatalf("the allow-list did not lift the block: %v", err)
	}
}
