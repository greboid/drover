# Moves

## Moving a stack

Use `drover move STACK NODE` to move a singleton to another node in its placement.

Drover checks the destination's Compose version, runtime and access to [secrets](secrets.md). It copies `host_files` and makes a first pass over the volumes while the stack runs. Then it stops the stack, copies the remaining volume changes, starts the stack on the destination and updates [DNS](#dns).

Options:

- `--dry-run`: run only the checks.
- `--skip-compose-version-check`: skip the Compose version comparison.
- `--allow-killed`: accept containers that exited with SIGKILL when stopping.

A stack [held stopped](stacks.md#stopped-stacks) stays stopped throughout a move, resume or abort. Drover copies its volumes in one pass and skips checks that need containers or images already cleaned up.

Before a move, drain traffic and take a backup. Source volumes are kept.

## Resuming

If a move fails, fix the cause and run `drover resume STACK`, or `drover resume` for every interrupted move. A daemon stopped mid-operation also leaves a move to resume.

## Aborting

`drover abort STACK` returns the stack to its source and uses the original volumes. Drover stops the destination stack if it started there and deletes the volumes created by the move, including anything written to them.

A move whose destination started and only has DNS left cannot be aborted. With `--force`, a destination that cannot be reached is skipped with a warning, leaving its containers or volumes behind.

## Draining a node

`drover node NODE drain` moves every singleton off a node, such as before maintenance, and `drover node NODE undrain` moves them back.

1. Checks every stack as `move --dry-run` does, and pulls its images on the destination. If any stack cannot move, all the reasons are listed and nothing moves.
2. Moves the stacks one at a time, in order of name, stopping at the first failure.

Each stack goes to the first other node in its placement that passes the checks; free memory is not considered. A stack whose placement lists only NODE cannot be drained. A stack held stopped stays stopped on its destination, as with `move`. Each and global stacks stay; `drover node NODE stop` stops them until `drover node NODE start`.

If a move fails, run `drover resume STACK` or `drover abort STACK`, then run the drain again for the rest.

Options:

- `--to NODE`: only move stacks to this node (`drain` only).
- `--dry-run`: run only the checks.
- `--skip-pinned`: leave stacks whose placement does not allow the destination instead of refusing.
- `--replace-volumes`: delete the stacks' volumes that already exist on the destination.
- `--skip-compose-version-check`, `--allow-killed` and `--wait-timeout`: as for `move`.

Moves keep source volumes. When draining or undraining to a node that already has volumes with the same names, use `--dry-run --replace-volumes` to see what would be deleted. With `--replace-volumes`, Drover deletes each stack's destination volumes just before moving it.

A drained stack's status shows the node it was drained from until it returns. If it is drained again from another node before that, it still returns to the first. `drover move` and `drover recover` clear this.

## Recovering from a dead node

`drover recover STACK NODE` gives a singleton whose owner is gone to another of its placement nodes and starts it there, without the owner's data. As the owner is still a member, it also needs `--without-peer`.

1. Refuses while the owner's daemon answers, the owner is online on tailscale, or this host is itself offline.
2. Checks NODE: secrets, the runtime, networks, host files and devices. Images NODE already has are used as they are, so the registry may be down; missing ones are pulled.
3. Lists the stack's volumes on NODE: an existing one, such as one left by an earlier move, is used, and a missing one starts empty. A stack with volumes goes no further without `--accept-data-loss`.
4. Records NODE as the owner, starts the stack and updates [DNS](#dns).

`--dry-run` stops after the third step and pulls nothing. An interrupted move is dropped, keeping any volumes it copied; they are listed as incomplete. The web UI offers recovery for stacks whose owner is down.

A volume that started empty can be filled from a backup with [`volume restore`](volumes.md#restoring) or [`volume import`](volumes.md#import).

When the former owner returns, the next refresh takes the stack down there and keeps its volumes, which show as `leftover`. Docker may start the old containers first, so both copies can run until then. `drover cluster forget` drops this: if the node comes back after being forgotten, the old copy is only reported.

### On a node outside the placement

A stack's secrets are encrypted to its placement nodes, so another node cannot start it. With the [backup key](secrets.md#backup-key), run this on NODE:

```sh
drover recover STACK NODE --add-placement --backup-key drover-backup.age --accept-data-loss --without-peer
```

- `--add-placement` adds NODE to `placement.nodes` in the stack's Compose file.
- `--backup-key FILE` re-encrypts the stack's secrets to NODE as well. This happens in the CLI; the backup key is not sent to the daemon. A stack without secrets does not need it. Use it alone when NODE is already in the placement but its key was not yet added to the secrets.

Drover commits the changes to the checkout on NODE and pushes after the stack starts. Run recovery on NODE so it can use the local commit even if the Git server was on the lost node. A push can take up to five minutes to fail. A later refresh retries it.

What NODE still needs:

- The images. Those it does not have are pulled, which fails if their registry was on the lost node; load them with `docker load`, or pull them from elsewhere and tag them with the name in the Compose file.
- The data, from a backup, with [`volume restore`](volumes.md#restoring) or [`volume import`](volumes.md#import).
- Anything else the stack uses on every node, such as `host_files` outside the checkout, external networks and the stack that proxies to it.

The backup key only helps if it existed before the node was lost, as secrets are encrypted to it while one of their nodes is up.

## DNS

After a move, Drover points each vhost in the vhost label (`DROVER_VHOST_LABEL`, default `com.chameth.vhost`) at the new owner with a mydnshost `RRCLONE` record to the node's target (`DROVER_DNS_RRCLONE`).

`drover stack STACK dns`, `drover node NODE dns` and `drover cluster dns` set records without a move.
