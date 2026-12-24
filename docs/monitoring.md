# Monitoring

## Notifications

Set `notify.url` in `config.yml` to receive alerts when registration, refresh, Git pull, discovery, mesh or [network](networks.md) failures appear, change or clear. Drover sends `{"message": ..., "channel": ...}` to the webhook, using the [irc-webhook](../../../../../../greboid/irc-webhook) format. See [Credentials](configuration.md#credentials) for webhook authentication.

## Periodic checks

Problems on stacks and nodes in [maintenance](stacks.md#maintenance) are not reported until it ends.

Each daemon checks every minute:

- Local services. Drover reports when a container has one of the following problems and when it recovers.
  - is unhealthy, restarting or dead.
  - exited with a code other than 0, 137 or 143, or with 137 because it ran out of memory.
  - was restarted by Docker three times within 30 minutes.
  - is missing for two checks in a row. Drover remembers intentionally stopped services in `stopped.json`, so you can prune their containers without triggering an alert. On the first check without that file, Drover treats missing containers as intentionally stopped.
- Services that run out of memory but keep running or restart, reported at most once every 30 minutes.
- Job runs. It reports each failed run once, including one whose container could not start; failures already present when the daemon starts are not reported.
- Scheduled jobs, through Docker's jobs extension. It reports one that is not scheduled for two checks in a row, starts more than 5 minutes late, or has been running for over 24 hours, as Docker starts no other run of it meanwhile. Paused jobs are not reported as late.
- Which nodes answer discovery. A member, singleton owner or placement node of an each or global stack missing for two checks in a row is reported, with the stacks it runs, by the first daemon by name that is up; every daemon reports it when it answers again. Drover does not move stacks off it; see [Recovering from a dead node](moves.md#recovering-from-a-dead-node).

## Status

`status`, `stack STACK`, `node`, `node NODE`, `cluster status`, `volumes`, `networks` and `unmanaged` show current state and take no lock. See [Commands](commands.md).

## Logs

Run `drover stack STACK logs [SERVICE|JOB]` to see what a service or job wrote. See [Stack logs](stacks.md#logs) for examples of following logs and selecting a time range or node.

## Container diagnostics

`drover stack STACK diagnostics [SERVICE|JOB] [--node NODE]` shows each container's state, restart count, times, exit code, OOM-killed flag, runtime error and healthcheck results, newest first. It includes stopped containers and retained job runs. The web dashboard's service pages show the same.

```sh
drover stack git diagnostics forgejo
drover stack backups diagnostics bailer --node srv-a
```

Restart counts and exit details apply to the current container. Healthcheck history goes back as far as Docker retains it. Inspection errors appear alongside the results Drover could collect.

## Unmanaged containers

`drover unmanaged [--node NODE]` lists the containers, running or stopped, that are not part of a stack registered to run on their node, with their image, state, creation time and published ports. The web dashboard has a page for them. Each is one of:

- `forgejo job`: created by a Forgejo runner for a task's job, steps or services, recognised by its name. These normally disappear when the job ends.
- `compose project`: of a Compose project that is not a registered stack.
- `leftover`: of a registered stack that does not run on this node.
- `standalone`: any other, such as one started with `docker run`.

A stack's containers on nodes that it is moving between, draining from or being renamed on are not listed. Drover only shows these containers; it does not change them.

## Resource usage

`drover node NODE` and `drover stack STACK`, and their web pages, sample the resource usage of running containers:

- CPU: 100% is one fully used core.
- Memory excludes inactive file cache when Docker reports it. Limits are per container.
- Network and block I/O are totals since the container started. Containers that share a network namespace may count the same traffic more than once.

Totals cover only the containers that could be sampled; the others are reported with their error.
