package config

import (
	"slices"
	"strings"
	"testing"

	"github.com/podcd/podcd/pkg/model"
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
        - {name: data, mountPath: /data, subPath: live/db, readOnly: true}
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
	want := []model.HostPath{{Path: "/srv/data"}, {Path: "/srv/unmounted"}, {Path: "/srv/data/seed", Writable: true}, {Path: "/srv/data/live/db"}}
	if !slices.Equal(app.HostPaths, want) {
		t.Errorf("host paths = %v; want %v", app.HostPaths, want)
	}
	for path, want := range map[string]string{
		"~/.config/podcd":      "must be absolute and hold no .. element",
		"../../podcd":          "must be absolute and hold no .. element",
		"/srv/data/link/../up": "must be absolute and hold no .. element",
	} {
		if _, err := resolveOne(t, pod(path, "")); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("hostPath %s: want %q, got %v", path, want, err)
		}
	}
	// A subPath is joined to its volume as written: one that steps through a folder and back out would be judged
	// as the cleaned path, while the runtime may follow a link at that folder first.
	for _, subPath := range []string{"link/../seed", "../seed", "/seed"} {
		files := pod("/srv/data", "")
		files["apps/api.yaml"] = strings.Replace(files["apps/api.yaml"], "subPath: seed", "subPath: "+subPath, 1)
		if _, err := resolveOne(t, files); err == nil || !strings.Contains(err.Error(), "subPath \""+subPath+"\" must be relative and hold no .. element") {
			t.Errorf("subPath %s: got %v", subPath, err)
		}
	}
	for annotation, want := range map[string]string{
		`"io.podman.annotations.volumes-from/api": other`:   "another container's volumes",
		`"io.podman.annotations.cid-file/api": /srv/victim`: "container ID file",
	} {
		if _, err := resolveOne(t, pod("/srv/data", annotation)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("annotation %s: got %v", annotation, err)
		}
	}
	app, err = resolveOne(t, pod("/srv/data", ""))
	if err != nil || app.HostPaths[0].Writable {
		t.Errorf("a volume mounted only through subPaths is not itself writable: %v %v", app.HostPaths, err)
	}
}

// The pod policy needs to know which pods ask for hostPID or a privileged container, init containers too.
func TestHostPIDAndPrivilegedAreCarriedToThePolicy(t *testing.T) {
	files := baseFiles()
	files["apps/api.yaml"] = `
apiVersion: v1
kind: Pod
metadata: {name: api}
spec:
  hostPID: true
  initContainers:
    - name: prepare
      image: registry.example.com/api@sha256:aaaa
      securityContext: {privileged: true}
  containers:
    - name: api
      image: registry.example.com/api@sha256:aaaa
`
	app, err := resolveOne(t, files)
	if err != nil || !app.HostPID || !app.Privileged {
		t.Errorf("hostPID %v, privileged %v, %v", app.HostPID, app.Privileged, err)
	}
	app, err = resolveOne(t, baseFiles())
	if err != nil || app.HostPID || app.Privileged {
		t.Errorf("a plain pod: hostPID %v, privileged %v, %v", app.HostPID, app.Privileged, err)
	}
}

// hostNetwork, hostIPC and added capabilities reach the policy, capabilities upper case, without CAP_, once each.
func TestHostNamespacesAndCapabilitiesAreCarriedToThePolicy(t *testing.T) {
	files := baseFiles()
	files["apps/api.yaml"] = `
apiVersion: v1
kind: Pod
metadata: {name: api}
spec:
  hostNetwork: true
  hostIPC: true
  initContainers:
    - name: prepare
      image: registry.example.com/api@sha256:aaaa
      securityContext: {capabilities: {add: [cap_sys_admin]}}
  containers:
    - name: api
      image: registry.example.com/api@sha256:aaaa
      securityContext: {capabilities: {add: [NET_ADMIN, SYS_ADMIN], drop: [ALL]}}
`
	app, err := resolveOne(t, files)
	if err != nil || !app.HostNetwork || !app.HostIPC || !slices.Equal(app.Capabilities, []string{"NET_ADMIN", "SYS_ADMIN"}) {
		t.Errorf("hostNetwork %v, hostIPC %v, capabilities %v, %v", app.HostNetwork, app.HostIPC, app.Capabilities, err)
	}
}

