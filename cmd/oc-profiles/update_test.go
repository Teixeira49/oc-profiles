package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/Teixeira49/oc-profiles/internal/update"
)

// fakeUpdater records calls; the real download/verify path is covered in
// internal/update.
type fakeUpdater struct {
	supportErr, preflightErr, checkErr, installErr error
	plan                                           update.Plan
	checkedVersion, warning                        string
	checked, installed                             bool
}

func (f *fakeUpdater) Supported() error { return f.supportErr }
func (f *fakeUpdater) Preflight() error { return f.preflightErr }
func (f *fakeUpdater) Check(_ context.Context, v string) (update.Plan, error) {
	f.checkedVersion, f.checked = v, true
	return f.plan, f.checkErr
}
func (f *fakeUpdater) Install(context.Context, update.Plan) (update.Result, error) {
	if f.installErr != nil {
		return update.Result{}, f.installErr
	}
	f.installed = true
	res := update.Result{From: f.plan.Current, To: f.plan.Target, Path: "/opt/bin/oc-profiles", OldPath: "/opt/bin/oc-profiles.old"}
	if f.warning != "" {
		res.OldPath, res.Warning = "", f.warning
	}
	return res, nil
}

func withUpdater(t *testing.T, f *fakeUpdater) {
	t.Helper()
	prev := newUpdater
	newUpdater = func() update.Updater { return f }
	t.Cleanup(func() { newUpdater = prev })
}

func newerPlan() update.Plan {
	return update.Plan{Current: "0.2.0", Target: "0.3.0", Available: true, ReleaseURL: update.ReleasesURL + "/tag/v0.3.0"}
}

// assertNoStore checks update never created or recovered the store.
func assertNoStore(t *testing.T, e env) {
	t.Helper()
	for _, dir := range []string{e.store, e.backup} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("update touched %s", dir)
		}
	}
}

func TestUpdateCheck(t *testing.T) {
	e := newEnv(t)
	f := &fakeUpdater{plan: newerPlan()}
	withUpdater(t, f)
	out, err := runCmd(t, "update", "--check")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Current version: v0.2.0", "Latest version:  v0.3.0\nRelease:         " + update.ReleasesURL + "/tag/v0.3.0\n", "Update available: run `oc-profiles update`"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	if f.installed || strings.Contains(out, "not available") {
		t.Fatalf("check installed or reported unsupported:\n%s", out)
	}
	assertNoStore(t, e)

	// Up to date, and a binary that cannot update itself still gets an answer.
	f.plan = update.Plan{Current: "0.3.0", Target: "0.3.0"}
	f.supportErr = update.ErrNotReleaseBuild
	out, err = runCmd(t, "update", "--check")
	if err != nil || !strings.Contains(out, "oc-profiles is up to date.") || !strings.Contains(out, update.GoInstallCommand) {
		t.Fatalf("%v\n%s", err, out)
	}

	// --check with an explicit version passes it through.
	if _, err := runCmd(t, "update", "--check", "--version", "v0.3.0"); err != nil || f.checkedVersion != "v0.3.0" {
		t.Fatalf("explicit check: %v %q", err, f.checkedVersion)
	}
}

func TestUpdateRequiresYesWithoutTerminal(t *testing.T) {
	e := newEnv(t)
	f := &fakeUpdater{plan: newerPlan()}
	withUpdater(t, f)
	withStdin(t, "", false)
	_, err := runCmd(t, "update")
	if err == nil || !strings.Contains(err.Error(), "pass --yes") || f.installed {
		t.Fatalf("err = %v installed = %v", err, f.installed)
	}
	out, err := runCmd(t, "update", "--yes")
	if err != nil || !f.installed || !strings.Contains(out, "Updated oc-profiles v0.2.0 → v0.3.0 (previous binary kept as /opt/bin/oc-profiles.old)") {
		t.Fatalf("%v\n%s", err, out)
	}
	assertNoStore(t, e)
}

