package config

import (
	"context"
	"strings"
	"testing"
)

// One template must not produce unbounded output: a short loop that renders megabytes is refused.
func TestRenderTemplateBoundsItsOutput(t *testing.T) {
	out, err := renderTemplate("big.yaml.tpl", []byte(`{{range 500000}}0123456789{{end}}`), Values{})
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("want the 5 MB render refused, got %d bytes, %v", len(out), err)
	}
	if out, err := renderTemplate("small.yaml.tpl", []byte(`{{range 1000}}0123456789{{end}}`), Values{}); err != nil || len(out) != 10000 {
		t.Fatalf("a small render must pass: %d bytes, %v", len(out), err)
	}
}

// The Pod name is the application's identity; an override must not change it.
func TestOverrideCannotRenameThePlayedPod(t *testing.T) {
	ix := loadIndex(t, map[string]string{
		"app.yaml": `
apiVersion: v1
kind: Pod
metadata: {name: web}
spec:
  containers:
    - name: web
      image: nginx
`,
		"host.yaml": `
apiVersion: gitops.podcd.io/v1
kind: Host
metadata: {name: vm-1}
spec:
  applications: [web]
  overrides:
    web:
      metadata: {name: db}
`,
	})
	_, err := ix.Resolve(context.Background(), ResolveOptions{Host: "vm-1"})
	if err == nil || !strings.Contains(err.Error(), `cannot rename the Pod ("web" to "db")`) {
		t.Fatalf("want the rename refused, got %v", err)
	}
}

const hostVM1Web = `
apiVersion: gitops.podcd.io/v1
kind: Host
metadata: {name: vm-1}
spec: {applications: [web]}
`

// An optional Secret that is not defined must vanish from the played Pod: left in, kube play looks it up
// in the agent user's own podman secret store. A defined one stays.
func TestAnOptionalSecretThatIsNotDefinedIsNotPlayed(t *testing.T) {
	manifest, err := resolvePod(t, map[string]string{"host.yaml": hostVM1Web, "app.yaml": `
apiVersion: v1
kind: Secret
metadata: {name: present}
stringData: {k: v}
---
apiVersion: v1
kind: Pod
metadata: {name: web}
spec:
  initContainers:
    - name: init
      image: nginx
      envFrom: [{secretRef: {name: absent-init, optional: true}}]
  containers:
    - name: web
      image: nginx
      envFrom:
        - secretRef: {name: absent-envfrom, optional: true}
        - secretRef: {name: present}
      env:
        - name: A
          valueFrom: {secretKeyRef: {name: absent-env, key: k, optional: true}}
      volumeMounts:
        - {name: creds, mountPath: /creds}
        - {name: both, mountPath: /both}
  volumes:
    - name: creds
      secret: {secretName: absent-volume, optional: true}
    - name: both
      projected:
        sources:
          - secret: {name: absent-projected, optional: true}
          - secret: {name: present}
`}, "vm-1")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(manifest, "absent") {
		t.Errorf("an undefined optional Secret is still referenced:\n%s", manifest)
	}
	if strings.Count(manifest, "name: web.present") < 3 || !strings.Contains(manifest, "emptyDir") {
		t.Errorf("want the defined Secret kept and the secret volume emptied:\n%s", manifest)
	}
}

// Network=host would put the pod on the host's network without hostNetwork saying so.
func TestTheHostNetworkIsNotANetworkToJoin(t *testing.T) {
	for _, name := range []string{"host", "Host"} {
		_, err := resolvePod(t, map[string]string{"host.yaml": hostVM1Web, "app.yaml": `
apiVersion: v1
kind: Pod
metadata: {name: web, annotations: {io.podcd.networks: "backend,` + name + `"}}
spec: {containers: [{name: web, image: nginx}]}
`}, "vm-1")
		if err == nil || !strings.Contains(err.Error(), "hostNetwork: true") {
			t.Errorf("%s: want the network refused, got %v", name, err)
		}
	}
}

// Every template that does not render is reported at once, not one per commit.
func TestEveryBrokenTemplateIsReported(t *testing.T) {
	broken := "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: %s}\ndata: {k: '{{ required \"%s must be set\" .Values.%s }}'}\n"
	ix := loadIndex(t, map[string]string{
		"host.yaml":  "apiVersion: gitops.podcd.io/v1\nkind: Host\nmetadata: {name: vm-1}\n",
		"a.yaml.tpl": strings.NewReplacer("%s", "a").Replace(broken),
		"b.yaml.tpl": strings.NewReplacer("%s", "b").Replace(broken),
	})
	_, err := ix.Resolve(context.Background(), ResolveOptions{Host: "vm-1"})
	if err == nil || !strings.Contains(err.Error(), "a must be set") || !strings.Contains(err.Error(), "b must be set") {
		t.Fatalf("want both templates reported, got %v", err)
	}
}

