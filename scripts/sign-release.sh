#!/usr/bin/env bash
# Verify, sign and publish a draft release. Run it on the maintainer's
# machine after the Release workflow for the tag has created the draft. See
# docs/development.md, "Signing a release".
#
# Usage: scripts/sign-release.sh vX.Y.Z [EXPECTED_COMMIT]
#
# Without EXPECTED_COMMIT the checkout must be clean with HEAD at the tag.
# With it, the tag must point at that commit (any form `git rev-parse`
# accepts, ideally a full hash you got from a trusted source). Only pass a
# commit you have reviewed: the rebuild runs its GoReleaser hooks and code
# on this machine.
#
# Env: OC_PROFILES_MINISIGN_KEY  path of the secret key file
#                                (default ~/.minisign/oc-profiles.key)
#
# The script never reads, prints or accepts the key's password: minisign
# prompts for it on the terminal. There is deliberately no flag to skip the
# confirmation.
#
# Steps, each of which stops the script on failure:
#   1. origin is github.com/Teixeira49/oc-profiles, and the tag exists
#      locally and on origin at the expected commit;
#   2. the release is a draft with exactly the four archives (each holding
#      only the binary, LICENSE, NOTICE and README.md as regular files) and
#      checksums.txt (a checksums.txt.minisig left by an earlier, interrupted
#      run is tolerated while the release is still a draft: it is replaced);
#   3. every archive matches checksums.txt;
#   4. the Go toolchain of the binaries matches the tag's go.mod (which the
#      Release workflow installs), the tag is rebuilt from a fresh clone with
#      the same GoReleaser and Go toolchain, and each released binary must be
#      byte-identical to the local build;
#   5. all hashes are shown and you must type "yes";
#   6. checksums.txt is signed with the trusted comment "oc-profiles vX.Y.Z",
#      verified locally and uploaded;
#   7. the uploaded signature is downloaded again and verified against the
#      downloaded checksums.txt with the tag's internal/update/minisign.pub,
#      and every archive is downloaded again and checked against it;
#   8. only then is the release published (un-drafted).
set -euo pipefail

repo="Teixeira49/oc-profiles"
binary="oc-profiles"
platforms=(darwin_amd64 darwin_arm64 linux_amd64 linux_arm64)
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
key="${OC_PROFILES_MINISIGN_KEY:-$HOME/.minisign/oc-profiles.key}"

die() {
  echo "sign-release: error: $*" >&2
  exit 1
}
step() { printf '\n==> %s\n' "$*"; }

# sha256 FILE prints the file's hex sha256 (macOS shasum or GNU sha256sum).
sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | cut -d' ' -f1
  else
    shasum -a 256 "$1" | cut -d' ' -f1
  fi
}

# --- arguments and tools ------------------------------------------------------

[ $# -ge 1 ] && [ $# -le 2 ] || die "usage: $0 vX.Y.Z [EXPECTED_COMMIT]"
version="$1"
expected_arg="${2:-}"
# Same grammar as ParseVersion/releaseVersion in internal/update/version.go
# and update.go: semver without leading zeros, numeric pre-release
# identifiers without leading zeros, and no build metadata.
num='(0|[1-9][0-9]*)'
pre_id='(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)'
version_re="^v$num\.$num\.$num(-$pre_id(\.$pre_id)*)?\$"
[[ "$version" =~ $version_re ]] || die "version must look like vX.Y.Z[-PRE] (got '$version')"
plain="${version#v}"
comment="oc-profiles $version"

for tool in git gh go goreleaser minisign tar; do
  command -v "$tool" >/dev/null 2>&1 || die "$tool is not installed"
done
command -v sha256sum >/dev/null 2>&1 || command -v shasum >/dev/null 2>&1 || die "neither sha256sum nor shasum is installed"
[ -f "$key" ] || die "secret key not found: $key (set OC_PROFILES_MINISIGN_KEY to its path)"
[ -r /dev/tty ] || die "a terminal is required (confirmation and the minisign password prompt)"

work="$(mktemp -d "${TMPDIR:-/tmp}/oc-profiles-sign.XXXXXX")"
cleanup() { rm -rf "$work"; }
# EXIT covers normal ends and `die`; the signal traps exit (running the EXIT
# trap) instead of letting the script carry on after the handler.
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
mkdir -p "$work/release" "$work/extract" "$work/sign" "$work/verify"

cd "$root"

# --- 1. tag and commit ---------------------------------------------------------

step "Checking origin"
origin_url="$(git remote get-url origin)" || die "no remote named origin"
origin_lc="$(tr '[:upper:]' '[:lower:]' <<<"$origin_url")"
repo_lc="$(tr '[:upper:]' '[:lower:]' <<<"$repo")"
case "$origin_lc" in
  "https://github.com/$repo_lc" | "https://github.com/$repo_lc.git" | \
    "git@github.com:$repo_lc" | "git@github.com:$repo_lc.git" | \
    "ssh://git@github.com/$repo_lc" | "ssh://git@github.com/$repo_lc.git") ;;
  *) die "origin is $origin_url, not github.com/$repo" ;;
