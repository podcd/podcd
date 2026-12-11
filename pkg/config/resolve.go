package config

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	sigyaml "sigs.k8s.io/yaml"

	"github.com/podcd/podcd/pkg/model"
)

// SecretProvisioner fetches Secrets that ExternalSecrets declare, only for
// names this host's workloads reference. ok is false when none targets the name.
type SecretProvisioner interface {
	ProvisionSecret(ctx context.Context, name string) (sec corev1.Secret, ok bool, err error)
	// AddExternalSecrets registers ExternalSecrets rendered from this host's templates.
	AddExternalSecrets(docs map[string]Doc[ExternalSecretSpec])
}

// ProvisioningError: an application's ExternalSecret could not be fetched, its host port is another's, its
// unit files on the host conflict, or the host's pod policy refused it. The other applications can still reconcile.
type ProvisioningError struct {
	Applications map[string]error
	Networks     map[string]error // networks of Git left as they are, each error naming its network
}

func (e *ProvisioningError) Error() string {
	var errs []error
	for _, app := range slices.Sorted(maps.Keys(e.Applications)) {
		errs = append(errs, fmt.Errorf("application %q: %w", app, e.Applications[app]))
	}
	for _, n := range slices.Sorted(maps.Keys(e.Networks)) {
		errs = append(errs, e.Networks[n])
	}
	return errors.Join(errs...).Error()
}

// ResolveOptions controls one compilation of the index for one host.
type ResolveOptions struct {
	// Host is the identity of this host. It must match a Host document.
	Host string
	// Secrets resolves ExternalSecret targets; nil (as in lint) means Git Secrets only.
	Secrets SecretProvisioner
	// Revisions is repo name -> commit, carried into the desired state for reporting.
	Revisions map[string]string
	// Values is the lowest-precedence input to {{ .Values }} templating
	Values Values
}

// Resolve compiles the index into the desired state for one host.
// Precedence, lowest first: Pod, Environment, each Group in Host order, Host.
// Output is sorted, so a commit always compiles to the same bytes.
func (ix *Index) Resolve(ctx context.Context, opts ResolveOptions) (model.DesiredState, error) {
	plan, err := ix.hostLayers(opts.Host, opts.Values)
	if err != nil {
		return model.DesiredState{}, err
	}
	// Templates render only now: their kind and name depend on this host's values.
	rendered, err := ix.renderTemplates(plan.values)
	if err != nil {
		return model.DesiredState{}, err
	}
	return ix.resolve(ctx, opts, plan, rendered, nil)
}

