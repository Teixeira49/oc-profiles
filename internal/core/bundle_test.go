package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var exportTime = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

func sampleProfiles() Profiles {
	return Profiles{Version: StoreVersion, SDDCleanup: true, Profiles: []Profile{
		prof("work", map[string]Assignment{RoleOrchestrator: opus, RoleWorker: gpt, RoleFixAgent: fable}),
		prof("cheap", map[string]Assignment{RoleOrchestrator: fable}),
	}}
}

func TestExportRoundTrip(t *testing.T) {
	data, err := MarshalExport(sampleProfiles(), "1.2.3", exportTime)
	if err != nil {
		t.Fatal(err)
	}
	var doc ExportDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Format != ExportFormat || doc.Schema != ExportSchema || doc.Version != "1.2.3" || doc.CreatedAt != "2026-11-30T12:00:00Z" {
		t.Fatalf("header = %+v", doc)
	}
	if strings.Contains(string(data), "sddCleanup") || strings.Contains(string(data), "templates") {
		t.Fatalf("export carries local-only state:\n%s", data)
	}
	ps, info, err := ParseExport(data)
	if err != nil {
		t.Fatal(err)
	}
	if info.Version != "1.2.3" || ps.SDDCleanup {
		t.Fatalf("info = %+v cleanup = %v", info, ps.SDDCleanup)
	}
	if got := strings.Join(ps.Names(), ","); got != "cheap,work" {
		t.Fatalf("names = %s", got)
	}
	w := ps.Profiles[ps.Find("work")]
	if w.Get(RoleOrchestrator) != opus || w.Get(RoleWorker) != gpt || w.Get(RoleFixAgent) != fable || w.Get(RoleExplore).IsSet() {
		t.Fatalf("work = %+v", w)
	}
}

