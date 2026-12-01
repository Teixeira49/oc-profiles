package update

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
)

func TestURLPolicy(t *testing.T) {
	cases := []struct {
		url string
		ok  bool
	}{
		{"https://api.github.com/repos/Teixeira49/oc-profiles/releases/latest", true},
		{"https://api.github.com/repos/teixeira49/OC-PROFILES/releases/tags/v1.0.0", true},
		{"https://github.com/Teixeira49/oc-profiles/releases/download/v1.0.0/checksums.txt", true},
		{"https://objects.githubusercontent.com/github-production-release-asset/123?sig=x", true},
		{"https://release-assets.githubusercontent.com/github-production-release-asset/123?sig=x", true},
		{"https://api.github.com:443/repos/Teixeira49/oc-profiles/releases/latest", true},
		{"http://github.com/Teixeira49/oc-profiles/releases/download/v1.0.0/checksums.txt", false},
		{"https://api.github.com/repos/someone/else/releases/latest", false},
		{"https://api.github.com/repos/Teixeira49/oc-profiles-fork/releases/latest", false},
		{"https://api.github.com/repos/Teixeira49/oc-profiles/../../someone/else", false},
		{"https://github.com/someone/else/releases/download/v1.0.0/checksums.txt", false},
		{"https://evil.example.com/Teixeira49/oc-profiles/checksums.txt", false},
		{"https://github.com.evil.example/Teixeira49/oc-profiles/checksums.txt", false},
		{"https://api.github.com:8443/repos/Teixeira49/oc-profiles/releases/latest", false},
		{"https://user:pass@github.com/Teixeira49/oc-profiles/releases/download/v1.0.0/x", false},
	}
	for _, c := range cases {
		u, err := url.Parse(c.url)
		if err != nil {
			t.Fatal(err)
		}
		if err := githubPolicy.check(u); (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.url, err, c.ok)
		}
	}
}

func TestInstallRefusesAssetOutsideAllowlist(t *testing.T) {
	f := newFixture(t)
	f.urls[testAsset] = "https://evil.example.com/" + testAsset
	u := f.updater(testCurrent)
	plan, err := u.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.Install(context.Background(), plan); !errors.Is(err, ErrURLNotAllowed) || !strings.Contains(err.Error(), "evil.example.com") {
		t.Fatalf("err = %v", err)
	}
	f.assertUntouched()
}

func TestInstallRefusesRedirectOutsideAllowlist(t *testing.T) {
	f := newFixture(t)
	var otherHits atomic.Int32
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { otherHits.Add(1) }))
	t.Cleanup(other.Close)
	f.redirectBase = other.URL
	f.urls[testAsset] = f.srv.URL + "/redirect/" + testAsset
	u := f.updater(testCurrent)
	plan, err := u.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.Install(context.Background(), plan); !errors.Is(err, ErrURLNotAllowed) {
		t.Fatalf("err = %v", err)
	}
	if otherHits.Load() != 0 {
		t.Fatal("followed a redirect to a host outside the allowlist")
	}
	f.assertUntouched()
}

// statusClient is a Client whose API is a TLS server running handler.
func statusClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	u := New(testCurrent, InstallMethodRelease)
	client := srv.Client()
	client.CheckRedirect = u.checkRedirect
	u.client = client
	u.policy = urlPolicy{strings.TrimPrefix(srv.URL, "https://"): ""}
	u.apiBase = srv.URL
	return u
}

func TestHTTPErrorMessages(t *testing.T) {
	reset := time.Now().Add(20 * time.Minute).Unix()
	cases := []struct {
		name    string
		status  int
		headers map[string]string
		want    error
		msg     string
	}{
		{"primary rate limit", http.StatusForbidden,
			map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": strconv.FormatInt(reset, 10)},
			ErrRateLimited, "GitHub rate limit exceeded (HTTP 403); try again after " + resetTime(reset)},
		{"secondary rate limit", http.StatusForbidden, map[string]string{"Retry-After": "60"},
			ErrRateLimited, "try again in 1m0s"},
		{"too many requests", http.StatusTooManyRequests, nil, ErrRateLimited, "(HTTP 429); try again later"},
		{"server error", http.StatusBadGateway, nil, ErrUnavailable, "GitHub is unavailable (HTTP 502 Bad Gateway); try again later"},
		{"bare forbidden", http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "12"}, nil,
			"GitHub refused the request (HTTP 403); this can be a rate limit, try again later"},
		{"other status", http.StatusTeapot, nil, nil, "unexpected HTTP status 418"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			u := statusClient(t, func(w http.ResponseWriter, r *http.Request) {
				for k, v := range c.headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(c.status)
			})
			_, err := u.Check(context.Background(), "")
			if err == nil {
				t.Fatal("check succeeded")
			}
			if c.want != nil && !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if c.want == nil && (errors.Is(err, ErrRateLimited) || errors.Is(err, ErrUnavailable)) {
				t.Fatalf("misclassified: %v", err)
			}
			if !strings.Contains(err.Error(), c.msg) {
				t.Fatalf("err = %q, want it to contain %q", err, c.msg)
			}
		})
	}
}