// resolve is Resolve past planning and rendering. used, when set, records what
// the compilation reads, by kind (see View).
func (ix *Index) resolve(ctx context.Context, opts ResolveOptions, plan hostPlan, rendered *Documents, used map[string]map[string]bool) (model.DesiredState, error) {
	var zero model.DesiredState
	host, layers, selected := plan.host, plan.layers, plan.selected
	for _, ex := range host.Spec.ExcludeApplications {
		if !selected[ex] {
			return zero, fmt.Errorf("%s: excludeApplications lists %q, which this host does not run anyway",
				host.Source, ex)
		}
		delete(selected, ex)
	}

	if err := ix.checkExternalSecretTargets(rendered); err != nil {
		return zero, err
	}
	docs := hostDocuments{ix, rendered}
	if opts.Secrets != nil {
		opts.Secrets.AddExternalSecrets(rendered.ExternalSecrets)
	}

	var p problems
	var apps []model.Application
	provisioningFailures := map[string]error{}
	for _, name := range slices.Sorted(maps.Keys(selected)) {
		var (
			app     model.Application
			src     Source
			origins []string
			err     error
		)
		doc, ok := docs.pod(name)
		if !ok {
			p.add("application %q: host %q should run it, but no Pod defines it", name, opts.Host)
			continue
		}
		pod := doc.Spec
		src = doc.Source
		origins, err = overlay(layers, podOverrides, name, "pod", src, func(o Override) (e error) {
			pod, e = patchPod(pod, o)
			return e
		})
		if err == nil && used != nil {
			markPod(used, name, pod)
		}
		if err == nil {
			app, err = docs.podToApplication(ctx, name, pod, opts.Secrets)
		}
		if err != nil {
			if isProvisioningFailure(err) {
				provisioningFailures[name] = err
				continue
			}
			p.errs = append(p.errs, err)
			continue
		}
		app.SourceRepo = src.Repo
		app.Origins = origins
		apps = append(apps, app)
	}

	// A network is wanted when an application here joins it. With a Network
	// document podcd manages it; without, it must already exist and is left alone.
	var networks []model.Network
	seenNet := map[string]bool{}
	for i := range apps {
		for _, n := range apps[i].Networks {
			if used != nil {
				used[KindNetwork][n] = true
			}
			doc, ok := docs.network(n)
			if !ok {
				continue
			}
			apps[i].ManagedNetworks = append(apps[i].ManagedNetworks, n)
			if seenNet[n] {
				continue
			}
			seenNet[n] = true
			net, err := networkFromDoc(doc, layers)
			if err != nil {
				p.errs = append(p.errs, err)
				continue
			}
			networks = append(networks, net)
		}
	}
	slices.SortFunc(networks, func(a, b model.Network) int { return cmp.Compare(a.Name, b.Name) })

	// Network overrides: same rules as application overrides below.
	for _, l := range layers {
		for name := range l.networkOverrides {
			switch {
			case seenNet[name]:
			case strings.HasPrefix(l.label, "host/"):
				p.add("%s overrides network %q, which no application on host %q joins", l.label, name, opts.Host)
			default:
				if _, ok := docs.network(name); !ok {
					p.add("%s overrides network %q, but no Network defines it", l.label, name)
				}
			}
		}
	}

	// Environment/group overrides need a defining Pod; host overrides need the host to run it.
	for _, l := range layers {
		for name := range l.overrides {
			switch {
			case selected[name]:
			case strings.HasPrefix(l.label, "host/"):
				p.add("%s overrides application %q, which host %q does not run", l.label, name, opts.Host)
			default:
				if _, ok := docs.pod(name); !ok {
					p.add("%s overrides application %q, but no Pod defines it", l.label, name)
				}
			}
		}
	}
	// Both applications of a port clash are refused on their own; beside a host-wide problem, it is one more.
	clashes, warnings := checkHostPortConflicts(apps)
	for _, c := range clashes {
		if len(p.errs) > 0 {
			p.errs = append(p.errs, c.err)
			continue
		}
		for _, name := range c.apps {
			provisioningFailures[name] = errors.Join(provisioningFailures[name], c.err)
		}
	}
	apps = slices.DeleteFunc(apps, func(a model.Application) bool { return provisioningFailures[a.Name] != nil })
	if err := p.err(); err != nil {
		return zero, err
	}

	desired := model.DesiredState{
		Host:         opts.Host,
		Environment:  host.Spec.Environment,
		Groups:       slices.Clone(host.Spec.Groups),
		Revisions:    opts.Revisions,
		Applications: apps,
		Networks:     networks,
		Warnings:     warnings,
	}
	if len(provisioningFailures) > 0 {
		return desired, &ProvisioningError{Applications: provisioningFailures}
	}
	return desired, nil
}

func isProvisioningFailure(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		children := joined.Unwrap()
		if len(children) == 0 {
			return false
		}
		for _, child := range children {
			if !isProvisioningFailure(child) {
				return false
			}
		}
		return true
	}
	var provisioningErr *SecretProvisionError
	return errors.As(err, &provisioningErr)
}

// layer is one source of overrides and values: environment, groups, host.
type layer struct {
	label            string
	overrides        map[string]Override
	networkOverrides map[string]Override
	values           Values
}

// hostPlan is one host's layers, lowest precedence first, the union of what
// they select, and their values merged onto agent.yaml's.
type hostPlan struct {
	host     Doc[HostSpec]
	layers   []layer
	selected map[string]bool
	values   Values
}

