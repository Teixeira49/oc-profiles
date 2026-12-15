// Package update implements the signed self-update of release binaries.
//
// Trust does not come from GitHub: anyone able to publish a release could
// also publish a matching checksums.txt. The maintainer signs checksums.txt
// offline with minisign, using a key that never touches GitHub, and the
// public key is embedded in this package. The updater verifies that
// signature, requires its trusted comment to name the exact target version
// (so an old signed checksums.txt cannot be replayed), checks the archive's
// sha256 against the verified checksums.txt, smoke-tests the new binary and
// only then swaps it in. Any unexpected condition fails closed and leaves the
// running binary untouched.
//
// Nothing here runs unless the user asks: there are no startup checks and no
// telemetry.
package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"aead.dev/minisign"
)

const (
	// Repo is the GitHub repository releases are published to.
	Repo = "Teixeira49/oc-profiles"
	// ReleasesURL is where users can download a release manually.
	ReleasesURL = "https://github.com/" + Repo + "/releases"
	// GoInstallCommand updates a binary built from source.
	GoInstallCommand = "go install github.com/Teixeira49/oc-profiles/cmd/oc-profiles@latest"
	// InstallMethodRelease is stamped into release binaries by GoReleaser
	// (-X main.installMethod=release).
	InstallMethodRelease = "release"

	defaultAPIBase = "https://api.github.com/repos/" + Repo
	binaryName     = "oc-profiles"
	checksumsName  = "checksums.txt"
	signatureName  = checksumsName + ".minisig"
	githubJSON     = "application/vnd.github+json"

	// Temp files are created next to the binary with these prefixes, so an
	// interrupted update's leftovers can be recognised and swept.
	updateTempPrefix = ".oc-profiles-update-"
	writeCheckPrefix = ".oc-profiles-write-check-"
)

// Size limits. Tests shrink the archive and binary limits through the
// Client fields.
const (
	maxAPIResponse = 1 << 20  // release metadata JSON
	maxChecksums   = 64 << 10 // checksums.txt
	// maxSignature fits checksums.txt.minisig for both key types: about
	// 300 bytes for Ed25519, about 10.6 KB for SLH-DSA-SHA2-128s (a
	// 7856-byte signature, base64-encoded, plus comments).
	maxSignature = 16 << 10
	maxArchive   = 50 << 20 // tar.gz download
	maxBinary    = 2 * maxArchive
	// maxDecompressedFactor bounds all archive members together, relative
	// to the binary size limit: room for LICENSE, NOTICE and README.md while
	// still stopping a decompression bomb.
	maxDecompressedFactor = 4
	maxArchiveEntries     = 256
	maxSmokeOutput        = 4 << 10 // bytes of `--version` output kept
	maxRedirects          = 10
	maxURLInMessage       = 120 // characters of a URL quoted in an error
	maxVersionDisplay     = 80  // characters of smoke-test output quoted in an error
)

// Timeouts. The stall timeout is a Client field so tests can shrink it.
const (
	checkTimeout          = 15 * time.Second // whole release lookup
	installTimeout        = 10 * time.Minute // whole download, verification and swap
	smokeTimeout          = 10 * time.Second // `<new binary> --version`
	tlsHandshakeTimeout   = 10 * time.Second
	responseHeaderTimeout = 30 * time.Second // request sent → response headers
	stallTimeout          = 30 * time.Second // longest gap without receiving data
	smokeWaitDelay        = 2 * time.Second  // after the smoke test is killed, before its pipes are closed
	smokeAttempts         = 5
	smokeRetryDelay       = 50 * time.Millisecond
	staleTempAge          = time.Hour // leftover temp files older than this are swept
)

// defaultBinaryMode is used for the new binary when the mode of the
// installed one cannot be read.
const defaultBinaryMode fs.FileMode = 0o755

