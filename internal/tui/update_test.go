package tui

import (
	"context"
	"errors"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/Teixeira49/oc-profiles/internal/core"
	"github.com/Teixeira49/oc-profiles/internal/update"
)

type fakeUpdater struct {
	preflightErr, checkErr, installErr error
	plan                               update.Plan
	checks, installs                   int
	checkCtx, installCtx               context.Context
	ignoreCancel                       bool // Install finishes even if cancelled (already swapping)
	checkIgnoresCancel                 bool // Check succeeds even if cancelled (answer already in flight)
}

func (f *fakeUpdater) Supported() error { return f.preflightErr }
func (f *fakeUpdater) Preflight() error { return f.preflightErr }
func (f *fakeUpdater) Check(ctx context.Context, _ string) (update.Plan, error) {
	f.checkCtx = ctx
	f.checks++
	if f.checkErr != nil {
		return update.Plan{}, f.checkErr
	}
	if f.checkIgnoresCancel {
		return f.plan, nil
	}
	return f.plan, ctx.Err()
}
func (f *fakeUpdater) Install(ctx context.Context, p update.Plan) (update.Result, error) {
	f.installCtx = ctx
	if err := ctx.Err(); err != nil && !f.ignoreCancel {
		return update.Result{}, err
	}
	if f.installErr != nil {
		return update.Result{}, f.installErr
	}
	f.installs++
	return update.Result{From: p.Current, To: p.Target, Path: "/x/oc-profiles", OldPath: "/x/oc-profiles.old"}, nil
}

func listModel(t *testing.T, f *fakeUpdater) Model {
	t.Helper()
	p := setup(t)
	if _, _, err := core.Import(p, core.ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	m := New(p, fakeLoader)
	m.updater = f
	return m
}

// pressCmd sends one key and returns the command it produced.
func pressCmd(t *testing.T, m Model, key string) (Model, tea.Cmd) {
	t.Helper()
	var msg tea.KeyMsg
	switch key {
	case "enter":
		msg = tea.KeyMsg{Type: tea.KeyEnter}
	case "esc":
		msg = tea.KeyMsg{Type: tea.KeyEsc}
	case "ctrl+c":
		msg = tea.KeyMsg{Type: tea.KeyCtrlC}
	default:
		msg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(key)}
	}
	next, cmd := m.Update(msg)
	return next.(Model), cmd
}

// deliver runs a command (as Bubble Tea would, off the update loop) and
// feeds its message back.
func deliver(t *testing.T, m Model, cmd tea.Cmd) Model {
	t.Helper()
	if cmd == nil {
		t.Fatal("expected a command")
	}
	next, _ := m.Update(cmd())
	return next.(Model)
}

func newerPlan() update.Plan {
	return update.Plan{Current: "0.2.0", Target: "0.3.0", Available: true, ReleaseURL: update.ReleasesURL + "/tag/v0.3.0"}
}

func TestUpdateCheckConfirmInstall(t *testing.T) {
	f := &fakeUpdater{plan: newerPlan()}
	m := listModel(t, f)
	if v := m.View(); !strings.Contains(v, "Check for updates") || !strings.Contains(v, "u: update") {
		t.Fatal("list lacks the update entry")
	}
	// The menu entry starts a background check without blocking Update.
	m.cursor = m.profileCount() + listUpdate
	m, cmd := pressCmd(t, m, "enter")
	if m.screen != screenUpdate || !strings.Contains(m.View(), "Checking for updates…") {
		t.Fatalf("screen = %v", m.screen)
	}
	m = deliver(t, m, cmd)
	v := m.View()
	if m.upd.phase != updateConfirm || m.cursor != int(updateCancel) || !strings.Contains(v, "v0.2.0") ||
		!strings.Contains(v, "v0.3.0") || !strings.Contains(v, update.ReleasesURL+"/tag/v0.3.0") || !strings.Contains(v, "Install v0.3.0") {
		t.Fatalf("confirm screen:\n%s", v)
	}
	// Enter on the default (Cancel) changes nothing.
	m = press(t, m, "enter")
	if m.screen != screenList || f.installs != 0 || !strings.Contains(m.status, "cancelled") {
		t.Fatalf("cancel: %v %q", m.screen, m.status)
	}

	m, cmd = pressCmd(t, m, "u")
	m = deliver(t, m, cmd)
	m, cmd = pressCmd(t, press(t, m, "k"), "enter")
	if m.upd.phase != updateInstalling || !strings.Contains(m.View(), "Downloading and verifying v0.3.0…") {
		t.Fatalf("installing: %v\n%s", m.upd.phase, m.View())
	}
	m = deliver(t, m, cmd)
	if m.screen != screenList || f.installs != 1 || m.errMsg != "" ||
		m.status != "Updated oc-profiles v0.2.0 → v0.3.0 (previous binary kept as /x/oc-profiles.old). Restart oc-profiles to use v0.3.0." {
		t.Fatalf("after install: %v %q %q", m.screen, m.status, m.errMsg)
	}
}

