---
id: secrets
title: Secrets
---

import SecretsDiagram from '@site/src/components/SecretsDiagram';

## How it works

<SecretsDiagram />

In a podcd GitOps repository, you reference secrets with an `ExternalSecret` and its `SecretStore`:

| Document | What it does |
|---|---|
| `SecretStore` | Configures the secret backend: the agent's environment, a files directory, or HashiCorp Vault |
| `ExternalSecret` | Configures one or more keys to fetch from a store and assemble into a `v1/Secret` |

A host fetches only the secrets its own applications reference.

Each application plays its own copy of a Secret, named `<application>.<secret>` in the played manifest. Podman keeps played Secrets in the agent user's single secret store, and removes them when a pod that uses them stops. Applications that shared a Secret under its Git name would remove it from each other. Under the scoped name they cannot, and podcd never replaces a podman secret the agent user made by hand. Expect the scoped name in `podman secret ls` and in podman's messages. Podman takes at most 253 characters, so the application and Secret names together must fit in 252. Docker plays the same manifest, so the limit holds there too.

### What Git may reference

Anyone who can push to the repository writes these documents, so the agent limits what they can reach on the host:

- `env:` references and keys of the `env` store read `agent.env` and the agent's environment. The exception is the references `agent.yaml` uses for the agent's own access (the repository token and SSH key, registry credentials, the Vault AppRole). Those never resolve from Git.
- Git has no `vault:` references: the `vault:` scheme belongs to the `vault` block in `agent.yaml`. A SecretStore in Git sets its own server and login. The references of the agent's own AppRole (`env:BAO_ROLE_ID`) do not resolve from Git either. Give SecretStores a separate AppRole whose policy covers only what the host's pods need.
  - An administrator can add the agent's own IDs to `agent.env` under a second name (`VAULT_ROLE_ID`). Git then shares the agent's AppRole. Anyone who can push to Git can read everything that AppRole can read, the repository token included. They can also point a SecretStore at a server they run and receive the IDs.
  - Bind a shared AppRole to the host with `secret_id_bound_cidrs` and `token_bound_cidrs`, so the IDs do not work elsewhere.
- `file:` references, the `file` store and `dataFrom` directories work only inside `secretsDir` from `agent.yaml`, after podcd resolves symlinks. Absolute paths must point inside it. Without `secretsDir`, Git can read no file. podcd refuses `agent.env`, the repository's SSH key and the files `agent.yaml` points at for its own credentials, even inside `secretsDir`.
- `podPolicy` in `agent.yaml` limits what a pod reaches on the host. Nothing in Git can change it:
  - **`allowHostPaths`** lists the folders `hostPath` volumes may come from. With no list, every path is allowed.
  - **The agent's own files are closed**, whatever that list says. podcd refuses a path that is one of them, a folder holding one, or a path inside one. That covers the agent's home and runtime folders (which hold `agent.yaml`, `envFile`, `stateDir`, `unitDir`, SSH keys, registry logins and the systemd and container sockets). It also covers every file `agent.yaml` points at for a credential, the container runtime's sockets, and `/proc`, where the agent's environment is readable.
  - **`allowAgentPaths`** opens such a path when an entry matches it exactly as the pod writes it, and nothing beneath or above it. The entry holds for every pod on the host, so for anyone who can push to Git. A pod with the mount can take over the agent's access.
  - **Nothing mounts beneath a writable mount.** podcd refuses a path inside a folder that any pod on the host mounts read-write. That pod could replace the path with a link to the agent's files, and the runtime follows the link at the next start. Mount the folder read-only, move the path out of it, or list the path in `allowNestedPaths`.
    - Works: several pods mount the same folder read-write.
    - Works: folders side by side, each read-write (`/data/a`, `/data/b`), also as `subPath` mounts of one volume.
    - Works: a path inside a folder that pods mount read-only.
    - Refused: a path inside a folder that some pod mounts read-write. A `subPath` counts: next to a read-write mount of its whole volume, or inside another read-write `subPath`.
  - **`allowNestedPaths`** opens a path beneath a writable mount when an entry matches it exactly: the `hostPath`, joined with the `subPath` if the mount has one. The refusal prints the path to list. Any pod that mounts a folder above the path read-write can then point it, or a link on the way to it, at any file the runtime can reach: the agent user's files with podman, every file on the host with docker. The pod that mounts the path reads that file, and writes it if its mount is read-write. An entry holds for every pod on the host, so for anyone who can push to Git. The other rules still apply to the path.
  - **No path through a link a pod could have made.** podcd refuses a host path that passes through a symlink, unless root owns the link. The message gives the real path to write instead. Such a link could point at a file that does not exist yet, for the runtime to create, or change after the check. With docker, or an agent running as root, containers run as root on the host, so podcd refuses every symlink.
  - `subPath` mounts are checked the same way. A `hostPath` must be absolute, a `subPath` relative, and neither may hold a `..` element.
  - **ConfigMap, Secret and projected volumes are mounted read-only**, whatever the pod says, as in Kubernetes. The runtime writes their files again at each start. A container that could replace one with a link would get the content written where the link points.
  - **Annotations the container runtime acts on are refused**, except `io.podman.annotations.init`, `io.podman.annotations.init.container.type`, `io.podman.annotations.autoremove`, `io.podman.annotations.infra.name`, `io.podman.annotations.kube.health.check`, `io.containers.autoupdate` and `io.containers.sdnotify`, each also with a `/container` suffix. The refusal covers the `io.podman.`, `io.containers.`, `io.kubernetes.cri-o.`, `io.kubernetes.cri.` and `run.oci.` namespaces and `bind-mount-options`. Some of these point at files on the host or replace the container's confinement. podcd treats annotations of any other namespace as labels and lets them through.
  - podcd does not apply a pod that breaks the policy, and the pod stays as it is on the host. The pass reports it and applies the others. `podcd validate` and `podcd plan` on the host show it, and `plan` prints the plan for the other pods first. `podcd lint` does not, because the policy belongs to the host.
  - **`hostPID` and privileged containers are refused** unless `allowHostPID` or `allowPrivileged` is set. A pod with `hostPID` sees every process on the host and can signal them. A privileged container is not confined to what the pod mounts.
  - **`hostNetwork` and `hostIPC` are refused** unless `allowHostNetwork` or `allowHostIPC` is set. A pod on the host's network reaches every service listening on the host's loopback. A pod with `hostIPC` shares the host's shared memory and message queues.
  - **Capabilities beyond the Kubernetes baseline set are refused** unless `allowCapabilities` lists them. The baseline is `AUDIT_WRITE`, `CHOWN`, `DAC_OVERRIDE`, `FOWNER`, `FSETID`, `KILL`, `MKNOD`, `NET_BIND_SERVICE`, `SETFCAP`, `SETGID`, `SETPCAP`, `SETUID` and `SYS_CHROOT`. Names are compared in upper case without `CAP_`. With docker, `SYS_ADMIN`, `SYS_MODULE` or `ALL` make a container root on the host. `allowPrivileged` allows every capability, since a privileged container has them all.
  - Not covered: other `securityContext` settings that loosen confinement (`seccompProfile`, `appArmorProfile`, `seLinuxOptions`, `procMount`). Also not covered: a link made by something other than a pod, or by a pod that was already running before the policy applied. The next pass refuses that pod's next version but does not stop it.
  - With docker, containers run as root on the host. A pod that may mount a host folder read-write is root over that folder, so on a docker host set `allowHostPaths` to the folders pods need; without it the policy keeps pods from the agent's files but not from the rest of the host.

