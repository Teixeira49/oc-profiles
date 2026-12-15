# Development

## Requirements

- Go (the version in `go.mod`, currently 1.27.4)
- macOS or Linux
- Optional: `opencode` on `PATH` to try the TUI's model picker

## Build and test

| Command | What it does |
| --- | --- |
| `make build` | Build `bin/oc-profiles`, stamping `main.version` from `git describe` (leading `v` stripped) |
| `make test` | `go test ./...` |
| `make vet` | `go vet ./...` |
| `make install` | Build and install to `$(PREFIX)` (default `~/.local/bin`) |
| `make uninstall` | Remove the installed binary only |
| `make clean` | Remove `bin/` |

CI (`.github/workflows/ci.yml`) runs on pushes and pull requests to `main`, on
Ubuntu and macOS: `go mod verify`, a `gofmt -l` check, `go vet ./...`,
`go test -race -count=1 ./...` and `go build ./...`. Run the same locally
before opening a PR:

```sh
gofmt -l . && go vet ./... && go test -race -count=1 ./...
```

## Trying it safely

Never point experiments at your real config. Every path is injectable:

```sh
export OC_PROFILES_OPENCODE_DIR=/tmp/oc-try/opencode
export OC_PROFILES_HOME=/tmp/oc-try/store
export OC_PROFILES_BACKUP_DIR=/tmp/oc-try/backup
mkdir -p "$OC_PROFILES_OPENCODE_DIR" && cp ~/.config/opencode/opencode.json "$OC_PROFILES_OPENCODE_DIR/"
go run ./cmd/oc-profiles import
go run ./cmd/oc-profiles apply --dry-run
```

## Conventions

