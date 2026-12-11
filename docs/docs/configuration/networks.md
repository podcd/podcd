---
id: networks
title: Networks
---

## Pod Networks

Pods reach each other by name over a shared podman network. A `Network` document declares a podman network.
`podcd` creates it on hosts that has applications requiring it, and recreates it when there are changes. Cleanup occurs when nothing on the host uses it.


```yaml
apiVersion: gitops.podcd.io/v1
kind: Network
metadata:
  name: backend
spec:
  driver: bridge          # bridge (default), macvlan, ipvlan
  subnet: 10.90.0.0/24
  gateway: 10.90.0.1
  ipRange: 10.90.0.128/25
  internal: false         # true: no route out of the host
  ipv6: false
  disableDNS: false
  dns: [10.90.0.53]
  options: {mtu: "1400"}  # driver options, --opt key=value
```

Every field is optional; `spec: {}` is a bridge network with podman's defaults.

```bash
podcd create network backend >> networks.yaml
podcd create network backend --subnet 10.90.0.0/24 --gateway 10.90.0.1 --internal
```

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: api
  annotations:
    io.podcd.networks: "backend"
```

A `Network` nobody joins will not be created. When the last pod on a host leaves it, it is removed in the same reconcile.

A definition with no `Network` document is taken as a reference to a network already on the host (e.g. podman's `podman`, or one made by hand), which podcd joins and otherwise leaves alone. `host` is refused: it is the host's own network, which a pod gets with `hostNetwork: true` where the host's `podPolicy` sets `allowHostNetwork: true`.

## What podcd writes

A Quadlet `.network` unit next to the pods' `.kube` units:

```text
~/.config/containers/systemd/podcd-backend.network
```

```ini
# Managed by podcd - do not edit. Change Git instead.
# podcd-network: backend
# podcd-spec-hash: 3f2a...
# podcd-renderer: 1

[Unit]
Description=podcd network backend

[Network]
NetworkName=backend
Label=io.podcd.managed=true
Label=io.podcd.network=backend
Subnet=10.90.0.0/24
Gateway=10.90.0.1

[Install]
WantedBy=default.target
```

Quadlet turns it into `podcd-backend-network.service`, a oneshot running `podman network create --ignore ... backend`. The pod's unit refers to the network by unit file:

```ini
[Kube]
Yaml=/home/podcd/.local/state/podcd/kube/api.yaml
Network=podcd-backend.network
```

which Quadlet resolves to `--network=backend` plus `Requires=`/`After=` on the network's service.
`podcd status` to show:
```text
networks
  NETWORK  UNIT    PODMAN
  backend  active  exists
```

## Lifecycle

The rendered `.network` unit is compared with the one on disk, as for pods:

- no unit for it -> **create**: write the unit, start its service
- the unit differs from what Git renders -> **update**: the network is recreated
- the unit is right but podman has no such network, or the service is not active -> **restart**: run the service again
- a managed network no pod on this host names any more -> **delete**: stop the service, remove the unit, `podman network rm`

Order within a reconcile: application deletes, network deletes, network creates and updates, then application restarts, updates and creates; an application on a recreated network is restarted before its own update too. A network an update moves an application off, or the version an interrupted update puts back joins, is deleted after that update, and not at all in a pass where an update rolled back.

### Changing a network

A `Network` change will cause a brief outage for everything on it.

Podman cannot change a network in place, and `podcd` has to stop the network's service (stopping every pod on it).
It runs `podman network rm`, starts the service to create it fresh, and restarts every pod on it in the same reconcile:

```text
  ~ update network backend - configuration in Git changed; the network is recreated and every application on it restarted
      - Subnet=10.90.0.0/24
      + Subnet=10.91.0.0/24
  > restart api - network backend is recreated
  > restart worker - network backend is recreated
