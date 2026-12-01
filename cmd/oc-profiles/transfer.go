package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/charmbracelet/x/term"

	"github.com/Teixeira49/oc-profiles/internal/backup"
	"github.com/Teixeira49/oc-profiles/internal/catalog"
	"github.com/Teixeira49/oc-profiles/internal/core"
)

// stdin and stdinIsTerminal are swapped by tests. Prompts are shown only
// when stdin is a terminal; they go to stderr so stdout stays clean.
var (
	stdin           io.Reader = os.Stdin
	stdinIsTerminal           = func() bool { return term.IsTerminal(os.Stdin.Fd()) }
)

// modelCheckTimeout bounds the advisory `opencode models` check.
const modelCheckTimeout = 10 * time.Second

// loadCatalog lists this machine's models for the import model check;
// swapped by tests.
var loadCatalog = func(paths core.Paths) (catalog.Catalog, error) {
	cat, err, _ := catalog.DiscoverWithTimeout(context.Background(), os.Getenv(core.EnvOpencodeBin), paths.VariantsFile, modelCheckTimeout)
	return cat, err
}

// Answer letters for the import prompts.
const (
	answerMerge     = "m"
	answerReplace   = "r"
	answerOverwrite = "o"
	answerSkip      = "s"
	answerYes       = "y"
	answerNo        = "n"
)

func cmdExport(paths core.Paths, file string, force bool, out io.Writer) error {
	names, err := core.ExportStore(paths, file, backup.Version, force)
	switch {
	case errors.Is(err, core.ErrExportExists):
		return fmt.Errorf("%w (use --force to overwrite)", err)
	case errors.Is(err, core.ErrLegacyStore):
		return fmt.Errorf("%w (%s)", err, paths.StoreDir)
	case err != nil:
		return err
	}
	fmt.Fprintf(out, "Exported %s to %s\n", core.CountNoun(len(names), "profile"), file)
	for _, n := range names {
		fmt.Fprintf(out, "  • %s\n", n)
	}
	return nil
}

// importFileOptions are the `import FILE` decision flags.
type importFileOptions struct {
	merge, replace bool
	onConflict     string // "", "overwrite" or "skip"
	yes            bool   // confirm that --replace removes local profiles
}

// errNoAnswer is returned when stdin ends before a valid answer.
var errNoAnswer = errors.New("cancelled (no answer)")

// prompter asks questions on stderr when stdin is a terminal.
type prompter struct {
	in          *bufio.Reader
	out         io.Writer
	interactive bool
}

// ask prompts until the first letter of the answer is one of choices
// (case-insensitive). An empty answer picks def when def is non-empty.
func (p prompter) ask(prompt, def string, choices ...string) (string, error) {
	for {
		fmt.Fprint(p.out, prompt)
		line, err := p.in.ReadString('\n')
		answer := strings.ToLower(strings.TrimSpace(line))
		if answer == "" && def != "" && err == nil {
			return def, nil
		}
		for _, c := range choices {
			if answer != "" && answer[:1] == c {
				return c, nil
			}
		}
		if err != nil {
			fmt.Fprintln(p.out)
			return "", errNoAnswer
		}
	}
}

func cmdImportFile(paths core.Paths, file string, opts importFileOptions, out, errOut io.Writer) error {
	switch opts.onConflict {
	case "", "overwrite", "skip":
	default:
		return fmt.Errorf("invalid --on-conflict %q (use overwrite or skip)", opts.onConflict)
	}
	// --on-conflict only makes sense when merging, so it implies --merge.
	opts.merge = opts.merge || opts.onConflict != ""
	plan, err := core.LoadImportPlan(paths, file)
	if errors.Is(err, core.ErrLegacyStore) {
		return fmt.Errorf("%w (%s)", err, paths.StoreDir)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Import file %s: %s (exported %s by oc-profiles %s)\n",
		file, core.CountNoun(len(plan.Incoming.Profiles), "profile"), plan.Info.CreatedAt, plan.Info.Version)

	ask := prompter{in: bufio.NewReader(stdin), out: errOut, interactive: stdinIsTerminal()}
	mode, err := chooseMode(plan, opts, ask)
	if err != nil {
		return importCancelled(err)
	}
	overwrite := map[string]bool{}
	if mode == core.ImportMerge {
		if overwrite, err = resolveConflicts(plan, opts, ask); err != nil {
			return importCancelled(err)
		}
	}
	outcome := plan.Resolve(mode, overwrite)
	if mode == core.ImportReplace {
		if err := confirmReplace(outcome, opts, ask); err != nil {
			return importCancelled(err)
		}
	}
	if !outcome.Changed() && core.StoreExists(paths) {
		fmt.Fprintf(out, "Nothing to import: %s.\n", outcome.Summary())
		return nil
	}
	res, err := core.CommitImport(paths, outcome)
	if err != nil {
		return err
	}
	return reportImport(paths, file, outcome, res, out, errOut)
}

// importCancelled names the command in a prompter's errNoAnswer.
func importCancelled(err error) error {
	if errors.Is(err, errNoAnswer) {
		return fmt.Errorf("import %w", err)
	}
	return err
}