- **Language**: code, comments, UI text and docs in English.
- **Commits**: [Conventional Commits](https://www.conventionalcommits.org/)
  (`feat:`, `fix:`, `docs:`, `test:`, `chore:`, `ci:`). The release changelog
  groups `feat` and `fix`, and leaves out `docs`, `test`, `chore` and `ci`.
- **Tests**: every behaviour change comes with a regression test. Tests use
  `t.TempDir()` and injected `core.Paths`; they must never touch the real
  home directory. TUI tests drive `Model.Update` with key messages.
- **Safety rules** in `internal/core`: never write `opencode.json` without a
  backup, the validation gate and the concurrency guard; never overwrite or
  delete an agent without the `[oc-profiles]` marker; write files only through
  `writeFileAtomic`.
- **Formatting**: `gofmt`. No other linters are required.
- **Dependencies**: keep them minimal (Bubble Tea and Lip Gloss, plus
  `aead.dev/minisign` for release signature verification).

## Cutting a release

Releases are built by GoReleaser (`.goreleaser.yaml`, v2 schema) from
`.github/workflows/release.yml` when a `v*` tag is pushed:

```sh
git tag -a v0.2.0 -m "v0.2.0"
git push origin v0.2.0
```

The workflow first refuses to run while `internal/update/minisign.pub` is
the placeholder or not a valid minisign public key. It then runs the tests
and builds `darwin` and `linux` for `amd64` and `arm64` with
`CGO_ENABLED=0`, `-trimpath` and `-X main.version=<version>`. It creates a
**draft** release with `oc-profiles_<version>_<os>_<arch>.tar.gz` archives (binary, LICENSE, NOTICE,
README.md), `checksums.txt` (sha256) and a changelog built from the commits.
Release binaries are also stamped with `-X main.installMethod=release`; only
those may self-update. Third-party actions in the workflows are pinned to full
commit SHAs (with a `# vX.Y.Z` comment); update both together.

A release is not complete until it is verified, signed and published with
`make sign-release` (next section); until then it is a draft that
`oc-profiles update` cannot see.

Check the configuration locally:

```sh
go run github.com/goreleaser/goreleaser/v2@latest check
go run github.com/goreleaser/goreleaser/v2@latest release --snapshot --clean   # writes dist/; delete it afterwards
```

## Signing a release

`oc-profiles update` only installs releases whose `checksums.txt` carries a
minisign signature made with the maintainer's offline key. The key never goes
to GitHub (no secret, no workflow step), so a compromised account or workflow
cannot produce an update users will install.

### One-time setup

1. Install [minisign](https://jedisct1.github.io/minisign/), the
   [GitHub CLI](https://cli.github.com/) (`gh auth login`) and the exact
   GoReleaser version pinned in `.github/workflows/release.yml` (the
   signing script rebuilds the release with it).
2. Generate the key pair, writing the public key into the repository
   (`-f` overwrites the committed placeholder):

   ```sh
   mkdir -p ~/.minisign
   minisign -G -f -p internal/update/minisign.pub -s ~/.minisign/oc-profiles.key
   ```

   minisign 2.x generates a post-quantum **SLH-DSA-SHA2-128s** key by
   default (key line starting with `U0`, signatures of about 10.6 KB);
   this is supported, and is the key oc-profiles uses. Adding `-E` would
   generate a classic Ed25519 key instead (key line starting with `RW`),
   which is also supported. Either way the updater only accepts
   signatures of the embedded key's algorithm. Note that minisign 0.12 and
   earlier cannot verify SLH-DSA signatures.

   The placeholder is a file whose comment says `PLACEHOLDER`; binaries
   built with it refuse to self-update with "this build has no release
   signing key", and the Release workflow refuses to build while it is
   there, and `TestEmbeddedKeyIsValid` fails CI. Commit
   `internal/update/minisign.pub`; it is embedded with `go:embed`, so the
   next release carries the key. No code change is needed.
3. Back up the key (see [Key backup](#key-backup)). Never commit the secret
   key or store it in GitHub secrets.

### Every release

```sh
git tag -a v0.3.1 -m "v0.3.1" && git push origin v0.3.1
# wait for the Release workflow to create the DRAFT release
git checkout v0.3.1          # or pass EXPECTED_COMMIT=<sha> instead
make sign-release VERSION=v0.3.1
```

Only pass `EXPECTED_COMMIT` for a commit you have reviewed: the
reproducibility check runs `goreleaser build` on it, which executes that
commit's GoReleaser hooks and builds its code on your machine.

GoReleaser creates the release as a **draft** (`release.draft: true`):
drafts are invisible to `oc-profiles update` and to GitHub's "latest
release" until they are signed. `scripts/sign-release.sh` then runs, and
stops at the first failure:

1. **Tag check**: `origin` is `github.com/Teixeira49/oc-profiles` (HTTPS or
   SSH form), the tag exists locally and on `origin` at the same commit,
   and that commit is either `HEAD` of a clean checkout or the
   `EXPECTED_COMMIT` you passed. The tag commit and its `git log -1
   --oneline` are printed.
2. **Draft check**: the release is still a draft and has exactly the four
   archives (darwin/linux × amd64/arm64) and `checksums.txt`. A
   `checksums.txt.minisig` left by an earlier, interrupted run is accepted
   while the release is a draft and gets replaced; any other asset stops the
   script. Published (non-draft) releases are never signed. Each archive
   must contain exactly `oc-profiles`, `LICENSE`, `NOTICE` and `README.md`,
   all regular files.
3. **Checksums**: every downloaded archive matches `checksums.txt`, which
   must list exactly those four archives.
4. **Reproducible build**: the tag is cloned into a temp dir and rebuilt
   with `goreleaser build --clean`, using the GoReleaser version pinned in
   the workflow and the Go toolchain recorded in the released binaries
   (`go version -m`; their `vcs.revision` must be the tag commit). That
   toolchain must equal the one the tag's `go.mod` pins (the `toolchain`
   directive, else the `go` directive), which is what the Release workflow
   installs (`setup-go` with `go-version-file: go.mod`). Builds
   are reproducible (`-trimpath`, `mod_timestamp`, no build date, user Go
   settings ignored), so the binary inside each released archive must be
   byte-identical to the local one. Archives are compared through their
   binaries, not as tarballs.
5. **Confirmation**: all hashes are printed and you must type `yes`. There
   is no flag to skip this.
6. **Sign**: `minisign -S -s <key> -x checksums.txt.minisig` signs
   `checksums.txt` with the trusted comment `oc-profiles v0.3.1` (exactly;
   the updater rejects any other comment). `-x` is always explicit because
   minisign 2 would name an SLH-DSA signature `checksums.txt.minisig2`,
   while the updater downloads `checksums.txt.minisig`; the legacy format
   (`-l`) is never used.
   minisign prompts for the key password itself; the script never reads,
   prints or accepts it. The signature is verified locally and uploaded
   with `gh release upload --clobber`.
7. **Re-verify**: `checksums.txt` and `checksums.txt.minisig` are downloaded
   again and verified with `minisign -V` against the tag's
   `internal/update/minisign.pub` (the key those binaries embed), including
   the trusted comment; all four archives are downloaded again and checked
   against that `checksums.txt` right before publishing.
8. **Publish**: only now is the draft published (`gh release edit
   --draft=false --latest`; pre-releases are marked as such instead).

The key path defaults to `~/.minisign/oc-profiles.key`; override it with
`OC_PROFILES_MINISIGN_KEY` (a path, never the password). If the script
stops, nothing is published: fix the cause and run it again.

### Key backup

Back up `~/.minisign/oc-profiles.key` **and** its password, separately and
offline: for example the key file on two encrypted USB drives kept in
different places and the password in a password manager. Check the backup
once by verifying a test signature made with the restored key against
`internal/update/minisign.pub`.

### Key loss or rotation

Only one public key is embedded in each binary, so:

- **Lost key or password**: existing binaries can never verify a new
  release. Generate a new pair, commit the new `minisign.pub`, cut a release
  and tell users to **reinstall manually once** (download and verify as in
  the README, or `go install`); from then on `update` works again.
- **Compromised key**: same as above, and announce it, because an attacker
  could sign releases that existing binaries would accept. Delete or
  re-sign any affected releases.
- **Planned rotation**: also requires every user to reinstall manually
  once. Prefer keeping the key safe over rotating it.

Future work (not implemented):

- Embed several trusted keys (current and next), so a planned rotation
  ships the next key in advance and needs no manual reinstall.
- A minimum-version floor in the trusted comment, so a signed release can
  refuse to be installed over versions it must not replace (for example
  after a key compromise).

## Contributing

1. Open an issue describing the problem or feature first.
2. Branch from `main`, keep changes focused, add tests.
3. Make sure the CI commands above pass.
4. Open a pull request with a Conventional Commit title.

Portions of the TUI and the name rules are adapted from gentle-ai (MIT); keep
`NOTICE` up to date when adapting more code.
