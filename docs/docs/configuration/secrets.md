---
id: secrets
title: Secrets
---

import SecretsDiagram from '@site/src/components/SecretsDiagram';

## How it works

<SecretsDiagram />

| Document | What it does |
|---|---|
| `SecretStore` | Where values come from: the agent's environment, a directory, or HashiCorp Vault |
| `ExternalSecret` | Which keys to fetch from a store, assembled into a `v1/Secret` |

A host fetches only the secrets its own pods reference.

### What Git may reference

Anyone who can push to Git writes these documents, so the agent limits what they reach:

| Source | From Git | Never from Git |
|---|---|---|
| `env:`, `env` store | `agent.env` and the agent's environment | References `agent.yaml` uses for the agent's own access: repository token and SSH key, registry credentials, Vault AppRole |
| `vault` store | The server and login the SecretStore names | `vault:` references (they belong to `agent.yaml`'s `vault` block); the agent's own AppRole references, e.g. `env:BAO_ROLE_ID` |
| `file:`, `file` store, `dataFrom` | Files inside `secretsDir` (`agent.yaml`), after symlinks; nothing without `secretsDir` | `agent.env`, the repository's SSH key, the agent's credential files, even inside `secretsDir` |

:::warning
Give SecretStores their own AppRole, scoped to what the host's pods need. The agent's own IDs in `agent.env` under a second name (`VAULT_ROLE_ID`) share its AppRole: anyone who pushes to Git then reads all it can read, the repository token included, and can send the IDs to a server they run. If shared, bind it to the host with `secret_id_bound_cidrs` and `token_bound_cidrs`.
:::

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

The file is re-read on every reconcile. Reference the secret from a Pod:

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

## `vault` store - HashiCorp Vault KV

Server, KV version and login in the `SecretStore`; login credentials from `agent.env`.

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

TLS: system store by default; `caCert` (a private CA's PEM bundle) replaces it for that server. Same for the `vault` block in `agent.yaml`.

Credentials in `agent.env`:

```bash
sudo -u podcd bash -lc 'umask 077 && cat >> ~/.config/podcd/agent.env' <<'EOF'
VAULT_ROLE_ID=xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx
VAULT_SECRET_ID=yyyyyyyy-yyyy-yyyy-yyyy-yyyyyyyyyyyy
EOF
```

`remoteRef.key` is the full KV path including mount; `property` selects the field:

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

Login on first use, again on token expiry or rejection. Reads cached 30s: many keys from one path, one round trip.

## Mounting secrets as files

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

## Git-defined Secrets

A plain `v1/Secret` in Git works. Not recommended.

## Registry credentials

- Login before anything is applied, password on stdin; again when credentials change and after a reboot (podman keeps logins in `$XDG_RUNTIME_DIR`).
- A pull Secret holds `.dockerconfigjson` (as `docker login` writes it) or `username` and `password`. With `username`/`password`, the pod's images must come from one fully qualified registry.
- One login per registry: every source naming a registry must carry the same credentials, or the reconcile fails.
- Pull Secrets are never played into the pod.

Default for one registry (`agent.yaml`), fetched from Vault:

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

## Repository credentials

See [private repositories](../installation.md#private-repositories).
