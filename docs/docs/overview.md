---
id: overview
title: Overview
---

import OverviewDiagram from '@site/src/components/OverviewDiagram';

<OverviewDiagram />

## Fetch

- The agent fetches the repository in `agent.yaml` at its `revision` (branch, tag or commit). If the remote is unreachable but a checkout exists, it reconciles that commit and reports the repository as offline.
- Every manifest goes into one index. Defining a name twice is an error.
- Compiled for the agent's host (default: hostname). See [Configuration model](configuration/model.md), [Values](configuration/values.md).

## Plan and reconcile

Per application of the `Host`, desired against actual:

| Case | Action |
|---|---|
| not on the host | create |
| rendered or played unit differs from disk | update |
| unchanged, unit not active | restart |
| podcd's, no longer in Git | delete if `prune` is on (default), else nothing |

[Networks](configuration/networks.md) are compared the same way. Deletes run before creates, so a renamed application frees its host port first.

## Ownership

The whole model in tables: [State and reconciliation model](reconciliation.md).

podcd acts only on an application whose ownership is established: a unit file in its `unitDir` whose podcd header mentions the application (docker: a record), or a valid update marker in its `stateDir` whose unit is podcd's or absent. Container labels alone are not: they don't mention an agent. A marker under a unit without podcd's header is reported (`recovery pending`), never adopted: the application stays foreign.

| Class | Evidence | Behaviour |
|---|---|---|
| managed | in Git, ownership established, or not on the host yet | reconciled |
| recovering | a valid update marker | its previous version goes back first; the marker stays until that is safe |
| extraneous | ownership established, not in Git | `prune: false`: never touched, plan says `not in Git, pruning disabled (extraneous)`. `prune: true`: deleted |
| foreign | no established ownership | never touched. Named by Git: `adoption conflict` |