func TestParseExportRejectsTamperingAndBadDocuments(t *testing.T) {
	good, err := MarshalExport(sampleProfiles(), "dev", exportTime)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct{ data, want string }{
		"tampered":         {strings.Replace(string(good), "anthropic/opus", "anthropic/opuz", 1), "checksum mismatch"},
		"format":           {strings.Replace(string(good), ExportFormat, "something-else", 1), "not an oc-profiles export file"},
		"newer schema":     {strings.Replace(string(good), `"schema": 1`, `"schema": 2`, 1), "newer oc-profiles"},
		"store file":       {`{"version": 2, "profiles": []}`, "not an oc-profiles export file"},
		"garbage":          {"not json", "not an oc-profiles export file"},
		"unknown field":    {strings.Replace(string(good), `"schema": 1`, `"schema": 1, "extra": true`, 1), "unknown field"},
		"trailing data":    {string(good) + "{}", "unexpected data"},
		"trailing brace":   {string(good) + "}", "unexpected data"},
		"trailing bracket": {string(good) + "]", "unexpected data"},
		"too large":        {`{"format": "oc-profiles-export", "pad": "` + strings.Repeat("x", MaxExportBytes) + `"}`, "larger than"},
	}
	for name, c := range cases {
		if _, _, err := ParseExport([]byte(c.data)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

// rawExport builds a document with a valid checksum around arbitrary profiles JSON.
func rawExport(t *testing.T, profilesJSON string) []byte {
	t.Helper()
	payload := `{"profiles":` + profilesJSON + `}`
	sum, err := PayloadChecksum([]byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(ExportDocument{Format: ExportFormat, Schema: ExportSchema, SHA256: sum, Payload: json.RawMessage(payload)})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestParseExportValidatesProfiles(t *testing.T) {
	one := func(models string) string {
		return `{"version": 2, "profiles": [{"name": "p", "models": ` + models + `}]}`
	}
	many := make([]string, MaxExportProfiles+1)
	for i := range many {
		many[i] = fmt.Sprintf(`{"name": "p%d", "models": {}}`, i)
	}
	cases := map[string]string{
		"invalid name":       `{"version": 2, "profiles": [{"name": "Bad_Name", "models": {}}]}`,
		"reserved name":      `{"version": 2, "profiles": [{"name": "default", "models": {}}]}`,
		"long name":          `{"version": 2, "profiles": [{"name": "` + strings.Repeat("a", MaxProfileNameLen+1) + `", "models": {}}]}`,
		"duplicate":          `{"version": 2, "profiles": [{"name": "a", "models": {}}, {"name": "a", "models": {}}]}`,
		"store schema":       `{"version": 1, "profiles": []}`,
		"empty":              `{"version": 2, "profiles": []}`,
		"too many":           `{"version": 2, "profiles": [` + strings.Join(many, ",") + `]}`,
		"unknown field":      `{"version": 2, "profiles": [{"name": "p", "models": {}, "prompt": "x"}]}`,
		"unknown role":       one(`{"sdd-apply": {"model": "a/b"}}`),
		"model no slash":     one(`{"worker": {"model": "gpt"}}`),
		"model empty half":   one(`{"worker": {"model": "openai/"}}`),
		"model whitespace":   one(`{"worker": {"model": "openai/gpt x"}}`),
		"model control char": one(`{"worker": {"model": "openai/gpt\u001b[31m"}}`),
		"model too long":     one(`{"worker": {"model": "a/` + strings.Repeat("m", MaxModelLen) + `"}}`),
		"variant no model":   one(`{"worker": {"variant": "high"}}`),
		"variant newline":    one(`{"worker": {"model": "a/b", "variant": "hi\ngh"}}`),
	}
	for name, js := range cases {
		if _, _, err := ParseExport(rawExport(t, js)); err == nil || !strings.Contains(err.Error(), "invalid profiles") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	ps, _, err := ParseExport(rawExport(t, `{"version": 2, "sddCleanup": true, "profiles": [{"name": "ok"}, {"name": "b", "models": {"worker": {"model": "openrouter/anthropic/claude", "variant": "high"}}}]}`))
	if err != nil || ps.SDDCleanup || ps.Profiles[ps.Find("ok")].Models == nil {
		t.Fatalf("valid: %+v %v", ps, err)
	}
}

func TestReadExportFile(t *testing.T) {
	dir := t.TempDir()
	if _, err := ReadExportFile(dir); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("dir: %v", err)
	}
	big := filepath.Join(dir, "big.json")
	writeTestFile(t, big, make([]byte, MaxExportBytes+10))
	if _, err := ReadExportFile(big); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("big: %v", err)
	}
	if _, err := ReadExportFile(filepath.Join(dir, "missing.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing: %v", err)
	}
}

func TestPlanImportClassifies(t *testing.T) {
	local := Profiles{Version: StoreVersion, Profiles: []Profile{
		prof("same", map[string]Assignment{RoleOrchestrator: opus}),
		prof("diff", map[string]Assignment{RoleOrchestrator: opus, RoleJudgeA: gpt}),
		prof("local-only", nil),
	}}
	incoming := Profiles{Version: StoreVersion, Profiles: []Profile{
		prof("same", map[string]Assignment{RoleOrchestrator: opus}),
		prof("diff", map[string]Assignment{RoleOrchestrator: fable}),
		prof("fresh", map[string]Assignment{RoleWorker: gpt}),
	}}
	pl := PlanImport(local, incoming)
	if strings.Join(pl.New, ",") != "fresh" || strings.Join(pl.Same, ",") != "same" || strings.Join(pl.ConflictNames(), ",") != "diff" || !pl.NeedsMode() {
		t.Fatalf("plan = %+v", pl)
	}
	if got := strings.Join(pl.ReplaceRemoves(), ","); got != "local-only" {
		t.Fatalf("replace removes = %s", got)
	}
	rows := pl.Conflict[0].Compare()
	if len(rows) != len(Roles()) || rows[0].Role.ID != RoleOrchestrator || !rows[0].Differs || rows[1].Differs {
		t.Fatalf("rows = %+v", rows)
	}
	if rows[0].LocalLabel() != "anthropic/opus [high]" || rows[4].LocalLabel() != "openai/gpt-x [xhigh]" || rows[4].ImportedLabel() != "(global)" || rows[1].LocalLabel() != "(default)" {
		t.Fatalf("labels: %q %q %q", rows[0].LocalLabel(), rows[4].ImportedLabel(), rows[1].LocalLabel())
	}
	if PlanImport(Profiles{}, incoming).NeedsMode() {
		t.Fatal("empty local store needs no mode")
	}
	// Nothing to import (identical subset of a larger store): no question.
	sub := PlanImport(local, Profiles{Profiles: local.Profiles[:1]})
	if sub.NeedsMode() || sub.HasChanges() {
		t.Fatal("identical subset needs no mode")
	}
	// Only new profiles and no local-only ones: merge == replace.
	if PlanImport(Profiles{Profiles: local.Profiles[:1]}, Profiles{Profiles: []Profile{local.Profiles[0], prof("x", nil)}}).NeedsMode() {
		t.Fatal("merge and replace agree; no question expected")
	}
}

func TestResolveMergeAndReplace(t *testing.T) {
	local := Profiles{Version: StoreVersion, SDDCleanup: true, Profiles: []Profile{
		prof("same", map[string]Assignment{RoleOrchestrator: opus}),
		prof("a", map[string]Assignment{RoleOrchestrator: opus}),
		prof("b", map[string]Assignment{RoleOrchestrator: opus}),
		prof("local-only", nil),
	}}
	incoming := Profiles{Version: StoreVersion, Profiles: []Profile{
		prof("same", map[string]Assignment{RoleOrchestrator: opus}),
		prof("a", map[string]Assignment{RoleOrchestrator: gpt}),
		prof("b", map[string]Assignment{RoleOrchestrator: fable}),
		prof("fresh", map[string]Assignment{RoleWorker: {Model: "zai/glm"}}),
	}}
	pl := PlanImport(local, incoming)

	m := pl.Resolve(ImportMerge, map[string]bool{"a": true})
	if strings.Join(m.Profiles.Names(), ",") != "a,b,fresh,local-only,same" || !m.Profiles.SDDCleanup || m.Verb() != "Merged" {
		t.Fatalf("merge names = %v", m.Profiles.Names())
	}
	get := func(ps Profiles, n string) Assignment { return ps.Profiles[ps.Find(n)].Get(RoleOrchestrator) }
	if get(m.Profiles, "a") != gpt || get(m.Profiles, "b") != opus {
		t.Fatal("overwrite/skip not honored")
	}
	if m.Summary() != "1 added, 1 overwritten, 1 skipped, 1 unchanged" || !m.Changed() {
		t.Fatalf("summary = %q", m.Summary())
	}
	if got := strings.Join(m.ImportedModels(), ","); got != "openai/gpt-x,zai/glm" {
		t.Fatalf("imported models = %s", got)
	}

	skipAll := pl.Resolve(ImportMerge, nil)
	if get(skipAll.Profiles, "a") != opus || len(skipAll.Skipped) != 2 {
		t.Fatalf("skip all = %+v", skipAll)
	}
	if nothing := PlanImport(local, Profiles{Profiles: []Profile{local.Profiles[0]}}).Resolve(ImportMerge, nil); nothing.Changed() {
		t.Fatal("identical import reported a change")
	}

	r := pl.Resolve(ImportReplace, nil)
	if strings.Join(r.Profiles.Names(), ",") != "a,b,fresh,same" || get(r.Profiles, "b") != fable || r.Verb() != "Replaced" {
		t.Fatalf("replace names = %v", r.Profiles.Names())
	}
	if r.Summary() != "1 added, 2 overwritten, 0 skipped, 1 unchanged, 1 removed" || strings.Join(r.Removed, ",") != "local-only" {
		t.Fatalf("replace summary = %q", r.Summary())
	}
}

func TestExportStoreAndWriteExport(t *testing.T) {
	p := newPaths(t)
	writeDoc(t, p, wrapDoc(gentleAgents()))
	newStore(t, p, prof("work", map[string]Assignment{RoleOrchestrator: opus}))
	before := readTestFile(t, p.ProfilesFile())
	dir := t.TempDir()
	out := filepath.Join(dir, "export.json")
	names, err := ExportStore(p, out, "dev", false)
	if err != nil || strings.Join(names, ",") != "work" {
		t.Fatalf("export: %v %v", names, err)
	}
	if info, _ := os.Stat(out); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v", info.Mode())
	}
	if _, err := ExportStore(p, out, "dev", false); !errors.Is(err, ErrExportExists) || strings.Contains(err.Error(), "--force") {
		t.Fatalf("overwrite without force: %v", err)
	}
	if _, err := ExportStore(p, out, "dev", true); err != nil {
		t.Fatal(err)
	}
	if _, err := ExportStore(p, dir, "dev", true); err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Fatalf("directory target: %v", err)
	}
	if _, err := ExportStore(p, filepath.Join(dir, "nope", "x.json"), "dev", false); err == nil {
		t.Fatal("missing directory accepted")
	}
	if string(readTestFile(t, p.ProfilesFile())) != string(before) {
		t.Fatal("export changed the store")
	}
	newStore(t, p)
	if _, err := ExportStore(p, filepath.Join(dir, "empty.json"), "dev", false); err == nil || !strings.Contains(err.Error(), "no profiles") {
		t.Fatalf("empty store: %v", err)
	}
}

// breakTemplatesSave makes apply fail after it has written opencode.json:
// templates.json becomes a symlink to a stale snapshot in a read-only
// directory, so refreshing it fails.
func breakTemplatesSave(t *testing.T, p Paths) {
	t.Helper()
	ro := filepath.Join(t.TempDir(), "ro")
	writeTestFile(t, filepath.Join(ro, "templates.json"), []byte(`{"version": 2, "sources": {}}`+"\n"))
	if err := os.Remove(p.TemplatesFile()); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(ro, "templates.json"), p.TemplatesFile()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(ro, 0o755) })
}

