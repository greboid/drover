# Commands

Run `drover help` for the command list. Commands that change state accept `--without-peer` to run without unreachable members (see [Cluster](cluster.md)). `--wait-timeout DURATION` sets how long to wait for services to become healthy.

## General

| Command | Description |
| --- | --- |
| `status` | Show stacks with Git and container status |
| `web` | Serve the web dashboard on this host |
| `refresh` | Pull the stacks repository, re-register stacks and reconcile containers |
| `apply [--wait-timeout D]` | Start every stack where it runs |
| `update [--wait-timeout D]` | Pull images and recreate every stack's containers |
| `check [PATH]` | Validate managed Compose files locally |
| `move STACK NODE [--dry-run] [--skip-compose-version-check] [--allow-killed] [--wait-timeout D]` | Migrate STACK and its volumes to NODE |
| `resume [STACK] [--allow-killed] [--wait-timeout D]` | Resume one or all interrupted moves |
| `abort STACK [--force] [--wait-timeout D]` | Return an interrupted move to its source |
| `recover STACK NODE [--dry-run] [--accept-data-loss] [--add-placement] [--backup-key FILE] [--wait-timeout D]` | Start STACK on NODE after losing the owner and its data |
| `volumes [--brief]` | List volumes with their sizes, stack and users, plus Docker storage usage on each node; `--brief` leaves out sizes and storage usage |
| `unmanaged [--node NODE]` | List containers [outside the registered stacks](monitoring.md#unmanaged-containers), such as those of Forgejo runner jobs |
| `networks [--node NODE] [--brief]` | List networks with their containers and published ports, and [check connectivity](networks.md#diagnostics) between nodes; `--brief` leaves out the checks |
| `backups` | List the snapshots in the [restic repository](volumes.md#backups) |
| `backups SNAPSHOT [PATH]` | List the files at PATH in SNAPSHOT |

See [Stacks](stacks.md), [Moves](moves.md) and [Volumes](volumes.md).

## Stacks

| Command | Description |
| --- | --- |
| `stack` | Same as `status` |
| `stack STACK [status] [--brief]` | Show STACK's services, [pending changes](stacks.md#pending-changes), scheduled jobs, resource usage, volumes and DNS; `--brief` leaves out pending changes, scheduled jobs and resource usage |
| `stack STACK refresh` | Pull and re-register, reconciling only STACK |
| `stack STACK apply [--node NODE] [--wait-timeout D]` | Start STACK on its owner, or every placement node; `--node` limits an each or global stack to NODE |
| `stack STACK update [--wait-timeout D]` | Pull images and recreate containers |
| `stack STACK start [--wait-timeout D]` | Start STACK |
| `stack STACK stop` | Stop STACK and [hold it stopped](stacks.md#stopped-stacks) until it is started |
| `stack STACK maintenance on\|off [--node NODE]` | Start or end [maintenance](stacks.md#maintenance) of STACK |
| `stack STACK rename NAME [--dry-run]` | [Rename](stacks.md#renaming-a-stack) STACK and its volumes, and commit the new name |
| `stack STACK restart [--node NODE]` | Restart containers without recreating them |
| `stack STACK service SERVICE start\|stop\|restart [--node NODE]` | Start, stop or restart existing service containers |
| `stack STACK rollback [--node NODE] [--wait-timeout D]` | Swap in the images the last update replaced and recreate containers |
| `stack STACK job JOB run [--node NODE]` | Run JOB now and wait for it to finish |
| `stack STACK job JOB status [--node NODE]` | Show the schedule and recent runs |
| `stack STACK job JOB pause\|resume\|cancel [--node NODE]` | Pause or resume the schedule, or cancel the active run on one node |
| `stack STACK logs [SERVICE\|JOB] [--node NODE] [--tail N\|all] [--since TIME] [--timestamps] [--follow]` | Read or follow container logs |
| `stack STACK diagnostics [SERVICE\|JOB] [--node NODE]` | Inspect container state, restart counts, OOM status and healthcheck results |
| `stack STACK history [--node NODE]` | Show recorded [deployments](stacks.md#deployment-history) with their trigger, commit, image digests and health |
| `stack STACK exec SERVICE [--node NODE] [--user USER] [--workdir DIR] -- COMMAND...` | Run COMMAND in SERVICE's running container |
| `stack STACK terminal SERVICE [--node NODE] [--user USER] [--workdir DIR] [-- COMMAND...]` | Open an interactive terminal in SERVICE's running container |
| `stack STACK cp [--node NODE] [--archive] SERVICE:PATH DEST\|-` | Copy files out of SERVICE's container |
| `stack STACK cp [--node NODE] [--archive] SRC\|- SERVICE:PATH` | Copy files into SERVICE's container |
| `stack STACK volume VOLUME export [--node NODE] [--live]` | Write VOLUME as a tar to stdout |
| `stack STACK volume VOLUME import [--node NODE] [--strip-components N] [--wait-timeout D]` | Replace VOLUME's data with a tar from stdin, stopping STACK while it is swapped in |
| `stack STACK volume VOLUME restore SNAPSHOT\|latest [--node NODE] [--path PATH] [--strip-components N] [--wait-timeout D]` | Replace VOLUME's data with a [restic snapshot](volumes.md#backups), stopping STACK while it is swapped in |
| `stack STACK networks [--node NODE] [--brief]` | Show STACK's networks, containers and published ports, and [check](networks.md#diagnostics) that nodes reach its containers |
| `stack STACK backups` | List the restic snapshots of STACK's volumes |
| `stack STACK postgres-upgrade SERVICE IMAGE [--dry-run] [--user USER] [--wait-timeout D]` | Copy SERVICE's databases to a [later PostgreSQL](stacks.md#upgrading-postgresql) and switch STACK to it |
| `stack STACK dns [--dry-run]` | Point STACK's DNS records at its owner |
| `stack STACK encrypt KEY [--secret NAME]` | Set KEY in STACK's secrets file, then commit and push it |

See [Stacks](stacks.md), [Volumes](volumes.md) and [Secrets](secrets.md).

## Nodes

| Command | Description |
| --- | --- |
| `node` | List discovered daemons and their builds |
| `node NODE [status] [--brief]` | Show stacks that run on NODE and their resource usage; `--brief` leaves out resource usage |
| `node NODE refresh` | Pull and re-register, reconciling only NODE |
| `node NODE reset-checkout [--dry-run]` | Make NODE's stacks checkout [match git](cluster.md#resetting-a-checkout), then refresh |
| `node NODE apply\|update\|start [--wait-timeout D]` | Act on every stack that runs on NODE |
| `node NODE stop` | Stop every stack that runs on NODE and hold them stopped until they are started |
| `node NODE maintenance on\|off` | Start or end [maintenance](stacks.md#maintenance) of NODE |
| `node NODE dns [--dry-run]` | Point DNS records of stacks NODE owns at it |
| `node NODE drain [--to NODE] [--dry-run] [--skip-pinned] [--replace-volumes] [--skip-compose-version-check] [--allow-killed] [--wait-timeout D]` | Move every singleton off NODE |
| `node NODE undrain [--dry-run] [--skip-pinned] [--replace-volumes] [--skip-compose-version-check] [--allow-killed] [--wait-timeout D]` | Return the stacks a drain moved off NODE |
| `node NODE adopt STACK` | Register singleton STACK with NODE as owner and start it |
| `node NODE volume NAME clear\|remove\|chmod MODE\|chown UID[:GID]` | Empty, remove, or recursively change the mode or owner of a volume |
| `node NODE volume NAME files [PATH]` | List a directory of a volume, or show a [file](volumes.md#files)'s details and any text in it |
| `node NODE volume NAME download PATH` | Write a file, or a directory as a tar, to stdout |
| `node NODE volume NAME upload PATH [--owner UID[:GID]] [--mode MODE] [--replace]` | Write stdin to a file in a volume |
| `node NODE volume NAME delete PATH [--recursive]` | Delete a file, or with `--recursive` a directory and everything in it |
| `node NODE volume NAME rename PATH NEW` | Rename or move a file or directory within a volume |
| `node NODE network NAME remove` | Remove an [unused network](networks.md#removing-networks) |
| `node NODE key list [--full]` | Show NODE's age keys |
| `node NODE key add [--x25519] [--with-key KEY] [--restart]` | Add a new key to NODE's credential |
| `node NODE key remove KEY [--with-key KEY] [--restart] [--force]` | Remove KEY, refused while secrets need it |
| `node NODE key reload` | Restart `docker.service` so runcage loads the credential; every container restarts |

See [Moves](moves.md#draining-a-node), [Volumes](volumes.md) and [Secrets](secrets.md#node-keys).

## Cluster

| Command | Description |
| --- | --- |
| `cluster status` | Show members, checkout and daemons |
| `cluster creds` | Set the stored DNS and git credentials |
| `cluster backup-key` | Generate a new backup age key, print its identity and add it to every secrets file |
| `cluster encrypt --nodes NODE,... [--output FILE] [INPUT]` | Encrypt a plaintext secrets document to the nodes' keys and the backup key |
| `cluster forget NODE` | Remove a decommissioned member |
| `cluster pick-state NODE` | Resolve diverged state by keeping NODE's copy |
| `cluster dns [--dry-run]` | Point every stack's DNS records at its owner |

See [Cluster](cluster.md), [Configuration](configuration.md#credentials) and [Secrets](secrets.md).

## Services

| Command | Description |
| --- | --- |
| `daemon` | Run the daemon |
| `plugin` | Run the Docker network plugin |
| `live-probe UNIT PID` | Check that service process PID is serving |

See [Installation](installation.md).

## Web UI

With `web.port` set in [config.yml](configuration.md#configyml), each daemon serves a web dashboard over HTTP on its tailscale addresses, for example `http://srv-a.example.ts.net:7420/`. Each page and action is checked against the caller's [tailscale grants](access.md#tailscale-grants) like a remote CLI command.

- Pages update live. Reload file and key pages to refresh them. The overview updates usage, disk, volume and backup figures every minute.
- You can leave the page while an action runs. Open its output again from the sidebar.
- The logs page follows the containers. Filter the loaded lines by text, regular expression, level or container; the filters are kept in the page's address. Levels are guessed from each line.
- Set flags in the action dialog or open the options menu. When a member is unreachable, the dashboard asks whether to proceed with `--without-peer`.
- Downloading a volume uses `--live` when running containers use it.
- A file uploaded into a container belongs to the container's user and has mode 0644, unless others are given.
- A value set in a stack's secrets file is encrypted in the dashboard's process, so only ciphertext reaches the locked command.
- Credentials are encrypted with the dashboard host's key, so store them from a node that can read the current ones.
- A generated backup key can be downloaded once, from the job's page.
- `/` or `Ctrl+K` searches stacks, nodes, pages and actions; `?` lists the other keyboard shortcuts.

### Tailscale service

With `web.serve: true`, each daemon also publishes the dashboard as the [tailscale service](https://tailscale.com/kb/1552/tailscale-services) `svc:drover` (or `svc:` followed by `web.service`), for example `https://drover.example.ts.net/`, redirecting HTTP to HTTPS. Tailscale sends each client to one of the daemons, and a daemon stops advertising the service when it shuts down.

The tailnet needs HTTPS certificates enabled, the service defined in the admin console with ports 80 and 443, and its hosts tagged and approved for it.

The daemon checks the service's entry in the node's serve config every five minutes and keeps other entries, except the node-level ones for ports 80 and 443 that earlier versions added. Those ports stay free for containers on the node's own tailscale addresses.

### Running it locally

`drover web [--listen ADDR]` serves the same dashboard on the machine running it, by default on `http://127.0.0.1:7420/`, sending each command to a daemon as the CLI does, so the daemon checks the host's grants. Set `DROVER_WEB_ASSETS` to the `internal/drover/web` directory of a checkout to read the templates and styles from there on every request while working on them.