// chooseMode decides merge or replace: an explicit flag wins; the question
// is asked only when the two would give different results.
func chooseMode(plan core.ImportPlan, opts importFileOptions, ask prompter) (core.ImportMode, error) {
	switch {
	case opts.replace:
		return core.ImportReplace, nil
	case opts.merge || !plan.NeedsMode():
		return core.ImportMerge, nil
	case !ask.interactive:
		return 0, fmt.Errorf("this computer already has %s; pass --merge or --replace (stdin is not a terminal)",
			core.CountNoun(len(plan.Local.Profiles), "profile"))
	}
	fmt.Fprintf(ask.out, "This computer already has %s: %s\n",
		core.CountNoun(len(plan.Local.Profiles), "profile"), strings.Join(plan.Local.Names(), ", "))
	answer, err := ask.ask("Merge (add new, decide on conflicts) or Replace (imported set becomes the whole set)? [m/r]: ",
		"", answerMerge, answerReplace)
	if err != nil {
		return 0, err
	}
	if answer == answerReplace {
		return core.ImportReplace, nil
	}
	return core.ImportMerge, nil
}

// resolveConflicts decides overwrite or skip for every differing same-name
// profile, from --on-conflict or by asking with a side-by-side role table.
func resolveConflicts(plan core.ImportPlan, opts importFileOptions, ask prompter) (map[string]bool, error) {
	overwrite := map[string]bool{}
	if len(plan.Conflict) == 0 {
		return overwrite, nil
	}
	if opts.onConflict == "" && !ask.interactive {
		return nil, fmt.Errorf("profiles %s differ from the local ones; pass --on-conflict=overwrite or --on-conflict=skip (stdin is not a terminal)",
			strings.Join(plan.ConflictNames(), ", "))
	}
	for _, c := range plan.Conflict {
		if opts.onConflict != "" {
			overwrite[c.Name] = opts.onConflict == "overwrite"
			continue
		}
		fmt.Fprintf(ask.out, "\nProfile %q exists with different models (* = differs):\n%s", c.Name, formatComparison(c))
		answer, err := ask.ask(fmt.Sprintf("Overwrite local %q with the imported one, or Skip? [o/s]: ", c.Name), "", answerOverwrite, answerSkip)
		if err != nil {
			return nil, err
		}
		overwrite[c.Name] = answer == answerOverwrite
	}
	return overwrite, nil
}

// confirmReplace makes sure the user knows which local profiles a replace
// removes: --yes, or a y/N answer on a terminal (default No).
func confirmReplace(outcome core.ImportOutcome, opts importFileOptions, ask prompter) error {
	if len(outcome.Removed) == 0 || opts.yes {
		return nil
	}
	list := strings.Join(outcome.Removed, ", ")
	if !ask.interactive {
		return fmt.Errorf("replace would remove %s (%s); pass --yes to confirm", core.CountNoun(len(outcome.Removed), "local profile"), list)
	}
	fmt.Fprintf(ask.out, "Replace removes %s: %s\n", core.CountNoun(len(outcome.Removed), "local profile"), list)
	answer, err := ask.ask("Continue? [y/N]: ", answerNo, answerYes, answerNo)
	if err != nil {
		return err
	}
	if answer != answerYes {
		return errors.New("import cancelled; nothing changed")
	}
	return nil
}

// formatComparison renders the role table, "*" marking differing rows.
func formatComparison(c core.ProfileConflict) string {
	rows := c.Compare()
	wRole, wLocal := len("role"), len("local")
	for _, r := range rows {
		wRole = max(wRole, len(r.Role.Label))
		wLocal = max(wLocal, len(r.LocalLabel()))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "    %-*s  %-*s  %s\n", wRole, "role", wLocal, "local", "imported")
	for _, r := range rows {
		mark := " "
		if r.Differs {
			mark = "*"
		}
		fmt.Fprintf(&b, "  %s %-*s  %-*s  %s\n", mark, wRole, r.Role.Label, wLocal, r.LocalLabel(), r.ImportedLabel())
	}
	return b.String()
}

// reportImport prints the result, mirrors the store, then runs the advisory
// model check.
func reportImport(paths core.Paths, file string, outcome core.ImportOutcome, res core.CommitResult, out, errOut io.Writer) error {
	for _, m := range res.MovedAside {
		fmt.Fprintf(out, "Previous store file kept as %s\n", m)
	}
	if res.CreatedStore {
		fmt.Fprintf(out, "Created the store in %s\n", paths.StoreDir)
	}
	for _, w := range res.SourceWarnings() {
		fmt.Fprintf(out, "  ! %s\n", w)
	}
	fmt.Fprintf(out, "%s profiles from %s: %s\n", outcome.Verb(), file, outcome.Summary())
	printList(out, "added", outcome.Added)
	printList(out, "overwritten", outcome.Overwritten)
	printList(out, "skipped", outcome.Skipped)
	printList(out, "unchanged", outcome.Unchanged)
	printList(out, "removed", outcome.Removed)
	for _, w := range res.Apply.Warnings {
		fmt.Fprintf(out, "  ! %s\n", w)
	}
	if res.Apply.InSync() {
		fmt.Fprintln(out, "opencode.json is already in sync.")
	} else {
		printApplyChanges(out, "Applied", paths, res.Apply)
	}
	// The import is committed either way: a failed snapshot is reported after
	// the model check so its warnings are not lost.
	snapErr := snapshot(paths, out)
	if models := outcome.ImportedModels(); len(models) > 0 {
		fmt.Fprintln(errOut, "Checking models…")
		for _, w := range modelWarnings(paths, models) {
			fmt.Fprintf(out, "  ! %s\n", w)
		}
	}
	return snapErr
}

// modelWarnings reports imported models this machine's OpenCode doesn't
// list, or one soft warning when the list is unavailable.
func modelWarnings(paths core.Paths, models []string) []string {
	cat, err := loadCatalog(paths)
	if err != nil {
		return []string{core.ModelCheckSkipped(err.Error())}
	}
	if len(cat.Providers) == 0 {
		return []string{core.ModelCheckSkipped("`opencode models` returned no models")}
	}
	return core.ModelWarnings(cat.Missing(models))
}