// Dropping an absent optional Secret for one host must not edit the document loaded from Git: a host
// resolved later from the same index, where the Secret exists, keeps the reference.
func TestDroppingAnOptionalSecretLeavesTheLoadedPodAlone(t *testing.T) {
	ix := loadIndex(t, map[string]string{ //nolint:gosec // test fixture, not a credential
		"hosts.yaml": "apiVersion: gitops.podcd.io/v1\nkind: Host\nmetadata: {name: vm-1}\nspec: {applications: [web]}\n---\n" +
			"apiVersion: gitops.podcd.io/v1\nkind: Host\nmetadata: {name: vm-2}\nspec: {applications: [web], values: [vm2.yaml]}\n",
		"vm2.yaml":       "withCreds: true\n",
		"creds.yaml.tpl": "{{ if .Values.withCreds }}apiVersion: v1\nkind: Secret\nmetadata: {name: creds}\nstringData: {k: v}\n{{ end }}",
		"web.yaml": `
apiVersion: v1
kind: Pod
metadata: {name: web}
spec:
  containers:
    - name: web
      image: nginx
      envFrom: [{secretRef: {name: creds, optional: true}}]
`,
	})
	ctx := context.Background()
	for _, host := range []string{"vm-1", "vm-2"} {
		got, err := ix.Resolve(ctx, ResolveOptions{Host: host})
		if err != nil {
			t.Fatal(err)
		}
		has := strings.Contains(string(got.Applications[0].Manifest), "secretRef")
		if want := host == "vm-2"; has != want {
			t.Errorf("%s: secretRef in manifest = %v, want %v:\n%s", host, has, want, got.Applications[0].Manifest)
		}
	}
}

// Podman keeps played Secrets in one store per user and removes them when any pod naming them stops, so each
// application plays its own copy, <app>.<name>, with every reference pointed at it.
func TestEachApplicationPlaysItsOwnCopyOfASharedSecret(t *testing.T) {
	pod := func(name string) string {
		return `apiVersion: v1
kind: Pod
metadata: {name: ` + name + `}
spec:
  containers:
    - name: c
      image: nginx
      envFrom: [{secretRef: {name: db}}]
      env: [{name: P, valueFrom: {secretKeyRef: {name: db, key: k}}}]
  volumes:
    - {name: v, secret: {secretName: db}}
    - {name: p, projected: {sources: [{secret: {name: db}}]}}
`
	}
	ix := loadIndex(t, map[string]string{ //nolint:gosec // test fixture, not a credential
		"host.yaml":   "apiVersion: gitops.podcd.io/v1\nkind: Host\nmetadata: {name: vm-1}\nspec: {applications: [api, web]}\n",
		"secret.yaml": "apiVersion: v1\nkind: Secret\nmetadata: {name: db}\nstringData: {k: x}\n",
		"api.yaml":    pod("api"),
		"web.yaml":    pod("web"),
	})
	got, err := ix.Resolve(context.Background(), ResolveOptions{Host: "vm-1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, app := range got.Applications {
		manifest := string(app.Manifest)
		if n := strings.Count(manifest, app.Name+".db"); n != 5 || strings.Contains(manifest, "name: db\n") || strings.Contains(manifest, "secretName: db\n") {
			t.Errorf("%s: want the Secret and its four references named %s.db, found %d:\n%s", app.Name, app.Name, n, manifest)
		}
	}
	if ix.Secrets["db"].Spec.Name != "db" || ix.Pods["api"].Spec.Spec.Volumes[0].Secret.SecretName != "db" {
		t.Error("scoping changed the documents loaded from Git")
	}
}

// The played name <app>.<secret> must fit podman's 253 characters.
func TestAScopedSecretNameMustFitPodman(t *testing.T) {
	long := strings.Repeat("s", 250)
	ix := loadIndex(t, map[string]string{ //nolint:gosec // test fixture, not a credential
		"host.yaml":   "apiVersion: gitops.podcd.io/v1\nkind: Host\nmetadata: {name: vm-1}\nspec: {applications: [api]}\n",
		"secret.yaml": "apiVersion: v1\nkind: Secret\nmetadata: {name: " + long + "}\nstringData: {k: x}\n",
		"api.yaml":    "apiVersion: v1\nkind: Pod\nmetadata: {name: api}\nspec:\n  containers: [{name: c, image: nginx, envFrom: [{secretRef: {name: " + long + "}}]}]\n",
	})
	if _, err := ix.Resolve(context.Background(), ResolveOptions{Host: "vm-1"}); err == nil || !strings.Contains(err.Error(), "more than the 253 that podman accepts") {
		t.Fatalf("want the long name refused, got %v", err)
	}
}
