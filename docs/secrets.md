# Secrets

## Using secrets in a stack

Secrets use [runcage](../../../../../../greboid/runcage) and Compose file secrets:

```yaml
services:
  web:
    runtime: runcage
    annotations:
      g5d.dev/runcage/keys: db_password   # optional subset
      g5d.dev/runcage/owner: "65532:65532" # optional
    secrets:
      - source: web
        target: /run/sops/secrets.yaml
secrets:
  web:
    file: ./secrets.sops.yaml
```

Keep the encrypted document in the stacks checkout. Each service gets one document, and runcage writes each selected key to a file in `/run/secrets`. Key names must match `[A-Za-z_][A-Za-z0-9_]*`. runcage decrypts the file on every container start, including starts through `docker compose`. Restart the container to load changes.

Drover rekeys secrets files to every placement node's key and commits the result.

A stack can register before its secrets are ready. It starts once the file contains every selected key, or at least one key if you haven't selected any. Use `drover stack STACK encrypt KEY` to add a key.

## Creating a secrets file

Encrypt a plaintext document to its placement nodes:

```sh
drover cluster encrypt --nodes n1,n2 --output stacks/web/secrets.sops.yaml plain.yaml
```

The input defaults to stdin and the output to stdout; `--output` never overwrites. Only the nodes' public keys are fetched from a member (the `recipients` command, which remote callers need granted); the plaintext stays on the calling machine. The document is also encrypted to the backup key.

## Setting one key

To add or replace one key in a stack's secrets file:

```sh
drover stack web encrypt db_password
```

Drover prompts for the value without echo. If stdin is a pipe or file, it reads the value from there and drops one trailing newline. Use `--secret NAME` when the stack declares more than one Compose secret. The CLI encrypts the value locally. A placement node adds it to the document, creating it if needed, and the daemon commits and pushes the file. Remote callers need the `stack encrypt` grant.

## Backup key

`drover cluster backup-key > drover-backup.age` creates a recovery key that every secrets file is also encrypted to. Store it off the nodes. It is needed to [recover a stack outside its placement](moves.md#on-a-node-outside-the-placement).

## Node keys

A node's identity may hold several keys, and secrets are encrypted to all of them. Drover reads each node's keys on every rekey; a key a node no longer holds is retired and removed from secrets files, and a retired key is never added back. Drover manages a node's keys through `runcage key`, run on the node with the runcage registered as Docker's runtime, so private keys never leave it:

- `drover node NODE key list [--full]` shows each key, whether it is in the node's credential, loaded by runcage, and recorded by Drover, or retired.
- `drover node NODE key add [--x25519] [--with-key KEY] [--restart]` adds a new post-quantum hybrid key, or an X25519 one, to the credential. `--with-key` is the systemd-creds key the credential is sealed with, `auto` unless given.
- `drover node NODE key remove KEY [--with-key KEY] [--restart] [--force]` removes a key, given whole or by at least 8 characters of its start or end. It is refused while a secrets file of a stack placed on the node is not encrypted to another key the credential keeps, unless `--force` is given.
- `drover node NODE key reload` restarts `docker.service` so runcage loads the credential; `--restart` does the same after an add or remove. Every container on the node restarts unless Docker's live-restore is on.

Once runcage has loaded a change, the node's daemon notices it within a minute and Drover rekeys.

### Replacing a node's key

1. `drover node NODE key add --restart`, and wait for the rekey, so every file holds the new key.
2. `drover node NODE key remove OLD --restart`, and wait for the next rekey to remove the old key.