// publicKey is the release signing key (a minisign .pub file). Until the
// maintainer commits the real key it holds a placeholder, and every update
// is refused with ErrNoSigningKey.
//
//go:embed minisign.pub
var publicKey []byte

// Errors callers can test with errors.Is. Their messages already include
// the suggested manual action.
var (
	ErrNotReleaseBuild = errors.New("this oc-profiles was not installed from a release archive, so it cannot update itself; update it with `" + GoInstallCommand + "`")
	ErrNoSigningKey    = errors.New("this build has no release signing key")
	ErrUnsigned        = errors.New("release is not signed")
	ErrVerification    = errors.New("release verification failed")
	ErrNotWritable     = errors.New("cannot write to the directory of the oc-profiles binary")
	ErrNoUpdate        = errors.New("no update to install")
	ErrUnsupported     = errors.New("unsupported platform")
	ErrNotFound        = errors.New("release not found")
)

// Plan describes a release found by Check.
type Plan struct {
	Current    string // installed version, without "v"
	Target     string // release version, without "v"
	ReleaseURL string // human-readable release page
	Available  bool   // Target is newer than Current
	Explicit   bool   // the user asked for this exact version
	Notice     string // downgrade / reinstall notice for explicit versions
	// DevBuild is set when Current is not a release version: nothing is
	// compared, NeedsInstall is false, and Install refuses it through
	// Supported (which requires a release version).
	DevBuild bool

	assets map[string]string // asset name -> download URL
}

// NeedsInstall reports whether Install would do anything: a newer release,
// or any explicitly requested version, never for a development build.
func (p Plan) NeedsInstall() bool { return !p.DevBuild && (p.Available || p.Explicit) }

// Result describes a completed update.
type Result struct {
	From, To string
	Path     string // updated executable
	OldPath  string // previous binary, kept as <Path>.old ("" if it could not be kept)
	Warning  string // non-fatal problem after the swap
}

// Updater is what the CLI and the TUI need from the self-updater. *Client
// implements it; tests inject fakes.
type Updater interface {
	// Supported reports whether this binary may update itself at all.
	Supported() error
	// Preflight runs Supported and checks the binary's directory is writable.
	Preflight() error
	// Check looks up the latest release, or an explicit version.
	Check(ctx context.Context, version string) (Plan, error)
	// Install downloads, verifies and installs the release in plan.
	Install(ctx context.Context, plan Plan) (Result, error)
}

var _ Updater = (*Client)(nil)

// Client checks for and installs signed releases from GitHub.
type Client struct {
	current       string
	installMethod string

	// Seams for tests; production values are set by New and are not
	// configurable from the environment or flags.
	client       *http.Client
	policy       urlPolicy
	apiBase      string
	publicKey    []byte
	executable   func() (string, error)
	goos, goarch string
	maxArchive   int64
	maxBinary    int64
	stallTimeout time.Duration
}

// New returns an updater for the running binary. installMethod is the
// value stamped at build time (InstallMethodRelease for release archives).
func New(currentVersion, installMethod string) *Client {
	u := &Client{
		current:       currentVersion,
		installMethod: installMethod,
		policy:        githubPolicy,
		apiBase:       defaultAPIBase,
		publicKey:     publicKey,
		executable:    os.Executable,
		goos:          runtime.GOOS,
		goarch:        runtime.GOARCH,
		maxArchive:    maxArchive,
		maxBinary:     maxBinary,
		stallTimeout:  stallTimeout,
	}
	u.client = &http.Client{Transport: newTransport(), CheckRedirect: u.checkRedirect}
	return u
}

// Supported reports whether this binary may update itself at all (release
// build with a signing key). It touches neither the network nor the disk.
func (u *Client) Supported() error {
	if u.installMethod != InstallMethodRelease {
		return ErrNotReleaseBuild
	}
	if _, err := parsePublicKey(u.publicKey); err != nil {
		return err
	}
	if _, err := ParseVersion(u.current); err != nil {
		return fmt.Errorf("installed version %q is not a release version; update manually from %s", u.current, ReleasesURL)
	}
	if _, err := u.assetName(u.current); err != nil {
		return err
	}
	return nil
}