func TestUpdateEscCancels(t *testing.T) {
	f := &fakeUpdater{plan: newerPlan()}
	m := listModel(t, f)

	// Esc while checking cancels the context; the flow ends when the
	// command reports back.
	m, cmd := pressCmd(t, m, "u")
	m = press(t, m, "esc")
	if m.screen != screenUpdate || !strings.Contains(m.View(), "Cancelling…") {
		t.Fatalf("esc while checking: %v", m.screen)
	}
	m = deliver(t, m, cmd)
	if f.checkCtx.Err() == nil || m.screen != screenList || m.status != "Update check cancelled." {
		t.Fatalf("after cancel: %v %q %q", m.screen, m.status, m.errMsg)
	}

	// Esc while installing cancels before anything is replaced.
	m, cmd = pressCmd(t, m, "u")
	m = deliver(t, m, cmd)
	m, cmd = pressCmd(t, press(t, m, "k"), "enter")
	m = press(t, m, "esc")
	m = deliver(t, m, cmd)
	if f.installs != 0 || m.screen != screenList || m.status != "Update cancelled; nothing changed." {
		t.Fatalf("install cancel: %d %v %q", f.installs, m.screen, m.status)
	}

	// Esc on the confirmation goes back.
	m, cmd = pressCmd(t, m, "u")
	m = press(t, deliver(t, m, cmd), "esc")
	if m.screen != screenList || f.installs != 0 {
		t.Fatal("esc on confirm")
	}
}

func TestUpdateErrorsAndUpToDate(t *testing.T) {
	f := &fakeUpdater{preflightErr: update.ErrNotReleaseBuild}
	m := listModel(t, f)
	m, cmd := pressCmd(t, m, "u")
	if cmd != nil || m.screen != screenList || !strings.Contains(m.View(), update.GoInstallCommand) {
		t.Fatalf("refusal: cmd=%v screen=%v err=%q", cmd != nil, m.screen, m.errMsg)
	}

	f.preflightErr = nil
	f.checkErr = errors.New("unexpected HTTP status 503")
	m, cmd = pressCmd(t, m, "u")
	m = deliver(t, m, cmd)
	if m.screen != screenList || !strings.Contains(m.errMsg, "Update check failed: unexpected HTTP status 503") {
		t.Fatalf("check error: %q", m.errMsg)
	}

	f.checkErr = nil
	f.plan = update.Plan{Current: "0.3.0", Target: "0.3.0"}
	m, cmd = pressCmd(t, m, "u")
	m = deliver(t, m, cmd)
	if m.screen != screenList || m.errMsg != "" || m.status != "oc-profiles v0.3.0 is up to date (latest release: v0.3.0)." {
		t.Fatalf("up to date: %q %q", m.status, m.errMsg)
	}

	f.plan = newerPlan()
	f.installErr = errors.New("release v0.3.0 is not signed yet")
	m, cmd = pressCmd(t, m, "u")
	m, cmd = pressCmd(t, press(t, deliver(t, m, cmd), "k"), "enter")
	m = deliver(t, m, cmd)
	if m.screen != screenList || !strings.Contains(m.errMsg, "Update failed (the installed binary is unchanged): release v0.3.0 is not signed yet") {
		t.Fatalf("install error: %q", m.errMsg)
	}

	m.updater = nil
	if m, _ = pressCmd(t, m, "u"); !strings.Contains(m.errMsg, "not available") {
		t.Fatalf("nil updater: %q", m.errMsg)
	}
}

// isQuit reports whether cmd is tea.Quit.
func isQuit(cmd tea.Cmd) bool {
	if cmd == nil {
		return false
	}
	_, ok := cmd().(tea.QuitMsg)
	return ok
}

// confirmScreen checks for an update and stops at the confirmation, with
// the cursor on Install.
func confirmScreen(t *testing.T, m Model) Model {
	t.Helper()
	m, cmd := pressCmd(t, m, "u")
	m = press(t, deliver(t, m, cmd), "k")
	if m.upd.phase != updateConfirm || m.cursor != int(updateInstall) {
		t.Fatalf("not on the confirmation: %v %d", m.upd.phase, m.cursor)
	}
	return m
}