func TestCommitImportCreatesStoreReplacesAndRollsBack(t *testing.T) {
	p := newPaths(t)
	writeDoc(t, p, wrapDoc(gentleAgents()))
	incoming := Profiles{Version: StoreVersion, Profiles: []Profile{prof("work", map[string]Assignment{RoleOrchestrator: opus})}}

	res, err := CommitImport(p, PlanImport(Profiles{}, incoming).Resolve(ImportMerge, nil))
	if err != nil || !res.CreatedStore || len(res.MissingSources) != 0 || len(res.MovedAside) != 0 {
		t.Fatalf("commit: %+v %v", res, err)
	}
	s, err := LoadStore(p)
	if err != nil || s.Profiles.Find("work") < 0 || !s.Sources.Has("gentle-orchestrator") {
		t.Fatalf("store: %v", err)
	}
	if !strings.Contains(string(readTestFile(t, p.OpencodeJSON())), `"odd-orchestrator-work"`) {
		t.Fatal("not applied")
	}

	// Merge that overwrites keeps the previous profiles.json aside.
	changed := Profiles{Version: StoreVersion, Profiles: []Profile{prof("work", map[string]Assignment{RoleOrchestrator: gpt})}}
	res, err = CommitImport(p, PlanImport(s.Profiles, changed).Resolve(ImportMerge, map[string]bool{"work": true}))
	if err != nil || len(res.MovedAside) != 1 || !strings.Contains(string(readTestFile(t, res.MovedAside[0])), "anthropic/opus") {
		t.Fatalf("merge overwrite: %+v %v", res, err)
	}

	// Replace keeps the previous profiles.json aside too.
	s, _ = LoadStore(p)
	repl := Profiles{Version: StoreVersion, Profiles: []Profile{prof("other", map[string]Assignment{RoleOrchestrator: gpt})}}
	res, err = CommitImport(p, PlanImport(s.Profiles, repl).Resolve(ImportReplace, nil))
	if err != nil || len(res.MovedAside) != 1 || !strings.Contains(res.MovedAside[0], "profiles.json.replaced-") {
		t.Fatalf("replace: %+v %v", res, err)
	}

	// An unmarked user agent at a needed key makes apply fail before writing.
	cfg := strings.Replace(string(readTestFile(t, p.OpencodeJSON())), `"gentle-ai-explore": {`, `"odd-explore-blocked": {"description": "mine"},
    "gentle-ai-explore": {`, 1)
	writeTestFile(t, p.OpencodeJSON(), []byte(cfg))
	before := readTestFile(t, p.ProfilesFile())
	cur, _ := LoadStore(p)
	blocked := Profiles{Version: StoreVersion, Profiles: []Profile{prof("blocked", nil)}}
	if _, err := CommitImport(p, PlanImport(cur.Profiles, blocked).Resolve(ImportReplace, nil)); err == nil || !strings.Contains(err.Error(), "import rolled back") {
		t.Fatalf("err = %v", err)
	}
	if string(readTestFile(t, p.ProfilesFile())) != string(before) {
		t.Fatal("store not rolled back")
	}
	matches, _ := filepath.Glob(p.ProfilesFile() + ".replaced-*")
	if len(matches) != 2 {
		t.Fatalf("rolled-back replace left aside files: %v", matches)
	}
}