// Preflight runs Supported and checks that the binary's directory is
// writable, before anything is downloaded.
func (u *Client) Preflight() error {
	if err := u.Supported(); err != nil {
		return err
	}
	_, err := u.target()
	return err
}

// target resolves the running executable (symlinks followed) and checks
// that its directory accepts new files.
func (u *Client) target() (string, error) {
	exe, err := u.executable()
	if err != nil {
		return "", fmt.Errorf("cannot locate the running binary: %w", err)
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return "", fmt.Errorf("cannot resolve the running binary: %w", err)
	}
	info, err := os.Stat(exe)
	if err != nil {
		return "", fmt.Errorf("cannot stat the running binary: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", exe)
	}
	dir := filepath.Dir(exe)
	probe, err := os.CreateTemp(dir, writeCheckPrefix+"*")
	if err != nil {
		return "", fmt.Errorf("%w %s (%v); fix its permissions or download the release manually from %s", ErrNotWritable, dir, err, ReleasesURL)
	}
	probe.Close()
	os.Remove(probe.Name())
	return exe, nil
}

func (u *Client) assetName(version string) (string, error) {
	switch u.goos + "/" + u.goarch {
	case "darwin/amd64", "darwin/arm64", "linux/amd64", "linux/arm64":
	default:
		return "", fmt.Errorf("%w %s/%s: releases are built for darwin and linux on amd64 and arm64", ErrUnsupported, u.goos, u.goarch)
	}
	return fmt.Sprintf("%s_%s_%s_%s.tar.gz", binaryName, version, u.goos, u.goarch), nil
}

// releaseJSON is the subset of the GitHub release API used here.
type releaseJSON struct {
	TagName string `json:"tag_name"`
	Draft   bool   `json:"draft"`
	Assets  []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
	} `json:"assets"`
}

// Check looks up the latest release, or the release for an explicit
// version ("" = latest). It downloads release metadata only.
//
// A binary whose version is not a release version (a development build)
// still gets the release information, with DevBuild set; such a plan never
// needs an install, and Install refuses it through Supported.
func (u *Client) Check(ctx context.Context, version string) (Plan, error) {
	var want *Version
	if version != "" {
		v, err := releaseVersion(version)
		if err != nil {
			return Plan{}, err
		}
		want = &v
	}
	rel, err := u.fetchRelease(ctx, want)
	if err != nil {
		return Plan{}, err
	}
	return u.buildPlan(rel, want)
}

// releaseVersion parses a version that names a release: build metadata
// ("+...") is valid semver but never part of a release tag.
func releaseVersion(s string) (Version, error) {
	v, err := ParseVersion(s)
	if err != nil {
		return Version{}, err
	}
	if v.Build != "" {
		return Version{}, fmt.Errorf("version %q has build metadata; release versions never do", s)
	}
	return v, nil
}

