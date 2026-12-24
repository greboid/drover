# Configuration

## Environment variables

- `DROVER_LOCAL_NODE`: node name (default: the hostname).
- `DROVER_STATE_DIR`: state directory (default: `/var/drover`).
- `DOCKER_HOST`: Docker daemon address (default: `unix:///var/run/docker.sock`). Use the local Docker daemon so Drover can read volume mountpoints. Drover ignores Docker contexts.
- `DROVER_VHOST_LABEL`: label listing a service's vhosts (default: `com.chameth.vhost`).
- `DROVER_DNS_RRCLONE`: `RRCLONE` target for a node, with `%s` for the node name, such as `(A,AAAA) $%s.nodes.example.com`. Required to update [DNS](moves.md#dns); there is no default.

The systemd units read these from `/var/drover/drover.env`.

## config.yml

Drover keeps the Git checkout in `stacks/` under the state directory. It reads `config.yml` from the state directory if it can access the file. Otherwise it uses `/etc/drover/config.yml`.

```yaml
debounce: 2s                       # quiet period after a file change
git:
  url: https://example/compose.git # cloned into stacks/ when missing
  branch: main
  pull: 5m                         # 0 disables
discovery:
  port: 7419
  tag: tag:drover
credentials:
  file: creds.sops.yaml            # relative to stacks/
notify:
  url: https://bot/webhook/sendmessage
  channel: "#ops"                  # optional
web:
  port: 7420                       # web UI on tailscale addresses; 0 (default) disables
  serve: true                      # web UI as a tailscale service on https://<service>.<tailnet>.ts.net/
  service: drover                  # service name, without svc:
wireguard:
  interface: drover0
  port: 51820                      # UDP, on every address; peers connect over tailscale
  network: 10.64.0.0/10            # mesh addresses; /10 or shorter
  containers: 10.128.0.0/9         # container addresses; /16 or shorter
```

See [Networks](networks.md) for `wireguard` and [Monitoring](monitoring.md) for `notify`.

## Credentials

Credentials are read from the environment, or else from the `credentials` file in the stacks repository, a sops document encrypted to every member's runcage identity. Set the stored values with `drover cluster creds`.

- `MYDNSHOST_API_USER`, `MYDNSHOST_API_KEY`: mydnshost credentials, used to update [DNS](moves.md#dns) after a move.
- `GIT_TOKEN`: used to push commits Drover makes to the stacks repository.
- `NOTIFY_KEY`: sent as `X-API-Key` to the notify webhook.
- `NOTIFY_SECRET`: signs the notify body as `X-Drover-Signature: sha256=<hex HMAC-SHA256>`.
- `RESTIC_REPOSITORY`, `RESTIC_PASSWORD`: the repository URL accepted by `restic -r` and its password. See [Backups](volumes.md#backups).

Set extra restic backend credentials, such as `AWS_ACCESS_KEY_ID` or `RESTIC_REST_USERNAME`, in the daemon's environment.

## State directory

| Path | Contents |
| --- | --- |
| `stacks/` | The stacks repository checkout |
| `state.json` | Cluster state, replicated to every member |
| `drover.sock` | CLI socket, mode 0660, group `docker` |
| `restic-cache/` | restic's cache of the [backup](volumes.md#backups) repository |
| `stopped.json` | Services last seen stopped on request, for [monitoring](monitoring.md#periodic-checks) |
| `network.json` | Network plugin endpoints |
| `wireguard.key` | WireGuard private key |
| `drover.env` | Optional environment for the systemd units |

The directory has mode 0750 and group `docker`; other files are root-only.

`state.json` can contain resolved environment values; protect its backups like secrets.
