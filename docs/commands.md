# Command reference

```
oc-profiles [command] [arguments] [flags]
```

With no command, oc-profiles opens the TUI (see [usage.md](usage.md)). Flags
are parsed by every command and may appear before, between or after the
arguments; a command ignores flags it doesn't use.

The example outputs below come from real runs against temporary directories
(paths shortened to `/tmp/demo`).

## Global flags and environment

| Flag | Environment variable | Default | Purpose |
| --- | --- | --- | --- |
| `--opencode-dir DIR` | `OC_PROFILES_OPENCODE_DIR` | `~/.config/opencode` | Directory holding `opencode.json` |
| `--store-dir DIR` | `OC_PROFILES_HOME` | `~/.config/oc-profiles` | The store (`profiles.json`, `templates.json`) |
| `--backup-dir DIR` | `OC_PROFILES_BACKUP_DIR` | `~/.local/share/oc-profiles/backup` | Backup mirror (must be absolute) |
| `--variants FILE` | `OC_PROFILES_VARIANTS_FILE` | `~/.gentle-ai/cache/model-variants.json` | gentle-ai's reasoning-effort cache (TUI picker) |
| | `OC_PROFILES_OPENCODE_BIN` | `opencode` from `PATH` | Binary used for `opencode models` (TUI picker) |
| `--version` | | | Print the version and exit |
| `-h`, `--help` | | | Print usage to stderr and exit 0 |

A flag beats its environment variable, which beats the default.

Command-specific flags: `--force`, `--allow-empty` (import), `--merge`,
`--replace`, `--on-conflict`, `--yes` (import FILE), `--force` (export),
`--dry-run` (apply), `--no-apply` (rename), `--seq N`, `--yes` (backup
restore), `--check`, `--yes`, `--version vX.Y.Z` (update). Commands ignore
flags they don't use, except that `import FILE` and `update` refuse any flag
outside their own (global flags are always accepted), `--merge`, `--replace`
and `--on-conflict` are refused on every other command, and `--check` is
refused everywhere but `update`. On `update`, `--version` takes a version;
everywhere else it prints the version.

## Exit codes

| Code | Meaning |
| --- | --- |
| `0` | Success, including "already in sync" and "Name unchanged; nothing to do." |
| `1` | Any error. The message is printed to stderr as `oc-profiles: <message>`. This includes `BACKUP FAILED (the store and opencode.json are fine): ...`, where the main work succeeded but the backup mirror couldn't be written. |

## Store recovery before commands

- **Mutating commands** (`migrate`, `apply`, `sync`, `rename`, `import FILE`,
  `backup restore` via its sync) first restore a missing or corrupt store from the newest valid
  backup snapshot and print `Recovered the store from backup snapshot #N (...); reason: ...`.
- **Read-only commands** (`list`, `export`, `apply --dry-run`, `backup list`) never
  change anything. With a broken store they report
  `store is missing; run \`oc-profiles sync\` to restore it from backup snapshot #N (...)`
  (or `store is corrupt: ...`). `backup list` prints it as a warning and still
  lists the snapshots.
- `import` (without FILE) and `backup restore` manage the store themselves
  and skip this step. `update` never reads or writes the store.

