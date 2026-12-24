# Cluster

## Members and state

Each daemon can coordinate changes and keeps a copy of `state.json`.

Commands that change state lock every known or discovered member, sync the newest state, and add newly discovered members. Read-only commands use cached results for up to five seconds or until the next state change.

State changes require every member to respond. Use `--without-peer` to proceed during an outage.

## Diverged state

If copies of the state were changed independently, for example by commands run with `--without-peer` on both sides of a partition, commands refuse to run and report each copy's node and version. `drover cluster pick-state NODE` keeps NODE's copy; every other copy is saved as `state.json.<unix time>.bak` in its state directory first.

Drover also refuses a stacks checkout that does not contain the commit the state was last registered from, so a lagging member cannot roll registrations back.

## Resetting a checkout

Local edits can block a pull when the same files changed upstream. `drover node NODE reset-checkout` makes the node's stacks checkout match the upstream branch, then refreshes the stacks there. It can be run from any host, and the web UI offers it on a node as "reset checkout to git".

- It discards edits to tracked files, staged changes and commits that were not pushed. `--dry-run` lists them.
- Untracked files stay, except one the upstream also has, which is replaced. An untracked file in a directory the upstream replaces with a file is refused.
- What it discards is first saved on the node as a commit under `refs/drover/discarded/`, named in the output. To see it, run `git show REF` in the checkout; to restore a file, run `git checkout REF -- FILE`. These refs are not pushed, and are kept until removed with `git update-ref -d REF`.

Reset requires a branch with an upstream and no rebase in progress.

## Removing a member

Stop the host's daemon, then run `drover cluster forget NODE`. It is refused while NODE still answers discovery. The node's keys are retired and removed from secrets files on the next rekey, and NODE is dropped from stacks still draining or pending a start on it. Forgetting a node that is no longer a member still drops it from that work.

## Upgrades

Hosts can be upgraded one at a time:

- `config.yml` settings a build does not know are logged and ignored.
- A build refuses to register a stack whose `x-drover` has keys it does not know, and keeps the stack's existing registration. Commit such a stack before or after upgrading; it registers once the upgraded hosts refresh.
- `state.json` fields a build does not know are kept when it writes the state back. A state format a build is too old for stops it from coordinating until it is upgraded.
- A newer state format is used only once every member's build supports it and every daemon has run for 10 minutes. Changes made with `--without-peer` never raise it. Until then, a node that has not been upgraded holds the format back; upgrade it or remove it with `drover cluster forget NODE`. `drover cluster status` and the web cluster page show the state format and what holds back a newer one.

`drover node` lists each daemon's build.
