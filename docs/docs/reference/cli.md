---
id: cli
title: CLI reference
---

Every command takes `-c`/`--config` to point at an `agent.yaml`.

Run `podcd <command> --help` to see the full flag list.

## Everyday

```bash
podcd status      # what is running here and when it last reconciled
podcd plan        # show changes without making them
podcd reconcile   # apply the current Git desired state
podcd health      # report application health; non-zero exit if an application is unhealthy (-o json only reports) or refused
podcd logs api    # recent output for one application (--tail N)
```

`status` works offline: it reads `state.json` and the runtime. `plan`, `reconcile` and `health` fetch Git first.

## The repository

```bash
podcd validate    # fetch, compile the configuration for this host, and check for errors
podcd lint        # check repository files, for every host they define, without fetching
podcd get         # what a repository defines (agent.yaml's, or --repo NAME|DIR|URL)
podcd init        # scaffold a minimal repository: one host, one nginx
podcd create      # prints a document from a kind: pod, network, host, group, environment
```

`lint` and `get` need no agent config when given a path:

```bash
podcd lint                                  # the current directory
podcd lint apps.yaml hosts.yaml
podcd lint --host prod-web-01 ./gitops      # only compile one host
podcd lint --values values/common.yaml .    # the agent.yaml fallback layer for *.tpl templates

podcd get                                   # every document, with its file and line
podcd get hosts                             # every host, even with --host
podcd get networks                          # NAME  DRIVER  SUBNET  SOURCE
podcd get pod api -o yaml                   # one document, as written
podcd get all --repo ./gitops               # a checkout you are editing
podcd get pods --repo https://github.com/podcd/podcd-gitops.git
podcd get pods --repo ./gitops --host vm-1  # *.tpl Pods too, rendered with vm-1's values
podcd get pods -a                           # every host's Pods, not only this one's
```

`get` narrows the listing to one host:

- with agent.yaml's repository: the agent's host, or `--host`
- with `--repo`: the `--host` host. Without `--host` there is no host, and `get` lists every plain document.

That host's listing holds only:

- its Host, environment and groups
- the Pods it runs
- the ConfigMaps, Secrets and Networks they reference
- the ExternalSecrets and SecretStores behind those Secrets

| Option | Effect |
|---|---|
| `-a`, `--all` | list everything, not only what the host uses |
| `--repo DIR\|URL` | rendered without agent.yaml's values |
| `-o yaml` | templates as rendered, not as written |

Templates (`*.tpl`) render with the host's values. With no host, `get` skips them and counts them.

## The agent

```bash
podcd run         # reconcile in a loop; what the systemd service runs
podcd install     # write the systemd user service file for the agent
podcd install --config /srv/podcd/agent.yaml   # ... running `podcd run --config /srv/podcd/agent.yaml`
podcd uninstall   # stop the agent's systemd user service and remove its unit file
podcd config      # view, create or edit agent.yaml
```

```bash
podcd config create --host prod-web-01 --repo-url git@github.com:you/gitops.git --revision main
podcd config create --path /srv/podcd/agent.yaml --env-file /srv/podcd/secrets.env --repo-url ...   # elsewhere
podcd config view
podcd config set revision v1.4.0            # alias for repository.revision
podcd config set repository.values.0 values/common.yaml
```

## Taking things down

```bash
podcd prune       # remove what podcd manages here but Git no longer declares, but no network an application on the host still joins
podcd remove      # stop and remove applications directly, without consulting Git (--all, or by name); alias rm
podcd teardown    # remove --all, then uninstall; --purge-state and --purge-config to also delete local state/config
```

None of them touches an application whose [ownership](../overview.md#ownership) is not established. An application that only container labels mention is listed as `ownership not verified, left alone`. A network they leave is listed with the reason (`networks in use, left alone: ...`). `podcd plan` marks what it leaves alone with `=`: extraneous and unverified applications, and held and kept networks.

## Shell completion

```bash
# bash
podcd completion bash | sudo tee /etc/bash_completion.d/podcd > /dev/null
# zsh
mkdir -p ~/.zsh/completions && podcd completion zsh > ~/.zsh/completions/_podcd   # then add ~/.zsh/completions to fpath before compinit
```

fish and PowerShell: `podcd completion --help`.

The container image has bash completion set up: `podman exec -it podcd-agent bash`.