// fetchRelease downloads the metadata of the latest release, or of want.
func (u *Client) fetchRelease(ctx context.Context, want *Version) (releaseJSON, error) {
	endpoint := u.apiBase + "/releases/latest"
	if want != nil {
		endpoint = u.apiBase + "/releases/tags/" + want.Tag()
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	data, err := u.get(ctx, endpoint, githubJSON, maxAPIResponse)
	if errors.Is(err, ErrNotFound) && want != nil {
		return releaseJSON{}, fmt.Errorf("%w: no release %s (see %s)", ErrNotFound, want.Tag(), ReleasesURL)
	}
	if err != nil {
		return releaseJSON{}, fmt.Errorf("checking for updates: %w", err)
	}
	var rel releaseJSON
	if err := json.Unmarshal(data, &rel); err != nil {
		return releaseJSON{}, fmt.Errorf("checking for updates: malformed release metadata: %w", err)
	}
	return rel, nil
}

// buildPlan validates release metadata and compares it with the installed
// version.
func (u *Client) buildPlan(rel releaseJSON, want *Version) (Plan, error) {
	if rel.Draft {
		return Plan{}, fmt.Errorf("release %s is a draft", rel.TagName)
	}
	if !strings.HasPrefix(rel.TagName, "v") {
		return Plan{}, fmt.Errorf("release tag %q is not a version", rel.TagName)
	}
	got, err := releaseVersion(rel.TagName)
	if err != nil {
		return Plan{}, fmt.Errorf("release tag: %w", err)
	}
	if want != nil && got.Compare(*want) != 0 {
		return Plan{}, fmt.Errorf("asked for %s but GitHub returned release %s", want.Tag(), rel.TagName)
	}
	p := Plan{
		Current:    u.current,
		Target:     got.String(),
		ReleaseURL: ReleasesURL + "/tag/" + got.Tag(),
		Explicit:   want != nil,
		assets:     map[string]string{},
	}
	if cur, err := ParseVersion(u.current); err != nil {
		p.DevBuild = true
	} else {
		p.Current = cur.String()
		p.Available = got.Compare(cur) > 0
		if p.Explicit {
			p.Notice = explicitNotice(got, cur)
		}
	}
	for _, a := range rel.Assets {
		if _, dup := p.assets[a.Name]; dup {
			return Plan{}, fmt.Errorf("release %s lists asset %s twice", rel.TagName, a.Name)
		}
		p.assets[a.Name] = a.URL
	}
	return p, nil
}

// explicitNotice warns when an explicitly requested release is not newer
// than the installed one.
func explicitNotice(target, current Version) string {
	switch c := target.Compare(current); {
	case c == 0:
		return fmt.Sprintf("%s is already installed; it will be reinstalled.", current.Tag())
	case c < 0:
		return fmt.Sprintf("%s is older than the installed %s; this is a downgrade.", target.Tag(), current.Tag())
	}
	return ""
}

// releaseAssets are the download URLs Install needs.
type releaseAssets struct {
	archiveName, archiveURL, sumsURL, sigURL string
}

// Install downloads, verifies and installs the release in p. The running
// binary is replaced only after every check passed, in this order:
// signature of checksums.txt → checksum line of the archive → archive
// sha256 → safe extraction → smoke test → atomic swap. The previous binary
// is kept as <binary>.old.
func (u *Client) Install(ctx context.Context, p Plan) (Result, error) {
	if !p.NeedsInstall() {
		return Result{}, fmt.Errorf("%w: %s is not newer than the installed %s", ErrNoUpdate, DisplayVersion(p.Target), DisplayVersion(p.Current))
	}
	if err := u.Supported(); err != nil {
		return Result{}, err
	}
	pk, err := parsePublicKey(u.publicKey)
	if err != nil {
		return Result{}, err
	}
	target, err := releaseVersion(p.Target)
	if err != nil {
		return Result{}, err
	}
	exe, err := u.target()
	if err != nil {
		return Result{}, err
	}
	sweepStaleTemps(exe, time.Now())
	assets, err := u.resolveAssets(p, target)
	if err != nil {
		return Result{}, err
	}

	ctx, cancel := context.WithTimeout(ctx, installTimeout)
	defer cancel()
	// Signature, checksum line and archive sha256.
	archive, err := u.fetchVerified(ctx, pk, target, assets, p.ReleaseURL)
	if err != nil {
		return Result{}, cancelled(ctx, err)
	}
	// Safe extraction next to the binary.
	tmp, err := u.stage(archive, filepath.Dir(exe), binaryMode(exe))
	if err != nil {
		return Result{}, err
	}
	defer removeIfExists(tmp) // no-op once renamed into place
	// Smoke test.
	if err := smokeTest(ctx, tmp, target.String()); err != nil {
		return Result{}, cancelled(ctx, err)
	}
	// Last chance to cancel: the swap below is never interrupted.
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	return swap(exe, tmp, p)
}

// cancelled reports a failure caused by cancelling ctx as a cancellation,
// so callers can tell it from a real verification failure.
func cancelled(ctx context.Context, err error) error {
	if cerr := ctx.Err(); errors.Is(cerr, context.Canceled) && !errors.Is(err, context.Canceled) {
		return fmt.Errorf("%w (%v)", cerr, err)
	}
	return err
}

// resolveAssets finds this platform's archive, checksums.txt and its
// signature in the release listing.
func (u *Client) resolveAssets(p Plan, target Version) (releaseAssets, error) {
	name, err := u.assetName(target.String())
	if err != nil {
		return releaseAssets{}, err
	}
	a := releaseAssets{archiveName: name}
	var ok bool
	if a.archiveURL, ok = p.assets[name]; !ok {
		return releaseAssets{}, fmt.Errorf("%w: release %s has no %s for %s/%s", ErrUnsupported, target.Tag(), name, u.goos, u.goarch)
	}
	if a.sumsURL, ok = p.assets[checksumsName]; !ok {
		return releaseAssets{}, fmt.Errorf("%w: release %s has no %s", ErrVerification, target.Tag(), checksumsName)
	}
	if a.sigURL, ok = p.assets[signatureName]; !ok {
		return releaseAssets{}, unsigned(target, p.ReleaseURL)
	}
	return a, nil
}

// fetchVerified downloads checksums.txt and its signature, verifies the
// signature (including the trusted comment naming target), then downloads
// the archive and returns it only if its sha256 matches the signed list.
func (u *Client) fetchVerified(ctx context.Context, pk minisign.PublicKey, target Version, a releaseAssets, releaseURL string) ([]byte, error) {
	sums, err := u.get(ctx, a.sumsURL, "application/octet-stream", maxChecksums)
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", checksumsName, err)
	}
	sig, err := u.get(ctx, a.sigURL, "application/octet-stream", maxSignature)
	if errors.Is(err, ErrNotFound) {
		return nil, unsigned(target, releaseURL)
	}
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", signatureName, err)
	}
	if err := verifySignature(pk, sums, sig, "oc-profiles "+target.Tag()); err != nil {
		return nil, err
	}
	wantSum, err := checksumFor(sums, a.archiveName)
	if err != nil {
		return nil, err
	}
	archive, err := u.get(ctx, a.archiveURL, "application/octet-stream", u.maxArchive)
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", a.archiveName, err)
	}
	if got := sha256.Sum256(archive); !bytes.Equal(got[:], wantSum) {
		return nil, fmt.Errorf("%w: sha256 of %s does not match checksums.txt", ErrVerification, a.archiveName)
	}
	return archive, nil
}

