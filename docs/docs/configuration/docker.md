---
id: docker
title: Docker runtime
---

A host without podman can run `podcd` with Docker. Set it in `agent.yaml`:

```yaml
runtime: docker
```

## What the host needs

- Docker, reachable by the agent's user through the `docker` CLI. Add the user to the `docker` group (`sudo usermod -aG docker $USER`, then log in again), or set `DOCKER_HOST` in `agent.env` for a rootless or remote daemon.
- One agent per daemon. A rootful daemon serves every user; for several agents on one host, see [Agents per host](../overview.md#agents-per-host).
- The Compose plugin, v2 or later (`docker compose version`).
- Access to `registry.k8s.io/pause:3.10` (directly or through a registry mirror) for the infra container.

## How a Pod runs

Each `Pod` becomes a Compose project `podcd-<app>` that emulates a podman pod:

- An **infra** container (`<app>-infra`, the pause image) owns the network namespace, the published `hostPort`s and the pod's networks. It carries the pod's name as a network alias, so other pods reach it by name over a [managed network](networks.md).
- Every container shares the infra container's network namespace (`network_mode: service:infra`). Containers of one pod talk over `localhost`, and the pod has one address per network.
- Init containers run first, in order, as services. The application's containers `depends_on` them completing successfully.
- The pod's `restartPolicy` becomes Compose's `restart:`. Docker brings the containers back on its own after a daemon restart or a reboot.
- `hostNetwork: true` puts the infra container, and so the pod, on the host's network. Ports are then not published.
- `hostPID: true` and `hostIPC: true` share the host's process and IPC namespaces with every container of the pod (`pid: host`, `ipc: host`).
- `livenessProbe` becomes the container's healthcheck. An exec probe runs as is, an httpGet probe needs `curl` in the image, and a tcpSocket probe needs `nc`.
- `resources.limits` become memory and CPU limits. `securityContext` sets the user, capabilities and read-only root. `terminationGracePeriodSeconds` becomes the stop timeout.

Containers are named `<app>-<container>`. Use these names with `docker logs`, and the project name with `docker compose -p`.

## ConfigMaps and Secrets

- Read as environment (`env`, `envFrom`): podcd writes them into the project's `compose.yaml`, which only the agent's user can read.
- Mounted as volumes: podcd writes them as files under `<stateDir>/docker/<app>/{configmaps,secrets}/`, one file per key, on every apply. podcd honours `items`, `subPath` and `defaultMode`.

Differences from podman:

- **File permissions.** Docker runs containers as real host uids, so the container's own user must be able to read a mounted file. The default mode is `0644`. That user must also be able to traverse `<stateDir>` and every directory above it, and `~/.local/state/podcd` usually is not traversable. To keep a secret to its container, set `defaultMode: 0400` on the volume and a matching `runAsUser` on the container.
- **Secrets on disk.** A Secret mounted as a file lives on the host's disk, under the agent user's state directory, for as long as the application is on the host. podman keeps it in a tmpfs.

## Volumes

- `hostPath` binds the path.
- `emptyDir` and `persistentVolumeClaim` become named volumes (`podcd-<app>_<volume>`, or the claim's own name).
- `configMap` and `secret` become files.

## What is not supported

These make the apply fail:

- Volume types other than `hostPath`, `emptyDir`, `persistentVolumeClaim`, `configMap` and `secret`
- `env[].valueFrom.fieldRef` and `resourceFieldRef`
- `subPath` on an `emptyDir` or `persistentVolumeClaim` mount
- `Network` documents with `disableDNS` or `dns`, which are podman-only options

These are accepted and ignored:

| Field | Notes |
|---|---|
| `startupProbe`, `readinessProbe` | Docker has one healthcheck per container over the `livenessProbe`. |
| `hostAliases`, `dnsConfig` | No per-container `/etc/hosts` or resolver settings are written. |
| `lifecycle` | No postStart or preStop hooks. |
| `resources.requests` | Only limits map to Docker; requests are a scheduler's concern. |
| `securityContext.fsGroup` (pod level) | Mounted files keep the agent user's ownership. |

## What podcd keeps on disk

podcd keeps a record of each application and network under `<stateDir>/docker/`, in the same unit format the podman runtime writes. That way `podcd plan` reads the same on both runtimes.

```text
<stateDir>/
  docker/
    podcd-<app>.kube          record of what was applied
    podcd-<network>.network   same, for a Network
    <app>/
      compose.yaml            the project, 0600
      configmaps/<volume>/    mounted ConfigMap keys
      secrets/<volume>/       mounted Secret keys
  kube/<app>.yaml             the played manifest, 0600
```

If an application's containers are gone but its record remains (say, after a `docker compose down` by hand), the next pass restarts it from the manifest.
