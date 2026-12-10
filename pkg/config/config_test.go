package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/podcd/podcd/pkg/model"
)

// writeTree writes files into a temporary directory and returns its path.
func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func loadIndex(t *testing.T, files map[string]string) *Index {
	t.Helper()
	ix := NewIndex()
	if err := ix.LoadTree("test", writeTree(t, files)); err != nil {
		t.Fatalf("loading tree: %v", err)
	}
	return ix
}

const digest = "@sha256:1111111111111111111111111111111111111111111111111111111111111111"

func baseFiles() map[string]string {
	return map[string]string{
		"apps/api.yaml": `
apiVersion: v1
kind: Pod
metadata:
  name: api
spec:
  containers:
    - name: api
      image: example.com/api` + digest + `
      ports:
        - containerPort: 8080
          hostPort: 8080
      env:
        - name: APP_ENV
          value: default
        - name: LOG_LEVEL
          value: info
`,
		"apps/frontend.yaml": `
apiVersion: v1
kind: Pod
metadata:
  name: frontend
spec:
  containers:
    - name: frontend
      image: example.com/frontend` + digest + `
      ports:
        - containerPort: 80
          hostPort: 8081
`,
		"envs/production.yaml": `
apiVersion: gitops.podcd.io/v1
kind: Environment
metadata:
  name: production
spec:
  overrides:
    api:
      spec:
        containers:
          - name: api
            env:
              - name: APP_ENV
                value: production
`,
		"groups/web.yaml": `
apiVersion: gitops.podcd.io/v1
kind: Group
metadata:
  name: web
spec:
  applications: [api, frontend]
  overrides:
    api:
      spec:
        containers:
          - name: api
            env:
              - name: LOG_LEVEL
                value: warn
`,
		"hosts/prod-web-01.yaml": `
apiVersion: gitops.podcd.io/v1
kind: Host
metadata:
  name: prod-web-01
spec:
  environment: production
  groups: [web]
`,
	}
}