func TestUpdatePromptOnTerminal(t *testing.T) {
	newEnv(t)
	f := &fakeUpdater{plan: newerPlan()}
	withUpdater(t, f)

	withStdin(t, "\n", true) // default No
	out, err := runCmd(t, "update")
	if err == nil || !strings.Contains(err.Error(), "update cancelled") || f.installed || !strings.Contains(out, "Install v0.3.0? [y/N]") {
		t.Fatalf("%v installed=%v\n%s", err, f.installed, out)
	}
	withStdin(t, "y\n", true)
	if out, err = runCmd(t, "update"); err != nil || !f.installed || !strings.Contains(out, "Release:         "+update.ReleasesURL) {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestUpdateRefusals(t *testing.T) {
	newEnv(t)
	f := &fakeUpdater{plan: newerPlan(), preflightErr: update.ErrNotReleaseBuild}
	withUpdater(t, f)
	if _, err := runCmd(t, "update", "--yes"); !errors.Is(err, update.ErrNotReleaseBuild) || !strings.Contains(err.Error(), update.GoInstallCommand) {
		t.Fatalf("go install build: %v", err)
	}
	if f.checkedVersion != "" || f.installed {
		t.Fatal("refused update still checked or installed")
	}

	// Same version without --version: nothing to do.
	f.preflightErr = nil
	f.plan = update.Plan{Current: "0.3.0", Target: "0.3.0"}
	out, err := runCmd(t, "update", "--yes")
	if err != nil || !strings.Contains(out, "up to date") || f.installed {
		t.Fatalf("%v\n%s", err, out)
	}

	// Explicit older version: allowed, with the notice.
	f.plan = update.Plan{Current: "0.3.0", Target: "0.2.0", Explicit: true, Notice: "v0.2.0 is older than the installed v0.3.0; this is a downgrade."}
	out, err = runCmd(t, "update", "--yes", "--version=v0.2.0")
	if err != nil || !f.installed || !strings.Contains(out, "Note: v0.2.0 is older") || f.checkedVersion != "v0.2.0" {
		t.Fatalf("%v\n%s", err, out)
	}

	f.installed, f.installErr = false, update.ErrUnsigned
	if _, err := runCmd(t, "update", "--yes"); !errors.Is(err, update.ErrUnsigned) ||
		!strings.HasPrefix(err.Error(), "Update failed (the installed binary is unchanged): ") {
		t.Fatalf("unsigned: %v", err)
	}

	// An interrupted install is reported as cancelled, not as a failure.
	f.installErr = context.Canceled
	if _, err := runCmd(t, "update", "--yes"); !errors.Is(err, update.ErrCancelled) {
		t.Fatalf("cancelled: %v", err)
	}
}

func TestUpdateFlagRejections(t *testing.T) {
	newEnv(t)
	withUpdater(t, &fakeUpdater{plan: newerPlan()})
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"list", "--check"}, "--check is only valid with `oc-profiles update`"},
		{[]string{"import", "file.json", "--check"}, "--check is only valid with `oc-profiles update`"},
		{[]string{"update", "--force"}, "--force cannot be used with `update`"},
		{[]string{"update", "--merge"}, "--merge cannot be used with `update`"},
		{[]string{"update", "--check", "--dry-run"}, "--dry-run cannot be used with `update`"},
		{[]string{"update", "--check", "--yes"}, "cannot be combined with --check"},
		{[]string{"update", "now"}, "usage: oc-profiles update [--check]"},
		{[]string{"update", "--version"}, "flag needs an argument"},
		{[]string{"update", "--version="}, "--version needs a value"},
		{[]string{"update", "--check", "--version", ""}, "--version needs a value"},
	}
	for _, c := range cases {
		_, err := runCmd(t, c.args...)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: err = %v, want %q", c.args, err, c.want)
		}
	}
	// --version keeps its meaning elsewhere.
	if out, err := runCmd(t, "--version"); err != nil || !strings.HasPrefix(out, "oc-profiles ") {
		t.Fatalf("--version: %v %q", err, out)
	}
}

func TestUpdateFlagRejectionsDoNotTouchNetwork(t *testing.T) {
	newEnv(t)
	f := &fakeUpdater{plan: newerPlan()}
	withUpdater(t, f)
	if _, err := runCmd(t, "update", "--yes", "--version="); !errors.Is(err, errEmptyVersion) {
		t.Fatalf("err = %v", err)
	}
	if f.checked || f.installed {
		t.Fatal("empty --version still checked or installed")
	}
}

func TestUpdateCheckOnDevBuild(t *testing.T) {
	newEnv(t)
	f := &fakeUpdater{
		plan:       update.Plan{Current: "dev", Target: "0.3.0", DevBuild: true, ReleaseURL: update.ReleasesURL + "/tag/v0.3.0"},
		supportErr: update.ErrNotReleaseBuild,
	}
	withUpdater(t, f)
	out, err := runCmd(t, "update", "--check")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Current version: dev\n", "Latest version:  v0.3.0\n", "self-update is disabled", update.ReleasesURL} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Update available") || strings.Contains(out, "up to date") || f.installed {
		t.Fatalf("dev build compared versions or installed:\n%s", out)
	}
	// Installing is still refused before any network access.
	f.preflightErr = update.ErrNotReleaseBuild
	f.checked = false
	if _, err := runCmd(t, "update", "--yes"); !errors.Is(err, update.ErrNotReleaseBuild) || f.checked {
		t.Fatalf("install on dev build: %v (checked=%v)", err, f.checked)
	}
}

func TestUpdateInstallWarning(t *testing.T) {
	newEnv(t)
	f := &fakeUpdater{plan: newerPlan(), warning: "could not keep the previous binary"}
	withUpdater(t, f)
	out, err := runCmd(t, "update", "--yes")
	if err != nil || !strings.Contains(out, "Updated oc-profiles v0.2.0 → v0.3.0 (/opt/bin/oc-profiles).") ||
		!strings.Contains(out, "warning: could not keep the previous binary") {
		t.Fatalf("%v\n%s", err, out)
	}
}
