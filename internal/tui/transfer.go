package tui

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/Teixeira49/oc-profiles/internal/backup"
	"github.com/Teixeira49/oc-profiles/internal/core"
)

// defaultTransferPath is offered by the export/import path input.
const defaultTransferPath = "~/oc-profiles-export.json"

type pathAction int

const (
	pathExport pathAction = iota
	pathImport
)

// Option indices of the transfer screens.
const (
	exportOverwrite = 0 // export confirm: Overwrite, Cancel
	exportCancel    = 1

	modeMerge   = 0 // import mode: Merge, Replace, Cancel
	modeReplace = 1
	modeCancel  = 2
	modeCount   = 3

	conflictOverwrite = 0 // conflict: Overwrite, Skip
	conflictSkip      = 1

	replaceConfirm = 0 // replace confirm: Replace & Sync, Cancel
	replaceCancel  = 1
)

// transferState holds the export/import flow.
type transferState struct {
	action   pathAction
	input    []rune
	pos      int
	err      string
	back     screen // where the flow returns when it ends
	path     string // expanded path being exported/imported
	plan     core.ImportPlan
	conflict int // index into plan.Conflict
	decide   map[string]bool
}

// expandHome turns a leading "~" into the user's home directory.
func expandHome(path string) string {
	if path == "~" || strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(path, "~"))
		}
	}
	return path
}

func (m *Model) startPath(action pathAction) {
	m.transfer = transferState{action: action, input: []rune(defaultTransferPath), back: m.screen}
	m.transfer.pos = len(m.transfer.input)
	m.status, m.errMsg = "", ""
	if action == pathImport {
		m.warnings = nil
	}
	m.screen = screenPath
	m.cursor = 0
}

// leaveTransfer returns to the screen the flow started from.
func (m *Model) leaveTransfer() {
	m.screen = m.transfer.back
	m.cursor = 0
}

func (m Model) updatePath(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	t := &m.transfer
	switch msg.String() {
	case "esc":
		m.leaveTransfer()
		return m, nil
	case "enter":
		raw := strings.TrimSpace(string(t.input))
		if raw == "" {
			t.err = "enter a file path"
			return m, nil
		}
		t.path = expandHome(raw)
		t.err = ""
		if t.action == pathExport {
			exists, err := core.ExportTargetExists(t.path)
			switch {
			case err != nil:
				t.err = err.Error()
			case exists:
				m.screen = screenExportConfirm
				m.cursor = exportCancel
			default:
				m.runExport(false)
			}
			return m, nil
		}
		m.loadImport()
		return m, nil
	}
	if editText(&t.input, &t.pos, msg, false) {
		t.err = ""
	}
	return m, nil
}

// --- export ---------------------------------------------------------------

func (m *Model) runExport(force bool) {
	names, err := core.ExportStore(m.paths, m.transfer.path, backup.Version, force)
	if err != nil {
		m.transfer.err = err.Error()
		m.screen = screenPath
		return
	}
	m.status = fmt.Sprintf("Exported %s to %s.", core.CountNoun(len(names), "profile"), m.transfer.path)
	m.errMsg = ""
	m.leaveTransfer()
}

func (m Model) updateExportConfirm(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "up", "k", "down", "j":
		m.cursor = navigate(key, m.cursor, 2)
	case "esc":
		m.screen = screenPath
	case "enter":
		if m.cursor == exportOverwrite {
			m.runExport(true)
		} else {
			m.screen = screenPath
		}
	}
	return m, nil
}

// --- import ---------------------------------------------------------------

// loadImport validates the file against the store as it is on disk now and
// decides which question comes next.
func (m *Model) loadImport() {
	t := &m.transfer
	plan, err := core.LoadImportPlan(m.paths, t.path)
	if err != nil {
		t.err = err.Error()
		return
	}
	t.plan = plan
	t.decide = map[string]bool{}
	if !plan.NeedsMode() {
		m.commitImport(core.ImportMerge)
		return
	}
	m.screen = screenImportMode
	m.cursor = modeMerge
}

func (m Model) updateImportMode(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "up", "k", "down", "j":
		m.cursor = navigate(key, m.cursor, modeCount)
	case "esc":
		m.screen = screenPath
	case "enter":
		switch m.cursor {
		case modeMerge:
			m.transfer.decide = map[string]bool{}
			if len(m.transfer.plan.Conflict) > 0 {
				m.transfer.conflict = 0
				m.screen = screenImportConflict
				m.cursor = conflictSkip
				return m, nil
			}
			m.commitImport(core.ImportMerge)
		case modeReplace:
			m.screen = screenReplaceConfirm
			m.cursor = replaceCancel
		default:
			m.status = "Import cancelled; nothing changed."
			m.leaveTransfer()
		}
	}
	return m, nil
}