esac
echo "origin: $origin_url"

step "Checking tag $version"
tag_commit="$(git rev-parse -q --verify "refs/tags/$version^{commit}")" \
  || die "tag $version does not exist locally (git fetch --tags origin)"
# Ask for the peeled ref explicitly: an exact pattern alone never returns the "^{}" line.
remote_tags="$(git ls-remote --tags origin "refs/tags/$version" "refs/tags/$version^{}")" \
  || die "cannot list the tags on origin"
# An annotated tag's commit is on its peeled "^{}" line; a lightweight tag has only one line.
remote_commit="$(awk -v t="refs/tags/$version^{}" '$2 == t { print $1 }' <<<"$remote_tags")"
[ -n "$remote_commit" ] || remote_commit="$(awk -v t="refs/tags/$version" '$2 == t { print $1 }' <<<"$remote_tags")"
[ -n "$remote_commit" ] || die "tag $version does not exist on origin"
[ "$remote_commit" = "$tag_commit" ] || die "tag $version is $tag_commit locally but $remote_commit on origin"

echo "Tag commit: $tag_commit"
echo "            $(git log -1 --oneline "$tag_commit")"
if [ -n "$expected_arg" ]; then
  expected="$(git rev-parse -q --verify "$expected_arg^{commit}")" || die "EXPECTED_COMMIT '$expected_arg' is not a commit"
  [ "$expected" = "$tag_commit" ] || die "tag $version points to $tag_commit, not the expected $expected"
  echo "Matches EXPECTED_COMMIT."
else
  [ -z "$(git status --porcelain)" ] || die "the checkout is not clean; commit or stash, or pass EXPECTED_COMMIT"
  head="$(git rev-parse HEAD)"
  echo "HEAD:       $head"
  echo "            $(git log -1 --oneline HEAD)"
  [ "$head" = "$tag_commit" ] || die "HEAD is not at $version; check out the tag or pass EXPECTED_COMMIT"
fi

# The binaries embed the public key of the tagged commit: verify with that one.
pubkey="$work/minisign.pub"
git show "$tag_commit:internal/update/minisign.pub" >"$pubkey"
if grep -q PLACEHOLDER "$pubkey"; then
  die "internal/update/minisign.pub at $version is the placeholder; those binaries cannot verify any signature"
fi
# Same check as the Release workflow: an "untrusted comment:" line and a key
# line of 56 base64 characters (2 algorithm bytes + 8-byte id + 32-byte key),
# starting with "RW" for Ed25519 or "U0" for SLH-DSA (the minisign 2 default).
if [ "$(grep -c . "$pubkey")" -ne 2 ] \
  || ! sed -n 1p "$pubkey" | grep -q '^untrusted comment: ' \
  || ! sed -n 2p "$pubkey" | grep -Eq '^(RW|U0)[A-Za-z0-9+/]{54}$'; then
  die "internal/update/minisign.pub at $version is not a valid minisign public key"
