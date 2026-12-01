package update

import (
	"errors"
	"fmt"
	"strings"
)

// User-facing texts shared by the CLI and the TUI, so their wording cannot
// drift apart.

// ErrCancelled reports an update stopped before anything changed. The CLI
// returns it; the TUI shows CancelledMessage, derived from it.
var ErrCancelled = errors.New("update cancelled; nothing changed")

// CancelledMessage is ErrCancelled as a status-line sentence.
var CancelledMessage = sentence(ErrCancelled.Error())

const (
	// CheckCancelledMessage reports a cancelled release lookup.
	CheckCancelledMessage = "Update check cancelled."
	// DevBuildNote explains why a development build cannot update itself.
	DevBuildNote = "This is not a release build, so self-update is disabled; install a release from " +
		ReleasesURL + " or run `" + GoInstallCommand + "`."
	// failurePrefix starts every install failure.
	failurePrefix = "Update failed (the installed binary is unchanged): "
)

// sentence capitalises s and ends it with a period.
func sentence(s string) string {
	return strings.ToUpper(s[:1]) + s[1:] + "."
}

// DisplayVersion shows a release version as its tag ("v1.2.3") and leaves
// anything else (such as "dev") as is.
func DisplayVersion(v string) string {
	parsed, err := ParseVersion(v)
	if err != nil {
		return v
	}
	return parsed.Tag()
}

// Field is one labelled line of a plan summary.
type Field struct {
	Label, Value string
}

// PlanSummary lists the installed version, the release and its page, in
// the order both the CLI and the TUI show them.
func PlanSummary(p Plan) []Field {
	label := "Latest version"
	if p.Explicit {
		label = "Target version"
	}
	return []Field{
		{"Current version", DisplayVersion(p.Current)},
		{label, DisplayVersion(p.Target)},
		{"Release", p.ReleaseURL},
	}
}

// UpToDateMessage reports that p has nothing newer to install.
func UpToDateMessage(p Plan) string {
	return fmt.Sprintf("oc-profiles %s is up to date (latest release: %s).", DisplayVersion(p.Current), DisplayVersion(p.Target))
}

// UpdatedMessage reports a completed update.
func UpdatedMessage(r Result) string {
	from, to := DisplayVersion(r.From), DisplayVersion(r.To)
	if r.OldPath == "" {
		return fmt.Sprintf("Updated oc-profiles %s → %s (%s).", from, to, r.Path)
	}
	return fmt.Sprintf("Updated oc-profiles %s → %s (previous binary kept as %s).", from, to, r.OldPath)
}

// RestartMessage asks the user to restart after an update to version.
func RestartMessage(version string) string {
	return fmt.Sprintf("Restart oc-profiles to use %s.", DisplayVersion(version))
}

// AlreadyUpdatedMessage answers a second update request in a session that
// already installed version.
func AlreadyUpdatedMessage(version string) string {
	return fmt.Sprintf("Already updated to %s. %s", DisplayVersion(version), RestartMessage(version))
}

// FailureMessage reports a failed install.
func FailureMessage(err error) string {
	return failurePrefix + err.Error()
}

// Failure is FailureMessage as an error that still matches err with
// errors.Is.
func Failure(err error) error {
	return fmt.Errorf("%s%w", failurePrefix, err)
}
