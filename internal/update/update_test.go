package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"aead.dev/minisign"
)

const (
	testCurrent = "0.2.0"
	testTarget  = "0.3.0"
	testGOOS    = "linux"
	testGOARCH  = "amd64"
)

var testAsset = fmt.Sprintf("oc-profiles_%s_%s_%s.tar.gz", testTarget, testGOOS, testGOARCH)

// tarEntry is one member of a generated release archive.
type tarEntry struct {
	name     string
	typeflag byte
	body     []byte
	linkname string
}

func makeTarball(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Typeflag: e.typeflag, Mode: 0o755, Linkname: e.linkname}
		if e.typeflag == tar.TypeReg {
			hdr.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if e.typeflag == tar.TypeReg {
			if _, err := tw.Write(e.body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// fakeBinary is a script standing in for a release binary: it prints the
// version the smoke test expects.
func fakeBinary(version string) []byte {
	return []byte("#!/bin/sh\necho 'oc-profiles " + version + "'\n")
}

func releaseArchive(t *testing.T, binary []byte) []byte {
	return makeTarball(t,
		tarEntry{name: "LICENSE", typeflag: tar.TypeReg, body: []byte("MIT")},
		tarEntry{name: "oc-profiles", typeflag: tar.TypeReg, body: binary},
		tarEntry{name: "README.md", typeflag: tar.TypeReg, body: []byte("# oc-profiles")},
	)
}

func checksums(files map[string][]byte) []byte {
	var b strings.Builder
	for _, name := range []string{testAsset, "oc-profiles_0.3.0_darwin_arm64.tar.gz"} {
		data, ok := files[name]
		if !ok {
			data = []byte("other")
		}
		sum := sha256.Sum256(data)
		fmt.Fprintf(&b, "%s  %s\n", hex.EncodeToString(sum[:]), name)
	}
	return []byte(b.String())
}

// signPrehashed signs like the minisign CLI does by default ("ED").
func signPrehashed(t *testing.T, priv minisign.PrivateKey, msg []byte, comment string) []byte {
	t.Helper()
	r := minisign.NewReader(bytes.NewReader(msg))
	if _, err := io.Copy(io.Discard, r); err != nil {
		t.Fatal(err)
	}
	return r.SignWithComments(priv, comment, "signature from test key")
}

// newKey generates an Ed25519 key: signing with it is fast, and the
// fixture signs many times. SLH-DSA keys are covered by
// TestInstallWithSLHDSAKey and the minisign CLI fixtures.
func newKey(t *testing.T) (minisign.PublicKey, minisign.PrivateKey, []byte) {
	t.Helper()
	return keyFrom(t, minisign.GenerateEdDSAKey)
}

func keyFrom(t *testing.T, generate func(io.Reader) (minisign.PublicKey, minisign.PrivateKey, error)) (minisign.PublicKey, minisign.PrivateKey, []byte) {
	t.Helper()
	pub, priv, err := generate(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	text, err := pub.MarshalText()
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv, text
}

// fixture is a fake GitHub (TLS) serving one release, plus an installed
// binary in a temp dir.
type fixture struct {
	t       *testing.T
	srv     *httptest.Server
	priv    minisign.PrivateKey
	pubText []byte
	dir     string
	exe     string
	orig    []byte

	tag    string            // release tag served as latest / by tag
	listed []string          // asset names listed in the release JSON
	files  map[string][]byte // served under /dl/<name>
	urls   map[string]string // per-asset URL overrides
	// redirectBase is where /redirect/<name> sends clients ("" = this server).
	redirectBase string
	hits         []string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("self-update is only supported on macOS and Linux")
	}
	_, priv, pubText := newKey(t)
	f := &fixture{t: t, priv: priv, pubText: pubText, tag: "v" + testTarget, urls: map[string]string{}}
	dir, err := filepath.EvalSymlinks(t.TempDir()) // macOS: /var -> /private/var
	if err != nil {
		t.Fatal(err)
	}
	f.dir = dir
	f.exe = filepath.Join(f.dir, "oc-profiles")
	f.orig = []byte("#!/bin/sh\necho 'oc-profiles " + testCurrent + "'\n")
	if err := os.WriteFile(f.exe, f.orig, 0o755); err != nil {
		t.Fatal(err)
	}
	archive := releaseArchive(t, fakeBinary(testTarget))
	f.files = map[string][]byte{testAsset: archive}
	f.files["checksums.txt"] = checksums(f.files)
	f.signChecksums("oc-profiles v" + testTarget)
	f.listed = []string{testAsset, "checksums.txt", "checksums.txt.minisig"}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fixture) signChecksums(comment string) {
	f.files["checksums.txt.minisig"] = signPrehashed(f.t, f.priv, f.files["checksums.txt"], comment)
}

func (f *fixture) serve(w http.ResponseWriter, r *http.Request) {
	f.hits = append(f.hits, r.URL.Path)
	if !strings.HasPrefix(r.Header.Get("User-Agent"), "oc-profiles/") {
		http.Error(w, "bad user agent", http.StatusBadRequest)
		return
	}
	switch {
	case r.URL.Path == "/releases/latest" || r.URL.Path == "/releases/tags/"+f.tag:
		rel := map[string]any{"tag_name": f.tag, "html_url": "https://example.invalid/ignored"}
		var assets []map[string]string
		for _, name := range f.listed {
			u := f.srv.URL + "/dl/" + name
			if o, ok := f.urls[name]; ok {
				u = o
			}
			assets = append(assets, map[string]string{"name": name, "browser_download_url": u})
		}
		rel["assets"] = assets
		_ = json.NewEncoder(w).Encode(rel)
	case strings.HasPrefix(r.URL.Path, "/redirect/"):
		base := f.srv.URL
		if f.redirectBase != "" {
			base = f.redirectBase
		}
		http.Redirect(w, r, base+"/dl/"+strings.TrimPrefix(r.URL.Path, "/redirect/"), http.StatusFound)
	case strings.HasPrefix(r.URL.Path, "/dl/"):
		data, ok := f.files[strings.TrimPrefix(r.URL.Path, "/dl/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	default:
		http.NotFound(w, r)
	}
}

func (f *fixture) updater(current string) *Client {
	u := New(current, InstallMethodRelease)
	client := f.srv.Client()
	client.CheckRedirect = u.checkRedirect
	u.client = client
	u.policy = urlPolicy{f.host(): ""}
	u.apiBase = f.srv.URL
	u.publicKey = f.pubText
	u.executable = func() (string, error) { return f.exe, nil }
	u.goos, u.goarch = testGOOS, testGOARCH
	return u
}

// host is the fixture server's "host:port", as urlPolicy keys it.
func (f *fixture) host() string {
	return strings.TrimPrefix(f.srv.URL, "https://")
}

// assertUntouched checks the installed binary is byte-identical and that no
// temp or .old file was left behind.
func (f *fixture) assertUntouched() {
	f.t.Helper()
	got, err := os.ReadFile(f.exe)
	if err != nil || !bytes.Equal(got, f.orig) {
		f.t.Fatalf("installed binary changed: %v", err)
	}
	f.assertDir("oc-profiles")
}

func (f *fixture) assertDir(want ...string) {
	f.t.Helper()
	entries, err := os.ReadDir(f.dir)
	if err != nil {
		f.t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	slices.Sort(want)
	if !slices.Equal(names, want) {
		f.t.Fatalf("dir holds %v, want %v", names, want)
	}
}

func TestInstallHappyPath(t *testing.T) {
	f := newFixture(t)
	link := filepath.Join(t.TempDir(), "oc-profiles-link")
	if err := os.Symlink(f.exe, link); err != nil {
		t.Fatal(err)
	}
	u := f.updater(testCurrent)
	u.executable = func() (string, error) { return link, nil } // resolved to the real file
	if err := u.Preflight(); err != nil {
		t.Fatal(err)
	}
	plan, err := u.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Available || plan.Current != testCurrent || plan.Target != testTarget || plan.Notice != "" ||
		plan.ReleaseURL != ReleasesURL+"/tag/v"+testTarget {
		t.Fatalf("plan = %+v", plan)
	}
	res, err := u.Install(context.Background(), plan)
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != f.exe || res.OldPath != f.exe+".old" || res.From != testCurrent || res.To != testTarget || res.Warning != "" {
		t.Fatalf("result = %+v", res)
	}
	if got, _ := os.ReadFile(f.exe); !bytes.Equal(got, fakeBinary(testTarget)) {
		t.Fatalf("new binary = %q", got)
	}
	if info, _ := os.Stat(f.exe); info.Mode().Perm() != 0o755 {
		t.Fatalf("mode = %v", info.Mode())
	}
	if old, _ := os.ReadFile(f.exe + ".old"); !bytes.Equal(old, f.orig) {
		t.Fatal("previous binary not kept as .old")
	}
	f.assertDir("oc-profiles", "oc-profiles.old")
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("symlink to the binary was replaced")
	}

	// A second update overwrites the previous .old.
	f.orig = fakeBinary(testTarget)
	f.tag = "v0.4.0"
	asset := "oc-profiles_0.4.0_linux_amd64.tar.gz"
	f.files[asset] = releaseArchive(t, fakeBinary("0.4.0"))
	sum := sha256.Sum256(f.files[asset])
	f.files["checksums.txt"] = []byte(hex.EncodeToString(sum[:]) + "  " + asset + "\n")
	f.signChecksums("oc-profiles v0.4.0")
	f.listed = []string{asset, "checksums.txt", "checksums.txt.minisig"}
	u = f.updater(testTarget)
	plan, err = u.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.Install(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if old, _ := os.ReadFile(f.exe + ".old"); !bytes.Equal(old, fakeBinary(testTarget)) {
		t.Fatal(".old not overwritten")
	}
	f.assertDir("oc-profiles", "oc-profiles.old")
}

func TestInstallFollowsHTTPSRedirectsAndAcceptsLegacySignature(t *testing.T) {
	f := newFixture(t)
	f.urls[testAsset] = f.srv.URL + "/redirect/" + testAsset
	// Legacy (non-prehashed "Ed") signature, as old minisign versions write.
	f.files["checksums.txt.minisig"] = minisign.SignWithComments(f.priv, f.files["checksums.txt"], "oc-profiles v"+testTarget, "legacy")
	u := f.updater(testCurrent)
	plan, err := u.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.Install(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.hits, "/redirect/"+testAsset) {
		t.Fatal("redirect not exercised")
	}
}

func TestExplicitVersionAllowsDowngradeAndReinstall(t *testing.T) {
	f := newFixture(t)
	u := f.updater("0.4.0")
	plan, err := u.Check(context.Background(), "v"+testTarget)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Available || !plan.Explicit || !plan.NeedsInstall() || !strings.Contains(plan.Notice, "downgrade") {
		t.Fatalf("plan = %+v", plan)
	}
	if _, err := u.Install(context.Background(), plan); err != nil {
		t.Fatal(err)
	}

	u = f.updater(testTarget)
	plan, err = u.Check(context.Background(), testTarget) // "v" is optional
	if err != nil || !strings.Contains(plan.Notice, "reinstalled") || !plan.NeedsInstall() {
		t.Fatalf("reinstall plan = %+v, %v", plan, err)
	}
}

func TestCheckWithoutUpdate(t *testing.T) {
	f := newFixture(t)
	for _, current := range []string{testTarget, "0.4.0"} {
		u := f.updater(current)
		plan, err := u.Check(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		if plan.Available || plan.NeedsInstall() {
			t.Fatalf("%s: plan = %+v", current, plan)
		}
		// Install refuses a same-version or older release without --version.
		if _, err := u.Install(context.Background(), plan); !errors.Is(err, ErrNoUpdate) {
			t.Fatalf("%s: err = %v", current, err)
		}
		f.assertUntouched()
	}
}

func TestCheckRejectsBadInput(t *testing.T) {
	f := newFixture(t)
	if _, err := f.updater(testCurrent).Check(context.Background(), "1.2"); err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("malformed --version: %v", err)
	}
	if _, err := f.updater(testCurrent).Check(context.Background(), "v9.9.9"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing tag: %v", err)
	}
	f.tag = "latest"
	if _, err := f.updater(testCurrent).Check(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "not a version") {
		t.Fatalf("bad tag: %v", err)
	}
	u := f.updater(testCurrent)
	u.apiBase = strings.Replace(f.srv.URL, "https://", "http://", 1)
	if _, err := u.Check(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "non-HTTPS") {
		t.Fatalf("http API: %v", err)
	}
}

func TestInstallRefusals(t *testing.T) {
	_, otherPriv, _ := newKey(t)
	cases := []struct {
		name  string
		setup func(f *fixture, u *Client)
		want  error
		msg   string
	}{
		{"bad signature", func(f *fixture, u *Client) {
			sig := f.files["checksums.txt.minisig"]
			lines := bytes.SplitN(sig, []byte("\n"), 3)
			b := []byte(string(lines[1]))
			if b[20] == 'A' {
				b[20] = 'B'
			} else {
				b[20] = 'A'
			}
			f.files["checksums.txt.minisig"] = bytes.Join([][]byte{lines[0], b, lines[2]}, []byte("\n"))
		}, ErrVerification, ""},
		{"signature by another key", func(f *fixture, u *Client) {
			f.files["checksums.txt.minisig"] = signPrehashed(t, otherPriv, f.files["checksums.txt"], "oc-profiles v"+testTarget)
		}, ErrVerification, "does not verify"},
		{"tampered checksums.txt", func(f *fixture, u *Client) {
			f.files["checksums.txt"] = append([]byte("0000  evil\n"), f.files["checksums.txt"]...)
		}, ErrVerification, "does not verify"},
		{"missing .minisig asset", func(f *fixture, u *Client) {
			f.listed = f.listed[:2]
		}, ErrUnsigned, "release v0.3.0 is not signed yet"},
		{"listed .minisig not downloadable", func(f *fixture, u *Client) {
			delete(f.files, "checksums.txt.minisig")
		}, ErrUnsigned, "not signed yet"},
		{"trusted comment for another version", func(f *fixture, u *Client) {
			f.signChecksums("oc-profiles v0.2.9")
		}, ErrVerification, `signature is for "oc-profiles v0.2.9"`},
		{"checksum mismatch", func(f *fixture, u *Client) {
			f.files[testAsset] = releaseArchive(t, []byte("#!/bin/sh\necho evil\n"))
		}, ErrVerification, "does not match"},
		{"no checksum line", func(f *fixture, u *Client) {
			f.files["checksums.txt"] = []byte("abc  other.tar.gz\n")
			f.signChecksums("oc-profiles v" + testTarget)
		}, ErrVerification, "no entry"},
		{"missing asset for platform", func(f *fixture, u *Client) {
			u.goarch = "arm64"
		}, ErrUnsupported, "has no oc-profiles_0.3.0_linux_arm64.tar.gz"},
		{"unsupported platform", func(f *fixture, u *Client) {
			u.goos = "windows"
		}, ErrUnsupported, "windows/amd64"},
		{"non-https asset URL", func(f *fixture, u *Client) {
			f.urls[testAsset] = strings.Replace(f.srv.URL, "https://", "http://", 1) + "/dl/" + testAsset
		}, nil, "non-HTTPS"},
		{"tarball with symlink", func(f *fixture, u *Client) {
			f.setArchive(makeTarball(t, tarEntry{name: "oc-profiles", typeflag: tar.TypeSymlink, linkname: "/bin/sh"}))
		}, ErrVerification, "not a regular file"},
		{"tarball with hard link", func(f *fixture, u *Client) {
			f.setArchive(makeTarball(t,
				tarEntry{name: "README.md", typeflag: tar.TypeReg, body: fakeBinary(testTarget)},
				tarEntry{name: "oc-profiles", typeflag: tar.TypeLink, linkname: "README.md"}))
		}, ErrVerification, "not a regular file"},
		{"tarball with path traversal", func(f *fixture, u *Client) {
			f.setArchive(makeTarball(t, tarEntry{name: "../oc-profiles", typeflag: tar.TypeReg, body: fakeBinary(testTarget)}))
		}, ErrVerification, "escapes"},
		{"tarball with absolute path", func(f *fixture, u *Client) {
			f.setArchive(makeTarball(t, tarEntry{name: "/oc-profiles", typeflag: tar.TypeReg, body: fakeBinary(testTarget)}))
		}, ErrVerification, "escapes"},
		{"tarball without binary", func(f *fixture, u *Client) {
			f.setArchive(makeTarball(t, tarEntry{name: "bin/oc-profiles", typeflag: tar.TypeReg, body: fakeBinary(testTarget)}))
		}, ErrVerification, "no oc-profiles binary"},
		{"oversize binary", func(f *fixture, u *Client) {
			u.maxBinary = 8
		}, ErrVerification, "too large"},
		{"oversize download", func(f *fixture, u *Client) {
			u.maxArchive = 16
		}, nil, "too large"},
		{"installMethod unset", func(f *fixture, u *Client) {
			u.installMethod = ""
		}, ErrNotReleaseBuild, GoInstallCommand},
		{"placeholder key", func(f *fixture, u *Client) {
			u.publicKey = placeholderKey(t)
		}, ErrNoSigningKey, "this build has no release signing key; update manually from " + ReleasesURL},
		{"smoke test prints wrong version", func(f *fixture, u *Client) {
			f.setArchive(releaseArchive(t, fakeBinary("0.2.9")))
		}, ErrVerification, `reports "oc-profiles 0.2.9"`},
		{"smoke test binary fails", func(f *fixture, u *Client) {
			f.setArchive(releaseArchive(t, []byte("#!/bin/sh\nexit 3\n")))
		}, ErrVerification, "failed to run"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			u := f.updater(testCurrent)
			plan, err := u.Check(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			c.setup(f, u)
			if c.name == "missing .minisig asset" || strings.Contains(c.name, "URL") {
				if plan, err = u.Check(context.Background(), ""); err != nil { // re-read the listing
					t.Fatal(err)
				}
			}
			_, err = u.Install(context.Background(), plan)
			if err == nil {
				t.Fatal("install succeeded")
			}
			if c.want != nil && !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if !strings.Contains(err.Error(), c.msg) {
				t.Fatalf("err = %q, want it to contain %q", err, c.msg)
			}
			f.assertUntouched()
		})
	}
}

// setArchive serves a new archive with a correctly signed checksum, so only
// the archive checks can reject it.
func (f *fixture) setArchive(data []byte) {
	f.files[testAsset] = data
	f.files["checksums.txt"] = checksums(f.files)
	f.signChecksums("oc-profiles v" + testTarget)
}

func placeholderKey(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("minisign.pub")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte("PLACEHOLDER")) {
		// The real key has been committed: use an equivalent placeholder.
		data = []byte("untrusted comment: PLACEHOLDER, not a key.\n")
	}
	return data
}

// TestEmbeddedKeyIsValid fails CI if internal/update/minisign.pub is the
// placeholder or not a valid minisign public key: release binaries could not
// verify any update.
func TestEmbeddedKeyIsValid(t *testing.T) {
	if bytes.Contains(publicKey, []byte("PLACEHOLDER")) {
		t.Fatal("internal/update/minisign.pub is still the placeholder")
	}
	pk, err := parsePublicKey(publicKey)
	if err != nil {
		t.Fatalf("internal/update/minisign.pub is not a valid minisign public key: %v", err)
	}
	if alg := pk.Algorithm(); alg != minisign.EdDSA && alg != minisign.SLHDSA {
		t.Fatalf("unexpected key algorithm %#x", alg)
	}
	if err := New(testCurrent, InstallMethodRelease).Supported(); errors.Is(err, ErrNoSigningKey) {
		t.Fatalf("release build rejects the embedded key: %v", err)
	}
}

func TestPreflightRefusesUnwritableDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newFixture(t)
	u := f.updater(testCurrent)
	plan, err := u.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f.dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(f.dir, 0o755) })
	if err := u.Preflight(); !errors.Is(err, ErrNotWritable) || !strings.Contains(err.Error(), "permissions") {
		t.Fatalf("preflight: %v", err)
	}
	before := len(f.hits)
	if _, err := u.Install(context.Background(), plan); !errors.Is(err, ErrNotWritable) {
		t.Fatalf("install: %v", err)
	}
	if len(f.hits) != before {
		t.Fatal("install downloaded before checking the directory")
	}
	os.Chmod(f.dir, 0o755)
	f.assertUntouched()
}

func TestInstallHonoursCancellation(t *testing.T) {
	f := newFixture(t)
	u := f.updater(testCurrent)
	plan, err := u.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := u.Install(ctx, plan); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	f.assertUntouched()
}

// releaseGuardKeyLine mirrors the key-line check in
// .github/workflows/release.yml and scripts/sign-release.sh: base64 of
// 2 algorithm bytes ("Ed" → "RW", "SL" → "U0"), an 8-byte key id and a
// 32-byte key, 42 bytes = 56 characters without padding.
var releaseGuardKeyLine = regexp.MustCompile(`^(RW|U0)[A-Za-z0-9+/]{54}$`)

// TestReleaseGuardAcceptsRealKeys keeps that shell check in sync with the
// key formats the minisign library and the minisign 2 CLI write.
func TestReleaseGuardAcceptsRealKeys(t *testing.T) {
	keys := map[string][]byte{}
	_, _, keys["library Ed25519"] = keyFrom(t, minisign.GenerateEdDSAKey)
	_, _, keys["library SLH-DSA"] = keyFrom(t, minisign.GenerateKey)
	for _, name := range []string{"ed25519.pub", "slhdsa.pub"} {
		data, err := os.ReadFile(filepath.Join("testdata", "minisign-cli", name))
		if err != nil {
			t.Fatal(err)
		}
		keys["CLI "+name] = data
	}
	keys["embedded"] = publicKey
	for name, text := range keys {
		lines := strings.Split(strings.TrimSpace(string(text)), "\n")
		if len(lines) != 2 || !strings.HasPrefix(lines[0], "untrusted comment: ") || !releaseGuardKeyLine.MatchString(lines[1]) {
			t.Errorf("%s does not match the release guard:\n%s", name, text)
		}
	}
	for _, bad := range []string{"PLACEHOLDER", "RWQ", "U0" + strings.Repeat("A", 55), "Ux" + strings.Repeat("A", 54)} {
		if releaseGuardKeyLine.MatchString(bad) {
			t.Errorf("guard accepts %q", bad)
		}
	}
}
