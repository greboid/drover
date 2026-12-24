# Installation

## Host requirements

- Docker Engine on each host. Drover includes Compose and talks directly to Docker Engine.
- Tailscale, with the host tagged `tag:drover`.
- [runcage](../../../../../../greboid/runcage) registered as the Docker runtime `runcage`, and its age identity. See [Secrets](secrets.md).
- A distinct persistent `/etc/machine-id`.
- systemd 258 or later with systemd-resolved. Prefer systemd 263 or later because Drover will eventually remove the polling fallback. For [name resolution](networks.md#name-resolution) on Drover networks, use the systemd-resolved stub (`127.0.0.53`) as the nameserver in `/etc/resolv.conf`.
- Disable other Compose boot units and reconcilers for managed projects. Tools that run Compose for a managed project, such as image updaters, must take an exclusive `flock` on the stack directory.
- For [backups](volumes.md#backups), the `restic` binary in the daemon's `PATH` on every member.
- For scheduled [jobs](stacks.md#jobs), the Docker engine's jobs extension: `"extensions": {"enable": ["org.mobyproject.jobs.v0"]}` in `daemon.json`.

## Building

```sh
go build -o drover .
```

## systemd units

On each host, install the binary and units as root.

```sh
install -m 0755 drover /usr/bin/drover
install -m 0644 deploy/systemd/*.service /etc/systemd/system/
systemctl daemon-reload
```

## Setting up a cluster

1. Write `/etc/drover/config.yml` on each host with at least `git.url` pointing to the stacks repository. If you need environment variables, put them in `/var/drover/drover.env`. See [Configuration](configuration.md).
2. On the first host, enable and start Drover as root.

   ```sh
   systemctl enable --now drover-plugin.service drover.service
   ```

   The daemon clones the repository into `stacks/` in the state directory. If the clone fails, it retries every minute. Commands that need the checkout are available once the clone succeeds.
3. On the first host, store the DNS and Git credentials with `drover cluster creds`. Create a backup key with `drover cluster backup-key > drover-backup.age` and store it off the nodes.
4. Run the same `systemctl enable --now` command on each remaining host. Check discovery with `drover node` and membership with `drover cluster status`. Drover records newly discovered hosts as members the next time it takes the cluster lock.
5. Follow the [first stack example](../README.md#first-stack) to register, start and move a stack.

### If the Git server is down

If Drover needs to clone the repository while the Git server is down, copy `stacks/`, including `.git`, from another node or a backup. Use a temporary name in the state directory, then rename it to `stacks` once the copy is complete. The daemon picks it up at the next retry.

## Service behaviour

- [`drover.service`](../deploy/systemd/drover.service) runs `drover daemon` as root after Docker and tailscaled. It is ready once its control socket is open. On `SIGTERM`, it waits up to 15 minutes for the current operation. Use `drover resume` to continue an interrupted move.
- [`drover-plugin.service`](../deploy/systemd/drover-plugin.service) runs `drover plugin`, the Docker network plugin for [drover networks](networks.md). It is ready before `docker.service` starts, because Docker restores containers on drover networks before it reports ready.

Both read [environment variables](configuration.md#environment-variables) from `/var/drover/drover.env` if present.

## Live probe

`drover live-probe UNIT PID` checks that the daemon or plugin process `PID` is serving. It is the readiness check run after a live update of the host image.