func TestCommitImportRollsBackAfterOpencodeWrite(t *testing.T) {
	p := newPaths(t)
	writeDoc(t, p, wrapDoc(gentleAgents()))
	s := newStore(t, p, prof("work", map[string]Assignment{RoleOrchestrator: opus}))
	if _, err := s.Apply(); err != nil {
		t.Fatal(err)
	}
	cfgBefore := readTestFile(t, p.OpencodeJSON())
	profBefore := readTestFile(t, p.ProfilesFile())
	breakTemplatesSave(t, p)

	incoming := Profiles{Version: StoreVersion, Profiles: []Profile{prof("new-one", map[string]Assignment{RoleOrchestrator: gpt})}}
	_, err := CommitImport(p, PlanImport(s.Profiles, incoming).Resolve(ImportMerge, nil))
	if err == nil || !strings.Contains(err.Error(), "import rolled back") || !strings.Contains(err.Error(), "update template snapshot") {
		t.Fatalf("err = %v", err)
	}
	if string(readTestFile(t, p.OpencodeJSON())) != string(cfgBefore) {
		t.Fatal("opencode.json not restored after a post-write failure")
	}
	if string(readTestFile(t, p.ProfilesFile())) != string(profBefore) {
		t.Fatal("profiles.json not restored")
	}
}

