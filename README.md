<p align="center">
  <img src="assets/podcd-mark.svg" alt="podcd" width="120">
</p>

<h1 align="center">podcd</h1>

<p align="center">A Git-driven reconciler for Linux workloads.</p>
<p align="center"><a href="https://podcd.github.io/podcd/">Documentation</a></p>
<p align="center">
  <a href="https://github.com/podcd/podcd/actions/workflows/ci.yml"><img src="https://github.com/podcd/podcd/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="https://github.com/podcd/podcd/actions/workflows/release.yml"><img src="https://github.com/podcd/podcd/actions/workflows/release.yml/badge.svg" alt="Release"></a>
  <a href="https://github.com/podcd/podcd/releases/latest"><img src="https://img.shields.io/github/v/release/podcd/podcd" alt="Latest release"></a>
  <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/podcd/podcd" alt="Go version"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-blue.svg" alt="MIT license"></a>
</p>

An agent on each host compiles the Git repository for that host and runs its pods, networks and secrets with Quadlet and systemd, or [Docker](https://podcd.github.io/podcd/configuration/docker). No control plane.

## Try it

Run the demo on a Linux host:

```bash
curl -fsSLO https://github.com/podcd/podcd/releases/latest/download/bootstrap.sh &&
  sudo bash bootstrap.sh \
  --repo-url https://github.com/podcd/podcd.git --repo-path examples --revision 4cd6a2307df35eb3cd6ff8afcb73064555a59ad1 --host local
podcd status
```

Details and teardown: [Demo deploy](https://podcd.github.io/podcd/installation#demo-deploy).

## Install

Install the binary:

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

Point the agent at your repository and start it:

```bash
podcd config create --repo-url <repo> --revision main   # --host defaults to the hostname
podcd install
systemctl --user daemon-reload && systemctl --user enable --now podcd-agent.service
podcd logs
```

## Docs

- [Overview](https://podcd.github.io/podcd/overview): how podcd works
- [Installation](https://podcd.github.io/podcd/installation): binary, demo, production deploy
- [Configuration](https://podcd.github.io/podcd/configuration/agent): `agent.yaml` and the documents in Git
- [CLI](https://podcd.github.io/podcd/reference/cli): every command

## Security

Report issues privately: [GitHub vulnerability reporting](https://github.com/podcd/podcd/security/advisories/new).

## Contributing

Building and testing: [Contributing](docs/docs/community/contribution.md).

## License

MIT. See [LICENSE](LICENSE).
