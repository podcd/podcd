package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func loadAgent(t *testing.T, yaml string) (AgentConfig, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	return LoadAgentConfig(path)
}

func TestRepoAuthTokenMustBeAReference(t *testing.T) {
	_, err := loadAgent(t, `
host: x
envFile: /etc/podcd/agent.env
repository:
  name: gitops
  url: https://gitlab.com/acme/gitops.git
  auth:
    token: glpat-literal-token
`)
	if err == nil || !strings.Contains(err.Error(), "must be a secret reference") {
		t.Fatalf("a literal token in agent.yaml must be refused, got: %v", err)
	}

	cfg, err := loadAgent(t, `
host: x
envFile: /etc/podcd/agent.env
repository:
  name: gitops
  url: https://gitlab.com/acme/gitops.git
  auth:
    username: gitlab+deploy-token-42
    token: env:GITOPS_TOKEN
`)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Repository.Auth.Token != "env:GITOPS_TOKEN" {
		t.Fatalf("auth not loaded: %+v", cfg.Repository.Auth)
	}
}

func TestRepoAuthIsTokenOrSSHNotBoth(t *testing.T) {
	_, err := loadAgent(t, `
host: x
envFile: /etc/podcd/agent.env
repository:
  name: gitops
  url: git@github.com:acme/gitops.git
  auth:
    token: env:T
    sshKeyPath: ~/.ssh/key
`)
	if err == nil || !strings.Contains(err.Error(), "pick one") {
		t.Fatalf("want an error about both auth kinds, got: %v", err)
	}
}

func TestRegistriesNeedAReferencedPasswordAndUniqueServers(t *testing.T) {
	_, err := loadAgent(t, `
host: x
envFile: /etc/podcd/agent.env
repository: {url: https://example.com/infra.git}
registries:
  - {server: registry.example.com, username: robot, password: hunter2}
  - {server: https://other.example.com, username: robot, password: env:P}
  - {server: other.example.com, username: robot, password: env:P}
  - {server: other.example.com, password: env:P}
`)
	for _, want := range []string{
		"registries[0]: password must be a secret reference",
		"registries[1]: registry server \"https://other.example.com\" must be a host[:port]",
		"registries[3]: server \"other.example.com\" is listed twice",
		"registries[3]: needs a username and password, or a secretRef",
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q in: %v", want, err)
		}
	}

	cfg, err := loadAgent(t, `
host: x
envFile: /etc/podcd/agent.env
repository: {url: https://example.com/infra.git}
registries:
  - {server: "registry.example.com:5000", username: env:REG_USER, password: env:REG_PASS}
`)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Registries) != 1 || cfg.Registries[0].Password != "env:REG_PASS" {
		t.Fatalf("registries not loaded: %+v", cfg.Registries)
	}
}

// Issue #44: the vault block and auth.sshKey. vault: references need the block; the block logs in with
// env: or file: references only; sshKey is a reference and excludes token and sshKeyPath.
func TestVaultBlockAndSSHKey(t *testing.T) {
	const head = "host: x\nenvFile: /etc/podcd/agent.env\nrepository:\n  name: gitops\n  url: git@git.example.com:acme/gitops.git\n"
	const vault = "vault:\n  server: https://bao.example.com:8200\n  appRole: {roleId: env:BAO_ROLE_ID, secretId: env:BAO_SECRET_ID}\n"
	for name, tc := range map[string]struct{ yaml, wantErr string }{
		"sshKey from vault":       {head + "  auth: {sshKey: vault:secret/nodes/x/git/private_key}\n" + vault, ""},
		"token from vault":        {head + "  auth: {token: vault:secret/nodes/x/git/token}\n" + vault, ""},
		"vault ref without block": {head + "  auth: {sshKey: vault:secret/nodes/x/git/private_key}\n", "repository.auth.sshKey is a vault: reference, but agent.yaml has no vault block"},
		"registry ref no block":   {head + "registries: [{server: r.example.com, username: robot, password: vault:secret/r/pw}]\n", "registries[0].password is a vault: reference"},
		"sshKey literal":          {head + "  auth: {sshKey: '-----BEGIN OPENSSH PRIVATE KEY-----'}\n", "auth.sshKey must be a secret reference"},
		"sshKey with sshKeyPath":  {head + "  auth: {sshKey: env:K, sshKeyPath: ~/.ssh/k}\n", "auth.sshKey replaces token and sshKeyPath"},
		"no server":               {head + "vault:\n  appRole: {roleId: env:A, secretId: env:B}\n", "vault.server \"\" must be an http:// or https:// address"},
		"appRole from vault":      {head + "vault:\n  server: https://b\n  appRole: {roleId: env:A, secretId: vault:secret/x/y}\n", "vault.appRole.secretId must be an env: or file: reference"},
		"server scheme typo":      {head + "vault:\n  server: htps://bao.example.com\n  appRole: {roleId: env:A, secretId: env:B}\n", "vault.server \"htps://bao.example.com\" must be an http:// or https:// address"},
		"namespace with a space":  {head + "vault:\n  server: https://bao.example.com\n  namespace: \"team a\"\n  appRole: {roleId: env:A, secretId: env:B}\n", "vault.namespace \"team a\" must not contain spaces or control characters"},
		"appRole literal":         {head + "vault:\n  server: https://b\n  appRole: {roleId: literal, secretId: env:B}\n", "vault.appRole.roleId must be an env: or file: reference"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadAgent(t, tc.yaml)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("got %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// podPolicy paths expand ~ like the other paths in agent.yaml, and a relative one is refused.
func TestPodPolicyPaths(t *testing.T) {
	t.Setenv("HOME", "/home/podcd")
	head := "host: h\nenvFile: /etc/podcd/agent.env\nrepository: {url: https://git.example.com/infra.git}\n"
	cfg, err := loadAgent(t, head+"podPolicy:\n  allowHostPaths: [~/data]\n  allowAgentPaths: [~/.ssh]\n  allowNestedPaths: [~/data/sub]\n")
	if err != nil || cfg.PodPolicy.AllowHostPaths[0] != "/home/podcd/data" || cfg.PodPolicy.AllowAgentPaths[0] != "/home/podcd/.ssh" || cfg.PodPolicy.AllowNestedPaths[0] != "/home/podcd/data/sub" {
		t.Errorf("~ in podPolicy: %+v, %v", cfg.PodPolicy, err)
	}
	for key := range map[string]bool{"allowHostPaths": true, "allowAgentPaths": true, "allowNestedPaths": true} {
		if _, err := loadAgent(t, head+"podPolicy:\n  "+key+": [data]\n"); err == nil || !strings.Contains(err.Error(), "podPolicy."+key+": \"data\" must be an absolute path") {
			t.Errorf("relative %s: %v", key, err)
		}
	}
}

// allowCapabilities takes names with or without CAP_, any case; anything else is refused.
func TestPodPolicyCapabilities(t *testing.T) {
	head := "host: h\nenvFile: /etc/podcd/agent.env\nrepository: {url: https://git.example.com/infra.git}\n"
	if _, err := loadAgent(t, head+"podPolicy:\n  allowCapabilities: [NET_ADMIN, cap_sys_time]\n"); err != nil {
		t.Errorf("valid capabilities: %v", err)
	}
	if _, err := loadAgent(t, head+"podPolicy:\n  allowCapabilities: [\"NET ADMIN\"]\n"); err == nil || !strings.Contains(err.Error(), "not a capability name") {
		t.Errorf("invalid capability: %v", err)
	}
}
