# Access

## How the CLI reaches a daemon

The CLI sends commands over the local `drover.sock` when available. Root and members of the `docker` group can run every command through the socket. When the local daemon is unavailable, the CLI connects to a tagged daemon over Tailscale.

The [web dashboard](commands.md#web-ui) uses each caller's Tailscale identity.

Each daemon logs the local user or tailscale login behind every command. `cluster creds` prompts on the calling host and needs root on a node.

## Tailscale grants

Remote CLI and web commands require a Tailscale grant.

```json
"grants": [
  {
    "src": ["group:ops"],
    "dst": ["tag:drover"],
    "ip": ["tcp:7419"],
    "app": {"g5d.dev/drover": [{"commands": ["status", "stack status", "stack apply"]}]}
  },
  {
    "src": ["tag:drover"],
    "dst": ["tag:drover"],
    "ip": ["tcp:7419"],
    "app": {"g5d.dev/drover": [{"commands": ["node"]}]}
  }
]
```

With `web.serve`, callers also need a grant that lets them reach the service, such as `{"src": ["group:ops"], "dst": ["svc:drover"], "ip": ["tcp:80", "tcp:443"]}`; the commands they may run still come from their `g5d.dev/drover` grants to `tag:drover`.

A grant names an ungrouped command by its word, such as `status` or `move`, and a grouped command by its group and verb, such as `stack apply` for `drover stack STACK apply`, `node list` for `drover node` and `node status` for `drover node NODE`.

`*` grants every command except `node`. Daemons need `node` to talk to each other; it is equivalent to root on every host, so grant it only to `tag:drover`.

Review these grants before assigning them.

- `recover`: can start a stack without its data, and change its placement.
- `node drain` and `node undrain`: can delete volumes on the destination, with `--replace-volumes`.
- `node volume files`: lists, views and downloads every file in every volume, which may include secrets.
- `node volume write`: uploads files to any volume, as any user and with any mode, and deletes and renames files in it. `node volume` grants neither this nor `node volume files`.
- `node network`: removes networks that no stack on the node declares and no container uses.
- `node reset-checkout`: discards local edits and unpushed commits in a node's stacks checkout, saving them there.
- `stack volume import`: replaces a volume's contents. `stack volume` grants only exports.
- `stack volume restore`: replaces a volume's contents with any snapshot in the restic repository, including another stack's.
- `backups`: lists every snapshot and the names of the files in them. `stack backups` lists only one stack's snapshots.
- `stack rename`: commits to the stacks repository and renames volumes.
- `stack postgres-upgrade`: commits to the stacks repository, and runs the image it is given with the service's secrets.
- `stack exec`: equivalent to a shell in every container.
- `stack terminal`: permits interactive shells and commands inside service containers, including through the web UI.
- `stack logs`: reads container logs, which may include application secrets or other sensitive data.
- `stack job status`: reads scheduled job history and scheduling state.
- `stack job pause`, `stack job resume` and `stack job cancel`: control scheduled jobs on one node. The existing `stack job` grant permits manual runs.
- `stack maintenance` and `node maintenance`: suspend deployments, scheduled jobs and notifications.
- `stack diagnostics`: reads container runtime state and healthcheck output, which may include sensitive application data.
- `unmanaged`: lists the containers outside the registered stacks, with their images and published ports.
- `networks` and `stack networks`: read container addresses, published ports and mesh endpoints, and ping containers from the nodes.
- `stack history`: reads deployment history, including commit subjects and Compose errors.
- `recipients`: needed by remote callers of `drover cluster encrypt`.
- `stack encrypt`: needed by remote callers of `drover stack STACK encrypt`.
