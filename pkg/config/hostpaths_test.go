package config

import (
	"slices"
	"strings"
	"testing"
)

const podWithHostPaths = `
apiVersion: v1
kind: Pod
metadata:
  name: api
  annotations: {ANNOTATION}
spec:
  initContainers:
    - name: prepare
      image: registry.example.com/api@sha256:aaaa
      volumeMounts:
        - {name: data, mountPath: /prepare, subPath: seed}
  containers:
    - name: api
      image: registry.example.com/api@sha256:aaaa
      volumeMounts:
        - {name: data, mountPath: /data, subPath: live/db}
  volumes:
    - name: data
      hostPath: {path: HOSTPATH}
    - name: unmounted
      hostPath: {path: /srv/unmounted}
`

// The host's pod policy judges every host path a pod reaches: volumes no container mounts and subPaths
// too. A path podcd and the runtime would read differently never gets that far.
func TestEveryHostPathOfAPodIsListed(t *testing.T) {
	pod := func(path, annotation string) map[string]string {
		files := baseFiles()
		files["apps/api.yaml"] = strings.NewReplacer("HOSTPATH", path, "ANNOTATION", annotation).Replace(podWithHostPaths)
		return files
	}
	app, err := resolveOne(t, pod("/srv/data", ""))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"/srv/data", "/srv/unmounted", "/srv/data/seed", "/srv/data/live/db"}; !slices.Equal(app.HostPaths, want) {
		t.Errorf("host paths = %v; want %v", app.HostPaths, want)
	}
	for path, want := range map[string]string{
		"~/.config/podcd": "must be an absolute path",
		"../../podcd":     "must be an absolute path",
	} {
		if _, err := resolveOne(t, pod(path, "")); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("hostPath %s: want %q, got %v", path, want, err)
		}
	}
	if _, err := resolveOne(t, pod("/srv/data", `"io.podman.annotations.volumes-from/api": other`)); err == nil || !strings.Contains(err.Error(), "another container's volumes") {
		t.Errorf("volumes-from: got %v", err)
	}
}
