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