func (m Model) updateReplaceConfirm(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "up", "k", "down", "j":
		m.cursor = navigate(key, m.cursor, 2)
	case "esc":
		m.screen = screenImportMode
		m.cursor = modeReplace
	case "enter":
		if m.cursor == replaceConfirm {
			m.commitImport(core.ImportReplace)
		} else {
			m.screen = screenImportMode
			m.cursor = modeReplace
		}
	}
	return m, nil
}

func (m Model) updateImportConflict(key string) (tea.Model, tea.Cmd) {
	t := &m.transfer
	switch key {
	case "up", "k", "down", "j":
		m.cursor = navigate(key, m.cursor, 2)
	case "esc":
		m.screen = screenImportMode
		m.cursor = modeMerge
	case "enter":
		t.decide[t.plan.Conflict[t.conflict].Name] = m.cursor == conflictOverwrite
		t.conflict++
		if t.conflict < len(t.plan.Conflict) {
			m.cursor = conflictSkip
			return m, nil
		}
		m.commitImport(core.ImportMerge)
	}
	return m, nil
}

// commitImport resolves the plan, saves, applies and mirrors the store.
func (m *Model) commitImport(mode core.ImportMode) {
	t := &m.transfer
	outcome := t.plan.Resolve(mode, t.decide)
	if !outcome.Changed() && core.StoreExists(m.paths) {
		m.status = "Nothing to import: " + outcome.Summary() + "."
		m.errMsg = ""
		m.leaveTransfer()
		return
	}
	res, err := core.CommitImport(m.paths, outcome)
	if err != nil {
		m.status = ""
		m.errMsg = "Import failed: " + err.Error()
		if core.StoreExists(m.paths) {
			m.reloadStore()
			m.refreshPlan()
		}
		m.leaveTransfer()
		return
	}
	s, err := core.LoadStore(m.paths)
	if err != nil {
		m.errMsg = "Could not load the imported store: " + err.Error()
		m.leaveTransfer()
		return
	}
	m.store = s
	m.errMsg = ""
	m.warnings = append(m.warnings, res.SourceWarnings()...)
	m.warnings = append(m.warnings, res.Apply.Warnings...)
	m.status = fmt.Sprintf("%s profiles from %s: %s. %s %s", outcome.Verb(), t.path, outcome.Summary(), applySummary(res.Apply), m.snapshotNote())
	m.warnings = append(m.warnings, m.modelWarnings(outcome.ImportedModels())...)
	m.refreshPlan()
	m.screen = screenList
	m.cursor = 0
}

// modelWarnings flags imported models missing from the catalog the TUI
// loads in the background.
func (m Model) modelWarnings(models []string) []string {
	if len(models) == 0 {
		return nil
	}
	switch m.picker.status {
	case catalogFailed:
		reason := "`opencode models` failed"
		if m.picker.err != nil {
			reason = m.picker.err.Error()
		}
		return []string{core.ModelCheckSkipped(reason)}
	case catalogLoading:
		return []string{core.ModelCheckSkipped("model list still loading")}
	}
	if len(m.picker.catalog.Providers) == 0 {
		return []string{core.ModelCheckSkipped("`opencode models` returned no models")}
	}
	return core.ModelWarnings(m.picker.catalog.Missing(models))
}

// rename saves and applies a rename as one transaction: if apply fails, the
// store and opencode.json are both restored.
func (m *Model) rename(from, to string) {
	if err := m.store.Profiles.Rename(from, to); err != nil {
		m.errMsg = err.Error()
		return
	}
	s := m.store
	res, err := core.RunTransaction(m.paths, func() (*core.Store, error) { return s, s.SaveProfiles() })
	if err != nil {
		var rb *core.RolledBackError
		if errors.As(err, &rb) {
			m.errMsg = "Apply failed, rename rolled back: " + rb.Error()
		} else {
			m.errMsg = "Rename failed: " + err.Error()
		}
		m.status = ""
		m.reloadStore()
		m.renameTo = from
		m.refreshPlan()
		return
	}
	m.errMsg = ""
	m.warnings = append(m.warnings, res.Warnings...)
	m.status = fmt.Sprintf("Profile %q renamed to %q. %s %s", from, to, applySummary(res), m.snapshotNote())
	m.refreshPlan()
}

// --- views ----------------------------------------------------------------

func (m Model) viewPath() string {
	t := m.transfer
	var b strings.Builder
	if t.action == pathExport {
		b.WriteString(titleStyle.Render("Export Profiles"))
		b.WriteString("\n\n")
		b.WriteString(subtextStyle.Render("Writes every profile's model assignments to a file you can import on another computer."))
	} else {
		b.WriteString(titleStyle.Render("Import Profiles"))
		b.WriteString("\n\n")
		b.WriteString(subtextStyle.Render("Reads profiles from a file written by Export profiles (oc-profiles export)."))
	}
	b.WriteString("\n\n")
	b.WriteString(headingStyle.Render("File path:"))
	b.WriteString("\n\n")
	b.WriteString(textField(t.input, t.pos, t.err))
	b.WriteString(helpStyle.Render("enter: continue • esc: back"))
	return b.String()
}

