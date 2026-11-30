package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/Teixeira49/oc-profiles/internal/catalog"
	"github.com/Teixeira49/oc-profiles/internal/core"
)

const config = `{
  "agent": {
    "gentle-ai-explore": {"description": "Explore.", "hidden": true, "mode": "subagent", "prompt": "explore"},
    "gentle-ai-verify": {"description": "Verify.", "hidden": true, "mode": "subagent", "prompt": "verify"},
    "gentle-ai-worker": {"description": "Worker.", "hidden": true, "mode": "subagent", "prompt": "work"},
    "gentle-orchestrator": {
      "model": "openai/gpt-x",
      "permission": {"task": {"*": "deny", "gentle-ai-explore": "allow", "gentle-ai-verify": "allow", "gentle-ai-worker": "allow", "jd-judge-a": "allow", "jd-judge-b": "allow"}},
      "prompt": "Use gentle-ai-explore, gentle-ai-worker and gentle-ai-verify."
    },
    "jd-judge-a": {"description": "Judge A.", "hidden": true, "mode": "subagent", "prompt": "a"},
    "jd-judge-b": {"description": "Judge B.", "hidden": true, "mode": "subagent", "prompt": "b"},
    "odd-orchestrator-alpha": {"description": "x [oc-profiles]", "mode": "primary", "model": "openai/gpt-y", "prompt": "x"}
  }
}
`

type env struct {
	oc, store, backup string
}

