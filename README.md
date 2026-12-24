# Drover

> [!CAUTION]
> An LLM wrote this code. I run Drover myself, but I can't guarantee how it will behave on your setup.

Drover runs Docker Compose projects across a group of hosts. It watches a Git repository for Compose files with an `x-drover` section. Each host runs a Drover daemon and discovers the others over Tailscale.

Choose where each stack runs. A `singleton` runs on one of its listed nodes and can move to another with its volumes. An `each` stack runs on every listed node. A `global` stack runs on every cluster member.

## First stack

Once [Drover is running on both hosts](docs/installation.md#setting-up-a-cluster), save this as `web/compose.yml` in the stacks repository and push it. Replace `srv-a` and `srv-b` with your node names.

```yaml
name: web
x-drover:
  placement:
    mode: singleton
    nodes: [srv-a, srv-b]
services:
  web:
    image: nginx
    volumes: [data:/data]
volumes:
  data:
```

Once Drover has pulled the change, start the stack on `srv-a`, check its status, then move it to `srv-b`. If a refresh says the stack has no owner, the `adopt` command assigns one.

```sh
drover node srv-a adopt web
drover status
drover move web srv-b
```

## Documentation

- [Installation](docs/installation.md): host requirements, systemd units and setting up a cluster
- [Configuration](docs/configuration.md): environment variables, `config.yml`, credentials and the state directory
- [Stacks](docs/stacks.md): `x-drover`, how stacks run, updates, rollback, jobs, exec and cp
- [Moves](docs/moves.md): moving, resuming and aborting, and DNS
- [Volumes](docs/volumes.md): listing, admin actions, export and import
- [Networks](docs/networks.md): cross-node networks, name resolution and the WireGuard mesh
- [Secrets](docs/secrets.md): runcage secrets, encrypting values and node keys
- [Monitoring](docs/monitoring.md): notifications, periodic checks and status commands
- [Cluster](docs/cluster.md): membership, the cluster lock, diverged state and upgrades
- [Access](docs/access.md): the CLI socket and tailscale grants
- [Commands](docs/commands.md): CLI command reference
- [Web dashboard](docs/commands.md#web-ui): setup, access and shortcuts
