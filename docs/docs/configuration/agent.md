---
id: agent
title: The agent configuration
---

`podcd` requires a config file to run (default: `~/.config/podcd/agent.yaml`).
The config tells `podcd` which Git repository to reconcile and which `Host` document this machine is. 

Lookup order: `~/.config/podcd/agent.yaml`, `/etc/podcd/agent.yaml`. A set `$PODCD_CONFIG` replaces both: a missing file there is an error, no fallback.

To create a config elsewhere: 
```sh
podcd config create --path <file>
```
To setup the service
```sh
podcd install --config <file>
```
To run the loop manually (e.g. for testing purposes):
```sh
podcd run --config <file>
```

### Reference

```yaml
# podcd agent configuration.
# Which Host document this machine is. Empty means the system hostname (with
# any domain stripped). PODCD_HOST in the environment overrides both.
host: local

# How often to pull and reconcile.
# interval: 1m0s

# Random extra delay on top of interval, so a fleet does not hit Git in
# lockstep.
# jitter: 10s

# Wait after a failed reconcile; doubles on each further failure.
# retryInterval: 15s

# Cap for the retry backoff.
# maxRetryInterval: 10m0s

# Podman runtime: how often a version of an application is tried again after
# its update failed and was rolled back. Then the application is degraded:
# tried only every degradedRetryInterval until Git changes it; podcd
# reconcile always tries it. 0: no retry. Failures that roll nothing back
# (pull, create, a failed restore) are not counted: tried on every pass.
# retryLimit: 5

# Podman runtime: how often a degraded application is tried once more. 0s:
# never, it waits for Git or podcd reconcile.
# degradedRetryInterval: 1h0m0s

# How often to remove images no container uses, after a successful
# reconcile. 0s (the default) disables it. It covers every unused image of
# the agent user (podman) or the whole daemon (docker), not only podcd's.
# imagePrune: 0s

# Container runtime: podman (rootless, via Quadlet) or docker (via Compose).
# runtime: podman

# The Git repository this host reconciles against.
repository:
  # A short name for this repository; it appears in logs and status.
  # name: infrastructure
  # Where to fetch from: https://, ssh (git@host:path) or a local path.
  url: git@github.com:podcd/podcd-gitops.git
  # A branch, a tag or a commit. A tag or commit pins the host.
  revision: main
  # Read only this subdirectory of the repository.
  # path: ""
  # Values file(s), relative to this repository's tree (path, if set), for
  # {{ .Values }} templating of *.tpl files - a host-local fallback beneath
  # what Host, Group and Environment documents declare. Repeated files
  # merge, later ones winning per key.
  # values: []
  # Disable host key / TLS verification. Visible here on purpose, rather
  # than an environment variable nobody sees.
  # insecure: false
  # A private repository needs a read credential. The token or sshKey is a
  # secret reference (env:, file:, or vault: with a vault block), never a
  # literal in this file; it is resolved on every fetch. GitLab deploy
  # tokens have their own username.
  # auth:
  #   username: gitlab+deploy-token-42
  #   token: env:GITOPS_TOKEN
  #   sshKeyPath: ~/.ssh/deploy_key
  #   sshKey: vault:secret/nodes/host-a/git/private_key
  #   sshKnownHostsPath: ~/.ssh/known_hosts

# Container registries to log in to before applying: server (host[:port])
# with username (a literal or a secret reference) and password (a secret
# reference), or with secretRef, the name of a Secret the agent provisions -
# an ExternalSecret target, typically fetched from Vault, or a plain Secret
# in Git - holding a .dockerconfigjson or username and password keys. Pods
# add their own through imagePullSecrets. The agent runs podman login
# (docker login) with the password on stdin, again whenever the credentials
# change. Rootless podman keeps the login in $XDG_RUNTIME_DIR, which a
# reboot clears; the restarted agent logs in again. Docker writes it to
# ~/.docker/config.json.
# registries:
#   - server: registry.example.com
#     username: robot-pull
#     password: env:REGISTRY_PASSWORD

# A Vault or OpenBao server the agent reads its own credentials from, for
# vault: references in this file (repository.auth.token,
# repository.auth.sshKey, registry username and password). Git cannot use
# it: SecretStores in Git name their own server and login. The login is
# revoked, best effort, when a podcd command or the agent ends.
# vault:
#   server: https://bao.example.internal:8200
#   namespace: team-a
#   caCert: /etc/pki/vault-ca.pem
#   appRole:
#     roleId: env:BAO_ROLE_ID
#     secretId: env:BAO_SECRET_ID

# Where the agent keeps checkouts, played manifests and state.json.
# stateDir: /home/podcd/.local/state/podcd

# Where Quadlet units are written. Must be a directory systemd --user reads.
# unitDir: /home/podcd/.config/containers/systemd

# Root for relative file: secret references, and the only place file: references written in Git may read.
# secretsDir: ""

# KEY=value file read for env: references (and loaded by the systemd unit).
# Re-read on every lookup so rotation needs no restart.
# envFile: /home/podcd/.config/podcd/agent.env

# What pods from Git may reach on this host. allowHostPaths lists the
# folders hostPath volumes may come from; unset, every path is allowed.
# Whatever that list says, a pod may not mount a path that reaches the
# agent's own files - its home folder and runtime folder (which hold this
# file, envFile, stateDir, unitDir, SSH keys, registry logins and the
# systemd and container sockets), the files this file names for credentials,
# the container runtime's sockets and /proc - unless allowAgentPaths names
# that path exactly. Nor may a pod mount a path inside a folder some pod
# mounts read-write, since that pod could swap it for a link to anywhere.
# hostPID, hostNetwork, hostIPC and privileged containers are refused unless
# allowHostPID, allowHostNetwork, allowHostIPC or allowPrivileged is set,
# and so are capabilities beyond the Kubernetes baseline set unless
# allowCapabilities lists them. A refused pod is not applied; the others
# are.
# podPolicy:
#   allowHostPaths: [/srv, /var/log/journal]
#   allowAgentPaths: [/run/user/1001/podman/podman.sock]
#   allowHostPID: true
#   allowPrivileged: true
#   allowHostNetwork: true
#   allowHostIPC: true
#   allowCapabilities: [NET_ADMIN]

# Remove applications that Git no longer declares. On by default; leaving
# orphans running is its own kind of drift.
# prune: true

# text or json.
# logFormat: text

# Serve Prometheus metrics at http://<metricsAddress>/metrics. Off by default:
# the agent listens on no port unless asked to.
# metricsEnabled: false

# host:port the metrics are served on, when metricsEnabled.
# metricsAddress: 127.0.0.1:9464
```

## Editing it

`podcd config set` edits the file in place, by yaml path:

```bash
podcd config set revision v1.4.0                 # alias for repository.revision
podcd config set interval 30s
podcd config set repository.auth.token env:GITOPS_TOKEN
podcd config set repository.values.0 values/common.yaml   # a list grows one item at a time
# fields that only make sense together are set together and validated once:
podcd config set repository.auth.sshKeyPath=~/.ssh/deploy_key repository.auth.sshKnownHostsPath=~/.ssh/known_hosts
podcd config view
```