func TestRunTransactionReportsFailedRollback(t *testing.T) {
	p := newPaths(t)
	writeDoc(t, p, wrapDoc(gentleAgents()))
	newStore(t, p, prof("work", nil))
	// A failed restore of opencode.json names the backup.
	tx, err := BeginTransaction(p)
	if err != nil {
		t.Fatal(err)
	}
	rbErr := tx.Rollback(ApplyResult{Backup: filepath.Join(t.TempDir(), "gone.bak")})
	if rbErr == nil || !strings.Contains(rbErr.Error(), "opencode.json may differ from the store; restore it from") {
		t.Fatalf("rollback err = %v", rbErr)
	}
}

func TestCommitImportDetectsStaleStore(t *testing.T) {
	p := newPaths(t)
	writeDoc(t, p, wrapDoc(gentleAgents()))
	s := newStore(t, p, prof("work", map[string]Assignment{RoleOrchestrator: opus}))
	o := PlanImport(s.Profiles, Profiles{Version: StoreVersion, Profiles: []Profile{prof("new-one", nil)}}).Resolve(ImportMerge, nil)
	// Someone edits the store between planning and committing.
	s.Profiles.Upsert(prof("sneaky", nil))
	if err := s.SaveProfiles(); err != nil {
		t.Fatal(err)
	}
	before := readTestFile(t, p.ProfilesFile())
	if _, err := CommitImport(p, o); !errors.Is(err, ErrStoreChanged) {
		t.Fatalf("err = %v", err)
	}
	if string(readTestFile(t, p.ProfilesFile())) != string(before) {
		t.Fatal("stale commit wrote the store")
	}
}

