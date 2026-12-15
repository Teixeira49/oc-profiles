# oc-profiles — agent rules

## Release after every merge to main (MANDATORY)

Every pull request merged into `main` ends with a **signed** release. A merge
is not finished, and the task must not be reported as done, until one of these
is true:

- the new release is published, signed, and independently verified; or
- the maintainer explicitly says, in their own words, to skip or postpone the
  release for that merge. Record what was postponed in the final message.

Right after the merge, the agent:

1. Proposes the next version (semver: `fix` → patch, `feat` → minor) and asks
   the maintainer to confirm it.
2. Tags `vX.Y.Z` on the updated `main` (annotated tag) and pushes it. Then it
   waits for the Release workflow to publish the **draft**.
3. Dry-runs `scripts/sign-release.sh` up to (not including) the confirmation
   prompt. It uses a truncated copy in the scratchpad that cannot sign, upload
   or publish. Then it reports the expected `checksums.txt` sha256.
4. **Stops and tells the maintainer to sign.** The maintainer runs this in
   their own terminal, never through the agent:

   ```
   cd ~/Desarrollo/oc-profiles && git checkout main && git pull
   git status                      # must be clean (move untracked files aside)
   make sign-release VERSION=vX.Y.Z
   ```

   The maintainer checks that the `checksums.txt` hash matches the one from
   step 3, types `yes`, and enters the key password.
5. After the maintainer confirms, verifies the release independently. It
   downloads the release into an empty scratch directory and checks:
   - `minisign -V` with `internal/update/minisign.pub` from the tag prints
     `Trusted comment: oc-profiles vX.Y.Z`;
   - `shasum -a 256 -c checksums.txt` passes for every archive;
   - the release is no longer a draft and is marked Latest.
6. Commits `docs: point install examples at the published vX.Y.Z release`
   directly on `main`.

## Signing key boundary (never cross)

- The private key `~/.minisign/oc-profiles.key` and its password never pass
  through the agent. Do not read, copy, print, move or pass the key, and do
  not run `minisign -S` or `make sign-release` on the maintainer's behalf,
  including via `!` commands.
- Never publish (un-draft) a release by any other means. An unsigned draft
  stays a draft.
- If signing fails, fix the cause through a PR. Never weaken the checks in
  `scripts/sign-release.sh`. Never re-tag a version that was ever pushed;
  delete the unpublished draft and tag, and bump the patch version instead.

## Conventions

- Feature and fix work goes through a branch and a PR, merged with rebase.
  Use conventional commits with no AI attribution lines.
- The GoReleaser version must match the one pinned in
  `.github/workflows/release.yml`.