func TestStalledResponseFails(t *testing.T) {
	// The handlers block on release (closed at cleanup) rather than
	// sleeping, so the only clock involved is the stall timer itself.
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	wait := func(r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}
	cases := map[string]http.HandlerFunc{
		"stalled body": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "1000")
			_, _ = w.Write([]byte(`{"tag_name":`))
			w.(http.Flusher).Flush()
			wait(r)
		},
		"stalled headers": func(w http.ResponseWriter, r *http.Request) {
			wait(r)
		},
	}
	for name, handler := range cases {
		t.Run(name, func(t *testing.T) {
			u := statusClient(t, handler)
			u.stallTimeout = 50 * time.Millisecond
			_, err := u.Check(context.Background(), "")
			if !errors.Is(err, ErrStalled) || !strings.Contains(err.Error(), "no data received for 50ms") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

// countingTimer records resets of the stall timer.
type countingTimer struct{ resets int }

func (c *countingTimer) Reset(time.Duration) bool { c.resets++; return true }

func TestProgressReaderResetsStallTimerOnData(t *testing.T) {
	timer := &countingTimer{}
	r := &progressReader{r: iotest.OneByteReader(strings.NewReader("abc")), timer: timer, timeout: time.Second}
	data, err := io.ReadAll(r)
	if err != nil || string(data) != "abc" {
		t.Fatalf("%q %v", data, err)
	}
	// One reset per chunk received; the final empty read (EOF) does not count.
	if timer.resets != 3 {
		t.Fatalf("resets = %d, want 3", timer.resets)
	}
}

func TestNewBoundsNetworkWaits(t *testing.T) {
	u := New(testCurrent, InstallMethodRelease)
	tr, ok := u.client.Transport.(*http.Transport)
	if !ok || tr.ResponseHeaderTimeout != responseHeaderTimeout || tr.TLSHandshakeTimeout != tlsHandshakeTimeout {
		t.Fatalf("transport = %#v", u.client.Transport)
	}
	if u.stallTimeout != stallTimeout || u.client.CheckRedirect == nil {
		t.Fatal("stall timeout or redirect policy missing")
	}
}

func TestInstallKeepsBinaryMode(t *testing.T) {
	f := newFixture(t)
	if err := os.Chmod(f.exe, 0o750); err != nil {
		t.Fatal(err)
	}
	u := f.updater(testCurrent)
	plan, err := u.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.Install(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{f.exe, f.exe + ".old"} {
		if info, err := os.Stat(p); err != nil || info.Mode().Perm() != 0o750 {
			t.Fatalf("%s: mode = %v, %v", p, info.Mode(), err)
		}
	}
	if got := binaryMode(f.dir + "/missing"); got != defaultBinaryMode {
		t.Fatalf("fallback mode = %v", got)
	}
}

func TestCheckOnDevBuildReportsLatest(t *testing.T) {
	f := newFixture(t)
	for _, method := range []string{"", InstallMethodRelease} {
		u := f.updater("dev")
		u.installMethod = method
		plan, err := u.Check(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		if !plan.DevBuild || plan.Available || plan.Current != "dev" || plan.Target != testTarget || plan.NeedsInstall() {
			t.Fatalf("plan = %+v", plan)
		}
		if err := u.Supported(); err == nil {
			t.Fatal("dev build is supported")
		}
		explicit, err := u.Check(context.Background(), "v"+testTarget)
		if err != nil || explicit.Notice != "" {
			t.Fatalf("explicit: %+v %v", explicit, err)
		}
		if explicit.NeedsInstall() {
			t.Fatal("dev build plan needs an install")
		}
		before := len(f.hits)
		if _, err := u.Install(context.Background(), explicit); err == nil {
			t.Fatal("dev build installed an update")
		}
		if len(f.hits) != before {
			t.Fatalf("dev build install reached the network: %v", f.hits[before:])
		}
		f.assertUntouched()
	}
}

func TestMessages(t *testing.T) {
	if got := UpToDateMessage(Plan{Current: "0.3.0", Target: "0.3.0"}); got != "oc-profiles v0.3.0 is up to date (latest release: v0.3.0)." {
		t.Fatal(got)
	}
	if got := DisplayVersion("dev"); got != "dev" {
		t.Fatal(got)
	}
	if got := DisplayVersion("v1.2.3"); got != "v1.2.3" {
		t.Fatal(got)
	}
	if got := UpdatedMessage(Result{From: "0.2.0", To: "0.3.0", Path: "/b/oc-profiles"}); got != "Updated oc-profiles v0.2.0 → v0.3.0 (/b/oc-profiles)." {
		t.Fatal(got)
	}
	if got := RestartMessage("0.3.0"); got != "Restart oc-profiles to use v0.3.0." {
		t.Fatal(got)
	}
}

func TestReleaseVersionsRejectBuildMetadata(t *testing.T) {
	f := newFixture(t)
	if _, err := f.updater(testCurrent).Check(context.Background(), "v"+testTarget+"+evil"); err == nil ||
		!strings.Contains(err.Error(), "build metadata") {
		t.Fatalf("explicit version with metadata: %v", err)
	}
	f.tag = "v" + testTarget + "+evil"
	if _, err := f.updater(testCurrent).Check(context.Background(), ""); err == nil ||
		!strings.Contains(err.Error(), "build metadata") {
		t.Fatalf("release tag with metadata: %v", err)
	}
	// A plan built elsewhere with metadata in the target is refused too.
	f.tag = "v" + testTarget
	u := f.updater(testCurrent)
	plan, err := u.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	plan.Target += "+evil"
	if _, err := u.Install(context.Background(), plan); err == nil || !strings.Contains(err.Error(), "build metadata") {
		t.Fatalf("install target with metadata: %v", err)
	}
	f.assertUntouched()
}

func TestInstallSweepsStaleTempFiles(t *testing.T) {
	f := newFixture(t)
	old := time.Now().Add(-2 * staleTempAge)
	write := func(name string, mtime time.Time) {
		p := filepath.Join(f.dir, name)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	write(".oc-profiles-update-123", old)
	write(".oc-profiles-update-123.old", old)
	write(".oc-profiles-write-check-456", old)
	write(".oc-profiles-update-fresh", time.Now()) // maybe another update running
	write("unrelated-old-file", old)
	if err := os.Chtimes(f.exe, old, old); err != nil { // never swept, however old
		t.Fatal(err)
	}
	u := f.updater(testCurrent)
	plan, err := u.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.Install(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	f.assertDir("oc-profiles", "oc-profiles.old", ".oc-profiles-update-fresh", "unrelated-old-file")

	// <exe>.old survives a later sweep even when it is old.
	if err := os.Chtimes(f.exe+".old", old, old); err != nil {
		t.Fatal(err)
	}
	sweepStaleTemps(f.exe, time.Now())
	f.assertDir("oc-profiles", "oc-profiles.old", ".oc-profiles-update-fresh", "unrelated-old-file")
}

func TestSharedMessages(t *testing.T) {
	if CancelledMessage != "Update cancelled; nothing changed." {
		t.Fatal(CancelledMessage)
	}
	got := PlanSummary(Plan{Current: "dev", Target: "0.3.0", ReleaseURL: "u", Explicit: true})
	want := []Field{{"Current version", "dev"}, {"Target version", "v0.3.0"}, {"Release", "u"}}
	if len(got) != len(want) {
		t.Fatalf("%v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%v, want %v", got, want)
		}
	}
	if PlanSummary(Plan{Target: "0.3.0"})[1].Label != "Latest version" {
		t.Fatal("latest label")
	}
	err := Failure(ErrUnsigned)
	if !errors.Is(err, ErrUnsigned) || err.Error() != FailureMessage(ErrUnsigned) {
		t.Fatalf("%v", err)
	}
}
