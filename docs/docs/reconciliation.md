---
id: reconciliation
title: State and reconciliation model
---

What podcd does in one pass with everything it finds on a host. More detail: [Overview](overview.md#ownership), [Networks](configuration/networks.md#what-podcd-will-not-touch), [CLI](reference/cli.md).

## A pass

1. Fetch the repository and compile the configuration for this host.
2. Inspect the host: units in `unitDir`, update markers in `stateDir`, containers and networks.
3. Sort every application and network into a class (below).
4. Plan: compare desired with actual for each application and network.
5. Apply: deletes and network changes first, then restarts, updates and creates.
6. Check health and record the pass in `state.json`.

Only one pass runs at a time. A file lock keeps the agent loop and `podcd reconcile` from overlapping.

## Ownership

podcd touches an application only when it recognizes the application as its own. It goes by its own files:

| Evidence | Counts as podcd's own |
|---|---|
| A unit file in this config's `unitDir` whose podcd header mentions the application (docker: its record in `stateDir`) | yes |
| A valid update marker in this config's `stateDir`, with podcd's unit or no unit | yes |
| Container labels | no: labels don't mention which config created the container |

podcd recognizes its own network via its `.network` unit in `unitDir` (docker: its record). A network with podcd's label but no unit is foreign.

## Classes

| Class | What it is | In a pass |
|---|---|---|
| managed | in Git; podcd's own, or not on the host yet | reconciled |
| recovering | has a valid update marker | previous version restored first, then reconciled |
| extraneous | podcd's own, not in Git | `prune: true`: deleted. `prune: false`: left alone and listed |
| foreign | podcd doesn't recognize it as its own | never touched |

## Refused and left alone

| Reported as | When | podcd | You |
|---|---|---|---|
| `ownership not verified` | only container labels; a marker moved aside as `.bad`; an unreadable marker with no unit | never pruned or removed, not even by `prune: true`, `remove --all` or `teardown`; listed with what is left | find the config that owns it, or delete it by hand |
| `adoption conflict` | Git mentions an application podcd doesn't recognize as its own | application refused | remove it by hand, or restore its podcd header |
| `ownership conflict` | the evidence disagrees: podcd-labelled containers mention a unit without podcd's header, or the header mentions a different application than the file name and labels | application refused | fix or remove the unit by hand |
| `recovery conflict` | the unit on disk is neither the one the marker replaced nor the one it wrote | marker kept, application refused | restore one of the two units, or delete the marker |
| `recovery pending` | an application with an update marker is refused | marker kept, nothing restored | fix the refusal; the previous version is then restored |

## Failures

Which failures stop the pass, and which let the other applications go on:

| Failure | This application | The others |
|---|---|---|
| compile: template, YAML or spec error | – | nothing changes on the host; the pass fails |
| refused: a Secret unavailable, pod policy, unit conflict, ownership | left as it is | reconciled; the pass reports the refusal |
| apply: create, update or delete fails (image pull, unit start, removal) | recorded | **stop**: they wait for the next pass |
| update of a degraded application fails again | stays degraded | go on |
| restore from an update marker fails | stops | go on; the pass fails |
| restart of an application not in Git fails | recorded | go on; the pass fails |
| network change fails | – | applications on that network keep their version; the others go on |
| unhealthy after the pass | recorded | applied; the pass fails |

A failed pass is retried after `retryInterval`, doubling each time up to `maxRetryInterval`.

## Retry and degraded

1. A failed update is rolled back and tried again on the retry backoff. Each try costs a short downtime.
2. After `retryLimit` tries (default 5) the application is **degraded**: podcd skips Git's version and keeps the previous one running. The pass doesn't fail.
3. podcd tries a degraded application again:
   - every `degradedRetryInterval`
   - when Git changes
   - when you run `podcd reconcile` (the manual retry)

Two cases don't count toward `retryLimit`: a version restored from an update marker, and an update with no runnable version on disk (no old unit or record, or an empty manifest). The second fails the pass and is retried on the backoff; the error says the application is down.

`podcd plan` (`! degraded`), `podcd status` and the metrics show degraded applications.

## Update marker

podman only. podcd writes the marker next to the manifest while an update runs, so an agent killed midway can restore the previous version.

| Marker | On the next pass |
|---|---|
| valid | previous version restored first, running or stopped as it was |
| previous version doesn't start | marker kept, tried again on the next pass; Git's next version still goes ahead |
| unit on disk matches neither side | `recovery conflict` |
| unreadable | moved aside as `.bad`: `ownership not verified`, nothing restored |

podcd deletes the marker once the previous version is back as it was, or a newer version from Git runs. `podcd remove` and pruning delete it along with the application.

A `.bad` marker may hold the only copy of the previous manifest. Save what you need before you delete it.

## Network holds

podcd doesn't remove or recreate a held network, and stops nothing on it. `podcd plan` shows `held: <why>` or `kept: <why>`; `podcd status` lists every network the last pass held or kept.

| Held because | Until |
|---|---|
| a refused, foreign or extraneous application uses it | that application leaves |
| a container that no application of this config owns is attached | you detach it |
| an application with no runnable version on disk uses it | that application's update has run; the next pass recreates the network |
| a new network needs a subnet that another network in use still has | you give it another subnet |
| its recreate failed (previous network restored, or lost) | `degradedRetryInterval`, a change in Git, or `podcd reconcile` |
| Git dropped it, but an application still uses it | that application leaves (`kept:`; `held:` if the application is foreign) |

If a recreate fails, podcd restores the previous network and restarts what ran on it. If the previous network can't be restored, podcd starts nothing on it and the pass reports which applications are down; the next pass creates the network again.

## Known limits

| Limit | Issue |
|---|---|
| podcd doesn't see a container that shares another container's network namespace (`network_mode: container:X`) | [#85](https://github.com/podcd/podcd/issues/85) |
| podcd doesn't see a container attached after the pass inspected the host | [#86](https://github.com/podcd/podcd/issues/86) |
| No end-to-end test fails a network recreate on real podman and docker | [#84](https://github.com/podcd/podcd/issues/84) |
| Several configs on one host: no test runs two with `prune: true` | [#78](https://github.com/podcd/podcd/issues/78) |