fi

# --- 2. release assets ----------------------------------------------------------

step "Checking the draft release"
is_draft="$(gh release view "$version" --repo "$repo" --json isDraft --jq .isDraft)" \
  || die "no release $version on GitHub (has the Release workflow finished?)"
[ "$is_draft" = "true" ] || die "release $version is already published; only drafts are signed (see docs/development.md)"

expected_assets=(checksums.txt)
for p in "${platforms[@]}"; do
  expected_assets+=("${binary}_${plain}_${p}.tar.gz")
done
asset_names="$(gh release view "$version" --repo "$repo" --json assets --jq '.assets[].name')" \
  || die "cannot list the assets of release $version"
stale_signature=0
while IFS= read -r name; do
  [ -n "$name" ] || continue
  if [ "$name" = "checksums.txt.minisig" ]; then
    stale_signature=1
    continue
  fi
  found=0
  for want in "${expected_assets[@]}"; do
    [ "$name" = "$want" ] && found=1
  done
  [ "$found" = 1 ] || die "unexpected asset on release $version: $name"
done <<<"$asset_names"
[ "$stale_signature" = 0 ] || echo "Note: an earlier run left checksums.txt.minisig; it will be replaced."

gh release download "$version" --repo "$repo" --dir "$work/release" \
  --pattern checksums.txt --pattern "${binary}_${plain}_*.tar.gz"
for want in "${expected_assets[@]}"; do
  [ -f "$work/release/$want" ] || die "release $version has no $want"
done
[ "$(find "$work/release" -type f | wc -l | tr -d ' ')" = "${#expected_assets[@]}" ] \
  || die "downloaded files differ from the expected assets"

# --- 3. checksums -----------------------------------------------------------------

step "Checking archives against checksums.txt"
sums="$work/release/checksums.txt"
[ "$(grep -c . "$sums")" = "${#platforms[@]}" ] || die "checksums.txt must list exactly ${#platforms[@]} archives"
for p in "${platforms[@]}"; do
  archive="${binary}_${plain}_${p}.tar.gz"
  listed="$(awk -v n="$archive" '$2 == n { print $1 }' "$sums")"
  [[ "$listed" =~ ^[0-9a-f]{64}$ ]] || die "checksums.txt has no single valid entry for $archive"
  actual="$(sha256 "$work/release/$archive")"
  [ "$actual" = "$listed" ] || die "$archive: sha256 $actual does not match checksums.txt ($listed)"
done
echo "All archives match checksums.txt."

# --- 4. reproducible build ------------------------------------------------------------

step "Extracting the released binaries"
# The archive members .goreleaser.yaml (archives.files) puts next to the binary.
expected_members="$(printf '%s\n' "$binary" LICENSE NOTICE README.md | LC_ALL=C sort)"
go_version=""
for p in "${platforms[@]}"; do
  archive="$work/release/${binary}_${plain}_${p}.tar.gz"
  members="$(tar -tzf "$archive" | LC_ALL=C sort)" || die "$archive is not a readable tar.gz"
  [ "$members" = "$expected_members" ] \
    || die "$archive members are not exactly: $(tr '\n' ' ' <<<"$expected_members")(found: $(tr '\n' ' ' <<<"$members"))"
  listing="$(tar -tvzf "$archive")" || die "$archive is not a readable tar.gz"
  while IFS= read -r line; do
    [ "${line:0:1}" = "-" ] || die "$archive has a member that is not a regular file: $line"
    case "$line" in *" link to "* | *" -> "*) die "$archive has a link: $line" ;; esac
  done <<<"$listing"
  mkdir "$work/extract/$p"
  tar -xzf "$archive" -C "$work/extract/$p" "$binary"
  bin="$work/extract/$p/$binary"
  [ -f "$bin" ] && [ ! -L "$bin" ] || die "$archive: $binary is not a regular file"

  info="$(go version -m "$bin")" || die "$p: cannot read Go build information"
  v="$(head -n1 <<<"$info" | awk '{ print $NF }')"
  [[ "$v" =~ ^go[0-9]+\.[0-9]+(\.[0-9]+)?$ ]] || die "$p: unexpected Go version '$v'"
  [ -z "$go_version" ] || [ "$go_version" = "$v" ] || die "$p was built with $v, the others with $go_version"
  go_version="$v"
  revision="$(awk '$1 == "build" && $2 ~ /^vcs.revision=/ { sub(/^vcs.revision=/, "", $2); print $2 }' <<<"$info")"
  [ -z "$revision" ] || [ "$revision" = "$tag_commit" ] || die "$p was built from $revision, not $tag_commit"
  if grep -q 'vcs.modified=true' <<<"$info"; then
    die "$p was built from a modified checkout"
  fi