// The container runtime acts on some annotations: they name host files, swap the seccomp filter or change
// the container's groups. Only a known few are passed on; an annotation of any other namespace is a label.
func TestOnlyKnownRuntimeAnnotationsArePassedOn(t *testing.T) {
	pod := func(annotation string) map[string]string {
		files := baseFiles()
		files["apps/api.yaml"] = strings.NewReplacer("HOSTPATH", "/srv/data", "ANNOTATION", annotation).Replace(podWithHostPaths)
		return files
	}
	for _, key := range []string{
		"run.oci.keep_original_groups", "run.oci.seccomp_bpf_data", "run.oci.hooks.stdout", "io.kubernetes.cri-o.Devices",
		"io.podman.annotations.label/api", "io.podman.annotations.userns", "io.containers.autoupdate.authfile", "bind-mount-options:/srv/data",
	} {
		if _, err := resolveOne(t, pod(`"`+key+`": "1"`)); err == nil || !strings.Contains(err.Error(), "annotation "+key+" is read by the container runtime") {
			t.Errorf("annotation %s: got %v", key, err)
		}
	}
	for _, key := range []string{
		"io.podman.annotations.init/api", "io.podman.annotations.infra.name", "io.containers.autoupdate", "io.containers.autoupdate/api",
		"prometheus.io/scrape", "example.com/owner", "io.podcd.userns",
	} {
		value := "true"
		if key == "io.podcd.userns" {
			value = "keep-id"
		}
		if _, err := resolveOne(t, pod(`"`+key+`": "`+value+`"`)); err != nil {
			t.Errorf("annotation %s: %v", key, err)
		}
	}
}

const podWithProjections = `
apiVersion: v1
kind: ConfigMap
metadata: {name: conf}
data: {app.conf: "x"}
---
apiVersion: v1
kind: Secret
metadata: {name: creds}
stringData: {token: "x"}
---
apiVersion: v1
kind: Pod
metadata: {name: api}
spec:
  initContainers:
    - name: prepare
      image: registry.example.com/api@sha256:aaaa
      volumeMounts:
        - {name: conf, mountPath: /init-conf}
  containers:
    - name: api
      image: registry.example.com/api@sha256:aaaa
      volumeMounts:
        - {name: conf, mountPath: /etc/app}
        - {name: creds, mountPath: /run/creds, readOnly: false}
        - {name: both, mountPath: /run/both}
        - {name: scratch, mountPath: /scratch}
  volumes:
    - name: conf
      configMap: {name: conf}
    - name: creds
      secret: {secretName: creds}
    - name: both
      projected:
        sources:
          - configMap: {name: conf}
    - name: scratch
      emptyDir: {}
`

// The runtime writes ConfigMap and Secret files again at each start. A container that could swap one for a
// link would have Git's content written where the link points, so those mounts are played read-only.
func TestConfigMapAndSecretMountsArePlayedReadOnly(t *testing.T) {
	files := baseFiles()
	files["apps/api.yaml"] = podWithProjections
	app, err := resolveOne(t, files)
	if err != nil {
		t.Fatal(err)
	}
	manifest := string(app.Manifest)
	for _, mount := range []string{"/init-conf", "/etc/app", "/run/creds", "/run/both"} {
		i := strings.Index(manifest, "mountPath: "+mount)
		if i < 0 {
			t.Fatalf("no mount %s in\n%s", mount, manifest)
		}
		if end := i + 80; !strings.Contains(manifest[i:min(end, len(manifest))], "readOnly: true") {
			t.Errorf("mount %s is not read-only:\n%s", mount, manifest[i:min(end, len(manifest))])
		}
	}
	if i := strings.Index(manifest, "mountPath: /scratch"); i < 0 || strings.Contains(manifest[i:min(i+80, len(manifest))], "readOnly: true") {
		t.Errorf("the emptyDir mount was touched:\n%s", manifest)
	}
}