func TestUpdateKeyAndMenuEntryStartCheck(t *testing.T) {
	for _, start := range []func(t *testing.T, m Model) (Model, tea.Cmd){
		func(t *testing.T, m Model) (Model, tea.Cmd) { return pressCmd(t, m, "u") },
		func(t *testing.T, m Model) (Model, tea.Cmd) {
			m.cursor = m.profileCount() + listUpdate
			return pressCmd(t, m, "enter")
		},
	} {
		f := &fakeUpdater{plan: newerPlan()}
		m, cmd := start(t, listModel(t, f))
		if cmd == nil || m.screen != screenUpdate || m.upd.phase != updateChecking || f.checks != 0 {
			t.Fatalf("cmd=%v screen=%v phase=%v checks=%d", cmd != nil, m.screen, m.upd.phase, f.checks)
		}
		if m = deliver(t, m, cmd); f.checks != 1 || m.upd.phase != updateConfirm {
			t.Fatalf("checks=%d phase=%v", f.checks, m.upd.phase)
		}
	}
}

func TestUpdateIgnoresStaleResults(t *testing.T) {
	f := &fakeUpdater{plan: newerPlan()}
	m := listModel(t, f)
	m, cmd := pressCmd(t, m, "u")
	stale := cmd()
	m = press(t, m, "esc") // cancel run 1; its result has not arrived yet
	m = deliver(t, m, func() tea.Msg { return updateCheckedMsg{seq: m.upd.seq, err: context.Canceled} })
	if m.screen != screenList {
		t.Fatalf("screen = %v", m.screen)
	}

	m, cmd = pressCmd(t, m, "u") // run 2
	next, _ := m.Update(stale)
	m = next.(Model)
	if m.screen != screenUpdate || m.upd.phase != updateChecking {
		t.Fatalf("stale check result applied: %v %v", m.screen, m.upd.phase)
	}
	m = deliver(t, m, cmd)
	m, cmd = pressCmd(t, press(t, m, "k"), "enter")
	next, _ = m.Update(updateInstalledMsg{seq: m.upd.seq - 1, res: update.Result{To: "9.9.9"}})
	if m = next.(Model); m.upd.phase != updateInstalling || m.updatedTo != "" {
		t.Fatalf("stale install result applied: %v %q", m.upd.phase, m.updatedTo)
	}
	if m = deliver(t, m, cmd); m.updatedTo != "0.3.0" {
		t.Fatalf("updatedTo = %q", m.updatedTo)
	}
}

func TestUpdateAfterSuccessAsksForRestart(t *testing.T) {
	f := &fakeUpdater{plan: newerPlan()}
	m := confirmScreen(t, listModel(t, f))
	m, cmd := pressCmd(t, m, "enter")
	m = deliver(t, m, cmd)
	if f.installs != 1 {
		t.Fatal("not installed")
	}
	checks := f.checks
	want := "Already updated to v0.3.0. Restart oc-profiles to use v0.3.0."
	m, cmd = pressCmd(t, m, "u")
	if cmd != nil || m.screen != screenList || m.status != want {
		t.Fatalf("u after update: cmd=%v screen=%v status=%q", cmd != nil, m.screen, m.status)
	}
	m.cursor = m.profileCount() + listUpdate
	m, cmd = pressCmd(t, m, "enter")
	if cmd != nil || m.screen != screenList || m.status != want || f.checks != checks || f.installs != 1 {
		t.Fatalf("menu after update: cmd=%v status=%q checks=%d installs=%d", cmd != nil, m.status, f.checks, f.installs)
	}
}

func TestCtrlCDuringCheckQuitsAtOnce(t *testing.T) {
	f := &fakeUpdater{plan: newerPlan()}
	m, cmd := pressCmd(t, listModel(t, f), "u")
	_, quit := pressCmd(t, m, "ctrl+c")
	if !isQuit(quit) {
		t.Fatal("ctrl+c while checking did not quit")
	}
	cmd() // the abandoned check sees a cancelled context
	if f.checkCtx.Err() == nil {
		t.Fatal("check context not cancelled")
	}
}