done
echo "Released binaries were built with $go_version."

# The Release workflow installs Go from go.mod (setup-go go-version-file);
# the binaries must agree with what the tag's go.mod asks for.
git show "$tag_commit:.github/workflows/release.yml" | grep -Eq '^ *go-version-file: *go\.mod *$' \
  || die "the Release workflow at $version does not take its Go version from go.mod"
gomod="$(git show "$tag_commit:go.mod")"
want_go="$(awk '$1 == "toolchain" { print $2 }' <<<"$gomod")"
[ -n "$want_go" ] || want_go="go$(awk '$1 == "go" { print $2 }' <<<"$gomod")"
[[ "$want_go" =~ ^go[0-9]+\.[0-9]+\.[0-9]+$ ]] \
  || die "go.mod at $version must pin an exact Go version (go or toolchain directive), found '$want_go'"
[ "$want_go" = "$go_version" ] || die "go.mod at $version asks for $want_go but the released binaries were built with $go_version"

pinned="$(git show "$tag_commit:.github/workflows/release.yml" | sed -n 's/^ *version: v\([0-9][0-9.]*\) *#.*GoReleaser.*/\1/p')"
[ -n "$pinned" ] || die "cannot find the pinned GoReleaser version in .github/workflows/release.yml"
local_goreleaser="$(goreleaser --version 2>/dev/null | awk '/^GitVersion:/ { print $2 }' || true)"
local_goreleaser="${local_goreleaser#v}" # GoReleaser prints "v2.20.3"; the pin is compared without the "v"
[ "$local_goreleaser" = "$pinned" ] || die "GoReleaser $pinned is required (the Release workflow's version), found '${local_goreleaser:-unknown}'"

step "Rebuilding $version from a clean clone (GoReleaser $pinned, $go_version)"
git clone --quiet --no-local "$root" "$work/src"
git -C "$work/src" -c advice.detachedHead=false checkout --quiet "refs/tags/$version"
[ "$(git -C "$work/src" rev-parse HEAD)" = "$tag_commit" ] || die "the clone is not at $tag_commit"
(
  cd "$work/src"
  # No user Go settings may leak into the build: they could change the output.
  env -u GOFLAGS -u GOAMD64 -u GOARM64 -u GOEXPERIMENT GOENV=off GOWORK=off GOTOOLCHAIN="$go_version" \
    goreleaser build --clean
) || die "local GoReleaser build failed"

step "Comparing released and locally built binaries"
mismatch=0
report=""
for p in "${platforms[@]}"; do
  os="${p%_*}"
  arch="${p#*_}"
  matches="$(find "$work/src/dist" -type f -name "$binary" -path "*_${os}_${arch}*")"
  [ "$(grep -c . <<<"$matches")" = 1 ] || die "cannot find a single local build for $p in dist/"
  released="$(sha256 "$work/extract/$p/$binary")"
  rebuilt="$(sha256 "$matches")"
  status="identical"
  if [ "$released" != "$rebuilt" ]; then
    status="MISMATCH"
    mismatch=1
  fi
  report+="$(printf '%-13s released %s\n%-13s local    %s  %s' "$p" "$released" "" "$rebuilt" "$status")"$'\n'
