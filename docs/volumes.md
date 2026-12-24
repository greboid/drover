# Volumes

## Listing

`drover volumes` lists Docker volumes across member and placement nodes. It shows each volume's stack, Compose key, attached containers and state.

- `current`: a volume the stack declares, on a node it runs on.
- `leftover`: a volume of a registered stack on a node it no longer runs on, such as the source of a move, or one the stack no longer declares.
- `moving`: a volume of a stack with a move in progress through that node.
- `orphan`: a Compose volume of no registered stack.
- `unmanaged`: any other volume.

## Storage usage

`drover volumes` and the dashboard show each volume's size, or a dash when Docker cannot measure it, and each node's Docker storage: images, container writable layers, volumes, build cache, the Docker root filesystem's free space and the largest images. Measurements are cached for one minute per node.

Image sizes include shared layers. Reclaimable space is Docker's estimate, which may include images kept for rollback and volumes Drover protects from removal.

## Actions

`drover node NODE volume NAME ACTION` acts on one volume:

- `clear` deletes everything in it, keeping the volume.
- `chmod MODE` sets an octal mode, such as `755` or `2770`, on it and everything in it, except symlinks.
- `chown UID[:GID]` sets a numeric owner, or `:GID` only, on it and everything in it.
- `remove` removes it.

Stop containers using the volume before clearing it. Removal requires a volume that is no longer current and has no attached containers, including stopped ones. You can change ownership or permissions while containers use the volume. Volumes marked `moving` are blocked from all four actions. The [web dashboard](commands.md#web-ui) shows which actions are available.

## Files

`drover node NODE volume NAME ACTION PATH` reads and writes files in any local volume, whether or not a container is running. PATH starts at the volume's root, not at where a container mounts it.

- `files [PATH]` lists a directory, by default the root, with each entry's mode, owner, size and modification time. For a file it shows the same details and, if it is text, its first 64 KiB. At most 5000 entries are listed.
- `download PATH > FILE` writes a file to the calling machine's stdout, or a directory as a tar.
- `upload PATH [--owner UID[:GID]] [--mode MODE] [--replace] < FILE` writes the calling machine's stdin to PATH, whose directory must exist. The file appears only once the upload is complete.
- `delete PATH [--recursive]` deletes a file or an empty directory, or with `--recursive` a directory and everything in it. A symlink is deleted, not its target.
- `rename PATH NEW` renames or moves a file, directory or symlink. NEW is a path from the volume's root if it starts with `/`, and otherwise relative to PATH's directory. An existing NEW is refused.

Use `--replace` to overwrite a file. This preserves its owner and mode and drops extended attributes. New files inherit the directory's owner and use mode 0644. Set `--owner` or `--mode` to override those values. File changes hold the cluster lock and are blocked on volumes marked `moving`. Drover lets you delete or rename files that a container is using.

`files` and `download` wait for no lock. Files may change while they are read, so a copy of a database's files taken this way may not be usable while the database runs.

Symlinks are followed within the volume. One with an absolute target, or that leads outside the volume, can be listed but not opened. Files whose names are not UTF-8 are listed but cannot be opened individually; download their directory instead. A volume with mount options, such as an NFS one, can be read or written only while a running container uses it.

The [web UI](commands.md#web-ui) opens a volume's files from its name on the volumes page or its stack's page. It shows images, video and audio, recognised by the extension of their name, where the browser supports the format. Seeking in a video needs a build that supports it on the volume's node too.

## Export

`drover stack STACK volume VOLUME export [--node NODE] > VOLUME.tar` writes one of the stack's own volumes as a PAX tar, with numeric ownership, extended attributes and hard links, to the calling machine's stdout; progress goes to stderr. An each or global stack needs `--node`.

A volume that running containers use is refused unless `--live` is given, as its copy may then be inconsistent; stop the stack first, or use the application's own dump.

## Import

`drover stack STACK volume VOLUME import [--node NODE] [--strip-components N] [--wait-timeout D] < VOLUME.tar` replaces everything in one of the stack's own volumes with an uncompressed tar from the calling machine's stdin. An each or global stack needs `--node`. The volume must already exist on the node.

1. Unpacks the tar into `drover-import` beside the volume's data, while the stack keeps running. The node needs space for both copies.
2. Stops the stack on that node, if it is running.
3. Swaps the two directories and deletes the old data. This is refused while a running container of another project uses the volume.
4. Starts the stack again, if it was running.

A truncated archive, an entry outside the volume or an unpacking error leaves the stack running with its original data. Export the volume first if you need the old data. The import holds the cluster lock throughout the upload and swap.

If an import is interrupted after it stopped the stack, the next refresh, such as when the daemon restarts, starts the stack again with either the old data or the new, never a mixture, and deletes the other copy.

`--strip-components N` drops leading directories, as tar does, for tars that do not start at the volume's root. A restic snapshot taken of `/data`, for example, needs one:

```sh
restic dump --archive tar SNAPSHOT /data | drover stack git volume data import --strip-components 1
```

Select only the volume's own directory from a backup that holds several: a tar whose entries would be stripped of different directories is refused.

## Backups

Use [restic](https://restic.net) to create, expire and check snapshots. To list and restore them with Drover, install `restic` on every member and set `RESTIC_REPOSITORY` and `RESTIC_PASSWORD` with `drover cluster creds`. The cluster shares one repository. See [Credentials](configuration.md#credentials).

- `drover backups` lists every snapshot, newest first.
- `drover stack STACK backups` lists those of the stack's own volumes.
- `drover backups SNAPSHOT [PATH]` lists the files in a directory of a snapshot, by default the one it was taken of.

A snapshot belongs to a volume when it has the restic tag `volume:NAME`, where NAME is the Docker volume's name, such as `volume:git_data`. A snapshot without one is listed only by `drover backups`, and can be restored by its ID. Listings are cached for up to five minutes.

### Restoring

`drover stack STACK volume VOLUME restore SNAPSHOT|latest [--node NODE] [--path PATH] [--strip-components N] [--wait-timeout D]` replaces everything in one of the stack's own volumes, as an [import](#import) does: the stack keeps running while the data is downloaded and unpacked, a failed download leaves the volume as it was, and the old data is not kept after the swap. The volume must already exist on the node.

- `latest` is the newest snapshot tagged with the volume. For an each or global stack, which needs `--node`, it is the newest that node took, as each node has its own data. A snapshot ID may be from any host.
- `--path` is the volume's directory in the snapshot. It is needed only when the snapshot was taken of several paths, or of a parent of the volume's data.
- `--path` may also name an uncompressed `.tar` file in the snapshot, which is unpacked into the volume.

Hard links in the snapshot become separate files. The daemon that runs the command downloads the data and sends it to the volume's node.

### Database dumps

A database's files copied while it runs may not be usable, so back up a dump and restore that. If a PostgreSQL stack writes `pg_dumpall` output to a `dumps` volume mounted at `/dumps`, restore that volume and then load the dump:

```sh
drover stack git volume dumps restore latest
drover stack git exec db -- psql -U postgres -f /dumps/all_databases.sql postgres
```

The server should be empty, as the dump does not replace databases that exist: stop the stack and `clear` its data volume first, so that the image creates a new one when it starts. Stop whatever uses the database until the dump is loaded.

## Moves

A [move](moves.md) copies a singleton's project-scoped local named volumes; anonymous, external and custom-driver volumes are not copied. Source volumes are kept and show as `leftover`.