func TestResolveInheritance(t *testing.T) {
	ix := loadIndex(t, baseFiles())
	got, err := ix.Resolve(context.Background(), ResolveOptions{Host: "prod-web-01"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(got.Applications) != 2 {
		t.Fatalf("want 2 applications, got %d", len(got.Applications))
	}
	// Sorted output, always.
	if got.Applications[0].Name != "api" || got.Applications[1].Name != "frontend" {
		t.Fatalf("applications are not sorted: %v", got.Names())
	}
	api := got.Applications[0]
	// Environment beats the Application default; the group beats the environment.
	if api.Env["APP_ENV"] != "production" {
		t.Errorf("APP_ENV = %q, want production (environment override)", api.Env["APP_ENV"])
	}
	if api.Env["LOG_LEVEL"] != "warn" {
		t.Errorf("LOG_LEVEL = %q, want warn (group override beats environment)", api.Env["LOG_LEVEL"])
	}
	if api.RestartPolicy != "always" {
		t.Errorf("restart policy = %q, want the always default", api.RestartPolicy)
	}
	// Port shorthand "8081:80".
	fe := got.Applications[1]
	if len(fe.Ports) != 1 || fe.Ports[0].Host != 8081 || fe.Ports[0].Container != 80 || fe.Ports[0].Protocol != "tcp" {
		t.Errorf("frontend ports = %+v, want 8081->80/tcp", fe.Ports)
	}
}

func TestHostOverrideBeatsGroup(t *testing.T) {
	files := baseFiles()
	files["hosts/prod-web-01.yaml"] = `
apiVersion: gitops.podcd.io/v1
kind: Host
metadata:
  name: prod-web-01
spec:
  environment: production
  groups: [web]
  overrides:
    api:
      spec:
        containers:
          - name: api
            env:
              - name: LOG_LEVEL
                value: debug
  excludeApplications: [frontend]
`
	ix := loadIndex(t, files)
	got, err := ix.Resolve(context.Background(), ResolveOptions{Host: "prod-web-01"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(got.Applications) != 1 {
		t.Fatalf("exclude did not drop frontend: %v", got.Names())
	}
	if got.Applications[0].Env["LOG_LEVEL"] != "debug" {
		t.Errorf("host override did not win: %v", got.Applications[0].Env)
	}
}

func TestGroupOrderIsDeterministic(t *testing.T) {
	files := baseFiles()
	files["groups/edge.yaml"] = `
apiVersion: gitops.podcd.io/v1
kind: Group
metadata:
  name: edge
spec:
  overrides:
    api:
      spec:
        containers:
          - name: api
            env:
              - name: LOG_LEVEL
                value: trace
`
	files["hosts/prod-web-01.yaml"] = `
apiVersion: gitops.podcd.io/v1
kind: Host
metadata:
  name: prod-web-01
spec:
  environment: production
  groups: [web, edge]
`
	ix := loadIndex(t, files)
	for i := 0; i < 5; i++ {
		got, err := ix.Resolve(context.Background(), ResolveOptions{Host: "prod-web-01"})
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		// The later group in the host's list wins, every time.
		if got.Applications[0].Env["LOG_LEVEL"] != "trace" {
			t.Fatalf("run %d: LOG_LEVEL = %q, want trace", i, got.Applications[0].Env["LOG_LEVEL"])
		}
	}
}

func TestImageMayBeATag(t *testing.T) {
	files := baseFiles()
	files["apps/api.yaml"] = `
apiVersion: v1
kind: Pod
metadata:
  name: api
spec:
  containers:
    - name: api
      image: example.com/api:latest
`
	ix := loadIndex(t, files)
	got, err := ix.Resolve(context.Background(), ResolveOptions{Host: "prod-web-01"})
	if err != nil {
		t.Fatalf("a tag is an acceptable image reference: %v", err)
	}
	if got.Applications[0].Image != "example.com/api:latest" {
		t.Errorf("image = %q", got.Applications[0].Image)
	}
}

func TestAllowMutableImageIsNotAField(t *testing.T) {
	// The field that used to relax the digest rule is gone with the rule, and
	// is rejected like any other unknown field.
	files := baseFiles()
	files["apps/api.yaml"] = `
apiVersion: v1
kind: Pod
metadata:
  name: api
spec:
  containers:
    - name: api
      image: example.com/api:latest
  allowMutableImage: true
`
	dir := writeTree(t, files)
	if err := NewIndex().LoadTree("repo", dir); err == nil || !strings.Contains(err.Error(), "allowMutableImage") {
		t.Fatalf("allowMutableImage should be rejected as an unknown field, got %v", err)
	}
}

func TestDuplicateApplicationIsAnError(t *testing.T) {
	ix := NewIndex()
	dir := writeTree(t, baseFiles())
	if err := ix.LoadTree("repo-a", dir); err != nil {
		t.Fatal(err)
	}
	err := ix.LoadTree("repo-b", dir)
	if err == nil {
		t.Fatal("the same Application in two repositories must be an error")
	}
	if !strings.Contains(err.Error(), "defined twice") {
		t.Errorf("error should name the conflict, got: %v", err)
	}
}

func TestUnknownHostIsAnError(t *testing.T) {
	ix := loadIndex(t, baseFiles())
	_, err := ix.Resolve(context.Background(), ResolveOptions{Host: "not-a-host"})
	if err == nil || !strings.Contains(err.Error(), "no Host document") {
		t.Fatalf("want a clear unknown-host error, got: %v", err)
	}
}

func TestMissingApplicationDefinitionIsAnError(t *testing.T) {
	files := baseFiles()
	delete(files, "apps/frontend.yaml")
	ix := loadIndex(t, files)
	_, err := ix.Resolve(context.Background(), ResolveOptions{Host: "prod-web-01"})
	if err == nil || !strings.Contains(err.Error(), "no Pod defines it") {
		t.Fatalf("want an error about the undefined workload, got: %v", err)
	}
}

func TestHostPortConflictIsAnError(t *testing.T) {
	files := baseFiles()
	files["apps/frontend.yaml"] = `
apiVersion: v1
kind: Pod
metadata:
  name: frontend
spec:
  containers:
    - name: frontend
      image: example.com/frontend` + digest + `
      ports:
        - containerPort: 80
          hostPort: 8080
`
	files["apps/worker.yaml"] = "apiVersion: v1\nkind: Pod\nmetadata: {name: worker}\nspec: {containers: [{name: worker, image: example.com/worker" + digest + "}]}\n"
	files["groups/web.yaml"] = strings.Replace(files["groups/web.yaml"], "[api, frontend]", "[api, frontend, worker]", 1)
	ix := loadIndex(t, files)
	desired, err := ix.Resolve(context.Background(), ResolveOptions{Host: "prod-web-01"})
	if err == nil || !strings.Contains(err.Error(), "both publish host port 8080") {
		t.Fatalf("want a port conflict error, got: %v", err)
	}
	// Both applications are refused on their own; the others still compile.
	var refused *ProvisioningError
	if !errors.As(err, &refused) || len(refused.Applications) != 2 || refused.Applications["api"] == nil || refused.Applications["frontend"] == nil {
		t.Fatalf("want api and frontend refused on their own, got %#v", err)
	}
	if len(desired.Applications) != 1 || desired.Applications[0].Name != "worker" {
		t.Fatalf("want worker alone in the desired state, got %+v", desired.Applications)
	}
}

func TestUnknownFieldIsRejected(t *testing.T) {
	ix := NewIndex()
	err := ix.LoadTree("test", writeTree(t, map[string]string{
		"a.yaml": `
apiVersion: v1
kind: Pod
metadata:
  name: api
spec:
  containers:
    - name: api
      imagee: example.com/api` + digest + `
`}))
	if err == nil || !strings.Contains(err.Error(), "imagee") {
		t.Fatalf("a misspelled field must fail loudly, got: %v", err)
	}
}

func TestOverrideForApplicationNotOnHost(t *testing.T) {
	override := func(app string) string {
		return `
  overrides:
    ` + app + `:
      spec:
        containers:
          - name: ` + app + `
            env:
              - name: X
                value: "1"
`
	}
	group := func(app string) string {
		return `
apiVersion: gitops.podcd.io/v1
kind: Group
metadata:
  name: web
spec:
  applications: [api]` + override(app)
	}

	// frontend is defined, just not on prod-web-01: allowed at the group layer.
	files := baseFiles()
	files["groups/web.yaml"] = group("frontend")
	ix := loadIndex(t, files)
	if _, err := ix.Resolve(context.Background(), ResolveOptions{Host: "prod-web-01"}); err != nil {
		t.Fatalf("a group override for an application another member runs must not fail this host: %v", err)
	}

	// frontnd is nobody's application: a typo, reported.
	files["groups/web.yaml"] = group("frontnd")
	ix = loadIndex(t, files)
	_, err := ix.Resolve(context.Background(), ResolveOptions{Host: "prod-web-01"})
	if err == nil || !strings.Contains(err.Error(), "no Pod defines it") {
		t.Fatalf("a group override for an undefined application should be reported, got: %v", err)
	}

	// The host itself overriding what it does not run is stale, reported.
	files = baseFiles()
	files["groups/web.yaml"] = group("api")
	files["hosts/prod-web-01.yaml"] = `
apiVersion: gitops.podcd.io/v1
kind: Host
metadata:
  name: prod-web-01
spec:
  groups: [web]` + override("frontend")
	ix = loadIndex(t, files)
	_, err = ix.Resolve(context.Background(), ResolveOptions{Host: "prod-web-01"})
	if err == nil || !strings.Contains(err.Error(), "does not run") {
		t.Fatalf("a host override for an application it does not run should be reported, got: %v", err)
	}
}

func TestAgentConfigDefaultsAndValidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.yaml")
	if err := os.WriteFile(path, []byte(`
host: prod-web-01
interval: 30s
envFile: /etc/podcd/agent.env
repository:
  name: infrastructure
  url: https://example.com/infra.git
  revision: main
`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadAgentConfig(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Interval.String() != "30s" {
		t.Errorf("interval = %v, want 30s (durations must parse from YAML)", cfg.Interval)
	}
	if cfg.Runtime != "podman" {
		t.Errorf("runtime default = %q, want podman", cfg.Runtime)
	}
	if !cfg.PruneEnabled() {
		t.Error("prune should default to on")
	}
	if cfg.StateDir == "" || cfg.UnitDir == "" {
		t.Error("state and unit directories must have defaults")
	}
}

func TestAgentConfigRejectsAMissingRepository(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.yaml")
	if err := os.WriteFile(path, []byte("host: x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadAgentConfig(path); err == nil || !strings.Contains(err.Error(), "no repository") {
		t.Fatalf("want an error about the missing repository, got: %v", err)
	}
}

func TestAgentConfigRejectsBadValuesPaths(t *testing.T) {
	base := AgentConfig{
		EnvFile:    "/etc/podcd/agent.env",
		Runtime:    "podman",
		LogFormat:  "text",
		Repository: RepositorySpec{Name: "infra", URL: "https://example.com/infra.git"},
	}
	for _, tc := range []struct {
		name  string
		value string
	}{
		{"absolute", "/etc/passwd"},
		{"escaping", "../../secrets.yaml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			cfg.Repository = RepositorySpec{Name: "infra", URL: "https://example.com/infra.git", Values: []string{tc.value}}
			if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "values file") {
				t.Fatalf("want a values-file error for %q, got: %v", tc.value, err)
			}
		})
	}

	cfg := base
	cfg.Repository = RepositorySpec{Name: "infra", URL: "https://example.com/infra.git", Values: []string{"values/prod.yaml"}}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("a relative values path should validate cleanly: %v", err)
	}
}

// envFile is where this host's secrets are, so the agent never guesses it: a
// config that does not name one is invalid, whatever the environment says,
// and the one it names is taken as written.
func TestEnvFileIsRequiredAndNeverDefaulted(t *testing.T) {
	t.Setenv("PODCD_CONFIG", "")
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.yaml")
	const repo = "repository:\n  name: infra\n  url: https://example.com/infra.git\n"

	if err := os.WriteFile(path, []byte(repo), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadAgentConfig(path); err == nil || !strings.Contains(err.Error(), "envFile is not set") {
		t.Fatalf("a config without envFile must be refused, got: %v", err)
	}

	if err := os.WriteFile(path, []byte(repo+"envFile: /run/secrets/agent.env\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadAgentConfig(path)
	if err != nil || cfg.EnvFile != "/run/secrets/agent.env" {
		t.Fatalf("envFile must be exactly what the document says: %q %v", cfg.EnvFile, err)
	}

	if got, want := EnvFileBeside(path), filepath.Join(dir, "agent.env"); got != want {
		t.Fatalf("EnvFileBeside(%s) = %q, want %q", path, got, want)
	}
	if DefaultAgentConfig().EnvFile != "" {
		t.Fatal("DefaultAgentConfig must not carry an envFile: config create decides it, per config")
	}
}

func TestImagePruneDefaultsOff(t *testing.T) {
	base := "envFile: /e\nrepository: {url: https://example.com/r.git}\n"
	for src, want := range map[string]time.Duration{
		base:                    0,
		base + "imagePrune: 0s": 0,
		base + "imagePrune: 6h": 6 * time.Hour,
	} {
		cfg, err := ParseAgentConfig([]byte(src))
		if err != nil {
			t.Fatalf("%q: %v", src, err)
		}
		if cfg.ImagePrune != want {
			t.Errorf("%q: imagePrune = %s, want %s", src, cfg.ImagePrune, want)
		}
	}
	if _, err := ParseAgentConfig([]byte(base + "imagePrune: -1h")); err == nil {
		t.Error("a negative imagePrune must be refused")
	}
}

func TestMetricsAreOffWithALoopbackDefault(t *testing.T) {
	cfg, err := ParseAgentConfig([]byte("envFile: /e\nrepository: {url: https://example.com/r.git}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MetricsEnabled || cfg.MetricsAddress != "127.0.0.1:9464" {
		t.Errorf("metricsEnabled = %v, metricsAddress = %q", cfg.MetricsEnabled, cfg.MetricsAddress)
	}
}

func TestMetricsAddressMustBeHostPort(t *testing.T) {
	base := "envFile: /e\nrepository: {url: https://example.com/r.git}\n"
	for addr, ok := range map[string]bool{
		`""`:              true,
		"127.0.0.1:9464":  true,
		":9464":           true,
		"9464":            false,
		"localhost:":      false,
		"localhost:99999": false,
		"localhost:http":  false,
	} {
		_, err := ParseAgentConfig([]byte(base + "metricsAddress: " + addr))
		if (err == nil) != ok {
			t.Errorf("metricsAddress %s: err = %v, want ok = %v", addr, err, ok)
		}
	}
}

// A port published on every address clashes with the same port on one address; two distinct addresses do not.
// 0.0.0.0 beside an IPv6 address is a warning only: rootless podman cannot start the pair, other runtimes can.
func TestHostPortConflictsTreatEveryAddressAsOverlapping(t *testing.T) {
	apps := func(a, b string) []model.Application {
		return []model.Application{
			{Name: "a", Ports: []model.Port{{Host: 80, Container: 80, Protocol: "tcp", HostIP: a}}},
			{Name: "b", Ports: []model.Port{{Host: 80, Container: 80, Protocol: "tcp", HostIP: b}}},
		}
	}
	for _, tc := range []struct {
		a, b        string
		clash, warn bool
	}{
		{"", "127.0.0.1", true, false}, {"0.0.0.0", "10.0.0.1", true, false}, {"10.0.0.1", "::", true, false},
		{"10.0.0.1", "10.0.0.1", true, false}, {"10.0.0.1", "10.0.0.2", false, false}, {"::0", "127.0.0.1", true, false},
		{"0:0:0:0:0:0:0:0", "::1", true, false}, {"::1", "0:0:0:0:0:0:0:1", true, false},
		{"::ffff:127.0.0.1", "127.0.0.1", true, false}, {"0.0.0.0", "::", true, false}, {"", "fd00::1", true, false},
		{"0.0.0.0", "::1", false, true}, {"::1", "0.0.0.0", false, true}, {"0.0.0.0", "fd00::1", false, true},
		{"127.0.0.1", "::1", false, false}, {"10.0.0.1", "fd00::1", false, false},
	} {
		problems, warnings := checkHostPortConflicts(apps(tc.a, tc.b))
		if len(problems) > 0 != tc.clash || len(warnings) > 0 != tc.warn {
			t.Errorf("%q and %q: clash %v warn %v, want %v %v", tc.a, tc.b, len(problems) > 0, len(warnings) > 0, tc.clash, tc.warn)
		}
	}
}

// A hostIP is compared as an address, so one that does not parse is refused rather than compared as text.
func TestHostIPMustBeAnAddress(t *testing.T) {
	files := baseFiles()
	files["apps/api.yaml"] = strings.Replace(files["apps/api.yaml"], "hostPort: 8080", "hostPort: 8080\n          hostIP: \"[::]\"", 1)
	if !strings.Contains(files["apps/api.yaml"], "hostIP") {
		t.Fatal("fixture did not take the hostIP")
	}
	_, err := loadIndex(t, files).Resolve(context.Background(), ResolveOptions{Host: "prod-web-01"})
	if err == nil || !strings.Contains(err.Error(), `hostIP "[::]" is not an IP address`) {
		t.Fatalf("want the hostIP refused, got %v", err)
	}
}

// retryLimit defaults to 5 and degradedRetryInterval to 1h; both keep an explicit 0 and refuse a negative value (#64).
func TestRetryLimitAndDegradedRetryInterval(t *testing.T) {
	for doc, want := range map[string]string{
		"":                             "5 1h0m0s",
		"retryLimit: 0\n":              "0 1h0m0s",
		"degradedRetryInterval: 0s\n":  "5 0s",
		"retryLimit: -1\n":             "retryLimit -1 must not be negative",
		"degradedRetryInterval: -1s\n": "degradedRetryInterval -1s must not be negative",
	} {
		path := filepath.Join(t.TempDir(), "agent.yaml")
		if err := os.WriteFile(path, []byte(doc+"envFile: /etc/podcd/agent.env\nrepository:\n  name: infra\n  url: https://example.com/infra.git\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadAgentConfig(path)
		got := fmt.Sprintf("%d %s", cfg.RetryLimit, cfg.DegradedRetryInterval)
		if err != nil {
			got = err.Error()
		}
		if !strings.Contains(got, want) {
			t.Errorf("%q: got %q, want %q", doc, got, want)
		}
	}
}

// A set PODCD_CONFIG is the only place looked at: a typo in it must fail,
// never fall back to the live config in the user's home.
func TestPodcdConfigNamingAMissingFileFails(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	live := filepath.Join(home, ".config", "podcd", "agent.yaml")
	if err := os.MkdirAll(filepath.Dir(live), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(live, []byte("envFile: /e\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "typo.yaml")
	t.Setenv("PODCD_CONFIG", missing)

	got, err := FindAgentConfig()
	if err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("FindAgentConfig() = %q, %v; want an error naming %s", got, err, missing)
	}
	if DefaultConfigPath() != missing {
		t.Fatalf("DefaultConfigPath() = %q, want %q", DefaultConfigPath(), missing)
	}

	t.Setenv("PODCD_CONFIG", "")
	if got, err := FindAgentConfig(); err != nil || got != live {
		t.Fatalf("without PODCD_CONFIG, FindAgentConfig() = %q, %v; want %s", got, err, live)
	}
}

func TestARepositoryURLWithAPasswordIsAWarning(t *testing.T) {
	for url, warned := range map[string]bool{
		"https://user:token@example.com/infra.git": true,
		"https://:token@example.com/infra.git":     true,
		"https://ghp_token@github.com/infra.git":   true,
		"ssh://git@example.com/infra.git":          false,
		"git@example.com:infra.git":                false,
	} {
		cfg := minimal()
		cfg.Repository.URL = url
		if err := cfg.Validate(); err != nil {
			t.Errorf("%s: want valid, got %v", url, err)
		}
		w := cfg.Warnings()
		if got := len(w) == 1 && strings.Contains(w[0], "repository.auth.token") && !strings.Contains(w[0], "token@"); got != warned {
			t.Errorf("%s: warned=%v, want %v (%v)", url, got, warned, w)
		}
	}
}