done
printf '%s' "$report"
[ "$mismatch" = 0 ] || die "the released binaries are not the ones the tag builds; do NOT sign this release"

# --- 5. confirmation -----------------------------------------------------------------

step "Summary"
echo "Release:        $version (draft)"
echo "Tag commit:     $tag_commit"
echo "Go toolchain:   $go_version"
echo "checksums.txt:  $(sha256 "$sums")"
sed 's/^/                /' "$sums"
echo "Trusted comment: $comment"
echo
printf 'Type "yes" to sign checksums.txt for %s: ' "$version" >/dev/tty
read -r answer </dev/tty || die "no answer; nothing signed"
[ "$answer" = "yes" ] || die "not confirmed; nothing signed"

# --- 6. sign -----------------------------------------------------------------------------

step "Signing (minisign asks for the key password)"
signature="$work/sign/checksums.txt.minisig"
# -x is explicit: minisign 2 would otherwise write <file>.minisig2 for an
# SLH-DSA key, but the updater downloads checksums.txt.minisig. No -l: the
# legacy (non-prehashed Ed25519) format is never produced.
minisign -S -s "$key" -m "$sums" -x "$signature" -t "$comment"
minisign -V -p "$pubkey" -m "$sums" -x "$signature" >/dev/null \
  || die "the new signature does not verify with the tag's public key (wrong secret key?)"
grep -qxF "trusted comment: $comment" "$signature" || die "unexpected trusted comment in the signature"
# Second line: "RU" = prehashed Ed25519 ("ED"), "U0" = SLH-DSA ("SL");
# "RW" would be the legacy format.
sed -n 2p "$signature" | grep -Eq '^(RU|U0)' || die "unexpected signature format (legacy or unknown algorithm)"

step "Uploading checksums.txt.minisig"
gh release upload "$version" --repo "$repo" --clobber "$signature"

# --- 7. re-verify what GitHub serves ---------------------------------------------------

step "Verifying the uploaded signature"
gh release download "$version" --repo "$repo" --dir "$work/verify" \
  --pattern checksums.txt --pattern checksums.txt.minisig
[ "$(sha256 "$work/verify/checksums.txt")" = "$(sha256 "$sums")" ] || die "checksums.txt changed on GitHub while signing"
minisign -V -p "$pubkey" -m "$work/verify/checksums.txt" -x "$work/verify/checksums.txt.minisig" \
  || die "the uploaded signature does not verify"
grep -qxF "trusted comment: $comment" "$work/verify/checksums.txt.minisig" \
  || die "the uploaded signature has an unexpected trusted comment"

# The archives users will download must still be the ones verified above.
mkdir "$work/verify/archives"
gh release download "$version" --repo "$repo" --dir "$work/verify/archives" --pattern "${binary}_${plain}_*.tar.gz"
[ "$(find "$work/verify/archives" -type f | wc -l | tr -d ' ')" = "${#platforms[@]}" ] \
  || die "the release no longer has exactly ${#platforms[@]} archives"
for p in "${platforms[@]}"; do
  archive="${binary}_${plain}_${p}.tar.gz"
  listed="$(awk -v n="$archive" '$2 == n { print $1 }' "$work/verify/checksums.txt")"
  [ -f "$work/verify/archives/$archive" ] || die "the release no longer has $archive"
  [ "$(sha256 "$work/verify/archives/$archive")" = "$listed" ] || die "$archive changed on GitHub after verification"
done
echo "Signature, trusted comment and all archives verified."

# --- 8. publish ---------------------------------------------------------------------------

step "Publishing $version"
if [[ "$version" == *-* ]]; then
  gh release edit "$version" --repo "$repo" --draft=false --prerelease --latest=false
else
  gh release edit "$version" --repo "$repo" --draft=false --latest
fi
[ "$(gh release view "$version" --repo "$repo" --json isDraft --jq .isDraft)" = "false" ] \
  || die "release $version is still a draft"
echo "Signed and published $version: https://github.com/$repo/releases/tag/$version"