- An extraneous application back in Git is managed again.
- A foreign application keeps its `adoption conflict` until it is removed by hand, or its podcd header is restored.
- Only container labels, a marker set aside as `.bad`, or a marker that cannot be read with no unit: `ownership not verified`. Never pruned or removed: in `podcd plan`, `podcd status`, `podcd prune` and `podcd remove`. The message mentions what is left: the containers with their pod (docker: project), a marker by its path, with why podcd cannot use it. podcd puts nothing back from such a marker, and it may hold the only copy of the previous manifest: keep what is still needed before deleting it. It suggests no removal of the containers: another podcd configuration may own them, so identify the one that does first.
- Evidence that disagrees is an `ownership conflict`, refused and reported: a unit file without podcd's header whose application podcd-labelled containers mention, or a unit file whose header mentions one application while its file name and the containers' labels mention another.
- An update marker whose unit on disk is neither the one it replaced nor the one it wrote is a `recovery conflict`: kept, the application refused. A marker of an earlier podcd (version 1) is recovered when the unit on disk is the one it replaced, or none.
- A network is podcd's only by its `.network` unit in `unitDir` (docker: its record). One that only carries podcd's label is not: never removed or recreated.
- A network is never removed or recreated while something podcd may not stop is on it: an application that is not managed (extraneous, foreign or in conflict), a container no application of this config owns, or an application that runs with no runnable version on disk. It is `held` in `podcd plan`, with why: nothing on it is stopped, and the pass fails. A new network that needs the subnet of a network in use is held the same way. See [Networks](configuration/networks.md#what-podcd-will-not-touch).

- One reconcile at a time, under a file lock: `podcd reconcile` and the agent loop never overlap.
- Destructive actions are logged before they run. The first failure stops the run and is recorded, with what the pass refused or held, except a failed recovery of an interrupted update (that app stops, the others go on) and a failed network change (it stays pending, the applications joining that network keep their version, the others go on; a failed recreate puts the previous network back, and is tried again only after `degradedRetryInterval`, on a change in Git or by `podcd reconcile`).
- An update stops the old version, then starts the new one: a brief downtime, since both may need the same host port. With podman, missing images are pulled before the stop, and a failed update, its start included, puts the old version back and starts it again if it was running; an agent killed midway leaves a marker beside the manifest, and the next pass does the same, for an application Git dropped while pruning is off too; that one's failure fails the pass, but no other application's update. The marker goes only when the previous version is back as it was, running or stopped, or a newer version of Git's runs; `podcd remove` and a prune delete it with the application, and one that cannot be read is moved aside as `.bad`. A previous version that does not start again keeps it, is retried on the next pass, and does not block Git's next version. A rolled-back version is tried again on the retry backoff, `retryLimit` times (default 5), each try with its downtime. Then the application is degraded: skipped without failing the pass, tried again every `degradedRetryInterval`, on a new commit, or by `podcd reconcile`. Only an update that itself rolled back counts, or any failed try of a degraded one; one put back from a marker does not. `podcd plan` (`! degraded`, JSON `degraded`), `podcd status` and the gauges below show both. With docker, images are pulled first (missing ones, and all with `imagePullPolicy: Always`), and a failed update puts the old version back and brings it up; it counts toward `retryLimit` as with podman, but no marker covers an agent killed midway. Without the old unit file (docker: its record), or with an empty manifest, no old version can run: the update's containers replaced whatever ran, nothing is started again, no marker keeps it, and the error says the application is down. Such a failure is no rollback: it never counts toward `retryLimit` or degrades the application, and fails the pass, retried on the retry backoff.
- A failed reconcile is retried after `retryInterval`, doubling up to `maxRetryInterval`. After a success, `interval` resumes.
- `jitter` adds a random delay to `interval`, so a fleet does not hit Git in lockstep.
- `imagePrune` (off by default, e.g. `24h`): after a successful reconcile, remove images no container uses (`podman image prune --all`).

## Agents per host

| Setup | Support |
|---|---|
| One agent per host | Supported |
| Several agents on one host | Possible, but experimental and not encouraged |

Every agent of a user labels its containers and networks the same way. Labels alone establish no ownership, of an application or of a network, but agents sharing a `unitDir` or `stateDir` treat each other's applications and networks as their own. To run more than one agent anyway:

- Give each its own `unitDir` and `stateDir`. An agent then never prunes or removes anything based on labels alone: it sees another agent's applications and networks as `ownership not verified` or foreign, even with `prune: true`, `remove --all` or `teardown`.
- Declare each application name in one agent only. If Git mentions a name another agent runs, podcd reports an `adoption conflict`.
- Keep `prune: false` on every agent but one: no test runs two agents with `prune: true` yet ([#78](https://github.com/podcd/podcd/issues/78)).

## State

`~/.local/state/podcd/state.json`: host identity, last revisions, last success and failure, per-application history. Metadata only, safe to delete; `podcd status` reads it offline.

Agent files, under its user's home:

```text
~/.config/podcd/agent.yaml          agent config
~/.config/podcd/agent.env           secrets
~/.config/containers/systemd/       Quadlet units podcd wrote
~/.local/state/podcd/               checkouts, played manifests, state.json
```

## Metrics

`metricsEnabled: true` serves `GET /metrics` on `metricsAddress` (default `127.0.0.1:9464`) in the Prometheus text format, rendered from `state.json` on every scrape.

| Metric | Meaning |
|---|---|
| `podcd_info{version,host}` | always 1; agent version and host |
| `podcd_last_attempt_timestamp_seconds` | start of the last reconcile, successful or not; 0 if never |
| `podcd_last_success_timestamp_seconds` | start of the last successful reconcile; 0 if never, so an age alert fires on a host that never succeeded |
| `podcd_consecutive_failures` | failed reconciles since the last success |
| `podcd_repository_info{repository,target_revision,last_attempt_revision,last_success_revision}` | always 1; see [Revisions](#revisions) |
| `podcd_repository_behind{repository}` | 1 if the host does not run the commit the last reconcile tried to deploy, or an application is out of sync |
| `podcd_repository_offline{repository}` | 1 if the last reconcile used the commit on disk because the remote was unreachable |
| `podcd_application_healthy{application}` | 1 if the application's last health check passed |
| `podcd_application_out_of_sync{application,reason}` | 1 while the application does not run Git's version, per reason. `rolled_back`: its update failed, the previous version runs again |
| `podcd_application_degraded{application}` | 1 once that version used up `retryLimit` |

Degraded: retried every `degradedRetryInterval` (default `1h`; `0s`: never, like Argo CD).

The port is bound once, at start. If that fails, the agent logs it and reconciles without metrics; restart the agent after freeing the port.

:::warning
The endpoint has no authentication and mentions the host, the version and every application. Keep it on loopback; bind another address only on a network you trust.
:::

- Containerized agent (`examples/quadlet`): it has its own loopback. Set `metricsAddress: 0.0.0.0:9464` and publish it with `PublishPort=127.0.0.1:9464:9464`.
- Scraper in a container (e.g. Grafana Alloy deployed by podcd): give its pod `hostNetwork: true` to reach the loopback address. The pod then shares the host's network namespace: it reaches every host port and its own ports open on the host. Use it only for a scraper you trust. The host's `podPolicy` must allow it: set `allowHostNetwork: true` in `agent.yaml`.

```hcl
prometheus.scrape "podcd" {
  targets    = [{"__address__" = "127.0.0.1:9464"}]
  forward_to = [prometheus.remote_write.default.receiver] // or otelcol.receiver.prometheus for OTLP
}
```

Alerts:

```promql
time() - podcd_last_success_timestamp_seconds > 900   # stuck, failing or gone; keep above interval
podcd_consecutive_failures > 3
podcd_repository_behind == 1                          # for 30m: a commit does not land
podcd_application_healthy == 0
podcd_application_degraded == 1                       # retries used up, the previous version runs
podcd_repository_offline == 1                         # for longer than an outage you tolerate
```

## Revisions

Per repository, in `state.json` and `podcd_repository_info`:

| Term | Meaning |
|---|---|
| `target_revision` | branch, tag or commit named by `repository.revision` in agent.yaml |
| `last_attempt_revision` | commit the target resolved to on the last reconcile: what podcd tried to deploy (`lastAttempt.revisions`) |
| `last_success_revision` | commit of the last successful reconcile, applied and healthy: what the host runs (`lastSuccess.revisions`) |

`podcd_repository_behind` is 1 while the last attempt and the last success differ: a newer commit has not reconciled successfully yet. Also 1 while an application is out of sync: a pass that skips a degraded application succeeds, so `last_success_revision` then mentions a commit that application does not run.

- While the remote is unreachable, podcd compares against the commit on disk: check `podcd_repository_offline` too.
- It reads 0 when the last reconcile failed before the commit was known, e.g. on an authentication error.
