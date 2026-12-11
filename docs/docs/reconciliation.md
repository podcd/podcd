---
id: reconciliation
title: State and reconciliation model
---

What podcd does with everything it finds on a host, in one pass. Details: [Overview](overview.md#ownership), [Networks](configuration/networks.md#what-podcd-will-not-touch), [CLI](reference/cli.md).

## A pass

1. Fetch the repository; compile the configuration for this host.
2. Inspect the host: units in `unitDir`, update markers in `stateDir`, containers, networks.
3. Classify every application and network (below).
4. Plan: desired against actual, per application and network.
5. Apply: deletes, network changes, then restarts, updates and creates.
6. Check health; record the pass in `state.json`.

One pass at a time, under a file lock: the agent loop and `podcd reconcile` never overlap.

## Ownership

podcd acts on an application only when its ownership is established, by its own files:

| Evidence | Establishes ownership |
|---|---|
| Unit file in this config's `unitDir` whose podcd header names the application (docker: its record in `stateDir`) | yes |
| Valid update marker in this config's `stateDir`, its unit podcd's or absent | yes |
| Container labels | never: they name no config |

A network is podcd's only by its `.network` unit in `unitDir` (docker: its record). A network with podcd's label and no unit is foreign.

## Classes

| Class | What it is | In a pass |
|---|---|---|
| managed | in Git; ownership established, or not on the host yet | reconciled |
| recovering | a valid update marker | previous version back first, then reconciled |
| extraneous | ownership established, not in Git | `prune: true`: deleted. `prune: false`: left alone, listed |
| foreign | no established ownership | never touched |

## Refused and left alone

| Reported as | When | podcd | You |
|---|---|---|---|
| `ownership not verified` | only container labels; a marker set aside as `.bad`; a marker that cannot be read, with no unit | never pruned or removed, with `prune: true`, `remove --all` and `teardown` too; listed with what is left | find the config that owns it; delete by hand |
| `adoption conflict` | Git names a foreign application | application refused | remove it by hand, or restore its podcd header |
| `ownership conflict` | evidence disagrees: a unit without podcd's header that podcd-labelled containers name, or a header naming another application than the file name and labels | application refused | fix or remove the unit by hand |
| `recovery conflict` | a marker whose unit on disk is neither the one it replaced nor the one it wrote | marker kept, application refused | restore one of the two units, or delete the marker |
| `recovery pending` | an application with an update marker is refused | marker kept, nothing put back | clear the refusal: the previous version then goes back |

## Failures

What stops the pass and what lets the other applications go on:

| Failure | This application | The others |
|---|---|---|
| compile: template, YAML or spec error | – | nothing changes on the host; the pass fails |
| refused: a Secret unavailable, pod policy, unit conflict, ownership | left as it is | reconcile; the pass reports the refusal |
| apply: create, update or delete fails (image pull, unit start, removal) | recorded | **stop**: not reached in this pass |
| update of a degraded application fails again | stays degraded | go on |
| recovery from an update marker fails | stops | go on; the pass fails |
| restart of an application not in Git fails | recorded | go on; the pass fails |
| network change fails | – | joining applications keep their version; the others go on |
| unhealthy after the pass | recorded | applied; the pass fails |

A failed pass is retried after `retryInterval`, doubling up to `maxRetryInterval`.

## Retry and degraded

1. An update that fails and rolls back is tried again on the retry backoff, each try with a short downtime.
2. After `retryLimit` tries (default 5) the application is **degraded**: Git's version is skipped, the previous one runs, the pass does not fail.
3. A degraded application is tried again:
   - every `degradedRetryInterval`
   - on a change in Git
   - by `podcd reconcile` (the manual retry)

Not counted toward `retryLimit`: a version put back from an update marker, and an update with no runnable version on disk (no old unit or record, or an empty manifest). That one fails the pass and is retried on the backoff; the error says the application is down.

`podcd plan` (`! degraded`), `podcd status` and the metrics show degraded applications.

## Update marker

podman only. Written beside the manifest while an update runs, so an agent killed midway can put the previous version back.

| Marker | Next pass |
|---|---|
| valid | previous version back first, running or stopped as it was |
| previous version does not start | marker kept, tried again next pass; Git's next version is not blocked |
| unit on disk matches neither side | `recovery conflict` |
| cannot be read | moved aside as `.bad`: `ownership not verified`, nothing put back |

The marker goes when the previous version is back as it was, or a newer version from Git runs. `podcd remove` and a prune delete it with the application.

A `.bad` marker may hold the only copy of the previous manifest: keep what you need before deleting it.

## Network holds

A held network is not removed or recreated; nothing on it is stopped. `podcd plan` shows `held: <why>` or `kept: <why>`; `podcd status` lists every network the last pass held or kept.

| Hold | Until |
|---|---|
| a refused, foreign or extraneous application uses it | that application leaves |
| a container no application of this config owns is attached | you detach it |
| an application with no runnable version on disk uses it | that application's update has run; the next pass recreates |
| a new network needs a subnet another network in use keeps | you give it another subnet |
| its recreate failed (previous network put back, or lost) | `degradedRetryInterval`, a change in Git, or `podcd reconcile` |
| Git dropped it, an application still uses it | that application leaves (`kept:`; `held:` under a foreign one) |

A failed recreate puts the previous network back and restarts what ran on it. If it cannot be put back, nothing is started on it and the pass says which applications are down; the next pass creates the network again.

## Known limits

| Limit | Issue |
|---|---|
| A container sharing another's network namespace (`network_mode: container:X`) is not seen | [#85](https://github.com/podcd/podcd/issues/85) |
| A container attached after the pass inspected the host is not seen | [#86](https://github.com/podcd/podcd/issues/86) |
| No end-to-end test injects a failed network recreate on real podman and docker | [#84](https://github.com/podcd/podcd/issues/84) |
| Several configs on one host: no test runs two with `prune: true` | [#78](https://github.com/podcd/podcd/issues/78) |