func TestCommitImportNewStoreRollsBackOnApplyFailure(t *testing.T) {
	p := newPaths(t)
	agents := gentleAgents()
	agents.Set("odd-explore-work", obj("description", "mine"))
	writeDoc(t, p, wrapDoc(agents))
	incoming := Profiles{Version: StoreVersion, Profiles: []Profile{prof("work", nil)}}
	if _, err := CommitImport(p, PlanImport(Profiles{}, incoming).Resolve(ImportMerge, nil)); err == nil || !strings.Contains(err.Error(), "import rolled back") {
		t.Fatalf("err = %v", err)
	}
	if StoreExists(p) || dirExists(p.StoreDir) {
		t.Fatal("store left behind")
	}

	// A pre-existing templates.json (no profiles.json) survives the rollback.
	writeTestFile(t, p.TemplatesFile(), []byte("{\"version\": 2, \"sources\": {}}\n"))
	if _, err := CommitImport(p, PlanImport(Profiles{}, incoming).Resolve(ImportMerge, nil)); err == nil {
		t.Fatal("expected failure")
	}
	if got := string(readTestFile(t, p.TemplatesFile())); got != "{\"version\": 2, \"sources\": {}}\n" || StoreExists(p) {
		t.Fatalf("templates.json = %q", got)
	}

	// No opencode.json: nothing is created.
	if err := os.RemoveAll(p.StoreDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(p.OpencodeJSON()); err != nil {
		t.Fatal(err)
	}
	if _, err := CommitImport(p, PlanImport(Profiles{}, incoming).Resolve(ImportMerge, nil)); err == nil || dirExists(p.StoreDir) {
		t.Fatalf("missing opencode.json: %v", err)
	}
}

func TestCommitImportKeepsAsideWhenRollbackFails(t *testing.T) {
	p := newPaths(t)
	writeDoc(t, p, wrapDoc(gentleAgents()))
	s := newStore(t, p, prof("work", map[string]Assignment{RoleOrchestrator: opus}))
	if _, err := s.Apply(); err != nil {
		t.Fatal(err)
	}
	breakTemplatesSave(t, p)
	// After the store is saved and before opencode.json is written, the
	// store directory becomes read-only: apply then fails and restoring
	// profiles.json fails too.
	testHookBeforeWrite = func() { os.Chmod(p.StoreDir, 0o555) }
	t.Cleanup(func() { testHookBeforeWrite = nil; os.Chmod(p.StoreDir, 0o755) })

	changed := Profiles{Version: StoreVersion, Profiles: []Profile{prof("work", map[string]Assignment{RoleOrchestrator: gpt})}}
	_, err := CommitImport(p, PlanImport(s.Profiles, changed).Resolve(ImportMerge, map[string]bool{"work": true}))
	if err == nil || !strings.Contains(err.Error(), "rollback failed") {
		t.Fatalf("err = %v", err)
	}
	asides, _ := filepath.Glob(p.ProfilesFile() + ".replaced-*")
	if len(asides) != 1 || !strings.Contains(err.Error(), asides[0]) {
		t.Fatalf("aside %v not kept or not named in %v", asides, err)
	}
	if !strings.Contains(string(readTestFile(t, asides[0])), "anthropic/opus") {
		t.Fatal("aside lost the previous profiles")
	}
}

func TestCommitImportRollbackReportsIrreversibleSDDCleanup(t *testing.T) {
	p := newPaths(t)
	writeDoc(t, p, wrapDoc(gentleAgents()))
	_, agents, _, err := ReadOpencode(p)
	if err != nil {
		t.Fatal(err)
	}
	s := &Store{Paths: p, Profiles: Profiles{Version: StoreVersion, SDDCleanup: true, Profiles: []Profile{prof("work", nil)}}, Sources: snapshotSources(agents)}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(p.legacyAssetsDir(), "prompts", "sdd-old.md"), []byte("old"))
	writeTestFile(t, filepath.Join(p.OpencodeDir, "prompts", "sdd-old.md"), []byte("old"))
	cfgBefore := readTestFile(t, p.OpencodeJSON())
	profBefore := readTestFile(t, p.ProfilesFile())
	breakTemplatesSave(t, p)

	incoming := Profiles{Version: StoreVersion, Profiles: []Profile{prof("new-one", nil)}}
	_, err = CommitImport(p, PlanImport(s.Profiles, incoming).Resolve(ImportMerge, nil))
	if err == nil || !strings.Contains(err.Error(), "import rolled back") || strings.Contains(err.Error(), "nothing changed") ||
		!strings.Contains(err.Error(), "not reversible") || !strings.Contains(err.Error(), "prompts/sdd-old.md") {
		t.Fatalf("err = %v", err)
	}
	if string(readTestFile(t, p.OpencodeJSON())) != string(cfgBefore) || string(readTestFile(t, p.ProfilesFile())) != string(profBefore) {
		t.Fatal("store or opencode.json not restored")
	}
}

