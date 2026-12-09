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

// A pod may not mount the agent's files, a folder holding one, a path inside its state, nor a symlink to
// any of them; agent.yaml's allow-list lifts the block for exactly the path named.
func TestPodsCannotMountTheAgentsFiles(t *testing.T) {
	root := t.TempDir()
	conf, secretsDir, data := filepath.Join(root, "conf"), filepath.Join(root, "secrets"), filepath.Join(root, "data")
	for _, dir := range []string{conf, secretsDir, data, filepath.Join(root, "state")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{filepath.Join(conf, "agent.env"), filepath.Join(secretsDir, "secret-id")} {
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(data, "innocent")
	if err := os.Symlink(filepath.Join(conf, "agent.env"), link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(root, "run"))

	cfg := config.DefaultAgentConfig()
	cfg.Path = filepath.Join(conf, "agent.yaml")
	cfg.EnvFile = filepath.Join(conf, "agent.env")
	cfg.StateDir = filepath.Join(root, "state")
	cfg.UnitDir = filepath.Join(root, "units")
	cfg.SecretsDir = secretsDir
	cfg.Vault = &config.VaultSpec{AppRole: config.VaultAppRole{RoleID: "env:R", SecretID: "file:secret-id"}} //nolint:gosec // secret references, not credentials

	check := func(path string) error {
		return checkHostPaths(cfg, []model.Application{{Name: "web", HostPaths: []string{path}}})
	}
	for _, path := range []string{
		cfg.EnvFile, cfg.Path, conf, root, "/", link, conf + "/../conf/agent.env",
		filepath.Join(cfg.StateDir, "repos"), cfg.UnitDir, filepath.Join(secretsDir, "secret-id"),
		filepath.Join(root, "run", "podman", "podman.sock"), "/var/run/docker.sock", "/proc",
	} {
		if err := check(path); err == nil || !strings.Contains(err.Error(), "podPolicy.allowHostPaths") {
			t.Errorf("hostPath %s was allowed: %v", path, err)
		}
	}
	for _, path := range []string{data, "/var/log/journal", "/etc/machine-id", filepath.Join(root, "confidential")} {
		if err := check(path); err != nil {
			t.Errorf("hostPath %s: %v", path, err)
		}
	}

	cfg.PodPolicy = &config.PodPolicy{AllowHostPaths: []string{"/"}}
	if err := check("/"); err != nil {
		t.Errorf("an allowed path was refused: %v", err)
	}
	if err := check(conf); err == nil {
		t.Error("allowing / also allowed the agent's folder")
	}
}

const appMountingTheAgentsState = `apiVersion: v1
kind: Pod
metadata: {name: api}
spec:
  containers:
    - name: api
      image: registry.example.com/api@sha256:aaaa
  volumes:
    - name: unmounted
      hostPath: {path: STATE}
---
apiVersion: gitops.podcd.io/v1
kind: Host
metadata: {name: vm-1}
spec:
  applications: [api]
`

// The block holds in a reconcile, for a volume no container mounts too, and nothing is applied.
func TestAReconcileRefusesAPodMountingTheAgentsState(t *testing.T) {
	rt := newFakeRuntime()
	e, repoDir := newTestEngine(t, rt, appWithPullSecrets)
	writeRepo(t, repoDir, strings.ReplaceAll(appMountingTheAgentsState, "STATE", e.cfg.StateDir))
	if _, err := e.Reconcile(context.Background(), Options{SkipHealth: true}); err == nil || !strings.Contains(err.Error(), "application api: hostPath") {
		t.Fatalf("want the pod refused, got %v", err)
	}
	e.cfg.PodPolicy = &config.PodPolicy{AllowHostPaths: []string{e.cfg.StateDir}}
	if _, err := e.Reconcile(context.Background(), Options{SkipHealth: true}); err != nil {
		t.Fatalf("the allow-list did not lift the block: %v", err)
	}
}