## `env` store - secrets from agent.env

Reads variables from the agent's environment and its `envFile`.

```yaml
# In Git: declare the store
apiVersion: external-secrets.io/v1beta1
kind: SecretStore
metadata:
  name: local
spec:
  provider:
    env: {}   # no configuration needed

---
apiVersion: external-secrets.io/v1beta1
kind: ExternalSecret
metadata:
  name: db-creds
spec:
  secretStoreRef:
    name: local
  target:
    name: db-creds        # the Secret name the Pod will reference
  data:
    - secretKey: PASSWORD
      remoteRef:
        key: DB_PASSWORD  # the environment variable name
    - secretKey: USERNAME
      remoteRef:
        key: DB_USER
```

On the host, add the values to `~/.config/podcd/agent.env`:

```bash
sudo -u podcd bash -lc 'umask 077 && cat >> ~/.config/podcd/agent.env' <<'EOF'
DB_PASSWORD=supersecret
DB_USER=app
EOF
```

podcd reads the file again on every pass. Reference the secret from a Pod:

```yaml
# envFrom injects every key as an environment variable
spec:
  containers:
    - name: api
      envFrom:
        - secretRef:
            name: db-creds

# or select individual keys
spec:
  containers:
    - name: api
      env:
        - name: DB_PASSWORD
          valueFrom:
            secretKeyRef:
              name: db-creds
              key: PASSWORD
```

---

## `file` store - secrets delivered by another tool

Reads one file per key from a directory, for when another tool (Vault Agent, a sidecar) writes the files.

```yaml
apiVersion: external-secrets.io/v1beta1
kind: SecretStore
metadata:
  name: secrets-dir
spec:
  provider:
    file:
      dir: myapp   # relative to secretsDir in agent.yaml; an absolute path must point inside it

---
apiVersion: external-secrets.io/v1beta1
kind: ExternalSecret
metadata:
  name: db-creds
spec:
  secretStoreRef:
    name: secrets-dir
  target:
    name: db-creds
  data:
    - secretKey: PASSWORD
      remoteRef:
        key: db_password        # filename under dir
```

`dataFrom` fetches every file in a directory at once:

