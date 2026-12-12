---
id: installation
title: Installation
---

## Install the binary

```bash
V=$(curl -fsSLI https://github.com/podcd/podcd/releases/latest \
  | sed -n 's/^[Ll]ocation:.*\/tag\/v\([^[:space:]]*\).*/\1/p' \
  | tr -d '\r')

A=$(uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/')

curl -fsSLO "https://github.com/podcd/podcd/releases/download/v$V/podcd_${V}_linux_${A}.tar.gz"
curl -fsSLO "https://github.com/podcd/podcd/releases/download/v$V/podcd_${V}_linux_${A}.tar.gz.sha256"

sha256sum -c "podcd_${V}_linux_${A}.tar.gz.sha256" &&
  tar -xzf "podcd_${V}_linux_${A}.tar.gz" &&
  sudo install -m 0755 podcd /usr/local/bin/podcd
```

The checksum catches a broken download. To check that podcd's release workflow built the archive from `main`, use the [GitHub CLI](https://cli.github.com/):

```bash
gh attestation verify "podcd_${V}_linux_${A}.tar.gz" --repo podcd/podcd \
  --signer-workflow podcd/podcd/.github/workflows/release.yml --source-ref refs/heads/main
```

The same works for `bootstrap.sh`, which carries the checksums of its release's archives and checks the binary it installs against them. For the image, verify `oci://ghcr.io/podcd/podcd:<version>`, then run it by the digest the command prints. Releases before build attestations have none.

Or build from source: `make build`.

## Demo deploy

`bootstrap.sh` installs Podman, enables lingering, downloads and verifies a release, points the agent at the example repository (the `local` Host defines one nginx), and starts the agent as a systemd user service. The script comes from the latest release, and the demo reads the examples of a fixed commit, never the tip of `main`.

```bash
curl -fsSLO https://github.com/podcd/podcd/releases/latest/download/bootstrap.sh &&
  sudo bash bootstrap.sh \
  --repo-url https://github.com/podcd/podcd.git --repo-path examples --revision 4cd6a2307df35eb3cd6ff8afcb73064555a59ad1 --host local
```

Without `--user`, the script sets up the user who ran it. Within a minute:

```bash
podcd status                          # last reconcile, and podcd-local running
curl -s http://127.0.0.1:8080/ | head -3
journalctl --user -u podcd-agent -f   # see pull, plan, apply
```

`podcd plan` shows what would change. `podcd reconcile` runs a pass by hand.

Tear down when done:

```bash
podcd teardown --purge-state --purge-config -y
```

## Production deploy

### Set up the GitOps repository

A repository needs at least a `Host` and a `Pod`. There is no prescribed directory structure.

See the [configuration model](configuration/model.md), [`examples/`](https://github.com/podcd/podcd/tree/main/examples) or [podcd/podcd-gitops](https://github.com/podcd/podcd-gitops).

`podcd init` scaffolds a podcd GitOps repository, and `podcd create` prints a single podcd manifest.

```bash
podcd lint                          # current directory
podcd lint --host prod-web-01 ./gitops
podcd get all --repo ./gitops       # inspect what a checkout defines
```

#### Private repositories

Add a read credential in `agent.yaml`. HTTPS token:

```yaml
repository:
  name: gitops
  url: https://gitlab.com/your-user/gitops.git
  revision: main
  auth:
    username: gitlab+deploy-token-42   # GitLab tokens have usernames; GitHub PATs can omit this
    token: env:GITOPS_TOKEN
```

SSH deploy key:

```yaml
repository:
  name: gitops
  url: git@github.com:your-user/gitops.git
  auth:
    sshKeyPath: ~/.ssh/deploy_key
    sshKnownHostsPath: ~/.ssh/known_hosts
```

```bash
ssh-keygen -t ed25519 -N "" -f ~/.ssh/deploy_key && ssh-keyscan github.com >> ~/.ssh/known_hosts
# add ~/.ssh/deploy_key.pub as a read-only deploy key on your host.
```

### Deploy the agent

```bash
podcd config create --repo-url <local/ssh/url> --revision main   # --host defaults to the hostname
podcd install
systemctl --user daemon-reload && systemctl --user enable --now podcd-agent.service
```

- `podcd config create` writes `~/.config/podcd/agent.yaml`.
  - `--path` writes the config elsewhere, and `--env-file` points `envFile` elsewhere.
  - Put [secrets](configuration/secrets.md) in the `envFile`, before or after you start the agent.
- `podcd install` writes `~/.config/systemd/user/podcd-agent.service`.
  - The service runs `podcd run --config <config>`.

### `bootstrap.sh` helper script

For a fresh machine that also needs Podman and a dedicated `podcd` service user.

```bash
curl -fsSLO https://github.com/podcd/podcd/releases/latest/download/bootstrap.sh &&
  sudo bash bootstrap.sh \
  --user podcd \
  --revision main \
  --repo-url git@github.com:you/gitops.git
```

The script installs Podman (apt or dnf), creates the `podcd` service user with a subordinate uid range (add `--allow-user-login` if needed), enables lingering, downloads and verifies the latest release, writes the agent config, and starts the service.

### Status

When the agent runs as a dedicated service user with no login shell:

```bash
sudo -u podcd bash -lc 'cd && podcd status'
sudo -u podcd bash -lc 'cd && podcd health'
sudo journalctl _UID="$(id -u podcd)" -u podcd-agent --user -f
sudo -u podcd XDG_RUNTIME_DIR="/run/user/$(id -u podcd)" systemctl --user status podcd-agent.service
```

## Container image

```bash
make image                                              # builds podcd:$(VERSION) from Containerfile
podman run --rm -v /repo:/repo:ro,Z ghcr.io/podcd/podcd:latest lint /repo
```

The image runs as non-root UID 1000 and carries `git`, `ssh`, `podman` and `systemctl`. It has no `docker` CLI: a containerized agent uses the podman runtime.
To reconcile from inside a container, it needs the host's Podman socket and systemd user bus bind-mounted in. [`examples/quadlet`](https://github.com/podcd/podcd/tree/main/examples/quadlet) has the unit.

| The containerized agent needs | Why |
|---|---|
| The host's UTS namespace (`--uts=host`), or `host` in `agent.yaml` | Its own host name is the container ID, which matches no Host document |
| Every file `agent.yaml` points at (SSH key, `known_hosts`, Vault `caCert`, `secretsDir`) inside a mounted folder, at the host's path | It sees no other file of the host |
| No network that podcd manages | podcd holds a network while a container it does not manage is attached |
| `~/.config` owned by its user (the example mounts a tmpfs there) | The podman client refuses a config folder owned by root, which bind mounts beneath it create |
| A repository URL it can reach | A path on the host or the host's loopback is not visible from the container |

It has no health check: `podcd health` reports the applications, not the agent, and fetches Git on every call. Alert on `podcd_last_success_timestamp_seconds`.
