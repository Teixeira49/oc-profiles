package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/Teixeira49/oc-profiles/internal/update"
)

// newUpdater builds the updater for the running binary; swapped by tests.
var newUpdater = func() update.Updater { return update.New(version, installMethod) }

// errEmptyVersion rejects `update --version=` (an empty value would
// silently mean "latest").
var errEmptyVersion = errors.New("--version needs a value (vX.Y.Z); omit it to use the latest release")

// updateOptions are the `update` flags.
type updateOptions struct {
	check   bool   // only report whether an update exists
	yes     bool   // install without asking
	version string // explicit target version ("" = latest)
}

// cmdUpdate checks for, and unless --check installs, a signed release. It
// never reads or writes the store.
func cmdUpdate(opts updateOptions, out, errOut io.Writer) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	u := newUpdater()
	if opts.check {
		return checkUpdate(ctx, u, opts.version, out)
	}
	return installUpdate(ctx, u, opts, out, errOut)
}

// installUpdate finds the target release, confirms it and installs it.
func installUpdate(ctx context.Context, u update.Updater, opts updateOptions, out, errOut io.Writer) error {
	// Refuse before any network access when this binary cannot update itself.
	if err := u.Preflight(); err != nil {
		return err
	}
	plan, err := u.Check(ctx, opts.version)
	if err != nil {
		return err
	}
	if !plan.NeedsInstall() {
		fmt.Fprintln(out, update.UpToDateMessage(plan))
		return nil
	}
	printPlan(plan, out)
	if !opts.yes {
		if err := confirmInstall(plan, errOut); err != nil {
			return err
		}
	}
	fmt.Fprintln(errOut, "Downloading and verifying…")
	res, err := u.Install(ctx, plan)
	switch {
	case errors.Is(err, context.Canceled):
		return update.ErrCancelled
	case err != nil:
		return update.Failure(err)
	}
	reportInstalled(res, out, errOut)
	return nil
}

// printSummary shows the plan summary shared with the TUI.
func printSummary(plan update.Plan, out io.Writer) {
	for _, f := range update.PlanSummary(plan) {
		fmt.Fprintf(out, "%-16s %s\n", f.Label+":", f.Value)
	}
}

// printPlan shows the summary and any notice before an install.
func printPlan(plan update.Plan, out io.Writer) {
	printSummary(plan, out)
	if plan.Notice != "" {
		fmt.Fprintf(out, "Note: %s\n", plan.Notice)
	}
}

// confirmInstall asks on the terminal; without one, --yes is required.
func confirmInstall(plan update.Plan, errOut io.Writer) error {
	if !stdinIsTerminal() {
		return fmt.Errorf("stdin is not a terminal; pass --yes to install %s", update.DisplayVersion(plan.Target))
	}
	ask := prompter{in: bufio.NewReader(stdin), out: errOut, interactive: true}
	answer, err := ask.ask(fmt.Sprintf("Install %s? [y/N]: ", update.DisplayVersion(plan.Target)), answerNo, answerYes, answerNo)
	if err != nil || answer != answerYes {
		return update.ErrCancelled
	}
	return nil
}

// reportInstalled prints the outcome of a completed update.
func reportInstalled(res update.Result, out, errOut io.Writer) {
	fmt.Fprintln(out, update.UpdatedMessage(res))
	if res.Warning != "" {
		fmt.Fprintf(errOut, "oc-profiles: warning: %s\n", res.Warning)
	}
}

// checkUpdate prints the installed and latest versions; it downloads
// release metadata only. Development builds still get the latest release.
func checkUpdate(ctx context.Context, u update.Updater, version string, out io.Writer) error {
	plan, err := u.Check(ctx, version)
	if err != nil {
		return err
	}
	printSummary(plan, out)
	target := update.DisplayVersion(plan.Target)
	switch {
	case plan.DevBuild:
		fmt.Fprintf(out, "Note: %s\n", update.DevBuildNote)
		return nil
	case plan.Available && plan.Explicit:
		fmt.Fprintf(out, "Update available: run `oc-profiles update --version %s` to install it.\n", target)
	case plan.Available:
		fmt.Fprintf(out, "Update available: run `oc-profiles update` to install %s.\n", target)
	case plan.Explicit && plan.Notice != "":
		fmt.Fprintf(out, "Note: %s\n", plan.Notice)
	default:
		fmt.Fprintln(out, "oc-profiles is up to date.")
	}
	if err := u.Supported(); err != nil {
		fmt.Fprintf(out, "Self-update is not available for this binary: %v\n", err)
	}
	return nil
}
