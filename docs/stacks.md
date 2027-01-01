# Stacks

## Defining a stack

Drover manages Compose files in `stacks/` that have a top-level `x-drover` key:

```yaml
x-drover:
  placement:
    mode: singleton          # or each, or global
    nodes: [srv-a, srv-b]    # not with global
  state:
    type: local
    migration: offline
    host_files: [/etc/app/serve.json, config.yml]
    host_directories: [".."]
    empty_image_volumes: {splitty: [/data]}
```

- `singleton` runs on one listed node, its owner. You can [move](moves.md) it to another listed node.
- `each` runs on every listed node.
- `global` follows cluster membership, including nodes that join later. Omit `nodes` and upgrade every member to a build that supports this mode. Older files that specify both `global` and `nodes` still behave like `each` and produce a warning.
- Keep mutable data in project-scoped local named volumes; a move copies only these.
- `host_files`: bind-mounted files copied to the destination on a move.
- `host_directories`: bind-mounted directories each host maintains itself.
- `empty_image_volumes`: image-declared volumes that must be empty and may be recreated empty.

Unknown `x-drover` keys stop a stack registering; see [Upgrades](cluster.md#upgrades).

## Checking before a push

`drover check [PATH]` validates managed Compose files in PATH or the current directory. It exits with an error if a stack would fail registration. You can run it in a pre-commit hook or CI without Docker or a running Drover cluster.

```sh
#!/bin/sh
# .git/hooks/pre-commit
exec drover check
```

- It reads the working tree, including changes that are not staged.
- Project names used twice and secrets files that are not encrypted are refused.
- It warns about what would stop a registered stack from starting: secrets that are missing or lack a selected key, and relative `host_files` that are not in the checkout.
- It cannot check what depends on the cluster: whether nodes exist, whether their keys can decrypt the secrets, images, external networks, or a change refused for an existing stack, such as each to singleton.
- Paths in `/var/drover/stacks`, or `stacks` in `DROVER_STATE_DIR` when set, stand for the checkout being checked.

## How stacks run

Each node runs Compose on the file in its own checkout, from the file's directory, as `docker compose -f FILE` would. Variables come only from the `.env` beside the file, not from the daemon's environment.

Drover records the revision of the file, its `.env`, the files its services bind-mount from the checkout and its secrets documents; a node whose checkout holds another revision pulls before running the stack. A changed registration is recorded as pending on each node it runs on, and every refresh retries it there until it starts.

Starting a stack recreates the services whose bind-mounted files or secrets changed, so a commit that only changes such a file reaches its containers. This covers single files that git tracks; changes inside a mounted directory, or to files outside the checkout, still need a `restart`.

A new singleton is assigned to the one node already running it, once every listed node has answered. If none runs it and its placement lists one node, it starts there, unless that node already has volumes of that name, such as those kept from a stack removed earlier. Otherwise use `drover node NODE adopt STACK`. For a stack whose name changed, see [Renaming a stack](#renaming-a-stack).

When a node leaves an each or global stack's placement, Drover retries bringing the stack down there on each refresh. It keeps the volumes.

A stack whose file is deleted, or loses its `x-drover` metadata, is taken down where it runs and deregistered; volumes are kept. A managed file that fails to import holds back only the project it would name: its `name`, else its directory. If that cannot be told, because the name uses a variable, `.env` sets `COMPOSE_PROJECT_NAME` or the file does not parse, nothing is deregistered on that refresh. A node forgotten with `drover cluster forget` is not contacted, so a stack on it is deregistered without being taken down.

Each refresh also reports a singleton with containers on a node other than its owner, as a refresh failure; Drover does not take it down.

## Refreshing

Drover refreshes stacks when files change. To pull the repository and refresh immediately, run `drover refresh`.

`drover stack STACK refresh` and `drover node NODE refresh` register every stack but start, move or take down only that stack, or only stacks on that node.

## Lifecycle commands

`apply`, `update`, `start`, `stop` and `dns` act on every stack, or are limited with `drover stack STACK ...` or `drover node NODE ...`.

- `apply` starts each stack on its owner, or every placement node for an each or global stack.
- Starting a stack removes containers and scheduled jobs whose service or job is no longer in its file, as `up --remove-orphans` does; set `COMPOSE_IGNORE_ORPHANS=true` in the stack's `.env` to keep them.

### Stopped stacks

`drover stack STACK stop` and `drover node NODE stop` hold a stack stopped on the nodes they stop it on, shown in its status. While it is held:

- A refresh, and `apply` or `update` for the cluster or a node, leave it stopped. Changes to its file, including its jobs, wait until it is started.
- A refresh stops its services if they are running, as Docker starts containers with `restart: always` when the host or Docker restarts.

`drover node NODE start`, or `apply`, `update`, `start`, `restart` or `rollback` on the stack itself, starts it and ends the hold. So do starting or restarting one of its services, `recover` and `adopt`. `move` and `drain` keep the hold: the stack is copied and left stopped on its destination, where its jobs are not scheduled until it is started. Stopping a single service holds nothing, and neither does stopping a stack that only has jobs.

### Maintenance

Use `drover stack STACK maintenance on [--node NODE]` for one stack or `drover node NODE maintenance on` for every stack on a node. Status shows when maintenance is active. During maintenance:

- A refresh leaves the stacks as they are. Changes from git are registered, and starting, moving or taking down a stack for them waits.
- Drover holds the `flock` on each stack's directory, so other tools that take it, such as Adze, wait. It waits up to two minutes for one already running.
- Scheduled jobs are paused. A run in progress finishes. `job JOB resume` is refused; `job JOB pause` keeps the job paused afterwards, as are jobs paused before.
- Drover does not notify about the stacks' containers and jobs. For a node, it also does not notify that the node is unreachable, or that its Docker does not answer.

Commands that name the stack work as usual, as do node commands for the node in maintenance. `apply` and `update` for the cluster leave everything in maintenance as it is, and `node NODE apply`, `update` and `start` leave stacks in maintenance themselves. `rename` is refused. A stack that is moved stays in maintenance on its destination.

`off` resumes the jobs, releases the directories and refreshes the stack or node, which applies the deferred changes. Problems that remain are then reported.

- The hold lasts only while the daemon runs. When the daemon restarts, a tool already waiting can deploy before Drover takes the `flock` again.
- A tool that handles deployments one at a time, as Adze does, waits with all of its later ones too, including those for other stacks on the node.
- `docker compose` does not take the `flock`, so it can still be used by hand.
- Alerts from other monitoring, such as Goplum, are not affected.

### Updates and rollback

`drover update` pulls the images of every stack on every node it runs on, then recreates changed containers, so a registry run as a stack is only restarted after all pulls finish.

`update` keeps each image a pull replaces, tagged `drover-rollback:<project>.<hash>` so that pruning dangling images leaves it. `drover stack STACK rollback [--node NODE]` swaps those images back in, keeping the current ones in their place, and recreates the containers; a second rollback undoes the first, and the next `update` pulls again. A prune that removes unused tagged images removes the kept images too.

Stacks that share an image each keep the one their own containers used, but the image's name is shared by the node: rolling back one stack also rolls back the others there when they are next started, with a warning that names them. Run `rollback` on them too to restart them on it now.

### Pending changes

When a stack's containers on a node differ from what the node's checkout would start, `drover stack STACK` and the stack's page in the web dashboard list what `apply` would change there:

- the services it would create, recreate, restart or remove, and the networks and volumes it would create or replace;
- the reason: a changed configuration, image, secret or mounted file, or something the service shares with one that is replaced;
- the services that depend on one that is recreated;
- the commit checked out and the one last deployed, when they are known.

`drover status` and the dashboard overview flag stacks with pending changes. You may see these during maintenance or after a failed start, a manual `docker compose` run, or an image pull for another stack.

Each node uses a Compose dry run. The overview can use results up to a minute old and omits stacks still waiting for a comparison. Open the stack's page for a fresh comparison. The dry run omits:

- changes to scheduled jobs;
- newer images in the registry, as only images already on the node are compared;
- secrets and mounted files of containers Adze created without `KEEP_LABELS=drover.secrets,drover.files`, as those do not record what they started with. An `apply` recreates such containers;
- anything about a stack that is being moved or renamed.

### Deployment history

`drover stack STACK history [--node NODE]` lists the stack's deployments on every node, newest first. The web dashboard shows them on the stack's page. Each entry has:

- the time, and how long Compose took for deployments Drover ran;
- the trigger: the Drover command and the host it came from, `refresh` for changes from git, `adze`, or `external` for anything else that replaced containers;
- the last commit that changed the stack's directory, and whether the Compose file had uncommitted changes;
- each service whose containers were created or removed, with its previous and current image digests (the image ID for images without one);
- the outcome: the Compose error, or the health of those services, or their container state without a healthcheck.

Starts that change nothing are not recorded, unless they fail or follow a failure. Repeated failures with the same trigger and commit share an entry. Failures before Compose runs, such as a failed pull, and job runs are not recorded.

Each node checks for deployments made outside Drover every minute, so several within a minute appear as one, and an Adze update that fails before replacing a container does not appear. A deployment counts as Adze's when the image it replaced is the one kept for rollback, which needs Adze's `ROLLBACK_REPO=drover-rollback`.

Each node keeps its latest 50 deployments of a stack in `deployments` in the state directory. History starts with the first deployment after upgrading, and follows a stack that is renamed. Nodes running an older build report that they do not support it, and deployments they ask other nodes for have the trigger `drover`.

## Jobs

Top-level `jobs` are checked as services are. Scheduled jobs need the Docker jobs extension (see [Host requirements](installation.md#host-requirements)).

- A job changed since it was registered is replaced.
- A job may mount `external` volumes, which a move does not copy; a service may not.
- Stopping a stack does not unregister its jobs.
- A stack with a scheduled job needs no services; its state shows as `jobs`.

`drover stack STACK job JOB run [--node NODE]` runs a job now, on each node the stack runs on, and waits for it. Stopped services it depends on are started; none are recreated. The end of its output is printed and a non-zero exit fails the command. It holds the stack's directory lock while it runs, so Compose actions on the stack wait for it. A job declared with `triggers: {manual: false}` cannot be run.

### Scheduled job management

`drover stack STACK` shows every scheduled job's state, next run, last success and latest outcome on each node.

```sh
drover stack backups job bailer status --node n1
drover stack backups job bailer pause --node n1
drover stack backups job bailer resume --node n1
drover stack backups job bailer cancel --node n1
```

- `status` lists the latest 50 runs the engine retains, including those whose containers have been removed.
- `pause` stops scheduled runs; one in progress finishes. Replacing the job's registration may end the pause.
- `cancel` stops the run in progress.

`pause`, `resume` and `cancel` need `--node` when the stack runs on several nodes, and work while a `job JOB run` is waiting.

## Logs

`drover stack STACK logs [SERVICE|JOB]` reads the logs of the stack's containers on every node it runs on, including stopped containers and job runs whose containers still exist. By default it shows the last 100 lines of each; `--since` takes a duration such as `1h` or a timestamp.

```sh
drover stack git logs forgejo --tail 50 --timestamps --follow
drover stack backups logs bailer --node srv-a --since 24h > backup.log
```

`--follow` (or `-f`) runs until interrupted and includes containers that start later, such as recreated ones. Restart it after the stack moves to another node. Each node needs a build that supports this; on older builds the stream ends when its containers stop.

## Working inside containers

`drover stack STACK exec SERVICE [--node NODE] [--user USER] [--workdir DIR] -- COMMAND...` runs a command in the service's first running container, on each node the stack runs on, without a terminal or stdin. The end of its output (up to 1 MiB) is printed once it finishes, and a non-zero exit fails the command. See [Access](access.md) before granting `stack exec`.

`drover stack STACK terminal SERVICE [--node NODE] [--user USER] [--workdir DIR] [-- COMMAND...]` opens an interactive TTY in the service's first running container. The default command is `/bin/sh`; for an image with Bash, for example:

```sh
drover stack git terminal forgejo --user root -- /bin/bash
```

An each or global stack running on several nodes needs `--node`. Exit the command or press Ctrl+] to disconnect. The web dashboard's service pages offer the same terminal.

`drover stack STACK cp [--node NODE] [--archive] SRC DST` copies files between the calling machine and a service's container, as `docker cp` does: one of `SRC` and `DST` is `SERVICE:PATH`, with an absolute path, and the other a local path, or `-` for a tar on stdout or stdin. It uses the service's first container, running or not, and reaches volumes through the paths they are mounted at. Copying in, `--archive` keeps the local ownership. An each or global stack needs `--node`.

None of `job run`, `logs`, `exec`, `terminal`, `cp` or `volume export` takes the cluster lock.

## Stack migrations

### Renaming a stack

`drover stack STACK rename NAME` sets `name: NAME` in the stack's Compose file, commits and pushes that, and renames the stack on each node it runs on:

1. Waits until the node's checkout has the new file; the stack runs on until then.
2. Takes the stack down.
3. Renames its volumes by moving each data directory, so nothing is copied and no space is needed.
4. Starts it under the new name, unless it was held stopped.

A name changed in git, in a file that stays where it is, is handled the same way. `--dry-run` runs only the checks. It is refused, leaving the stack as it is, when:

- a node is unreachable, or already has volumes or containers of the new name.
- another stack uses a network or volume named after the old name; give that a fixed `name:` first.
- a move is unfinished, or the commit also changes the placement.

An interrupted rename is continued by the next refresh; until it is done the stack cannot be started or moved.

The rename does not change:

- The directory. Once the rename is done it can be moved with `git mv`, as the file now names the project. Moving the directory of a file without `name:` is not seen as a rename: the old stack is taken down and a new one registered with empty volumes.
- References in other stacks to `<service>.<stack>.drover`, which it warns about.
- Volumes left on other nodes by earlier moves, which then show as `orphan`.
- Images kept for `rollback`, which no longer apply.

### Upgrading PostgreSQL

`drover stack STACK postgres-upgrade SERVICE IMAGE` moves a singleton's database service to an image with a newer PostgreSQL major version.

1. Pulls IMAGE and checks the versions, the superuser and the free space, which must fit a second copy of the data.
2. Stops the stack's other services. It is refused while anything else is connected to the database.
3. Copies everything with `pg_dumpall` into a temporary server running IMAGE, on a new volume named after the version, such as `db-19` for `db`.
4. Compares the roles, databases, row counts and sequences of both servers, and updates the planner statistics.
5. Commits the new image and volume to the stack's Compose file, starts the stack and pushes the commit.

`--dry-run` copies to a temporary server while the stack keeps running, then deletes the copy. It shows whether the data restores, and takes about as long as the stack would be stopped.

A failure before the commit deletes the copy and starts the stack as it was; so does the next refresh if the upgrade is interrupted. The old volume is never changed. It shows as `leftover` until removed with `drover node NODE volume NAME remove`. To go back, revert the commit; anything written since the upgrade is then only in the new volume, which has to be removed before upgrading again.

- The superuser is the service's `POSTGRES_USER`, else `postgres`; `--user` names another. It must be able to connect inside the container without a password, as the official image allows.
- Settings made with `ALTER SYSTEM`, or by editing files in the data directory such as `pg_hba.conf`, are not copied. Those that differ are listed as warnings, also by `--dry-run`.
- Extensions the databases use must be in IMAGE.
- Tablespaces, a separate WAL directory and a data volume other services mount are refused.
- A stack that serves the stacks repository or its own registry, such as Forgejo, must be upgraded from the node it runs on. Elsewhere it is refused once the repository cannot be reached, and the stack starts again.