func (m Model) viewExportConfirm() string {
	var b strings.Builder
	b.WriteString(titleStyle.Render("Export Profiles"))
	b.WriteString("\n\n")
	b.WriteString(warningStyle.Render(m.transfer.path + " already exists. Overwrite it?"))
	b.WriteString("\n\n")
	b.WriteString(renderOptions([]string{"Overwrite", "Cancel"}, m.cursor))
	b.WriteString("\n")
	b.WriteString(helpStyle.Render("j/k: navigate • enter: confirm • esc: back"))
	return b.String()
}

func (m Model) viewImportMode() string {
	pl := m.transfer.plan
	var b strings.Builder
	b.WriteString(titleStyle.Render("Import Profiles"))
	b.WriteString("\n\n")
	b.WriteString(subtextStyle.Render(fmt.Sprintf("%s holds %s; this computer has %d.", m.transfer.path,
		core.CountNoun(len(pl.Incoming.Profiles), "profile"), len(pl.Local.Profiles))))
	b.WriteString("\n\n")
	b.WriteString(unselectedStyle.Render(fmt.Sprintf("  New: %d   Identical: %d   Different: %d", len(pl.New), len(pl.Same), len(pl.Conflict))))
	b.WriteString("\n\n")
	b.WriteString(subtextStyle.Render("Merge adds new profiles and asks about each different one."))
	b.WriteString("\n")
	b.WriteString(subtextStyle.Render("Replace makes the imported profiles the whole set (profiles.json is kept as *.replaced-<time>)."))
	b.WriteString("\n\n")
	b.WriteString(renderOptions([]string{"Merge", "Replace", "Cancel"}, m.cursor))
	b.WriteString("\n")
	b.WriteString(helpStyle.Render("j/k: navigate • enter: confirm • esc: back"))
	return b.String()
}

func (m Model) viewReplaceConfirm() string {
	pl := m.transfer.plan
	var b strings.Builder
	b.WriteString(titleStyle.Render("Replace Profiles"))
	b.WriteString("\n\n")
	removed := pl.ReplaceRemoves()
	if len(removed) == 0 {
		b.WriteString(warningStyle.Render("No local profile is removed."))
	} else {
		b.WriteString(warningStyle.Render(fmt.Sprintf("Replace removes %s (and its agents in opencode.json):", core.CountNoun(len(removed), "local profile"))))
	}
	b.WriteString("\n\n")
	for _, n := range removed {
		b.WriteString(unselectedStyle.Render("  • " + n))
		b.WriteString("\n")
	}
	if names := pl.ConflictNames(); len(names) > 0 {
		b.WriteString("\n")
		b.WriteString(subtextStyle.Render("Overwritten with the imported models: " + strings.Join(names, ", ")))
		b.WriteString("\n")
	}
	b.WriteString("\n")
	b.WriteString(subtextStyle.Render("The current profiles.json is kept as profiles.json.replaced-<time>."))
	b.WriteString("\n\n")
	b.WriteString(renderOptions([]string{"Replace & Sync", "Cancel"}, m.cursor))
	b.WriteString("\n")
	b.WriteString(helpStyle.Render("j/k: navigate • enter: confirm • esc: back"))
	return b.String()
}

func (m Model) viewImportConflict() string {
	t := m.transfer
	c := t.plan.Conflict[t.conflict]
	var b strings.Builder
	b.WriteString(titleStyle.Render(fmt.Sprintf("Import Profiles (%d/%d)", t.conflict+1, len(t.plan.Conflict))))
	b.WriteString("\n\n")
	b.WriteString(warningStyle.Render(fmt.Sprintf("Profile %q already exists with different models.", c.Name)))
	b.WriteString("\n\n")
	rows := c.Compare()
	wRole, wLocal := len("Role"), len("Local")
	for _, r := range rows {
		wRole = max(wRole, len(r.Role.Label))
		wLocal = max(wLocal, len(r.LocalLabel()))
	}
	b.WriteString(headingStyle.Render(fmt.Sprintf("    %-*s  %-*s  %s", wRole, "Role", wLocal, "Local", "Imported")))
	b.WriteString("\n")
	for _, r := range rows {
		line := fmt.Sprintf("%-*s  %-*s  %s", wRole, r.Role.Label, wLocal, r.LocalLabel(), r.ImportedLabel())
		if r.Differs {
			b.WriteString(warningStyle.Render("  ≠ " + line))
		} else {
			b.WriteString(subtextStyle.Render("    " + line))
		}
		b.WriteString("\n")
	}
	b.WriteString("\n")
	b.WriteString(renderOptions([]string{"Overwrite with imported", "Skip (keep local)"}, m.cursor))
	b.WriteString("\n")
	b.WriteString(helpStyle.Render("j/k: navigate • enter: confirm • esc: back"))
	return b.String()
}