// hostLayers looks up a host and plans its layers; base is agent.yaml's values.
func (ix *Index) hostLayers(name string, base Values) (hostPlan, error) {
	if name == "" {
		return hostPlan{}, errors.New("no host identity, so podcd cannot decide what should run here")
	}
	host, ok := ix.Hosts[name]
	if !ok {
		known := ix.HostNames()
		if len(known) == 0 {
			return hostPlan{}, fmt.Errorf("no Host document matches %q (no Host documents were found at all)", name)
		}
		return hostPlan{}, fmt.Errorf("no Host document matches %q (known hosts: %s)", name, strings.Join(known, ", "))
	}

	plan := hostPlan{host: host, selected: map[string]bool{}}
	addLayer := func(label, repo string, spec SelectionSpec) error {
		for _, n := range spec.Applications {
			plan.selected[n] = true
		}
		values, err := ix.layerValues(repo, spec.Values)
		if err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		plan.layers = append(plan.layers, layer{label, spec.Overrides, spec.NetworkOverrides, values})
		return nil
	}

	if e := host.Spec.Environment; e != "" {
		env, ok := ix.Environments[e]
		if !ok {
			return hostPlan{}, fmt.Errorf("%s: environment %q is not defined (known: %s)",
				host.Source, e, strings.Join(slices.Sorted(maps.Keys(ix.Environments)), ", "))
		}
		if err := addLayer("environment/"+e, env.Source.Repo, env.Spec); err != nil {
			return hostPlan{}, err
		}
	}
	for _, g := range host.Spec.Groups {
		group, ok := ix.Groups[g]
		if !ok {
			return hostPlan{}, fmt.Errorf("%s: group %q is not defined (known: %s)",
				host.Source, g, strings.Join(slices.Sorted(maps.Keys(ix.Groups)), ", "))
		}
		if err := addLayer("group/"+g, group.Source.Repo, group.Spec); err != nil {
			return hostPlan{}, err
		}
	}
	hostSelection := SelectionSpec{Applications: host.Spec.Applications, Overrides: host.Spec.Overrides, NetworkOverrides: host.Spec.NetworkOverrides, Values: host.Spec.Values}
	if err := addLayer("host/"+name, host.Source.Repo, hostSelection); err != nil {
		return hostPlan{}, err
	}

	// Values: same precedence, with agent.yaml's values below all layers.
	plan.values = base
	for _, l := range plan.layers {
		plan.values = MergeValues(plan.values, l.values)
	}
	return plan, nil
}

// View is the index as one host sees it: its templates rendered with its
// values, beside the plain documents, and by kind the names its reconcile reads.
type View struct {
	// Rendered holds only the rendered templates; nil when they did not render.
	Rendered *Documents
	// Used is the host's Host, environment and groups, and, once it compiles,
	// its Pods, the ConfigMaps, Secrets and Networks they reference, the
	// ExternalSecrets that provision those Secrets and the SecretStores they name.
	Used map[string]map[string]bool
}

// View renders the index for host. base is agent.yaml's values; secrets its
// registry secretRefs, which count as used. An unknown host or a broken layer
// returns no view. Past that, a failure returns the view so far with the error:
// templates that do not render leave Rendered nil, a host that does not compile
// leaves Used with no kinds beyond Host, Environment and Group.
func (ix *Index) View(ctx context.Context, host string, base Values, secrets []string) (*View, error) {
	plan, err := ix.hostLayers(host, base)
	if err != nil {
		return nil, err
	}
	v := &View{Used: map[string]map[string]bool{KindHost: {host: true}, KindEnvironment: {}, KindGroup: {}}}
	if e := plan.host.Spec.Environment; e != "" {
		v.Used[KindEnvironment][e] = true
	}
	for _, g := range plan.host.Spec.Groups {
		v.Used[KindGroup][g] = true
	}

	rendered, err := ix.renderTemplates(plan.values)
	if err != nil {
		return v, fmt.Errorf("%d template(s) not rendered for %s: %w", len(ix.templates), host, err)
	}
	v.Rendered = rendered

	used := maps.Clone(v.Used)
	for _, k := range []string{KindPod, KindConfigMap, KindSecret, KindNetwork, KindExternalSecret, KindSecretStore} {
		used[k] = map[string]bool{}
	}
	if _, err := ix.resolve(ctx, ResolveOptions{Host: host}, plan, rendered, used); err != nil {
		return v, fmt.Errorf("cannot tell what %s uses: %w", host, err)
	}
	for _, s := range secrets {
		used[KindSecret][s] = true
	}
	for _, d := range []*Documents{&ix.Documents, rendered} {
		for name, es := range d.ExternalSecrets {
			if used[KindSecret][cmp.Or(es.Spec.Target.Name, name)] {
				used[KindExternalSecret][name] = true
				used[KindSecretStore][es.Spec.SecretStoreRef.Name] = true
			}
		}
	}
	v.Used = used
	return v, nil
}