func TestCtrlCDuringInstallWaitsForCompletion(t *testing.T) {
	for _, swapped := range []bool{false, true} {
		f := &fakeUpdater{plan: newerPlan(), ignoreCancel: swapped}
		m := confirmScreen(t, listModel(t, f))
		m, install := pressCmd(t, m, "enter")

		m, cmd := pressCmd(t, m, "ctrl+c")
		if cmd != nil || m.screen != screenUpdate || !strings.Contains(m.View(), "Finishing update…") {
			t.Fatalf("ctrl+c quit before the install finished: cmd=%v\n%s", cmd != nil, m.View())
		}
		// Neither a second Ctrl+C nor Esc cuts it short.
		if m, cmd = pressCmd(t, m, "ctrl+c"); cmd != nil {
			t.Fatal("second ctrl+c quit")
		}
		if m, cmd = pressCmd(t, m, "esc"); cmd != nil || m.screen != screenUpdate {
			t.Fatal("esc ended the wait")
		}

		next, quit := m.Update(install())
		m = next.(Model)
		if !isQuit(quit) {
			t.Fatal("did not quit after the install finished")
		}
		if f.installCtx.Err() == nil {
			t.Fatal("install context not cancelled")
		}
		switch {
		case swapped && (f.installs != 1 || !strings.Contains(m.exitNote, "Restart oc-profiles to use v0.3.0")):
			t.Fatalf("finished install: installs=%d note=%q", f.installs, m.exitNote)
		case !swapped && (f.installs != 0 || m.exitNote != update.CancelledMessage):
			t.Fatalf("cancelled install: installs=%d note=%q", f.installs, m.exitNote)
		}
	}
}

func TestEscDuringCheckWinsOverLateSuccess(t *testing.T) {
	f := &fakeUpdater{plan: newerPlan(), checkIgnoresCancel: true}
	m := listModel(t, f)
	m, cmd := pressCmd(t, m, "u")
	m = press(t, m, "esc")
	m = deliver(t, m, cmd) // the check succeeded anyway
	if m.screen != screenList || m.status != update.CheckCancelledMessage || m.upd.phase == updateConfirm {
		t.Fatalf("late success after esc: screen=%v phase=%v status=%q", m.screen, m.upd.phase, m.status)
	}

	// The next run starts clean: no leftover "Cancelling…" state.
	m = confirmScreen(t, m)
	m, _ = pressCmd(t, m, "enter")
	if m.upd.cancelling || !strings.Contains(m.View(), "Downloading and verifying v0.3.0…") {
		t.Fatalf("stale cancelling state:\n%s", m.View())
	}
	if m = press(t, m, "esc"); !strings.Contains(m.View(), "Cancelling…") {
		t.Fatal("esc during install ignored")
	}
}

func TestInstallFailureAfterEscReportsRealError(t *testing.T) {
	f := &fakeUpdater{plan: newerPlan(), ignoreCancel: true, installErr: errors.New("release verification failed: sha256 mismatch")}
	m := confirmScreen(t, listModel(t, f))
	m, cmd := pressCmd(t, m, "enter")
	m = press(t, m, "esc")
	m = deliver(t, m, cmd)
	if m.status != "" || m.errMsg != update.FailureMessage(f.installErr) {
		t.Fatalf("status=%q err=%q", m.status, m.errMsg)
	}
}

func TestQuitRequestsDuringInstallWait(t *testing.T) {
	f := &fakeUpdater{plan: newerPlan()}
	m := confirmScreen(t, listModel(t, f))
	m, install := pressCmd(t, m, "enter")

	// Quits Bubble Tea would act on before the model sees them are turned
	// into quit requests while installing.
	for _, msg := range []tea.Msg{tea.QuitMsg{}, tea.InterruptMsg{}} {
		if got := filterQuit(m, msg); got != (quitRequestMsg{}) {
			t.Fatalf("filterQuit(%T) = %T during install", msg, got)
		}
	}
	// An OS signal (forwarded as quitRequestMsg) waits for the install.
	next, cmd := m.Update(quitRequestMsg{})
	m = next.(Model)
	if cmd != nil || !m.upd.quitAfter || !strings.Contains(m.View(), "Finishing update…") {
		t.Fatalf("signal during install: cmd=%v\n%s", cmd != nil, m.View())
	}
	next, cmd = m.Update(install())
	if m = next.(Model); !isQuit(cmd) || m.exitNote != update.CancelledMessage {
		t.Fatalf("after install: quit=%v note=%q", isQuit(cmd), m.exitNote)
	}

	// Outside an install, quits pass through and signals quit at once.
	if got := filterQuit(m, tea.QuitMsg{}); got != (tea.QuitMsg{}) {
		t.Fatalf("filterQuit outside install = %T", got)
	}
	if _, cmd := m.Update(quitRequestMsg{}); !isQuit(cmd) {
		t.Fatal("signal outside an install did not quit")
	}
}
