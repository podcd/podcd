package config

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"k8s.io/apimachinery/pkg/util/validation"
	sigyaml "sigs.k8s.io/yaml"

	"github.com/podcd/podcd/pkg/model"
)

// Labels podcd stamps on every pod it plays, so it can recognise its own work.
const (
	LabelManaged = "io.podcd.managed"
	LabelApp     = "io.podcd.app"
)

// AnnotationNetworks lists the networks the pod joins, comma separated.
const AnnotationNetworks = "io.podcd.networks"

// podNetworks reads AnnotationNetworks, sorted and deduplicated.
func podNetworks(pod corev1.Pod) []string {
	raw := pod.Annotations[AnnotationNetworks]
	if raw == "" {
		return nil
	}
	seen := map[string]bool{}
	for _, n := range strings.Split(raw, ",") {
		if n = strings.TrimSpace(n); n != "" {
			seen[n] = true
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// AnnotationUserNS sets podman's --userns for the pod.
const AnnotationUserNS = "io.podcd.userns"

// userNSModes are the modes podman's --userns accepts, before any ":options".
var userNSModes = []string{"auto", "host", "keep-id", "nomap", "ns", "private"}

// podUserNS reads AnnotationUserNS, trimmed.
func podUserNS(pod corev1.Pod) string {
	return strings.TrimSpace(pod.Annotations[AnnotationUserNS])
}

// checkUserNS reports what is wrong with a userns value, or "" when nothing is wrong.
func checkUserNS(v string) string {
	if v == "" {
		return ""
	}
	if strings.ContainsAny(v, " \t\n\r") {
		return fmt.Sprintf("annotation %s must not contain whitespace", AnnotationUserNS)
	}
	mode, _, _ := strings.Cut(v, ":")
	if !slices.Contains(userNSModes, mode) {
		return fmt.Sprintf("annotation %s: unknown mode %q (one of %s)", AnnotationUserNS, mode, strings.Join(userNSModes, ", "))
	}
	return ""
}

func patchPod(pod corev1.Pod, override Override) (corev1.Pod, error) {
	if len(bytes.TrimSpace(override)) == 0 {
		return pod, nil
	}
	original, err := json.Marshal(pod)
	if err != nil {
		return pod, err
	}
	patched, err := strategicpatch.StrategicMergePatch(original, []byte(override), corev1.Pod{})
	if err != nil {
		return pod, fmt.Errorf("strategic merge patch: %w", err)
	}
	var out corev1.Pod
	if err := sigyaml.UnmarshalStrict(patched, &out); err != nil {
		return pod, fmt.Errorf("patched pod is not valid: %w", err)
	}
	// The Pod name is the application's identity; a renamed Pod could replace another application's.
	if out.Name != pod.Name {
		return pod, fmt.Errorf("an override cannot rename the Pod (%q to %q)", pod.Name, out.Name)
	}
	return out, nil
}

func (h hostDocuments) podToApplication(ctx context.Context, name string, pod corev1.Pod, provisioner SecretProvisioner) (model.Application, error) {
	p := problems{prefix: fmt.Sprintf("pod %q: ", name)}

	if !validName(name) {
		p.add("name must be lowercase letters, digits and dashes")
	}
	if len(pod.Spec.Containers) == 0 {
		p.add("has no containers")
	}

	app := model.Application{
		Name:          name,
		RestartPolicy: kubeRestartPolicy(pod.Spec.RestartPolicy),
		Labels:        maps.Clone(pod.Labels),
		Networks:      podNetworks(pod),
		UserNS:        podUserNS(pod),
	}
	if msg := checkUserNS(app.UserNS); msg != "" {
		p.add("%s", msg)
	}
	// Written into the unit as Network=; a newline would inject directives.
	for _, n := range app.Networks {
		switch {
		case !networkNameRE.MatchString(n):
			p.add("annotation %s: %q is not a valid network name", AnnotationNetworks, n)
		case strings.EqualFold(n, "host"):
			// Network=host is a mode, not a network: the pod would share the host's network unseen.
			p.add("annotation %s: \"host\" is the host's own network, not a network to join; set hostNetwork: true instead", AnnotationNetworks)
		}
	}
	for _, c := range pod.Spec.InitContainers {
		if c.Name != "" {
			app.InitContainers = append(app.InitContainers, c.Name)
		}
	}

	seenNames := map[string]bool{}
	for _, c := range allContainers(pod) {
		if c.Name == "" {
			p.add("a container has no name")
		} else if seenNames[c.Name] {
			p.add("container %q is defined twice", c.Name)
		}
		seenNames[c.Name] = true
		if c.Image == "" {
			p.add("container %q has no image", c.Name)
		}
		app.Images = append(app.Images, c.Image)
		for _, cp := range c.Ports {
			if cp.HostPort == 0 {
				continue
			}
			if cp.HostIP != "" && net.ParseIP(cp.HostIP) == nil {
				p.add("container %q: hostIP %q is not an IP address", c.Name, cp.HostIP)
			}
			app.Ports = append(app.Ports, model.Port{
				Host:      int(cp.HostPort),
				Container: int(cp.ContainerPort),
				Protocol:  cmp.Or(strings.ToLower(string(cp.Protocol)), "tcp"),
				HostIP:    cp.HostIP,
			})
		}
	}
	if len(app.Images) > 0 {
		app.Image = app.Images[len(app.Images)-1] // the main container comes last
	}
	slices.SortFunc(app.Ports, comparePorts)

	// Env and Volumes from the first container, for reporting.
	if len(pod.Spec.Containers) > 0 {
		c := pod.Spec.Containers[0]
		for _, e := range c.Env {
			if e.ValueFrom == nil {
				if app.Env == nil {
					app.Env = make(map[string]string)
				}
				app.Env[e.Name] = e.Value
			}
		}
		// Map volume mounts back to model.Volume via pod.Spec.Volumes lookup.
		volByName := make(map[string]corev1.Volume, len(pod.Spec.Volumes))
		for _, v := range pod.Spec.Volumes {
			volByName[v.Name] = v
		}
		for _, m := range c.VolumeMounts {
			pv, ok := volByName[m.Name]
			if !ok || pv.HostPath == nil {
				continue
			}
			v := model.Volume{Source: pv.HostPath.Path, Destination: m.MountPath}
			if m.ReadOnly {
				v.Options = "ro"
			}
			app.Volumes = append(app.Volumes, v)
		}
	}

	app.HostPaths = hostPaths(pod, &p)
	app.HostPID = pod.Spec.HostPID
	app.HostNetwork = pod.Spec.HostNetwork
	app.HostIPC = pod.Spec.HostIPC
	for _, c := range allContainers(pod) {
		if sc := c.SecurityContext; sc != nil && sc.Capabilities != nil {
			for _, cap := range sc.Capabilities.Add {
				if n := NormalizeCapability(string(cap)); !slices.Contains(app.Capabilities, n) {
					app.Capabilities = append(app.Capabilities, n)
				}
			}
		}
	}
	slices.Sort(app.Capabilities)
	app.Privileged = slices.ContainsFunc(allContainers(pod), func(c corev1.Container) bool {
		return c.SecurityContext != nil && c.SecurityContext.Privileged != nil && *c.SecurityContext.Privileged
	})
	// Referenced ConfigMaps and Secrets must exist unless optional.
	refs := collectRefs(pod)
	var configMaps []corev1.ConfigMap
	for _, cmName := range slices.Sorted(maps.Keys(refs.configMaps)) {
		doc, ok := h.configMap(cmName)
		if !ok {
			if !refs.configMaps[cmName] {
				p.add("refers to ConfigMap %q, which is not defined", cmName)
			}
			continue
		}
		configMaps = append(configMaps, doc.Spec)
	}
	// An ExternalSecret wins over a Git Secret of the same name; fetched only when referenced.
	lookup := func(secName string, optional bool) (corev1.Secret, bool) {
		if provisioner != nil {
			sec, ok, err := provisioner.ProvisionSecret(ctx, secName)
			if err != nil {
				p.errs = append(p.errs, &SecretProvisionError{Secret: secName, Err: err})
				return corev1.Secret{}, false
			}
			if ok {
				return sec, true
			}
		}
		doc, ok := h.secret(secName)
		if !ok && !optional && !h.externalSecretDeclares(secName) {
			p.add("refers to Secret %q, which is not defined (define it in Git or provision it with an ExternalSecret)", secName)
		}
		return doc.Spec, ok
	}
	var secretDocs []corev1.Secret
	unresolved := map[string]bool{}
	for _, secName := range slices.Sorted(maps.Keys(refs.secrets)) {
		if sec, ok := lookup(secName, refs.secrets[secName]); ok {
			secretDocs = append(secretDocs, sec)
		} else {
			unresolved[secName] = true
		}
	}
	// Left in, an optional reference to a Secret that is not here would be looked up in the
	// agent user's own podman secret store when the pod is played.
	pod = dropSecretRefs(pod, unresolved)

	// Pull Secrets become registry logins the agent performs; they are not played.
	hosts := imageHosts(app.Images)
	for _, ref := range pod.Spec.ImagePullSecrets {
		sec, ok := lookup(ref.Name, false)
		if !ok {
			continue
		}
		logins, err := PullLogins(sec, hosts)
		if err != nil {
			p.add("imagePullSecrets: Secret %q: %v", ref.Name, err)
			continue
		}
		app.Logins = append(app.Logins, logins...)
	}
	pod.Spec.ImagePullSecrets = nil

	checkFiles(&p, pod, configMaps, secretDocs)
	for _, s := range secretDocs {
		// podman refuses longer secret names; see scopeSecrets.
		if n := len(name) + 1 + len(s.Name); n > validation.DNS1123SubdomainMaxLength {
			p.add("Secret %q: podcd plays it as %s.%s, which has %d characters, more than the %d that podman accepts. Shorten the Secret's name", s.Name, name, s.Name, n, validation.DNS1123SubdomainMaxLength)
		}
	}

	if err := p.err(); err != nil {
		return model.Application{}, err
	}

	// Label the pod (inherited by its containers) so Inspect knows it is ours.
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	pod.Labels[LabelManaged] = "true"
	pod.Labels[LabelApp] = name

	pod, secretDocs = scopeSecrets(name, pod, secretDocs)
	pod = readOnlyProjections(pod)
	manifest, err := renderManifest(pod, configMaps, secretDocs)
	if err != nil {
		return model.Application{}, fmt.Errorf("pod %q: %w", name, err)
	}
	app.SetManifest(manifest)
	return app, nil
}

// networkNameRE is what podman and docker accept as a network name.
var networkNameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// checkFiles rejects keys, item paths, subPaths and volume names that would
// escape a volume's directory: the docker runtime lays them out as host files.
func checkFiles(p *problems, pod corev1.Pod, configMaps []corev1.ConfigMap, secretDocs []corev1.Secret) {
	key := func(kind, name, k string) {
		if errs := CheckKey(k); errs != "" {
			p.add("%s %q: key %q: %s", kind, name, k, errs)
		}
	}
	for _, cm := range configMaps {
		for k := range cm.Data {
			key(KindConfigMap, cm.Name, k)
		}
		for k := range cm.BinaryData {
			key(KindConfigMap, cm.Name, k)
		}
	}
	for _, s := range secretDocs {
		for k := range s.Data {
			key(KindSecret, s.Name, k)
		}
		for k := range s.StringData {
			key(KindSecret, s.Name, k)
		}
	}
	for _, v := range pod.Spec.Volumes {
		if v.Name == "." || v.Name == ".." || strings.ContainsAny(v.Name, `/\`) {
			p.add("volume %q: name must not contain a path", v.Name)
		}
		var items []corev1.KeyToPath
		switch {
		case v.ConfigMap != nil:
			items = v.ConfigMap.Items
		case v.Secret != nil:
			items = v.Secret.Items
		}
		for _, it := range items {
			if !filepath.IsLocal(it.Path) {
				p.add("volume %q: item path %q must be relative and stay inside the volume", v.Name, it.Path)
			}
		}
	}
	for _, c := range allContainers(pod) {
		for _, m := range c.VolumeMounts {
			// No .. element, as Kubernetes has it: the pod policy judges the cleaned path, and the runtime may follow a
			// link at the folder a .. steps back out of.
			if m.SubPath != "" && (!filepath.IsLocal(m.SubPath) || slices.Contains(strings.Split(m.SubPath, "/"), "..")) {
				p.add("container %q: subPath %q must be relative and hold no .. element", c.Name, m.SubPath)
			}
			// A mount point is also a path podcd creates on the host, below a ConfigMap it writes for docker.
			if !strings.HasPrefix(m.MountPath, "/") || slices.Contains(strings.Split(m.MountPath, "/"), "..") {
				p.add("container %q: mountPath %q must be absolute and hold no .. element", c.Name, m.MountPath)
			}
		}
	}
}

// CheckKey returns why k is not a valid ConfigMap or Secret key, or "".
func CheckKey(k string) string {
	return strings.Join(validation.IsConfigMapKey(k), "; ")
}

// SecretProvisionError is a failed ExternalSecret fetch; other applications still compile.
type SecretProvisionError struct {
	Secret string
	Err    error
}

func (e *SecretProvisionError) Error() string { return fmt.Sprintf("Secret %q: %v", e.Secret, e.Err) }
func (e *SecretProvisionError) Unwrap() error { return e.Err }

// allContainers lists init containers then regular containers.
func allContainers(pod corev1.Pod) []corev1.Container {
	return slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers)
}

// dropSecretRefs returns pod without any reference to the named Secrets, as Kubernetes treats an
// optional Secret that does not exist: no variables, and an empty volume in place of a secret volume.
// It edits a deep copy: pod may share its slices with the document loaded from Git.
func dropSecretRefs(pod corev1.Pod, names map[string]bool) corev1.Pod {
	if len(names) == 0 {
		return pod
	}
	pod = *pod.DeepCopy()
	for _, cs := range [][]corev1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
		for i := range cs {
			c := &cs[i]
			c.EnvFrom = slices.DeleteFunc(c.EnvFrom, func(e corev1.EnvFromSource) bool {
				return e.SecretRef != nil && names[e.SecretRef.Name]
			})
			c.Env = slices.DeleteFunc(c.Env, func(e corev1.EnvVar) bool {
				return e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil && names[e.ValueFrom.SecretKeyRef.Name]
			})
		}
	}
	for i := range pod.Spec.Volumes {
		v := &pod.Spec.Volumes[i]
		if v.Secret != nil && names[v.Secret.SecretName] {
			v.VolumeSource = corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
		}
		if v.Projected != nil {
			v.Projected.Sources = slices.DeleteFunc(v.Projected.Sources, func(s corev1.VolumeProjection) bool {
				return s.Secret != nil && names[s.Secret.Name]
			})
		}
	}
	return pod
}

// scopeSecrets names each played Secret <app>.<name> and points the pod's references at it. Podman keeps
// played Secrets in the agent user's one secret store and removes them when any pod naming them stops, so
// two applications sharing a Secret would take it from each other; application names hold no dot, so the
// scoped names cannot collide. It edits a deep copy, as dropSecretRefs does.
func scopeSecrets(app string, pod corev1.Pod, secretDocs []corev1.Secret) (corev1.Pod, []corev1.Secret) {
	if len(secretDocs) == 0 {
		return pod, secretDocs
	}
	scoped := func(name string) string { return app + "." + name }
	out := make([]corev1.Secret, len(secretDocs))
	for i, s := range secretDocs {
		s.ObjectMeta = *s.ObjectMeta.DeepCopy()
		s.Name = scoped(s.Name)
		out[i] = s
	}
	pod = *pod.DeepCopy()
	for _, cs := range [][]corev1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
		for i := range cs {
			for j := range cs[i].EnvFrom {
				if r := cs[i].EnvFrom[j].SecretRef; r != nil {
					r.Name = scoped(r.Name)
				}
			}
			for j := range cs[i].Env {
				if v := cs[i].Env[j].ValueFrom; v != nil && v.SecretKeyRef != nil {
					v.SecretKeyRef.Name = scoped(v.SecretKeyRef.Name)
				}
			}
		}
	}
	for i := range pod.Spec.Volumes {
		v := &pod.Spec.Volumes[i]
		if v.Secret != nil {
			v.Secret.SecretName = scoped(v.Secret.SecretName)
		}
		if v.Projected != nil {
			for j := range v.Projected.Sources {
				if s := v.Projected.Sources[j].Secret; s != nil {
					s.Name = scoped(s.Name)
				}
			}
		}
	}
	return pod, out
}

// renderManifest writes the played documents in a fixed order.
func renderManifest(pod corev1.Pod, configMaps []corev1.ConfigMap, secretDocs []corev1.Secret) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString("# Managed by podcd - do not edit. Generated from Git; secrets resolved on this host.\n")
	docs := make([]any, 0, 1+len(configMaps)+len(secretDocs))
	for i := range configMaps {
		cm := configMaps[i]
		cm.TypeMeta.APIVersion, cm.TypeMeta.Kind = CoreAPIVersion, KindConfigMap
		docs = append(docs, cm)
	}
	for i := range secretDocs {
		s := secretDocs[i]
		s.TypeMeta.APIVersion, s.TypeMeta.Kind = CoreAPIVersion, KindSecret
		docs = append(docs, s)
	}
	pod.TypeMeta.APIVersion, pod.TypeMeta.Kind = CoreAPIVersion, KindPod
	pod.Status = corev1.PodStatus{}
	docs = append(docs, pod)

	for i, d := range docs {
		if i > 0 {
			b.WriteString("---\n")
		}
		out, err := sigyaml.Marshal(d)
		if err != nil {
			return nil, err
		}
		b.Write(out)
	}
	return b.Bytes(), nil
}

// refSet maps referenced names to "optional"; required wins.
type refSet struct {
	configMaps map[string]bool
	secrets    map[string]bool
}

func mark(into map[string]bool, name string, optional *bool) {
	if name == "" {
		return
	}
	opt := optional != nil && *optional
	if seen, ok := into[name]; ok {
		opt = opt && seen
	}
	into[name] = opt
}

// collectRefs walks every place a Pod can name a ConfigMap or a Secret.
func collectRefs(pod corev1.Pod) refSet {
	r := refSet{configMaps: map[string]bool{}, secrets: map[string]bool{}}
	for _, c := range allContainers(pod) {
		for _, e := range c.EnvFrom {
			if e.ConfigMapRef != nil {
				mark(r.configMaps, e.ConfigMapRef.Name, e.ConfigMapRef.Optional)
			}
			if e.SecretRef != nil {
				mark(r.secrets, e.SecretRef.Name, e.SecretRef.Optional)
			}
		}
		for _, e := range c.Env {
			if e.ValueFrom == nil {
				continue
			}
			if e.ValueFrom.ConfigMapKeyRef != nil {
				mark(r.configMaps, e.ValueFrom.ConfigMapKeyRef.Name, e.ValueFrom.ConfigMapKeyRef.Optional)
			}
			if e.ValueFrom.SecretKeyRef != nil {
				mark(r.secrets, e.ValueFrom.SecretKeyRef.Name, e.ValueFrom.SecretKeyRef.Optional)
			}
		}
	}
	for _, v := range pod.Spec.Volumes {
		if v.ConfigMap != nil {
			mark(r.configMaps, v.ConfigMap.Name, v.ConfigMap.Optional)
		}
		if v.Secret != nil {
			mark(r.secrets, v.Secret.SecretName, v.Secret.Optional)
		}
		if v.Projected != nil {
			for _, s := range v.Projected.Sources {
				if s.ConfigMap != nil {
					mark(r.configMaps, s.ConfigMap.Name, s.ConfigMap.Optional)
				}
				if s.Secret != nil {
					mark(r.secrets, s.Secret.Name, s.Secret.Optional)
				}
			}
		}
	}
	return r
}

func kubeRestartPolicy(p corev1.RestartPolicy) string {
	switch p {
	case corev1.RestartPolicyOnFailure:
		return "on-failure"
	case corev1.RestartPolicyNever:
		return "no"
	default:
		return "always"
	}
}

// hostPaths lists every host path the pod reaches: each hostPath volume, mounted or not, and each
// subPath beneath one. The host's pod policy judges them, so a path the agent cannot judge is refused here.
func hostPaths(pod corev1.Pod, p *problems) []model.HostPath {
	for _, key := range slices.Sorted(maps.Keys(pod.Annotations)) {
		switch {
		case strings.HasPrefix(key, "io.podman.annotations.volumes-from/"):
			p.add("annotation %s: mounting another container's volumes is not supported", key)
		case strings.HasPrefix(key, "io.podman.annotations.cid-file"):
			// podman removes the file this names along with the container.
			p.add("annotation %s: setting a container ID file on the host is not supported", key)
		case runtimeAnnotation(key) && !passedAnnotation(key):
			p.add("annotation %s is read by the container runtime, and podcd does not pass it on. podcd passes on only %s", key, strings.Join(passedAnnotations, ", "))
		}
	}
	var paths []model.HostPath
	index := map[string]int{}
	for _, v := range pod.Spec.Volumes {
		if v.HostPath == nil {
			continue
		}
		// A relative, ~ or .. path can mean one place to podcd and another to the runtime.
		if path := v.HostPath.Path; !filepath.IsAbs(path) || slices.Contains(strings.Split(path, "/"), "..") {
			p.add("volume %q: hostPath %q must be absolute and hold no .. element", v.Name, path)
			continue
		}
		index[v.Name] = len(paths)
		paths = append(paths, model.HostPath{Path: v.HostPath.Path})
	}
	for _, c := range slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers) {
		for _, m := range c.VolumeMounts {
			i, ok := index[m.Name]
			switch {
			case !ok:
			case m.SubPath == "":
				paths[i].Writable = paths[i].Writable || !m.ReadOnly
			default:
				paths = append(paths, model.HostPath{Path: filepath.Join(paths[i].Path, m.SubPath), Writable: !m.ReadOnly})
			}
		}
	}
	return paths
}

// runtimeAnnotationPrefixes are the annotation namespaces podman and the OCI runtime act on. Some name files
// on the host, replace the seccomp filter or change the container's groups, so only passedAnnotations of
// them reach the runtime; any other annotation is a label to it.
var runtimeAnnotationPrefixes = []string{"io.podman.", "io.containers.", "io.kubernetes.cri-o.", "io.kubernetes.cri.", "run.oci.", "bind-mount-options"}

// passedAnnotations are the runtime annotations a pod may carry: an exact key, or a key with a /container suffix.
var passedAnnotations = []string{
	"io.podman.annotations.init", "io.podman.annotations.init.container.type", "io.podman.annotations.autoremove",
	"io.podman.annotations.infra.name", "io.podman.annotations.kube.health.check",
	"io.containers.autoupdate", "io.containers.sdnotify",
}

func runtimeAnnotation(key string) bool {
	return slices.ContainsFunc(runtimeAnnotationPrefixes, func(prefix string) bool { return strings.HasPrefix(key, prefix) })
}

func passedAnnotation(key string) bool {
	base, _, _ := strings.Cut(key, "/")
	return slices.Contains(passedAnnotations, base)
}

// readOnlyProjections mounts every ConfigMap, Secret, projected and downwardAPI volume read-only, as
// Kubernetes does. The runtime writes their files again at each start; a container that could swap one for
// a link would have the content written wherever the link points. It edits a deep copy.
func readOnlyProjections(pod corev1.Pod) corev1.Pod {
	projected := map[string]bool{}
	for _, v := range pod.Spec.Volumes {
		if v.ConfigMap != nil || v.Secret != nil || v.Projected != nil || v.DownwardAPI != nil {
			projected[v.Name] = true
		}
	}
	if len(projected) == 0 {
		return pod
	}
	pod = *pod.DeepCopy()
	for _, cs := range [][]corev1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
		for i := range cs {
			for j := range cs[i].VolumeMounts {
				if m := &cs[i].VolumeMounts[j]; projected[m.Name] {
					m.ReadOnly = true
				}
			}
		}
	}
	return pod
}
