package config

import (
	"strings"
	"testing"
)

// A mount point is a path inside the container and, for docker, one podcd creates on the host: it may
// not climb out with a .. element.
func TestAMountPathStaysAbsolute(t *testing.T) {
	pod := func(mountPath string) map[string]string {
		files := baseFiles()
		files["apps/api.yaml"] = `
apiVersion: v1
kind: Pod
metadata: {name: api}
spec:
  containers:
    - name: api
      image: registry.example.com/api@sha256:aaaa
      volumeMounts:
        - {name: data, mountPath: "` + mountPath + `"}
  volumes:
    - name: data
      emptyDir: {}
`
		return files
	}
	for _, path := range []string{"/a/../../../escaped", "/..", "data", "../data"} {
		if _, err := resolveOne(t, pod(path)); err == nil || !strings.Contains(err.Error(), "must be absolute and hold no .. element") {
			t.Errorf("mountPath %s: got %v", path, err)
		}
	}
	for _, path := range []string{"/data", "/data/", "/etc/app..d/conf"} {
		if _, err := resolveOne(t, pod(path)); err != nil {
			t.Errorf("mountPath %s: %v", path, err)
		}
	}
}