See [architecture.md](architecture.md#backup-mirror-and-recovery) for the
precedence rules.

## `oc-profiles` (TUI)

Opens the interactive menu. Recovers the store and regenerates missing
profile agents on start.

## `import`

```
oc-profiles import [--force [--allow-empty]]
```

Builds the store from `opencode.json`: one profile per
`odd-orchestrator-<name>` agent (reserved or invalid names are skipped with a
warning). With no ODD profiles it converts gentle-ai 3.7
`sdd-orchestrator-<name>` profiles and schedules the SDD cleanup. It also
snapshots gentle-ai's source agents into `templates.json`, then writes a
backup snapshot.

| Flag | Effect |
| --- | --- |
| `--force` | Replace an existing store. The old files are kept as `profiles.json.replaced-<time>` and `templates.json.replaced-<time>`. |
| `--allow-empty` | With `--force`, allow replacing a store that has profiles with one that has none. Without it, that case fails with `import found no profiles but the existing store has some; pass --allow-empty to replace it anyway`. |

```
$ oc-profiles import
Imported 1 profiles into /tmp/demo/store
  • work
Backup snapshot #1 (2026-11-18T17:00:50Z, new)

$ oc-profiles import
oc-profiles: store already exists (use --force to overwrite): /tmp/demo/store

$ oc-profiles import --force
Previous store file kept as /tmp/demo/store/profiles.json.replaced-20261118T170050.659701000Z
Previous store file kept as /tmp/demo/store/templates.json.replaced-20261118T170050.659804000Z
Imported 1 profiles into /tmp/demo/store
  • work-2
Backup snapshot #4 (2026-11-18T17:00:50Z, unchanged)
```

## `export`

```
oc-profiles export FILE [--force]
```

Writes every profile's model assignments to FILE so they can be imported on
another computer. Read-only on the store. FILE is written atomically with mode
`0600`. An existing FILE is refused unless `--force`; a directory or other
non-regular file is always refused, and so is a store with no profiles.
The profiles must pass the same checks `import FILE` applies (see its
Validation paragraph); otherwise export fails with `cannot export: invalid
profiles: ...` and writes nothing. With `--force` the replaced file also ends
up with mode `0600`.

The file holds only the profiles: `templates.json` (this machine's gentle-ai
agents) and the transient `sddCleanup` flag are not exported. Format:

| Field | Meaning |
| --- | --- |
| `format` | Always `oc-profiles-export` |
| `schema` | Export format version (`1`) |
| `createdAt` | UTC timestamp (RFC 3339) |
| `ocProfilesVersion` | Version of the writing binary |
| `sha256` | Hash of the compact JSON of `payload` (same scheme as backup snapshots). An integrity check against corruption and accidental edits, not proof of who wrote the file. |
| `payload` | `{"profiles": <profiles.json, schema v2>}` |

| Flag | Effect |
| --- | --- |
| `--force` | Overwrite an existing FILE. |

```
$ oc-profiles export profiles.json
Exported 1 profile to profiles.json
  • work

$ oc-profiles export profiles.json
oc-profiles: profiles.json: file already exists (use --force to overwrite)
```

## `import FILE`

```
oc-profiles import FILE [--merge [--on-conflict=overwrite|skip] | --replace [--yes]]
```

Imports the profiles from a file written by `export`, then applies them and
writes a backup snapshot. Nothing changes if any check fails.

**Validation.** FILE must be a regular file of at most 1 MiB with the
`oc-profiles-export` format marker, a supported schema, a matching checksum
and no unknown fields. It must hold 1 to 100 profiles with valid, unique names
(at most 64 characters), known role IDs only, and models shaped
`provider/model` using only `A-Z a-z 0-9 . _ : / @ + -` (variants use the same
characters), at most 200 characters each; a variant needs a model.

**Combining with local profiles.**

- **No local profiles:** imported directly. With no store, one is created and
  `templates.json` is filled from `opencode.json`'s gentle-ai agents, as
  `import` does. Profile agents already in `opencode.json`
  (`odd-orchestrator-<name>`) count as local profiles, so they are never
  dropped silently.
- **Merge or Replace** is asked only when there is something to import (a new
  or different profile) and the two would give different results (a
  different same-name profile, or a local profile the file doesn't have).
  Importing profiles that are all already identical prints
  `Nothing to import: ...` and writes nothing.
  - **Merge** adds profiles with new names. Same-name profiles with identical
    models are reported as unchanged; for each one that differs, a role table
    (`*` marks differing rows) is shown and you choose **Overwrite** or
    **Skip**.
  - **Replace** makes the imported profiles the whole set. It lists the local
    profiles it removes and asks `Continue? [y/N]` (default No).
- Whenever profiles are overwritten or removed, the previous `profiles.json`
  is kept as `profiles.json.replaced-<time>`.
- After the backup snapshot, imported models that this machine's
  `opencode models` doesn't list are reported as warnings
  (`! model "..." is not available ...`); the import still happens. If the
  model list can't be loaded (10 s limit) or is empty, one
  `model check skipped: ...` warning is printed instead.

**Safety.**

- The local profiles are re-read just before writing; if they changed since
  the questions were asked, the import stops with `the store changed during
  import; run it again` and writes nothing.
- If apply fails, even after it has written `opencode.json`, the store files
  and `opencode.json` are restored (`apply failed, import rolled back (nothing
  changed): ...`); a store created by the import is removed again. If
  restoring `opencode.json` itself fails, the error names the
  `opencode.json.bak-oc-profiles-*` file to restore it from, and a
  `profiles.json.replaced-*` copy made by the import is kept and named.
- Exception: while a post-migration SDD cleanup is pending, apply may already
  have deleted retired SDD prompt/skill files and the legacy snapshot when it
  fails. Those deletions are not reversible; the error says so and lists the
  files instead of "nothing changed".
- oc-profiles takes no lock. Another oc-profiles (or the TUI) writing the
  store during an import can race with it; the re-read check above and
  apply's `opencode.json changed during apply; re-run` guard catch most cases,
  and the `opencode.json` backups and backup snapshots are always kept.

**Prompts and flags.** Prompts are written to stderr and shown only when stdin
is a terminal. Otherwise a needed decision must come from a flag, or the
command fails naming it. Flags skip the matching prompt on a terminal too.
Any other command flag (`--force`, `--dry-run`, `--seq`, ...) is refused, and
these flags are refused on every other command.

| Flag | Effect |
| --- | --- |
| `--merge` | Merge without asking. |
| `--replace` | Replace without asking which mode. Mutually exclusive with `--merge`. |
| `--on-conflict=overwrite\|skip` | Resolve every differing same-name profile when merging. Implies `--merge` (no Merge/Replace question). Not allowed with `--replace`; an empty or other value is refused. |
| `--yes` | With `--replace`: confirm removing the local profiles the file doesn't have. Required without a terminal when any would be removed. |

```
$ oc-profiles import profiles.json        # new computer, no store
Import file profiles.json: 1 profile (exported 2026-11-30T18:10:55Z by oc-profiles 0.2.0)
Created the store in /tmp/demo/store
Merged profiles from profiles.json: 1 added, 0 overwritten, 0 skipped, 0 unchanged
  added: work
Applied to /tmp/demo/oc/opencode.json
  added: odd-orchestrator-work
  added: odd-explore-work
  added: odd-worker-work
  added: odd-verify-work
opencode.json backup: /tmp/demo/oc/opencode.json.bak-oc-profiles-20261130141055
Backup snapshot #1 (2026-11-30T18:10:56Z, new)
Checking models…
  ! model "openai/gpt-y" is not available in this OpenCode (`opencode models`); its agents will fail until it is

$ oc-profiles import profiles.json        # on a terminal, with local profiles
Import file profiles.json: 2 profiles (exported 2026-11-30T17:09:11Z by oc-profiles 0.2.0)
This computer already has 1 profile: alpha
Merge (add new, decide on conflicts) or Replace (imported set becomes the whole set)? [m/r]: m

Profile "alpha" exists with different models (* = differs):
    role          local         imported
  * Orchestrator  openai/gpt-y  zai/glm
    Explore       (default)     (default)
    Worker        (default)     (default)
    Verify        (default)     (default)
  * Judge A       (global)      openai/gpt-x [high]
    Judge B       (global)      (global)
    Fix Agent     (global)      (global)
Overwrite local "alpha" with the imported one, or Skip? [o/s]: o
Previous store file kept as /tmp/demo/store/profiles.json.replaced-<time>
Merged profiles from profiles.json: 1 added, 1 overwritten, 0 skipped, 0 unchanged
  added: beta
  overwritten: alpha
Applied to /tmp/demo/oc/opencode.json
  ...
Backup snapshot #2 (2026-11-30T17:09:11Z, new)

$ oc-profiles import profiles.json < /dev/null
oc-profiles: this computer already has 2 profiles; pass --merge or --replace (stdin is not a terminal)

$ oc-profiles import profiles.json --merge < /dev/null
oc-profiles: profiles work differ from the local ones; pass --on-conflict=overwrite or --on-conflict=skip (stdin is not a terminal)

$ oc-profiles import profiles.json --merge --on-conflict=skip
Nothing to import: 0 added, 0 overwritten, 1 skipped, 0 unchanged.

$ oc-profiles import profiles.json --replace < /dev/null
oc-profiles: replace would remove 1 local profile (home); pass --yes to confirm

$ oc-profiles import profiles.json --replace --yes
Previous store file kept as /tmp/demo/store/profiles.json.replaced-20261130T181056.320928000Z
Replaced profiles from profiles.json: 0 added, 1 overwritten, 0 skipped, 0 unchanged, 1 removed
  overwritten: work
  removed: home
Applied to /tmp/demo/oc/opencode.json
  updated: odd-orchestrator-work
  removed: odd-explore-home
  ...
Backup snapshot #4 (2026-11-30T18:10:56Z, new)
```

## `migrate`

```
oc-profiles migrate
```

Converts a v1 store (gentle-ai 3.7 SDD profiles) to the v2 ODD schema. The
whole old store is first copied to `<store>.bak-v1-<time>`. Mapping:
orchestrator ← `sdd-orchestrator-P`, explore ← `sdd-explore-P`, worker ←
`sdd-apply-P`, verify ← `sdd-verify-P`, judges ← `jd-judge-a/b-P`; the fix
agent stays unassigned. The next `apply` performs the one-time SDD cleanup.
Safe to re-run if interrupted.

```
$ oc-profiles migrate
oc-profiles: store is already schema v2; nothing to migrate
```

## `apply`

```
oc-profiles apply [--dry-run]
```

Reconciles `opencode.json` with the store, using gentle-ai's live agents as
templates (see [the apply pipeline](architecture.md#the-apply-pipeline)).
Writes `opencode.json.bak-oc-profiles-<time>` before changing the file (the
newest 10 are kept) and a backup snapshot when anything changed. Nothing is
written when the result is identical.

| Flag | Effect |
| --- | --- |
| `--dry-run` | Show what would change; write nothing (read-only). |

```
$ oc-profiles apply --dry-run
Restored 3 missing profile agents.
Would apply to /tmp/demo/oc/opencode.json
  added: odd-explore-work
  added: odd-worker-work
  added: odd-verify-work
  updated: odd-orchestrator-work

$ oc-profiles apply
Restored 3 missing profile agents.
Applied to /tmp/demo/oc/opencode.json
  added: odd-explore-work
  added: odd-worker-work
  added: odd-verify-work
  updated: odd-orchestrator-work
opencode.json backup: /tmp/demo/oc/opencode.json.bak-oc-profiles-20261118130050
Backup snapshot #1 (2026-11-18T17:00:50Z, unchanged)

$ oc-profiles apply
opencode.json is already in sync; nothing to do.
```

Warnings are printed as `  ! <message>` lines. Errors that stop apply without
writing anything: `refusing to overwrite agents not managed by oc-profiles: ...`,
`validation failed, nothing written: ...`, `opencode.json changed during apply; re-run`.

## `sync`

```
oc-profiles sync
```

Recovers the store if needed, applies it (regenerating any missing profile
agents), then writes a backup snapshot. Run it after `gentle-ai sync` or
"Configure models".

```
$ oc-profiles sync
opencode.json is already in sync.
Backup snapshot #1 (2026-11-18T17:00:50Z, unchanged)
```

## `rename`

```
oc-profiles rename OLD NEW [--no-apply]
```

Renames a profile and keeps every model assignment, judges and fix agent
included. NEW must be a valid, unused slug. Then applies: the `-OLD` agents are
removed and the `-NEW` ones generated. If that apply fails, the rename is
rolled back, including `opencode.json` if apply had already written it
(`apply failed, rename rolled back (profile is still "OLD"): ...`). A pending
SDD cleanup's file deletions are the exception (reported in the error). No
lock is taken: see the note on concurrent writers under `import FILE`.

| Flag | Effect |
| --- | --- |
| `--no-apply` | Only rename in the store (and snapshot it); run `apply` later. |

```
$ oc-profiles rename work work-2
Renamed profile "work" to "work-2" in /tmp/demo/store/profiles.json
Applied to /tmp/demo/oc/opencode.json
  added: odd-orchestrator-work-2
  added: odd-explore-work-2
  added: odd-worker-work-2
  added: odd-verify-work-2
  removed: odd-explore-work
  removed: odd-orchestrator-work
  removed: odd-verify-work
  removed: odd-worker-work
opencode.json backup: /tmp/demo/oc/opencode.json.bak-oc-profiles-20261118130050-1
Backup snapshot #2 (2026-11-18T17:00:50Z, new)

$ oc-profiles rename work-2 Bad_Name
oc-profiles: profile name "Bad_Name" must be lowercase alphanumeric with hyphens (no leading/trailing hyphen)

$ oc-profiles rename work-2 work --no-apply
Renamed profile "work-2" to "work" in /tmp/demo/store/profiles.json
Skipped apply (--no-apply); run `oc-profiles apply` to update opencode.json.
Backup snapshot #3 (2026-11-18T17:00:50Z, new)
```

## `list`

```
oc-profiles list
```

Prints one `name<TAB>orchestrator model [variant]` line per profile. Read-only.

```
$ oc-profiles list
work	anthropic/claude-opus-5-5 [high]
```

## `backup list`

```
oc-profiles backup list
```

Lists snapshots newest first: sequence, UTC time, profile count, `valid` or
`CORRUPT: <reason>`, and `(current)`. Read-only.

```
$ oc-profiles backup list
Snapshots in /tmp/demo/backup (store last mirrored #3):
  #3    2026-11-18T17:00:50Z  1 profiles  valid (current)
  #2    2026-11-18T17:00:50Z  1 profiles  valid
  #1    2026-11-18T17:00:50Z  1 profiles  valid
```

## `backup restore`

```
oc-profiles backup restore [--seq N] --yes
```

Replaces the store with snapshot N (default: the newest snapshot whose
checksum verifies and whose content is a valid store), keeping the previous
files as `*.replaced-<time>`, then runs `sync`.

| Flag | Effect |
| --- | --- |
| `--seq N` | Snapshot to restore. An invalid explicit snapshot is an error. |
| `--yes` | Required confirmation. |

```
$ oc-profiles backup restore --seq 1
oc-profiles: restore replaces the store; re-run with --yes to confirm

$ oc-profiles backup restore --seq 2 --yes
Restored the store from snapshot #2 (2026-11-18T17:00:50Z, 1 profiles); previous files kept as *.replaced-*
Synced to /tmp/demo/oc/opencode.json
  added: odd-orchestrator-work-2
  ...
Backup snapshot #4 (2026-11-18T17:00:50Z, new)
```

## `update`

```
oc-profiles update [--check] [--yes] [--version vX.Y.Z]
```

Updates the running binary to a newer **signed** GitHub release. Nothing is
checked or downloaded unless you run this command (no startup checks, no
telemetry).

| Flag | Effect |
| --- | --- |
| `--check` | Print the installed and latest versions and whether an update is available; downloads release metadata only. Works on any build: a development build (`go install`, `make build`) still gets the latest release, with a note that self-update is disabled for non-release builds. Exit 0. |
| `--yes` | Install without asking. Required when stdin is not a terminal. |
| `--version vX.Y.Z` | Target that exact release (the `v` is optional). Allows a same-version reinstall or a downgrade, with a notice. Without it, only a newer release is installed. An empty value (`--version=`) is an error. |

Without `--check` it shows the current and target versions and the release
page, then asks `Install vX.Y.Z? [y/N]` on stderr (default No). On success:
`Updated oc-profiles vA → vB (previous binary kept as <path>.old).` A failed
install reports `Update failed (the installed binary is unchanged): ...`;
`Ctrl+C` during it reports `update cancelled; nothing changed`. Restart
oc-profiles to use the new version.

Before replacing anything the updater:

1. refuses binaries not built by the release workflow (`go install`,
   `make build`): update those with
   `go install github.com/Teixeira49/oc-profiles/cmd/oc-profiles@latest`;
2. checks it can write to the binary's directory (symlinks resolved); it
   never uses `sudo`;
3. downloads `checksums.txt` and `checksums.txt.minisig`, verifies the
   minisign signature with the public key built into the binary, and requires
   the signature's trusted comment to be exactly `oc-profiles vX.Y.Z` for the
   target version;
4. downloads `oc-profiles_<version>_<os>_<arch>.tar.gz` and checks its
   sha256 against the verified `checksums.txt`;
5. extracts only the `oc-profiles` regular file (links, path traversal and
   oversize entries are rejected) next to the binary, runs `<new> --version`
   and requires it to print the target version;
6. keeps the current binary as `<path>.old` (replacing an older `.old`) and
   atomically renames the new one into place, keeping the installed
   binary's permission bits (`0755` if they cannot be read).

Downloads are HTTPS only and size limited, and only from allowlisted hosts:
`api.github.com` (paths under `/repos/Teixeira49/oc-profiles/`),
`github.com` (paths under `/Teixeira49/oc-profiles/`) and GitHub's release
download hosts `objects.githubusercontent.com` and
`release-assets.githubusercontent.com`; every redirect is checked too. A
download fails if no data arrives for 30 seconds, or if the server takes
more than 30 seconds to answer; the whole lookup is limited to 15 seconds and
the whole install to 10 minutes.

Any failure stops the update with the current binary unchanged and temp files
removed. Temp files an interrupted update could not remove (process killed,
power loss) are named `.oc-profiles-update-*` or
`.oc-profiles-write-check-*` next to the binary; the next update deletes
those older than one hour. It never touches the binary or `<path>.old`.
Release tags with build metadata (`v1.2.3+meta`) are refused. Common refusals:

| Message | Meaning |
| --- | --- |
| `this oc-profiles was not installed from a release archive ...` | Built from source; use `go install ...@latest` |
| `this build has no release signing key; update manually from ...` | The binary was built before the release key existed |
| `release vX.Y.Z is not signed yet ...` | The maintainer hasn't uploaded `checksums.txt.minisig` yet; try later |
| `release verification failed: ...` | Bad or foreign signature, wrong trusted comment, checksum mismatch, bad archive or failed smoke test |
| `cannot write to the directory of the oc-profiles binary ...` | Fix the directory's permissions or install manually |
| `GitHub rate limit exceeded (HTTP 403); try again after 15:04 CET` | Too many unauthenticated GitHub API requests from your IP (also HTTP 429); wait until the time shown |
| `GitHub refused the request (HTTP 403); this can be a rate limit, try again later` | A 403 without rate-limit headers |
| `GitHub is unavailable (HTTP 503 ...); try again later` | GitHub returned a 5xx error |
| `download stalled: no data received for 30s ...` | The connection stopped delivering data; check it and retry |
| `refusing to download from an unexpected location: ...` | A release asset or redirect pointed outside the allowlisted GitHub hosts |

```
$ oc-profiles update --check
Current version: v0.3.1
Latest version:  v0.4.0 (https://github.com/Teixeira49/oc-profiles/releases/tag/v0.4.0)
Update available: run `oc-profiles update` to install v0.4.0.

$ oc-profiles update
Current version: v0.3.1
Target version:  v0.4.0
Release:         https://github.com/Teixeira49/oc-profiles/releases/tag/v0.4.0
Install v0.4.0? [y/N]: y
Downloading and verifying…
Updated oc-profiles v0.3.1 → v0.4.0 (previous binary kept as /home/me/.local/bin/oc-profiles.old).

$ oc-profiles update --check      # on a development build
Current version: dev
Latest version:  v0.4.0 (https://github.com/Teixeira49/oc-profiles/releases/tag/v0.4.0)
Note: This is not a release build, so self-update is disabled; install a release from https://github.com/Teixeira49/oc-profiles/releases or run `go install github.com/Teixeira49/oc-profiles/cmd/oc-profiles@latest`.
```

To undo an update, move `<path>.old` back over the binary.

Known limitations: failed requests are not retried (run the command again),
GitHub API requests are unauthenticated (`GITHUB_TOKEN` is not used, so the
anonymous rate limit applies), and nothing prevents two updates of the same
binary from running at the same time.

## `version` / `--version`

```
$ oc-profiles --version
oc-profiles 0.3.1
```

## `help`

Prints the usage summary to stdout (`-h`/`--help` print it to stderr).