```

### Adoption

When a `Network` document first appears for a name the host already has, podcd writes the unit and `--ignore` keeps the existing network, i.e. a stray Network will then be adopted. The next change to the document recreates it with the declared settings. Until then, removing the document removes only the unit: podcd deletes only networks carrying its `io.podcd.network` label.

### Removal

Removal comes after every pod on it is gone. While a container that is not podcd's is attached, the network is held (`Git dropped it, but container ... is attached`) until you detach it. `podcd remove --all`, `prune` and `teardown` remove managed networks after the applications, but none that an application they leave, or such a container, still uses. Each is listed with why: `networks in use, left alone: backend (application legacy uses it)`. `podcd remove NAME` removes applications only.

## Overrides and templates

`networkOverrides` on an `Environment`, `Group` or `Host` merges into the spec, with the same precedence as application overrides (a separate key, so a network and an application may share a name):

```yaml
apiVersion: gitops.podcd.io/v1
kind: Host
metadata:
  name: vm-1
spec:
  groups: [web]
  networkOverrides:
    backend:
      subnet: 10.91.0.0/24
      options: {mtu: "1500"}
```

A `Network` may also be a `*.tpl` [template](values.md):

```yaml
# networks/backend.yaml.tpl
apiVersion: gitops.podcd.io/v1
kind: Network
metadata:
  name: backend
spec:
  subnet: '{{ required "values: backendSubnet" .Values.backendSubnet }}'
```

## What podcd will not touch

A `podcd-*.network` file without podcd's header is not managed: a reconcile refuses the applications on that network with `unit ... exists but is not managed by podcd`, and the others reconcile. A network that would be recreated stays as it is, nothing on it stopped, while an application that is not [managed](../overview.md#ownership) uses it: refused, foreign, or extraneous with pruning off (once an interrupted update of it is put back). The applications of Git on it are refused too (`must be recreated, but refused or foreign application ... uses it`) until that one leaves. A network Git dropped stays while such an application uses it, and says why: under a foreign application a pruning pass holds it (`Git dropped it, but foreign application ... uses it; waiting until it leaves`), otherwise `podcd plan` lists it as `kept: ... application ... on this host still uses it`. `podcd status` lists every network the last pass held or kept, with the same reason, whether that pass failed or not. `podcd plan` shows such a network as `held: <why>`.

A network with a container on it that no application of this config owns (no unit, no podcd label, or another agent's) is held as well, before anything is stopped: `container "x" is attached and podcd does not manage it; remove it from the network to continue`. `podcd status` lists the container beside the network. Limits: a container that shares another's network namespace (`network_mode: container:X`) is not seen, and goes down with X; one attached after the pass inspected the host is not seen either.

A recreate the runtime refuses stays pending: the pass fails with `network ... stays pending`, and the applications joining the network keep their version (`application ... waits for network ...`).

- The previous network is put back from its old unit (docker: created again from its record) and checked. Only then are the applications on it started again: `the previous network is back`.
- If it cannot be put back, nothing is started on it: the pass says `the previous network could not be put back` and `application ... is down`. The next pass has nothing left to stop and creates the network again.
- A recreate that failed is not repeated on every pass. While the network exists it is held, nothing on it stopped (`its recreate failed (...)`), until `degradedRetryInterval` has passed, Git changes the network, or `podcd reconcile` runs.

A removal the runtime refuses stays pending too, and is tried on the next pass. The planner compares the subnet the network has, not only its unit.

Also held, or left alone:

- A network that would be recreated under an application that runs with no runnable version on disk (its manifest empty or gone) is held too: that application's update is applied first, on the network as it is, and the next pass recreates the network (`runs with no runnable version on disk; its update goes first`).
- A new network never takes a subnet from a network that is in use, by an application of any class or a container: it is held, its applications waiting on their running version (`needs subnet ..., which network ... keeps while ... uses it`); give it another subnet.
- A podman network without a podcd unit in `unitDir` is not podcd's, whether or not it carries podcd's `io.podcd.network` label: never removed or recreated.
- A podcd network whose unit was deleted by hand is adopted again while Git defines it: the next reconcile rewrites the unit. Once Git does not, it is left alone; remove it with `podman network rm`.