// markPod records a Pod a host runs, after overrides, and what it references.
func markPod(used map[string]map[string]bool, name string, pod corev1.Pod) {
	used[KindPod][name] = true
	refs := collectRefs(pod) // its values say optional, not used
	for n := range refs.configMaps {
		used[KindConfigMap][n] = true
	}
	for n := range refs.secrets {
		used[KindSecret][n] = true
	}
	for _, ref := range pod.Spec.ImagePullSecrets {
		used[KindSecret][ref.Name] = true
	}
}

// podOverrides and networkOverrides pick a layer's override map for overlay.
func podOverrides(l layer) map[string]Override     { return l.overrides }
func networkOverrides(l layer) map[string]Override { return l.networkOverrides }

// layerValues merges a layer's values files in order, relative to the document's repository.
func (ix *Index) layerValues(repo string, files []string) (Values, error) {
	values := Values{}
	for _, f := range files {
		v, err := ix.readValuesFile(repo, f)
		if err != nil {
			return nil, err
		}
		values = MergeValues(values, v)
	}
	return values, nil
}

// renderTemplates renders every template with one host's values and decodes
// the results like plain documents. Every failure is reported, not only the first.
// Rendered names must not collide with any other.
func (ix *Index) renderTemplates(values Values) (*Documents, error) {
	rendered := newDocuments()
	var errs []error
	for _, tpl := range ix.templates {
		out, err := renderTemplate(tpl.String(), tpl.Raw, values)
		if err == nil {
			err = rendered.addDocuments(tpl.Repo, tpl.Path, out, true)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	if err := ix.checkNoOverlap(&rendered); err != nil {
		return nil, err
	}
	return &rendered, nil
}

// checkNoOverlap is put's "defined twice" rule across the two sets.
func (ix *Index) checkNoOverlap(rendered *Documents) error {
	for name, doc := range rendered.Pods {
		if prev, ok := ix.Pods[name]; ok {
			return fmt.Errorf("Pod %q is defined twice: %s and %s (rendered)", name, prev.Source, doc.Source)
		}
	}
	for name, doc := range rendered.ConfigMaps {
		if prev, ok := ix.ConfigMaps[name]; ok {
			return fmt.Errorf("ConfigMap %q is defined twice: %s and %s (rendered)", name, prev.Source, doc.Source)
		}
	}
	for name, doc := range rendered.Secrets {
		if prev, ok := ix.Secrets[name]; ok {
			return fmt.Errorf("Secret %q is defined twice: %s and %s (rendered)", name, prev.Source, doc.Source)
		}
	}
	for name, doc := range rendered.ExternalSecrets {
		if prev, ok := ix.ExternalSecrets[name]; ok {
			return fmt.Errorf("ExternalSecret %q is defined twice: %s and %s (rendered)", name, prev.Source, doc.Source)
		}
	}
	for name, doc := range rendered.Networks {
		if prev, ok := ix.Networks[name]; ok {
			return fmt.Errorf("Network %q is defined twice: %s and %s (rendered)", name, prev.Source, doc.Source)
		}
	}
	return nil
}

// checkExternalSecretTargets: at most one ExternalSecret, plain or rendered, per target Secret. The provisioner keeps one per target and would pick one at random.
func (ix *Index) checkExternalSecretTargets(rendered *Documents) error {
	targets := map[string]Source{}
	for _, set := range []map[string]Doc[ExternalSecretSpec]{ix.ExternalSecrets, rendered.ExternalSecrets} {
		for _, name := range slices.Sorted(maps.Keys(set)) {
			doc := set[name]
			target := cmp.Or(doc.Spec.Target.Name, name)
			if prev, ok := targets[target]; ok {
				return fmt.Errorf("two ExternalSecrets target Secret %q: %s and %s", target, prev, doc.Source)
			}
			targets[target] = doc.Source
		}
	}
	return nil
}

// hostDocuments is what one host sees: the shared plain documents plus its
// rendered templates. checkNoOverlap guarantees a name is in at most one.
type hostDocuments struct {
	*Index
	rendered *Documents
}

func (h hostDocuments) pod(name string) (Doc[corev1.Pod], bool) {
	if d, ok := h.Pods[name]; ok {
		return d, true
	}
	d, ok := h.rendered.Pods[name]
	return d, ok
}

func (h hostDocuments) configMap(name string) (Doc[corev1.ConfigMap], bool) {
	if d, ok := h.ConfigMaps[name]; ok {
		return d, true
	}
	d, ok := h.rendered.ConfigMaps[name]
	return d, ok
}

func (h hostDocuments) network(name string) (Doc[NetworkSpec], bool) {
	if d, ok := h.Networks[name]; ok {
		return d, true
	}
	d, ok := h.rendered.Networks[name]
	return d, ok
}

// networkFromDoc applies every layer's override and validates the name (a unit file and podman network name).
func networkFromDoc(doc Doc[NetworkSpec], layers []layer) (model.Network, error) {
	if !validName(doc.Name) {
		return model.Network{}, fmt.Errorf("%s: network %q: name must be lowercase letters, digits and dashes", doc.Source, doc.Name)
	}
	sp := doc.Spec
	origins, err := overlay(layers, networkOverrides, doc.Name, "network", doc.Source, func(o Override) error {
		return patchNetwork(&sp, o)
	})
	if err != nil {
		return model.Network{}, err
	}
	return model.Network{
		Name:       doc.Name,
		Driver:     sp.Driver,
		Subnet:     sp.Subnet,
		Gateway:    sp.Gateway,
		IPRange:    sp.IPRange,
		Internal:   sp.Internal,
		IPv6:       sp.IPv6,
		DisableDNS: sp.DisableDNS,
		DNS:        slices.Clone(sp.DNS),
		Options:    maps.Clone(sp.Options),
		SourceRepo: doc.Source.Repo,
		Origins:    origins,
	}, nil
}

// patchNetwork merges an override by strictly decoding it into the existing spec.
func patchNetwork(sp *NetworkSpec, o Override) error {
	if len(bytes.TrimSpace(o)) == 0 {
		return nil
	}
	if err := sigyaml.UnmarshalStrict(o, sp); err != nil {
		return err
	}
	return nil
}

func (h hostDocuments) secret(name string) (Doc[corev1.Secret], bool) {
	if d, ok := h.Secrets[name]; ok {
		return d, true
	}
	d, ok := h.rendered.Secrets[name]
	return d, ok
}

// externalSecretDeclares reports, from Git alone, whether an ExternalSecret
// targets this Secret name, so lint does not flag it as undefined.
func (h hostDocuments) externalSecretDeclares(name string) bool {
	declares := func(docs map[string]Doc[ExternalSecretSpec]) bool {
		for esName, es := range docs {
			target := es.Spec.Target.Name
			if target == "" {
				target = esName
			}
			if target == name {
				return true
			}
		}
		return false
	}
	return declares(h.ExternalSecrets) || declares(h.rendered.ExternalSecrets)
}

// overlay applies every layer's override for name in order and returns the provenance trail.
func overlay(layers []layer, pick func(layer) map[string]Override, name, kind string, src Source, apply func(Override) error) ([]string, error) {
	origins := []string{src.String()}
	for _, l := range layers {
		o, ok := pick(l)[name]
		if !ok {
			continue
		}
		if err := apply(o); err != nil {
			return nil, fmt.Errorf("%s: override for %s %q: %w", l.label, kind, name, err)
		}
		origins = append(origins, l.label)
	}
	return origins, nil
}

// checkHostPortConflicts catches two applications publishing the same host port. An empty or :: host IP
// binds every address of both families, so it clashes with any address on that port, and 0.0.0.0 with any
// IPv4 address. 0.0.0.0 beside an IPv6 address is a warning: rootless podman's port forwarder binds 0.0.0.0
// for IPv6 too, so that pair fails at start there, while other runtimes run both.
func checkHostPortConflicts(apps []model.Application) (problems []portClash, warnings []string) {
	type key struct {
		port  int
		proto string
	}
	type binding struct{ ip, app string }
	seen := map[key][]binding{}
	for _, a := range apps {
		for _, p := range a.Ports {
			k := key{p.Host, p.Protocol}
			i := slices.IndexFunc(seen[k], func(b binding) bool { return addressesOverlap(b.ip, p.HostIP) })
			if i >= 0 {
				problems = append(problems, portClash{[2]string{seen[k][i].app, a.Name},
					fmt.Errorf("applications %q and %q both publish host port %d/%s", seen[k][i].app, a.Name, p.Host, p.Protocol)})
				continue
			}
			if i := slices.IndexFunc(seen[k], func(b binding) bool { return ipv4AnyBesideIPv6(b.ip, p.HostIP) }); i >= 0 {
				warnings = append(warnings, fmt.Sprintf("applications %q and %q publish host port %d/%s on 0.0.0.0 and an IPv6 address; rootless podman cannot start both", seen[k][i].app, a.Name, p.Host, p.Protocol))
			}
			seen[k] = append(seen[k], binding{p.HostIP, a.Name})
		}
	}
	return problems, warnings
}

// portClash is two applications on one host port.
type portClash struct {
	apps [2]string
	err  error
}

// ipv4AnyBesideIPv6 reports whether one host IP is 0.0.0.0 and the other an IPv6 address other than ::.
func ipv4AnyBesideIPv6(a, b string) bool {
	ipA, ipB := net.ParseIP(a), net.ParseIP(b)
	if ipA == nil || ipB == nil {
		return false
	}
	v4Any := func(ip net.IP) bool { return ip.IsUnspecified() && ip.To4() != nil }
	v6 := func(ip net.IP) bool { return ip.To4() == nil && !ip.IsUnspecified() }
	return v4Any(ipA) && v6(ipB) || v4Any(ipB) && v6(ipA)
}

// addressesOverlap reports whether two host IPs, validated by podToApplication, can bind the same port: equal
// addresses, an empty or IPv6 unspecified address (every address of both families), or 0.0.0.0 with any
// IPv4 address.
func addressesOverlap(a, b string) bool {
	if a == "" || b == "" {
		return true
	}
	ipA, ipB := net.ParseIP(a), net.ParseIP(b)
	if ipA == nil || ipB == nil {
		return a == b
	}
	v4 := func(ip net.IP) bool { return ip.To4() != nil }
	switch {
	case ipA.Equal(ipB):
		return true
	case ipA.IsUnspecified() && !v4(ipA), ipB.IsUnspecified() && !v4(ipB):
		return true
	case ipA.IsUnspecified() || ipB.IsUnspecified():
		return v4(ipA) && v4(ipB)
	}
	return false
}

func comparePorts(a, b model.Port) int {
	return cmp.Or(
		cmp.Compare(a.Host, b.Host),
		cmp.Compare(a.Container, b.Container),
		cmp.Compare(a.Protocol, b.Protocol),
		cmp.Compare(a.HostIP, b.HostIP),
	)
}

func validName(s string) bool {
	if s == "" || len(s) > 60 {
		return false
	}
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case r == '-' && i > 0 && i < len(s)-1:
		default:
			return false
		}
	}
	return true
}
