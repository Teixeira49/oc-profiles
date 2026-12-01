package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/Teixeira49/oc-profiles/internal/update"
)

type updatePhase int

const (
	updateChecking updatePhase = iota
	updateConfirm
	updateInstalling
)

// updateOption is a row of the update confirmation.
type updateOption int

const (
	updateInstall updateOption = iota
	updateCancel
)

// updateOptions labels the confirmation rows, indexed by updateOption.
func updateOptions(p update.Plan) []string {
	return []string{"Install " + update.DisplayVersion(p.Target), "Cancel"}
}

// updateState holds the check → confirm → install flow. Network work runs
// in tea.Cmds; Esc cancels it through the context and the flow waits for
// the command to report back, so the outcome shown is always the real one.
type updateState struct {
	phase      updatePhase
	plan       update.Plan
	cancel     context.CancelFunc
	cancelling bool // Esc pressed in the current phase; reset on every phase change
	quitAfter  bool // quit requested during the install: quit once it has finished
	seq        int  // results of an older run are ignored
}

// installing reports whether an install command is in flight.
func (m Model) installing() bool {
	return m.screen == screenUpdate && m.upd.phase == updateInstalling
}

type updateCheckedMsg struct {
	seq  int
	plan update.Plan
	err  error
}

type updateInstalledMsg struct {
	seq int
	res update.Result
	err error
}

// quitRequestMsg is an OS signal (SIGINT, SIGTERM, SIGHUP) delivered to the
// program by Run, or a quit that arrived while an install was in flight.
type quitRequestMsg struct{}