// sweepStaleTemps removes best-effort the temp files an interrupted update
// (killed process, power loss) may have left next to exe. Only files with
// this package's temp prefixes that are older than staleTempAge go; exe
// and <exe>.old are never touched.
func sweepStaleTemps(exe string, now time.Time) {
	dir := filepath.Dir(exe)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	keep := map[string]bool{filepath.Base(exe): true, filepath.Base(exe) + ".old": true}
	for _, e := range entries {
		name := e.Name()
		if keep[name] || !e.Type().IsRegular() ||
			!(strings.HasPrefix(name, updateTempPrefix) || strings.HasPrefix(name, writeCheckPrefix)) {
			continue
		}
		if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > staleTempAge {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

// binaryMode returns the permission bits of the installed binary, so the
// update keeps them, or defaultBinaryMode when they cannot be read.
func binaryMode(exe string) fs.FileMode {
	info, err := os.Stat(exe)
	if err != nil {
		return defaultBinaryMode
	}
	return info.Mode().Perm()
}

// stage extracts the binary into a temp file next to the target, so the
// final rename stays on one filesystem, and gives it mode.
func (u *Client) stage(archive []byte, dir string, mode fs.FileMode) (string, error) {
	f, err := os.CreateTemp(dir, updateTempPrefix+"*")
	if err != nil {
		return "", fmt.Errorf("%w %s: %v", ErrNotWritable, dir, err)
	}
	name := f.Name()
	err = extractBinary(archive, u.maxBinary, maxDecompressedFactor*u.maxBinary, f)
	if err == nil {
		err = f.Sync()
	}
	// Close always; its error matters only if nothing failed before (a
	// failed close can mean the data never reached the disk).
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(name, mode)
	}
	if err != nil {
		os.Remove(name)
		return "", err
	}
	return name, nil
}

// smokeTest runs `<bin> --version` and requires it to report want.
func smokeTest(ctx context.Context, bin, want string) error {
	ctx, cancel := context.WithTimeout(ctx, smokeTimeout)
	defer cancel()
	var out capWriter
	var err error
	// A freshly written executable can briefly be "busy" on Linux when
	// another goroutine forked while it was open; retry a few times.
	for attempt := 0; attempt < smokeAttempts; attempt++ {
		out = capWriter{left: maxSmokeOutput}
		cmd := exec.CommandContext(ctx, bin, "--version")
		cmd.Stdout = &out
		// Do not hang on pipes held open by a killed binary's children.
		cmd.WaitDelay = smokeWaitDelay
		err = cmd.Run()
		if !errors.Is(err, syscall.ETXTBSY) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(smokeRetryDelay):
		}
	}
	if err != nil {
		return fmt.Errorf("%w: the new binary failed to run (%v)", ErrVerification, err)
	}
	if got := strings.TrimSpace(out.buf.String()); got != "oc-profiles "+want {
		return fmt.Errorf("%w: the new binary reports %q, expected %q", ErrVerification, truncate(got, maxVersionDisplay), "oc-profiles "+want)
	}
	return nil
}

// capWriter keeps at most left bytes and silently drops the rest.
type capWriter struct {
	buf  bytes.Buffer
	left int
}

func (w *capWriter) Write(p []byte) (int, error) {
	n := min(len(p), w.left)
	w.buf.Write(p[:n])
	w.left -= n
	return len(p), nil
}

// swap keeps the current binary as <exe>.old (hard link, so exe never
// disappears) and atomically renames the new one into place.
func swap(exe, tmp string, p Plan) (Result, error) {
	res := Result{From: p.Current, To: p.Target, Path: exe, OldPath: exe + ".old"}
	oldTmp := tmp + ".old"
	if err := os.Link(exe, oldTmp); err != nil {
		if err := copyFile(exe, oldTmp); err != nil {
			removeIfExists(oldTmp)
			return Result{}, fmt.Errorf("keeping the current binary: %w", err)
		}
	}
	if err := os.Rename(tmp, exe); err != nil {
		removeIfExists(oldTmp)
		return Result{}, fmt.Errorf("installing the new binary: %w", err)
	}
	if err := os.Rename(oldTmp, res.OldPath); err != nil {
		removeIfExists(oldTmp)
		res.OldPath = ""
		res.Warning = "could not keep the previous binary: " + err.Error()
	}
	// Persist the renames. The swap already happened, so a failed directory
	// fsync is not worth reporting: at worst a crash right now undoes it.
	if d, err := os.Open(filepath.Dir(exe)); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return res, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, binaryMode(src))
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// refusal is an error with its own message that still matches a sentinel
// with errors.Is.
type refusal struct {
	kind error
	msg  string
}

func (r *refusal) Error() string        { return r.msg }
func (r *refusal) Is(target error) bool { return target == r.kind }

func unsigned(v Version, releaseURL string) error {
	return &refusal{ErrUnsigned, fmt.Sprintf("release %s is not signed yet (no %s); try again later, or download and verify it manually from %s",
		v.Tag(), signatureName, releaseURL)}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
