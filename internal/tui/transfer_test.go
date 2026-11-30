package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Teixeira49/oc-profiles/internal/core"
)

func withCatalog(t *testing.T, m Model) Model {
	t.Helper()
	cat, _, _ := fakeLoader(context.Background())
	next, _ := m.Update(catalogMsg{cat: cat})
	return next.(Model)
}

func setPath(m Model, path string) Model {
	m.transfer.input = []rune(path)
	m.transfer.pos = len(m.transfer.input)
	return m
}

func writeExport(t *testing.T, ps ...core.Profile) string {
	t.Helper()
	data, err := core.MarshalExport(core.Profiles{Version: core.StoreVersion, Profiles: ps}, "test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "export.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestExportFlow(t *testing.T) {
	p := setup(t)
	if _, _, err := core.Import(p, core.ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	m := New(p, fakeLoader)
	if v := m.View(); !strings.Contains(v, "Export profiles") || !strings.Contains(v, "x: export") || !strings.Contains(v, "i: import") {
		t.Fatal("list missing export/import entries")
	}
	// The menu entry opens the path screen with a default path.
	m.cursor = m.profileCount() + listExport
	m = press(t, m, "enter")
	if m.screen != screenPath || string(m.transfer.input) != defaultTransferPath {
		t.Fatalf("screen = %v input = %q", m.screen, string(m.transfer.input))
	}
	if m = press(t, m, "esc"); m.screen != screenList {
		t.Fatal("esc did not go back")
	}

	file := filepath.Join(t.TempDir(), "out.json")
	m = setPath(press(t, m, "x"), file)
	m = press(t, m, "enter")
	if m.screen != screenList || !strings.Contains(m.status, "Exported 1 profile to "+file) {
		t.Fatalf("export: %v %q %q", m.screen, m.status, m.transfer.err)
	}
	ps, _, err := core.ParseExport(mustRead(t, file))
	if err != nil || ps.Find("base") < 0 {
		t.Fatalf("exported file: %v", err)
	}

	// Existing file: confirmation defaults to Cancel.
	os.WriteFile(file, []byte("keep"), 0o600)
	m = setPath(press(t, m, "x"), file)
	m = press(t, m, "enter")
	if m.screen != screenExportConfirm || m.cursor != 1 {
		t.Fatalf("screen = %v cursor = %d", m.screen, m.cursor)
	}
	m = press(t, m, "enter")
	if m.screen != screenPath || string(mustRead(t, file)) != "keep" {
		t.Fatal("cancel overwrote the file")
	}
	m = press(t, m, "enter", "k", "enter")
	if m.screen != screenList || string(mustRead(t, file)) == "keep" {
		t.Fatalf("overwrite failed: %q", m.transfer.err)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestImportFromFileIntoEmptyStore(t *testing.T) {
	p := setup(t)
	file := writeExport(t, core.Profile{Name: "moved", Models: map[string]core.Assignment{core.RoleOrchestrator: {Model: "openai/gpt-y", Variant: "high"}, core.RoleWorker: {Model: "nope/missing"}}})
	m := withCatalog(t, New(p, fakeLoader))
	if m.screen != screenImport || !strings.Contains(m.View(), "Import from file") {
		t.Fatal("no-store screen lacks Import from file")
	}
	m = press(t, m, "j", "enter")
	if m.screen != screenPath || m.transfer.action != pathImport {
		t.Fatalf("screen = %v", m.screen)
	}
	// Invalid file: error stays on the path screen.
	bad := filepath.Join(t.TempDir(), "bad.json")
	os.WriteFile(bad, []byte(`{"format": "x"}`), 0o600)
	m = press(t, setPath(m, bad), "enter")
	if m.screen != screenPath || !strings.Contains(m.transfer.err, "not an oc-profiles export file") {
		t.Fatalf("bad file: %v %q", m.screen, m.transfer.err)
	}
	// opencode.json already holds the marked "base" profile agents: they count
	// as local profiles, so the import asks merge or replace.
	m = press(t, setPath(m, file), "enter")
	if m.screen != screenImportMode || !strings.Contains(m.View(), "this computer has 1") {
		t.Fatalf("screen = %v err = %q", m.screen, m.transfer.err)
	}
	m = press(t, m, "enter") // Merge (no conflicts)
	if m.screen != screenList || m.errMsg != "" || m.store.Profiles.Find("moved") < 0 || m.store.Profiles.Find("base") < 0 {
		t.Fatalf("import: %v %q %q", m.screen, m.errMsg, m.transfer.err)
	}
	if !strings.Contains(m.status, "1 added") || !strings.Contains(m.status, "Backup #1") {
		t.Fatalf("status = %q", m.status)
	}
	if !strings.Contains(strings.Join(m.warnings, "\n"), `"nope/missing" is not available`) || strings.Contains(strings.Join(m.warnings, "\n"), "gpt-y") {
		t.Fatalf("warnings = %v", m.warnings)
	}
	if !core.StoreExists(p) || !strings.Contains(readConfig(t, p), `"odd-orchestrator-moved"`) {
		t.Fatal("store not created or not applied")
	}
}

func TestImportMergeWithConflictOverwrite(t *testing.T) {
	p := setup(t)
	if _, _, err := core.Import(p, core.ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	file := writeExport(t,
		core.Profile{Name: "base", Models: map[string]core.Assignment{core.RoleOrchestrator: {Model: "zai/glm"}, core.RoleJudgeA: {Model: "openai/gpt-y"}}},
		core.Profile{Name: "extra", Models: map[string]core.Assignment{}},
	)
	m := withCatalog(t, New(p, fakeLoader))
	m = setPath(press(t, m, "i"), file)
	m = press(t, m, "enter")
	if m.screen != screenImportMode || !strings.Contains(m.View(), "Different: 1") {
		t.Fatalf("screen = %v err = %q", m.screen, m.transfer.err)
	}
	// Cancel leaves everything unchanged.
	before := string(mustRead(t, p.ProfilesFile()))
	m = press(t, m, "j", "j", "enter")
	if m.screen != screenList || string(mustRead(t, p.ProfilesFile())) != before {
		t.Fatal("cancel changed the store")
	}

	m = setPath(press(t, m, "i"), file)
	m = press(t, m, "enter", "enter") // Merge
	if m.screen != screenImportConflict || m.cursor != 1 {
		t.Fatalf("screen = %v cursor = %d", m.screen, m.cursor)
	}
	v := m.View()
	for _, want := range []string{`Profile "base" already exists`, "Local", "Imported", "≠ Orchestrator", "openai/gpt-x", "zai/glm", "(global)", "Overwrite with imported"} {
		if !strings.Contains(v, want) {
			t.Fatalf("conflict view missing %q:\n%s", want, v)
		}
	}
	m = press(t, m, "k", "enter")
	if m.screen != screenList || m.errMsg != "" {
		t.Fatalf("commit: %v %q", m.screen, m.errMsg)
	}
	if !strings.Contains(m.status, "1 added, 1 overwritten, 0 skipped, 0 unchanged") {
		t.Fatalf("status = %q", m.status)
	}
	i := m.store.Profiles.Find("base")
	if i < 0 || m.store.Profiles.Profiles[i].Get(core.RoleOrchestrator).Model != "zai/glm" || m.store.Profiles.Find("extra") < 0 {
		t.Fatalf("store = %+v", m.store.Profiles)
	}
	if cfg := readConfig(t, p); !strings.Contains(cfg, `"jd-judge-a-base"`) || !strings.Contains(cfg, `"odd-orchestrator-extra"`) {
		t.Fatal("opencode.json not applied")
	}
}

// importStore sets up a store with "base" (openai/gpt-x) plus extra profiles.
func importStore(t *testing.T, extra ...core.Profile) (core.Paths, Model) {
	t.Helper()
	p := setup(t)
	s, _, err := core.Import(p, core.ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range extra {
		s.Profiles.Upsert(e)
	}
	if err := s.SaveProfiles(); err != nil {
		t.Fatal(err)
	}
	return p, withCatalog(t, New(p, fakeLoader))
}

func startImport(t *testing.T, m Model, file string) Model {
	t.Helper()
	return press(t, setPath(press(t, m, "i"), file), "enter")
}

func TestImportReplaceConfirmAndEsc(t *testing.T) {
	p, m := importStore(t, core.Profile{Name: "local-only", Models: map[string]core.Assignment{}})
	file := writeExport(t, core.Profile{Name: "base", Models: map[string]core.Assignment{core.RoleOrchestrator: {Model: "zai/glm"}}})
	before := string(mustRead(t, p.ProfilesFile()))

	m = startImport(t, m, file)
	if m.screen != screenImportMode {
		t.Fatalf("screen = %v err = %q", m.screen, m.transfer.err)
	}
	// Esc from the mode screen goes back to the path input.
	if m = press(t, m, "esc"); m.screen != screenPath {
		t.Fatalf("esc from mode: %v", m.screen)
	}
	m = press(t, m, "enter", "j", "enter") // Replace
	if m.screen != screenReplaceConfirm || m.cursor != replaceCancel {
		t.Fatalf("screen = %v cursor = %d", m.screen, m.cursor)
	}
	v := m.View()
	if !strings.Contains(v, "• local-only") || !strings.Contains(v, "Overwritten with the imported models: base") {
		t.Fatalf("confirm view:\n%s", v)
	}
	// Default (Cancel) and Esc both return to the mode screen unchanged.
	if m = press(t, m, "enter"); m.screen != screenImportMode || string(mustRead(t, p.ProfilesFile())) != before {
		t.Fatal("cancel did not go back unchanged")
	}
	m = press(t, m, "enter")
	if m = press(t, m, "esc"); m.screen != screenImportMode {
		t.Fatal("esc from confirm")
	}
	m = press(t, m, "enter", "k", "enter")
	if m.screen != screenList || m.errMsg != "" || !strings.Contains(m.status, "Replaced profiles") || !strings.Contains(m.status, "1 removed") {
		t.Fatalf("replace: %v %q %q", m.screen, m.status, m.errMsg)
	}
	if strings.Join(m.store.Profiles.Names(), ",") != "base" {
		t.Fatalf("store = %v", m.store.Profiles.Names())
	}
	if asides, _ := filepath.Glob(p.ProfilesFile() + ".replaced-*"); len(asides) != 1 {
		t.Fatalf("asides = %v", asides)
	}
}

func TestImportMultipleConflictsAndEsc(t *testing.T) {
	_, m := importStore(t, core.Profile{Name: "two", Models: map[string]core.Assignment{core.RoleOrchestrator: {Model: "openai/gpt-x"}}})
	file := writeExport(t,
		core.Profile{Name: "base", Models: map[string]core.Assignment{core.RoleOrchestrator: {Model: "zai/glm"}}},
		core.Profile{Name: "two", Models: map[string]core.Assignment{core.RoleOrchestrator: {Model: "openai/gpt-y"}}},
	)
	m = press(t, startImport(t, m, file), "enter") // Merge
	if m.screen != screenImportConflict || !strings.Contains(m.View(), "(1/2)") {
		t.Fatalf("screen = %v", m.screen)
	}
	// Esc from a conflict returns to the mode screen; nothing is decided.
	if m = press(t, m, "esc"); m.screen != screenImportMode {
		t.Fatal("esc from conflict")
	}
	m = press(t, m, "enter", "k", "enter") // overwrite base
	if m.screen != screenImportConflict || m.cursor != conflictSkip || !strings.Contains(m.View(), "(2/2)") {
		t.Fatalf("second conflict: %v cursor %d", m.screen, m.cursor)
	}
	m = press(t, m, "enter") // skip two (default)
	if !strings.Contains(m.status, "0 added, 1 overwritten, 1 skipped, 0 unchanged") {
		t.Fatalf("status = %q err = %q", m.status, m.errMsg)
	}
	get := func(n string) string {
		return m.store.Profiles.Profiles[m.store.Profiles.Find(n)].Get(core.RoleOrchestrator).Model
	}
	if get("base") != "zai/glm" || get("two") != "openai/gpt-x" {
		t.Fatalf("base=%s two=%s", get("base"), get("two"))
	}
}

func TestImportDirectCommitAndNothingToImport(t *testing.T) {
	p, m := importStore(t)
	// Only a new profile, no local-only ones: merge == replace, no question.
	file := writeExport(t,
		core.Profile{Name: "base", Models: map[string]core.Assignment{core.RoleOrchestrator: {Model: "openai/gpt-x"}}},
		core.Profile{Name: "fresh", Models: map[string]core.Assignment{}},
	)
	m = startImport(t, m, file)
	if m.screen != screenList || !strings.Contains(m.status, "1 added, 0 overwritten, 0 skipped, 1 unchanged") {
		t.Fatalf("direct commit: %v %q %q %q", m.screen, m.status, m.errMsg, m.transfer.err)
	}
	if !strings.Contains(readConfig(t, p), `"odd-orchestrator-fresh"`) {
		t.Fatal("not applied")
	}
	before := string(mustRead(t, p.ProfilesFile()))
	m = startImport(t, m, file)
	if m.screen != screenList || !strings.Contains(m.status, "Nothing to import") || string(mustRead(t, p.ProfilesFile())) != before {
		t.Fatalf("re-import: %v %q", m.screen, m.status)
	}
	// Missing file: error stays on the path screen.
	m = startImport(t, m, filepath.Join(t.TempDir(), "missing.json"))
	if m.screen != screenPath || m.transfer.err == "" {
		t.Fatalf("missing file: %v %q", m.screen, m.transfer.err)
	}
}

func TestImportCommitFailureReloadsStore(t *testing.T) {
	p, m := importStore(t)
	// A user agent sits at a key the imported profile needs: apply fails.
	cfg := strings.Replace(readConfig(t, p), `"jd-judge-a": {`, `"odd-worker-blocked": {"description": "mine", "mode": "subagent"},
    "jd-judge-a": {`, 1)
	if err := os.WriteFile(p.OpencodeJSON(), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	before := string(mustRead(t, p.ProfilesFile()))
	file := writeExport(t, core.Profile{Name: "blocked", Models: map[string]core.Assignment{}})
	m = press(t, startImport(t, m, file), "enter") // Merge
	if m.screen != screenList || !strings.Contains(m.errMsg, "import rolled back") {
		t.Fatalf("screen = %v err = %q", m.screen, m.errMsg)
	}
	if m.store.Profiles.Find("blocked") >= 0 || string(mustRead(t, p.ProfilesFile())) != before {
		t.Fatal("store not rolled back / reloaded")
	}
	if readConfig(t, p) != cfg {
		t.Fatal("opencode.json changed")
	}
}

func TestModelCheckWhileCatalogLoading(t *testing.T) {
	p := setup(t)
	m := New(p, fakeLoader) // catalog never delivered: still loading
	file := writeExport(t, core.Profile{Name: "fresh", Models: map[string]core.Assignment{core.RoleOrchestrator: {Model: "a/b"}}})
	m = press(t, setPath(press(t, m, "j", "enter"), file), "enter", "enter")
	if !strings.Contains(strings.Join(m.warnings, "\n"), "model check skipped: model list still loading") {
		t.Fatalf("warnings = %v status = %q err = %q", m.warnings, m.status, m.errMsg)
	}
}

func TestExportRefusesDirectory(t *testing.T) {
	_, m := importStore(t)
	dir := t.TempDir()
	m = press(t, setPath(press(t, m, "x"), dir), "enter")
	if m.screen != screenPath || !strings.Contains(m.transfer.err, "is a directory") {
		t.Fatalf("screen = %v err = %q", m.screen, m.transfer.err)
	}
}

func TestRenameShowsApplyWarningsAndRollback(t *testing.T) {
	p, m := importStore(t)
	m = press(t, m, "a")
	// An unmarked agent at a key the rename to "base-y" needs, and one at a
	// stale profile key that apply keeps with a warning.
	cfg := strings.Replace(readConfig(t, p), `"jd-judge-a": {`, `"odd-worker-base-y": {"description": "mine", "mode": "subagent"},
    "odd-worker-zzz": {"description": "mine too", "mode": "subagent"},
    "jd-judge-a": {`, 1)
	if err := os.WriteFile(p.OpencodeJSON(), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	before := string(mustRead(t, p.ProfilesFile()))
	m.cursor = m.store.Profiles.Find("base")
	m = press(t, m, "r", "-", "y", "enter", "enter")
	if !strings.Contains(m.errMsg, "Apply failed, rename rolled back") || !strings.Contains(m.errMsg, "odd-worker-base-y") {
		t.Fatalf("err = %q", m.errMsg)
	}
	if string(mustRead(t, p.ProfilesFile())) != before || m.store.Profiles.Find("base") < 0 || readConfig(t, p) != cfg {
		t.Fatal("rename not rolled back")
	}

	m.warnings = nil
	m.cursor = m.store.Profiles.Find("base")
	m = press(t, m, "r", "-", "x", "enter", "enter")
	if m.errMsg != "" || m.store.Profiles.Find("base-x") < 0 {
		t.Fatalf("rename: %q", m.errMsg)
	}
	if !strings.Contains(strings.Join(m.warnings, "\n"), `kept "odd-worker-zzz"`) {
		t.Fatalf("warnings = %v", m.warnings)
	}
}