// startUpdateCheck refuses binaries that cannot update themselves before
// any network access, then checks the latest release in the background.
//
// Once an update has been installed, the running binary is stale: another
// install would replace <binary>.old (the only copy of the previous
// version), so the user is asked to restart instead.
func (m *Model) startUpdateCheck() tea.Cmd {
	m.status, m.errMsg = "", ""
	if m.updatedTo != "" {
		m.status = update.AlreadyUpdatedMessage(m.updatedTo)
		return nil
	}
	if m.updater == nil {
		m.errMsg = "Self-update is not available in this build."
		return nil
	}
	if err := m.updater.Preflight(); err != nil {
		m.errMsg = "Cannot update: " + err.Error()
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.upd = updateState{phase: updateChecking, cancel: cancel, seq: m.upd.seq + 1}
	m.screen = screenUpdate
	m.cursor = 0
	u, seq := m.updater, m.upd.seq
	return func() tea.Msg {
		plan, err := u.Check(ctx, "")
		return updateCheckedMsg{seq: seq, plan: plan, err: err}
	}
}

func (m Model) onUpdateChecked(msg updateCheckedMsg) (tea.Model, tea.Cmd) {
	if msg.seq != m.upd.seq || m.screen != screenUpdate || m.upd.phase != updateChecking {
		return m, nil
	}
	m.upd.cancel()
	switch {
	// Esc was pressed: the user asked to stop, even if the check made it.
	case m.upd.cancelling || errors.Is(msg.err, context.Canceled):
		m.endUpdate(update.CheckCancelledMessage, "")
	case msg.err != nil:
		m.endUpdate("", "Update check failed: "+msg.err.Error())
	case !msg.plan.NeedsInstall():
		m.endUpdate(update.UpToDateMessage(msg.plan), "")
	default:
		m.upd.plan = msg.plan
		m.upd.phase, m.upd.cancelling = updateConfirm, false
		m.cursor = int(updateCancel)
	}
	return m, nil
}

func (m Model) onUpdateInstalled(msg updateInstalledMsg) (tea.Model, tea.Cmd) {
	if msg.seq != m.upd.seq || !m.installing() {
		return m, nil
	}
	m.upd.cancel()
	switch {
	// Only a real cancellation counts as one: a failure that happened
	// while Esc was pending is still reported as the failure it is.
	case errors.Is(msg.err, context.Canceled):
		m.endUpdate(update.CancelledMessage, "")
	case msg.err != nil:
		m.endUpdate("", update.FailureMessage(msg.err))
	default:
		if msg.res.Warning != "" {
			m.warnings = append(m.warnings, msg.res.Warning)
		}
		m.updatedTo = msg.res.To
		m.endUpdate(update.UpdatedMessage(msg.res)+" "+update.RestartMessage(msg.res.To), "")
	}
	if m.upd.quitAfter {
		m.exitNote = strings.TrimSpace(m.status + " " + m.errMsg)
		return m, tea.Quit
	}
	return m, nil
}

// quitOrFinishUpdate handles every request to quit: Ctrl+C, OS signals and
// quits arriving during an install. Outside an install it quits at once
// (a check is read-only, so it is just cancelled). During an install it
// cancels what can still be cancelled but waits for the install to report
// back before quitting, so the binary swap and temp-file cleanup are never
// cut short.
func (m Model) quitOrFinishUpdate() (tea.Model, tea.Cmd) {
	if m.installing() {
		if !m.upd.quitAfter {
			m.upd.quitAfter = true
			m.upd.cancel()
		}
		return m, nil
	}
	if m.upd.cancel != nil {
		m.upd.cancel()
	}
	return m, tea.Quit
}

// filterQuit is the program's message filter: Bubble Tea ends the program
// on tea.QuitMsg and tea.InterruptMsg before the model sees them, so while
// an install is in flight they become quitRequestMsg instead.
func filterQuit(model tea.Model, msg tea.Msg) tea.Msg {
	m, ok := model.(Model)
	if !ok || !m.installing() {
		return msg
	}
	switch msg.(type) {
	case tea.QuitMsg, tea.InterruptMsg:
		return quitRequestMsg{}
	}
	return msg
}

// endUpdate returns to the profile list with a status or an error.
func (m *Model) endUpdate(status, errMsg string) {
	m.status, m.errMsg = status, errMsg
	m.screen = screenList
	m.cursor = 0
}

func (m Model) onUpdateKey(key string) (tea.Model, tea.Cmd) {
	if m.upd.phase != updateConfirm {
		if key == "esc" && !m.upd.cancelling && !m.upd.quitAfter {
			m.upd.cancelling = true
			m.upd.cancel()
		}
		return m, nil
	}
	switch key {
	case "up", "k", "down", "j":
		m.cursor = navigate(key, m.cursor, len(updateOptions(m.upd.plan)))
	case "esc":
		m.endUpdate(update.CancelledMessage, "")
	case "enter":
		if updateOption(m.cursor) != updateInstall {
			m.endUpdate(update.CancelledMessage, "")
			return m, nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		m.upd.phase, m.upd.cancel, m.upd.cancelling = updateInstalling, cancel, false
		u, plan, seq := m.updater, m.upd.plan, m.upd.seq
		return m, func() tea.Msg {
			res, err := u.Install(ctx, plan)
			return updateInstalledMsg{seq: seq, res: res, err: err}
		}
	}
	return m, nil
}

func (m Model) viewUpdate() string {
	u := m.upd
	var b strings.Builder
	b.WriteString(titleStyle.Render("Check for Updates"))
	b.WriteString("\n\n")
	switch u.phase {
	case updateChecking, updateInstalling:
		text := "Checking for updates…"
		if u.phase == updateInstalling {
			text = fmt.Sprintf("Downloading and verifying %s…", update.DisplayVersion(u.plan.Target))
		}
		help := "esc: cancel"
		switch {
		case u.quitAfter:
			text, help = "Finishing update… oc-profiles will quit when it is done.", "please wait"
		case u.cancelling:
			text = "Cancelling…"
		}
		b.WriteString(subtextStyle.Render(text))
		b.WriteString("\n\n")
		b.WriteString(helpStyle.Render(help))
		return b.String()
	}
	for i, f := range update.PlanSummary(u.plan) {
		value := unselectedStyle.Render(f.Value)
		if i == 1 { // the release to install
			value = selectedStyle.Render(f.Value)
		}
		b.WriteString(subtextStyle.Render(fmt.Sprintf("%-16s ", f.Label+":")))
		b.WriteString(value)
		b.WriteString("\n")
	}
	b.WriteString("\n")
	if u.plan.Notice != "" {
		b.WriteString(warningStyle.Render(u.plan.Notice))
		b.WriteString("\n\n")
	}
	b.WriteString(subtextStyle.Render("The release is verified against the oc-profiles signing key before it replaces this binary;"))
	b.WriteString("\n")
	b.WriteString(subtextStyle.Render("the current binary is kept as <path>.old."))
	b.WriteString("\n\n")
	b.WriteString(renderOptions(updateOptions(u.plan), m.cursor))
	b.WriteString("\n")
	b.WriteString(helpStyle.Render("j/k: navigate • enter: confirm • esc: back"))
	return b.String()
}