func TestCommitImportKeepsFreshSDDCleanupFlag(t *testing.T) {
	p := newPaths(t)
	writeDoc(t, p, wrapDoc(gentleAgents()))
	s := newStore(t, p, prof("work", nil))
	s.Profiles.SDDCleanup = true
	if err := s.SaveProfiles(); err != nil {
		t.Fatal(err)
	}
	o := PlanImport(s.Profiles, Profiles{Version: StoreVersion, Profiles: []Profile{prof("new-one", nil)}}).Resolve(ImportMerge, nil)
	// The flag is cleared after planning (as a successful apply does).
	s.Profiles.SDDCleanup = false
	if err := s.SaveProfiles(); err != nil {
		t.Fatal(err)
	}
	if _, err := CommitImport(p, o); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(readTestFile(t, p.ProfilesFile())), "sddCleanup") {
		t.Fatal("stale plan set sddCleanup again")
	}
}

func TestValidateAssignmentsAllowlist(t *testing.T) {
	ok := []Assignment{
		{Model: "anthropic/claude-opus-5-5", Variant: "high"},
		{Model: "openai/gpt-6.1-sol", Variant: "xhigh"},
		{Model: "openrouter/x/y:free"},
		{Model: "openrouter/anthropic/claude-3"},
		{Model: "bedrock/anthropic.claude-v2@2024+eu_1"},
	}
	for _, a := range ok {
		if err := ValidateAssignments(prof("p", map[string]Assignment{RoleWorker: a})); err != nil {
			t.Errorf("%+v rejected: %v", a, err)
		}
	}
	bad := []Assignment{
		{Model: "openai/gpt‮-x"},
		{Model: "openai/gpt​-x"},
		{Model: "openai/gpt-x", Variant: "hi​gh"},
		{Model: "openai/gpt-x", Variant: "h‮igh"},
		{Model: "openai/gpt x"},
		{Model: "openai/gpté"},
	}
	for _, a := range bad {
		if err := ValidateAssignments(prof("p", map[string]Assignment{RoleWorker: a})); err == nil {
			t.Errorf("%+q accepted", a)
		}
	}
}

func TestExportValidatesLikeImport(t *testing.T) {
	p := newPaths(t)
	writeDoc(t, p, wrapDoc(gentleAgents()))
	dir := t.TempDir()
	cases := map[string]struct {
		profile Profile
		want    string
	}{
		"long name": {prof(strings.Repeat("a", MaxProfileNameLen+1), nil), "longer than 64 characters"},
		"tilde":     {prof("work", map[string]Assignment{RoleWorker: {Model: "openai/gpt~x"}}), "characters outside"},
	}
	for name, c := range cases {
		// Write the store directly: these profiles bypass the TUI/CLI rules.
		s := &Store{Paths: p, Profiles: Profiles{Version: StoreVersion, Profiles: []Profile{c.profile}}, Sources: obj()}
		if err := s.Save(); err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(dir, name+".json")
		_, err := ExportStore(p, out, "dev", false)
		if err == nil || !strings.Contains(err.Error(), "cannot export: invalid profiles") || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v", name, err)
		}
		if _, statErr := os.Lstat(out); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("%s: file written", name)
		}
		// Import rejects the same profile with the same message.
		data, _ := json.Marshal(Profiles{Version: StoreVersion, Profiles: []Profile{c.profile}})
		if _, _, err := ParseExport(rawExport(t, string(data))); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: import err = %v", name, err)
		}
	}
}

func TestExportForceResetsMode(t *testing.T) {
	p := newPaths(t)
	writeDoc(t, p, wrapDoc(gentleAgents()))
	newStore(t, p, prof("work", nil))
	out := filepath.Join(t.TempDir(), "export.json")
	writeTestFile(t, out, []byte("old"))
	if err := os.Chmod(out, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ExportStore(p, out, "dev", true); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(out); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v", info.Mode().Perm())
	}
	// Store files keep their mode (mode-preserving writes are unchanged).
	if err := os.Chmod(p.ProfilesFile(), 0o640); err != nil {
		t.Fatal(err)
	}
	s, _ := LoadStore(p)
	if err := s.SaveProfiles(); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(p.ProfilesFile()); info.Mode().Perm() != 0o640 {
		t.Fatalf("store mode = %v", info.Mode().Perm())
	}
}