```yaml
  dataFrom:
    - extract:
        key: tls   # directory under dir; every file becomes one key
```

---

## `vault` store - HashiCorp Vault KV

The `SecretStore` sets the server, KV version and auth method.
Vault's own credentials are references that podcd resolves from `agent.env`.

```yaml
apiVersion: external-secrets.io/v1beta1
kind: SecretStore
metadata:
  name: vault
spec:
  provider:
    vault:
      server: https://vault.example.com
      kvVersion: 2          # 1 or 2; default 2
      # namespace: team-a  # Vault Enterprise only
      # caCert: /etc/pki/vault-ca.pem
      auth:
        appRole:
          roleId: env:VAULT_ROLE_ID        # resolved from agent.env
          secretRef:
            name: env:VAULT_SECRET_ID      # resolved from agent.env
        # tokenSecretRef:
        #   name: env:VAULT_TOKEN          # alternative to AppRole
```

podcd checks the server's certificate against the system store. `caCert` points at the PEM bundle of a private CA instead, which replaces the system store for that server. The same holds for the `vault` block in `agent.yaml`.

Create an AppRole for your pods and add its credentials to `agent.env`. Do not reuse the AppRole from `agent.yaml`: anyone who can push to Git could then read everything the agent can read from Vault. See [What Git may reference](#what-git-may-reference).

```bash
sudo -u podcd bash -lc 'umask 077 && cat >> ~/.config/podcd/agent.env' <<'EOF'
VAULT_ROLE_ID=xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx
VAULT_SECRET_ID=yyyyyyyy-yyyy-yyyy-yyyy-yyyyyyyyyyyy
EOF
```

`remoteRef.key` is the full KV path, mount included. `property` selects the field:

```yaml
apiVersion: external-secrets.io/v1beta1
kind: ExternalSecret
metadata:
  name: db-creds
spec:
  secretStoreRef:
    name: vault
  target:
    name: db-creds
  data:
    - secretKey: PASSWORD
      remoteRef:
        key: secret/prod/db     # mount/path
        property: password      # field within the KV secret
```

`dataFrom` extracts every field from one KV path:

```yaml
  dataFrom:
    - extract:
        key: secret/prod/db     # all fields become Secret keys
```

The agent logs in once per SecretStore, on first use, and keeps the login across passes. It logs in again when:

- its token expires, or Vault no longer knows it
- the store's `provider` or its `caCert` file changes

A 403 for a path the role may not read keeps the token. The agent asks Vault whether the token is still valid (`auth/token/lookup-self`, allowed by the `default` policy). If the token lacks that policy, the agent replaces it once. It remembers the refused path for the new token until a read of that path succeeds.

The agent revokes a login it drops: when the store changes or leaves Git, or when the agent stops. It never revokes a token given with `tokenSecretRef`.

Within one pass, the agent reads each path once, so many keys from one path cost one round trip. Every pass reads afresh, so a value rotated in Vault reaches the next pass.

---

## Mounting secrets as files

Standard Kubernetes volume syntax:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: api
spec:
  volumes:
    - name: db-secret-vol
      secret:
        secretName: db-creds
  containers:
    - name: api
      image: example.com/api@sha256:...
      volumeMounts:
        - name: db-secret-vol
          mountPath: /run/secrets/db
          readOnly: true
```

---

## Git-defined Secrets

You can write a plain `v1/Secret` into Git. Not recommended.

## Registry credentials

The agent logs in to private registries before it applies anything, with the password on stdin.
It logs in again when the credentials change. Rootless podman keeps the login in `$XDG_RUNTIME_DIR`, which a reboot clears, so the restarted agent logs in again.

A pull Secret holds either a `.dockerconfigjson` key (as `docker login` writes it) or `username` and `password` keys.
With `username`/`password`, the registry is the one the pod's images come from. That must be a single, fully qualified registry.

Fetched from Vault, as the default for one registry (`agent.yaml`):

```yaml
registries:
  - server: registry.example.com
    secretRef: registry-creds   # the Secret the ExternalSecret below provisions
```

```yaml
apiVersion: external-secrets.io/v1beta1
kind: ExternalSecret
metadata:
  name: registry-creds
spec:
  secretStoreRef:
    name: vault
  target:
    name: registry-creds
  data:
    - secretKey: username
      remoteRef: {key: secret/prod/registry, property: username}
    - secretKey: password
      remoteRef: {key: secret/prod/registry, property: password}
```

Per pod, with the standard field:

```yaml
spec:
  imagePullSecrets:
    - name: registry-creds
```

Or from the agent's own references, with no Secret at all:

```yaml
registries:
  - server: registry.example.com
    username: robot-pull
    password: env:REGISTRY_PASSWORD
```

The agent user holds one login per registry, so every source that mentions the same registry must carry the same credentials. A mismatch fails the pass.
podcd never plays pull Secrets into the pod.

## Repository credentials

See [private repositories](../installation.md#private-repositories).
