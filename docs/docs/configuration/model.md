---
id: model
title: The configuration model
---

podcd reads every `.yaml`, `.yml` and `.tpl` file in the repository. There is no prescribed directory structure.

`podcd`'s Kinds use `apiVersion: gitops.podcd.io/v1`:

- `Pod`: an application definition, referenced by name
- `Network`: a podman network
- `Environment`: what applies to a whole environment
- `Group`: a role or machine-purpose definition
- `Host`: a specific VM, with its environment, groups and overrides

`Environment`, `Group` and `Host` decide **which applications run on a host**, and may override them. A Pod can join a `Network`.

## Pod

A Pod in `podcd` is a plain Kubernetes `Pod`. podman plays it through a Quadlet `.kube` unit:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: local
spec:
  restartPolicy: Always
  terminationGracePeriodSeconds: 30
  containers:
    - name: nginx
      image: docker.io/library/nginx@sha256:72ba65eb42c10344912a84ff42408db7d34f2feb642204570ab8fc5ffd29f1d3
      ports:
        - containerPort: 80
          hostPort: 8080
          hostIP: 127.0.0.1
      resources:
        limits:
          memory: 256Mi
      livenessProbe:
        httpGet: { path: /, port: 80 }
```

An application is healthy when its containers are running.
`initContainers` run before the containers.

A Pod sets its networks with an annotation. podcd writes them into the unit's `Network=` lines:

```yaml
metadata:
  annotations:
    io.podcd.networks: "edge,monitoring"
```

A Pod can join a [`Network`](#network), which podcd creates and removes.
A Pod can also join a network already on the host (podman's own `podman`, or one made by hand).

An annotation also sets the user namespace. podcd writes it into the unit's `UserNS=` line (`podman kube play --userns`):

```yaml
metadata:
  annotations:
    io.podcd.userns: "keep-id"
```

A `--userns` value applies to every container in the pod.

podcd refuses an application in these cases, and reconciles the others:

- A ConfigMap or Secret it references does not exist and is not marked optional.
- Its host port conflicts with another application on the host. podcd refuses both applications of the clash.
- The host has two unit files for the application (or its network), one without podcd's header, or any other evidence that establishes no [ownership](../overview.md#ownership). For a network, podcd refuses the applications on it.

If an update of such an application was cut short, podcd leaves it as it was and keeps its marker (`recovery pending: ownership conflict`). podcd restores the previous version once the conflict clears.

`0.0.0.0` and an IPv6 address on the same port only cause a warning: rootless podman cannot start both, other runtimes can.

podcd removes a reference to an optional Secret that does not exist before it plays the pod. A secret volume for that Secret becomes an empty directory, as in Kubernetes.

## Network

A `Network` defines how podman creates a network of that name. podcd keeps it on a host as long as a pod there mentions it in `io.podcd.networks`. `Host`, `Group` and `Environment` do not select networks.

Changing the network recreates it and restarts the pods on it.
See [Networks](networks.md) for fields, lifecycle, `networkOverrides` and templating.

## Host

The `Host` an agent identifies as decides what runs on its machine:

```yaml
apiVersion: gitops.podcd.io/v1
kind: Host
metadata:
  name: local
spec:
  environment: local
  groups:
    - local
  applications:
    - my-api
```

The final set is the union of everything the environment, the groups and the host itself select. A host can remove something a layer above selected:

```yaml
spec:
  groups:
    - web
  excludeApplications:
    - node-exporter
```

Excluding an application that was never selected is an error.

## Groups and environments

A group selects what its hosts run, and may override it as well:

```yaml
apiVersion: gitops.podcd.io/v1
kind: Group
metadata:
  name: web
spec:
  applications:
    - nginx
    - node-exporter
  overrides:
    nginx:
      spec:
        containers:
          - name: nginx
            ports:
              - containerPort: 80
                hostPort: 9090
```

An `Environment` works the same way.

Both `Group` and `Environment` can list [values files](values.md).

## Overrides, inheritance and merge rules

Precedence runs from lowest to highest:

```text
Pod -> Environment override -> Group overrides -> Host override
```

Groups apply in the order the host lists them, so later entries win:

```yaml
groups:
  - base
  - web
```

`web` overrides `base`, and the host overrides both.

An override is a **strategic merge patch** against the Pod:

```yaml
# pod
containers:
  - name: api
    env:
      - {name: LOG_LEVEL, value: info}
      - {name: PORT, value: "8080"}
```

```yaml
# host override
spec:
  containers:
    - name: api
      env:
        - {name: LOG_LEVEL, value: debug}
```

```yaml
# result
containers:
  - name: api
    env:
      - {name: LOG_LEVEL, value: debug}
      - {name: PORT, value: "8080"}
```

To parametrize *within* a shared definition (an image tag per environment, say), use [values templating](values.md).