func newEnv(t *testing.T) env {
	t.Helper()
	root := t.TempDir()
	e := env{filepath.Join(root, "oc"), filepath.Join(root, "store"), filepath.Join(root, "backup")}
	if err := os.MkdirAll(e.oc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.oc, "opencode.json"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	// Never fall back to the real home in tests.
	t.Setenv("OC_PROFILES_OPENCODE_DIR", e.oc)
	t.Setenv("OC_PROFILES_HOME", e.store)
	t.Setenv("OC_PROFILES_BACKUP_DIR", e.backup)
	t.Setenv("OC_PROFILES_VARIANTS_FILE", filepath.Join(root, "variants.json"))
	return e
}

func runCmd(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	err := run(args, &out, &errOut)
	return out.String() + errOut.String(), err
}

func TestSyncBackupListAndRestoreCommands(t *testing.T) {
	e := newEnv(t)
	out, err := runCmd(t, "import")
	if err != nil || !strings.Contains(out, "Backup snapshot #1") {
		t.Fatalf("import: %v\n%s", err, out)
	}
	out, err = runCmd(t, "sync")
	if err != nil || !strings.Contains(out, "Restored 4 missing profile agents") && !strings.Contains(out, "Synced") {
		t.Fatalf("sync: %v\n%s", err, out)
	}
	synced, _ := os.ReadFile(filepath.Join(e.oc, "opencode.json"))

	// Wipe the profile agents, as a gentle-ai sync might; sync restores them.
	if err := os.WriteFile(filepath.Join(e.oc, "opencode.json"), []byte(strings.Replace(config, `,
    "odd-orchestrator-alpha": {"description": "x [oc-profiles]", "mode": "primary", "model": "openai/gpt-y", "prompt": "x"}`, "", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err = runCmd(t, "sync")
	if err != nil || !strings.Contains(out, "Restored 4 missing profile agents") || !strings.Contains(out, "unchanged") {
		t.Fatalf("recovery sync: %v\n%s", err, out)
	}
	if got, _ := os.ReadFile(filepath.Join(e.oc, "opencode.json")); !bytes.Equal(got, synced) {
		t.Fatal("sync did not restore the file byte-for-byte")
	}

	// Rename -> snapshot #2; list shows both.
	if out, err = runCmd(t, "rename", "alpha", "beta"); err != nil || !strings.Contains(out, "Backup snapshot #2 (") {
		t.Fatalf("rename: %v\n%s", err, out)
	}
	out, err = runCmd(t, "backup", "list")
	if err != nil || !strings.Contains(out, "#2 ") || !strings.Contains(out, "#1 ") || !strings.Contains(out, "(current)") {
		t.Fatalf("list: %v\n%s", err, out)
	}

	// Restore requires --yes.
	if _, err := runCmd(t, "backup", "restore", "--seq", "1"); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("restore without --yes: %v", err)
	}
	out, err = runCmd(t, "backup", "restore", "--seq", "1", "--yes")
	if err != nil || !strings.Contains(out, "Restored the store from snapshot #1") || !strings.Contains(out, "Backup snapshot #3") {
		t.Fatalf("restore: %v\n%s", err, out)
	}
	if got, _ := os.ReadFile(filepath.Join(e.oc, "opencode.json")); !bytes.Equal(got, synced) {
		t.Fatal("restore + sync did not bring back alpha")
	}
}

func TestCommandsAutoRecoverDeletedStore(t *testing.T) {
	e := newEnv(t)
	if _, err := runCmd(t, "import"); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(e.store); err != nil {
		t.Fatal(err)
	}
	// Read-only commands only diagnose: no store is written.
	for _, args := range [][]string{{"list"}, {"apply", "--dry-run"}} {
		_, err := runCmd(t, args...)
		if err == nil || !strings.Contains(err.Error(), "run `oc-profiles sync` to restore it from backup snapshot #1") {
			t.Fatalf("%v: %v", args, err)
		}
		if _, statErr := os.Stat(e.store); !os.IsNotExist(statErr) {
			t.Fatalf("%v mutated the store dir", args)
		}
	}
	out, err := runCmd(t, "backup", "list")
	if err != nil || !strings.Contains(out, "store is missing") || !strings.Contains(out, "#1") {
		t.Fatalf("backup list: %v\n%s", err, out)
	}
	if _, statErr := os.Stat(e.store); !os.IsNotExist(statErr) {
		t.Fatal("backup list mutated the store dir")
	}
	// A mutating command recovers.
	out, err = runCmd(t, "sync")
	if err != nil || !strings.Contains(out, "Recovered the store from backup snapshot #1") {
		t.Fatalf("sync: %v\n%s", err, out)
	}
	if out, err = runCmd(t, "list"); err != nil || !strings.Contains(out, "alpha") {
		t.Fatalf("list: %v\n%s", err, out)
	}
}

func TestRenameRollsBackWhenApplyFails(t *testing.T) {
	e := newEnv(t)
	if _, err := runCmd(t, "import"); err != nil {
		t.Fatal(err)
	}
	if _, err := runCmd(t, "sync"); err != nil {
		t.Fatal(err)
	}
	// The user owns an unmarked agent at a key the renamed profile would need.
	cfgPath := filepath.Join(e.oc, "opencode.json")
	cfg, _ := os.ReadFile(cfgPath)
	cfg = bytes.Replace(cfg, []byte(`"jd-judge-a": {`), []byte(`"odd-worker-beta": {"description": "mine", "mode": "subagent"},
    "jd-judge-a": {`), 1)
	if err := os.WriteFile(cfgPath, cfg, 0o644); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(e.store, "profiles.json"))
	_, err := runCmd(t, "rename", "alpha", "beta")
	if err == nil || !strings.Contains(err.Error(), "rename rolled back") || !strings.Contains(err.Error(), `"odd-worker-beta"`) {
		t.Fatalf("err = %v", err)
	}
	if after, _ := os.ReadFile(filepath.Join(e.store, "profiles.json")); !bytes.Equal(before, after) {
		t.Fatal("store not rolled back")
	}
	if got, _ := os.ReadFile(cfgPath); !bytes.Equal(got, cfg) {
		t.Fatal("opencode.json changed by a failed rename")
	}
}

func TestVersionCommandAndFlag(t *testing.T) {
	newEnv(t)
	for _, args := range [][]string{{"version"}, {"--version"}} {
		out, err := runCmd(t, args...)
		if err != nil || out != "oc-profiles "+version+"\n" {
			t.Fatalf("%v: %q %v", args, out, err)
		}
	}
}

func TestResolveVersion(t *testing.T) {
	mod := func(v string) *debug.BuildInfo { return &debug.BuildInfo{Main: debug.Module{Version: v}} }
	cases := []struct {
		name, stamped, want string
		info                *debug.BuildInfo
		ok                  bool
	}{
		{"ldflags stamp wins", "1.2.3", "1.2.3", mod("v9.9.9"), true},
		{"go install uses module version", "dev", "0.1.0", mod("v0.1.0"), true},
		{"local build stays dev", "dev", "dev", mod("(devel)"), true},
		{"no build info stays dev", "dev", "dev", nil, false},
	}
	for _, c := range cases {
		if got := resolveVersion(c.stamped, c.info, c.ok); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// fakeCatalog makes the import model check deterministic.
func fakeCatalog(t *testing.T, models ...string) {
	t.Helper()
	prev := loadCatalog
	loadCatalog = func(core.Paths) (catalog.Catalog, error) {
		return catalog.Catalog{Providers: catalog.ParseModels([]byte(strings.Join(models, "\n")))}, nil
	}
	t.Cleanup(func() { loadCatalog = prev })
}

// withStdin makes import read answers from input; tty says whether it acts
// like a terminal.
func withStdin(t *testing.T, input string, tty bool) {
	t.Helper()
	prevIn, prevTTY := stdin, stdinIsTerminal
	stdin = strings.NewReader(input)
	stdinIsTerminal = func() bool { return tty }
	t.Cleanup(func() { stdin, stdinIsTerminal = prevIn, prevTTY })
}

// exportFrom builds an export file holding the given profiles.json content.
func exportFrom(t *testing.T, profilesJSON string) string {
	t.Helper()
	ps, err := core.ParseStorePayload(core.Paths{}, []byte(profilesJSON), nil)
	if err != nil {
		t.Fatal(err)
	}
	data, err := core.MarshalExport(ps.Profiles, "test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "in.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func storeProfiles(t *testing.T, e env) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(e.store, "profiles.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestExportThenImportIntoEmptyStore(t *testing.T) {
	fakeCatalog(t, "openai/gpt-x")
	withStdin(t, "", false)
	newEnv(t)
	if _, err := runCmd(t, "import"); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "profiles-export.json")
	out, err := runCmd(t, "export", file)
	if err != nil || !strings.Contains(out, "Exported 1 profile to "+file) || !strings.Contains(out, "• alpha") {
		t.Fatalf("export: %v\n%s", err, out)
	}
	if _, err := runCmd(t, "export", file); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("export over existing file: %v", err)
	}
	if _, err := runCmd(t, "export", file, "--force"); err != nil {
		t.Fatal(err)
	}
	if _, err := runCmd(t, "export"); err == nil || !strings.Contains(err.Error(), "usage: oc-profiles export FILE") {
		t.Fatalf("export without file: %v", err)
	}

	// "Another computer": fresh store and backup dirs, and an opencode.json
	// without profile agents.
	e2 := newEnv(t)
	bare := strings.Replace(config, `,
    "odd-orchestrator-alpha": {"description": "x [oc-profiles]", "mode": "primary", "model": "openai/gpt-y", "prompt": "x"}`, "", 1)
	if err := os.WriteFile(filepath.Join(e2.oc, "opencode.json"), []byte(bare), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err = runCmd(t, "import", file)
	if err != nil {
		t.Fatalf("import file: %v\n%s", err, out)
	}
	for _, want := range []string{"Created the store in", "1 added, 0 overwritten, 0 skipped, 0 unchanged", "added: alpha", `! model "openai/gpt-y" is not available`, "Applied to", "Backup snapshot #1"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
	if _, err := os.Stat(filepath.Join(e2.store, "templates.json")); err != nil {
		t.Fatal("templates.json not created")
	}
	if out, err := runCmd(t, "list"); err != nil || !strings.Contains(out, "alpha\topenai/gpt-y") {
		t.Fatalf("list: %v\n%s", err, out)
	}
	// Importing the same file again changes nothing, even without flags.
	out, err = runCmd(t, "import", file)
	if err != nil || !strings.Contains(out, "Nothing to import: 0 added, 0 overwritten, 0 skipped, 1 unchanged") {
		t.Fatalf("re-import: %v\n%s", err, out)
	}
}

func TestImportFileDecisions(t *testing.T) {
	fakeCatalog(t, "openai/gpt-x", "openai/gpt-y", "zai/glm")
	file := exportFrom(t, `{"version": 2, "profiles": [
		{"name": "alpha", "models": {"orchestrator": {"model": "zai/glm"}}},
		{"name": "beta", "models": {"worker": {"model": "openai/gpt-x", "variant": "high"}}}]}`)

	setupStore := func(t *testing.T) env {
		e := newEnv(t)
		if _, err := runCmd(t, "import"); err != nil {
			t.Fatal(err)
		}
		return e
	}

	t.Run("non-tty without flags fails", func(t *testing.T) {
		withStdin(t, "", false)
		e := setupStore(t)
		before := storeProfiles(t, e)
		if _, err := runCmd(t, "import", file); err == nil || !strings.Contains(err.Error(), "--merge or --replace") {
			t.Fatalf("err = %v", err)
		}
		if _, err := runCmd(t, "import", file, "--merge"); err == nil || !strings.Contains(err.Error(), "--on-conflict=") || !strings.Contains(err.Error(), "alpha") {
			t.Fatalf("err = %v", err)
		}
		if _, err := runCmd(t, "import", file, "--merge", "--replace"); err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
			t.Fatalf("err = %v", err)
		}
		if _, err := runCmd(t, "import", file, "--merge", "--on-conflict=maybe"); err == nil || !strings.Contains(err.Error(), "invalid --on-conflict") {
			t.Fatalf("err = %v", err)
		}
		if storeProfiles(t, e) != before {
			t.Fatal("failed import changed the store")
		}
	})

	t.Run("merge skip", func(t *testing.T) {
		withStdin(t, "", false)
		e := setupStore(t)
		out, err := runCmd(t, "import", file, "--merge", "--on-conflict=skip")
		if err != nil || !strings.Contains(out, "Merged profiles from") || !strings.Contains(out, "1 added, 0 overwritten, 1 skipped, 0 unchanged") {
			t.Fatalf("%v\n%s", err, out)
		}
		if s := storeProfiles(t, e); !strings.Contains(s, "openai/gpt-y") || !strings.Contains(s, `"beta"`) {
			t.Fatalf("store = %s", s)
		}
	})

	t.Run("merge overwrite with flags anywhere", func(t *testing.T) {
		withStdin(t, "", false)
		e := setupStore(t)
		out, err := runCmd(t, "import", "--on-conflict", "overwrite", file, "--merge")
		if err != nil || !strings.Contains(out, "1 added, 1 overwritten, 0 skipped, 0 unchanged") || !strings.Contains(out, "Backup snapshot #2") {
			t.Fatalf("%v\n%s", err, out)
		}
		if s := storeProfiles(t, e); strings.Contains(s, "openai/gpt-y") || !strings.Contains(s, "zai/glm") {
			t.Fatalf("store = %s", s)
		}
		if cfg, _ := os.ReadFile(filepath.Join(e.oc, "opencode.json")); !strings.Contains(string(cfg), `"odd-worker-beta"`) {
			t.Fatal("not applied")
		}
	})

	t.Run("replace", func(t *testing.T) {
		withStdin(t, "", false)
		e := setupStore(t)
		only := exportFrom(t, `{"version": 2, "profiles": [{"name": "gamma", "models": {}}]}`)
		if _, err := runCmd(t, "import", only, "--replace"); err == nil || !strings.Contains(err.Error(), "replace would remove 1 local profile (alpha); pass --yes") {
			t.Fatalf("replace without --yes: %v", err)
		}
		out, err := runCmd(t, "import", only, "--replace", "--yes")
		if err != nil || !strings.Contains(out, "Replaced profiles from") || !strings.Contains(out, "removed: alpha") || !strings.Contains(out, "profiles.json.replaced-") {
			t.Fatalf("%v\n%s", err, out)
		}
		if s := storeProfiles(t, e); strings.Contains(s, "alpha") || !strings.Contains(s, "gamma") {
			t.Fatalf("store = %s", s)
		}
	})

	t.Run("interactive prompts", func(t *testing.T) {
		withStdin(t, "m\nx\no\n", true)
		e := setupStore(t)
		out, err := runCmd(t, "import", file)
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		for _, want := range []string{"[m/r]", `Profile "alpha" exists with different models`, "* Orchestrator", "openai/gpt-y", "zai/glm", "(global)", "[o/s]", "1 overwritten"} {
			if !strings.Contains(out, want) {
				t.Fatalf("output missing %q:\n%s", want, out)
			}
		}
		if s := storeProfiles(t, e); !strings.Contains(s, "zai/glm") {
			t.Fatalf("store = %s", s)
		}
	})

	t.Run("interactive replace asks before removing", func(t *testing.T) {
		withStdin(t, "r\n\n", true) // replace, then the default (No)
		e := setupStore(t)
		only := exportFrom(t, `{"version": 2, "profiles": [{"name": "gamma", "models": {}}]}`)
		before := storeProfiles(t, e)
		var stdout, stderr bytes.Buffer
		err := run([]string{"import", only}, &stdout, &stderr)
		if err == nil || !strings.Contains(err.Error(), "cancelled") || storeProfiles(t, e) != before {
			t.Fatalf("default No did not cancel: %v", err)
		}
		if !strings.Contains(stderr.String(), "Replace removes 1 local profile: alpha") || strings.Contains(stdout.String(), "[m/r]") {
			t.Fatalf("prompts must go to stderr only:\nstdout:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
		}
		withStdin(t, "r\ny\n", true)
		if out, err := runCmd(t, "import", only); err != nil || !strings.Contains(out, "removed: alpha") {
			t.Fatalf("%v\n%s", err, out)
		}
	})

	t.Run("on-conflict implies merge", func(t *testing.T) {
		withStdin(t, "", true) // a terminal with no answers: any prompt would cancel
		e := setupStore(t)
		out, err := runCmd(t, "import", file, "--on-conflict=overwrite")
		if err != nil || strings.Contains(out, "[m/r]") || !strings.Contains(out, "Merged profiles") || !strings.Contains(out, "1 overwritten") {
			t.Fatalf("%v\n%s", err, out)
		}
		if s := storeProfiles(t, e); !strings.Contains(s, "zai/glm") {
			t.Fatalf("store = %s", s)
		}
	})

	t.Run("bad file", func(t *testing.T) {
		withStdin(t, "", false)
		setupStore(t)
		bad := filepath.Join(t.TempDir(), "bad.json")
		os.WriteFile(bad, []byte(`{"format": "oc-profiles-export", "schema": 1, "sha256": "00", "payload": {"profiles": {}}}`), 0o600)
		if _, err := runCmd(t, "import", bad); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestImportFileWithoutStoreKeepsProfileAgents(t *testing.T) {
	fakeCatalog(t, "openai/gpt-x", "openai/gpt-y")
	withStdin(t, "", false)
	e := newEnv(t) // opencode.json has odd-orchestrator-alpha but there is no store
	file := exportFrom(t, `{"version": 2, "profiles": [{"name": "beta", "models": {}}]}`)
	if _, err := runCmd(t, "import", file); err == nil || !strings.Contains(err.Error(), "already has 1 profile;") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(e.store); !os.IsNotExist(err) {
		t.Fatal("store created by a failed import")
	}
	out, err := runCmd(t, "import", file, "--merge")
	if err != nil || !strings.Contains(out, "added: beta") || strings.Contains(out, "removed: odd-orchestrator-alpha") {
		t.Fatalf("%v\n%s", err, out)
	}
	if s := storeProfiles(t, e); !strings.Contains(s, `"alpha"`) || !strings.Contains(s, `"beta"`) {
		t.Fatalf("store = %s", s)
	}
}

func TestImportFileFlagChecks(t *testing.T) {
	withStdin(t, "", false)
	newEnv(t)
	file := exportFrom(t, `{"version": 2, "profiles": [{"name": "beta", "models": {}}]}`)
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"import", file, "--dry-run"}, "--dry-run cannot be used with `import FILE`"},
		{[]string{"import", file, "--force"}, "--force cannot be used with `import FILE`"},
		{[]string{"import", file, "--allow-empty"}, "--allow-empty cannot be used"},
		{[]string{"import", file, "--seq", "2"}, "--seq cannot be used"},
		{[]string{"import", file, "--no-apply"}, "--no-apply cannot be used"},
		{[]string{"import", file, "--replace", "--on-conflict=skip"}, "--on-conflict only applies to --merge"},
		{[]string{"import", file, "--merge", "--yes"}, "--yes only applies to --replace"},
		{[]string{"import", file, "--on-conflict="}, `invalid --on-conflict ""`},
		{[]string{"import", file, "--on-conflict", "maybe"}, `invalid --on-conflict "maybe"`},
		{[]string{"import", file, "--on-conflict=skip", "--replace", "--yes"}, "--on-conflict only applies to --merge"},
		{[]string{"import", "--merge"}, "--merge is only valid with `oc-profiles import FILE`"},
		{[]string{"apply", "--replace"}, "--replace is only valid"},
		{[]string{"export", file, "--on-conflict=skip"}, "--on-conflict is only valid"},
		{[]string{"export"}, "usage: oc-profiles export FILE [--force]"},
		{[]string{"import", "a", "b"}, "oc-profiles import FILE [--merge [--on-conflict=overwrite|skip] | --replace [--yes]]"},
	}
	for _, c := range cases {
		if _, err := runCmd(t, c.args...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: err = %v, want %q", c.args, err, c.want)
		}
	}
}

// breakTemplatesSave makes apply fail after it has written opencode.json:
// templates.json becomes a symlink to a stale snapshot in a read-only
// directory, so refreshing it fails.
func breakTemplatesSave(t *testing.T, store string) {
	t.Helper()
	ro := filepath.Join(t.TempDir(), "ro")
	if err := os.MkdirAll(ro, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ro, "templates.json"), []byte(`{"version": 2, "sources": {}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tpl := filepath.Join(store, "templates.json")
	os.Remove(tpl)
	if err := os.Symlink(filepath.Join(ro, "templates.json"), tpl); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(ro, 0o755) })
}

func TestRenameAndImportRollBackAfterOpencodeWrite(t *testing.T) {
	fakeCatalog(t, "openai/gpt-x", "openai/gpt-y")
	withStdin(t, "", false)
	e := newEnv(t)
	if _, err := runCmd(t, "import"); err != nil {
		t.Fatal(err)
	}
	if _, err := runCmd(t, "sync"); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(e.oc, "opencode.json")
	cfgBefore, _ := os.ReadFile(cfgPath)
	profBefore := storeProfiles(t, e)
	breakTemplatesSave(t, e.store)

	_, err := runCmd(t, "rename", "alpha", "beta")
	if err == nil || !strings.Contains(err.Error(), "rename rolled back") || !strings.Contains(err.Error(), "update template snapshot") {
		t.Fatalf("rename err = %v", err)
	}
	if got, _ := os.ReadFile(cfgPath); !bytes.Equal(got, cfgBefore) {
		t.Fatal("opencode.json not restored after a failed rename")
	}
	if storeProfiles(t, e) != profBefore {
		t.Fatal("store not restored after a failed rename")
	}

	file := exportFrom(t, `{"version": 2, "profiles": [{"name": "gamma", "models": {}}]}`)
	_, err = runCmd(t, "import", file, "--merge")
	if err == nil || !strings.Contains(err.Error(), "import rolled back") {
		t.Fatalf("import err = %v", err)
	}
	if got, _ := os.ReadFile(cfgPath); !bytes.Equal(got, cfgBefore) {
		t.Fatal("opencode.json not restored after a failed import")
	}
	if storeProfiles(t, e) != profBefore {
		t.Fatal("store not restored after a failed import")
	}
}

func TestImportWithoutFileUnchanged(t *testing.T) {
	newEnv(t)
	out, err := runCmd(t, "import")
	if err != nil || !strings.Contains(out, "Imported 1 profiles into") || !strings.Contains(out, "• alpha") {
		t.Fatalf("import: %v\n%s", err, out)
	}
	if _, err := runCmd(t, "import"); err == nil || !strings.Contains(err.Error(), "store already exists") {
		t.Fatalf("second import: %v", err)
	}
	if out, err := runCmd(t, "import", "--force"); err != nil || !strings.Contains(out, "profiles.json.replaced-") {
		t.Fatalf("import --force: %v\n%s", err, out)
	}
}

func TestImportFileBackupFailureStillChecksModels(t *testing.T) {
	fakeCatalog(t, "openai/gpt-x")
	withStdin(t, "", false)
	e := newEnv(t)
	// A relative backup dir makes every snapshot write fail.
	t.Setenv("OC_PROFILES_BACKUP_DIR", "relative/backup")
	file := exportFrom(t, `{"version": 2, "profiles": [{"name": "beta", "models": {"worker": {"model": "zai/glm"}}}]}`)
	out, err := runCmd(t, "import", file, "--merge")
	if err == nil || !strings.Contains(err.Error(), "BACKUP FAILED") {
		t.Fatalf("err = %v\n%s", err, out)
	}
	if !strings.Contains(out, `model "zai/glm" is not available`) || !strings.Contains(out, "added: beta") {
		t.Fatalf("model check skipped after backup failure:\n%s", out)
	}
	if s := storeProfiles(t, e); !strings.Contains(s, `"beta"`) {
		t.Fatalf("import not committed: %s", s)
	}
}
