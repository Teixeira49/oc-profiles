package core

import (
	"errors"
	"fmt"
	"os"
	"sort"
)

// Importing an export file: LoadImportPlan validates the file and classifies
// its profiles against the local ones, the front-end asks the user (merge or
// replace, overwrite or skip per conflict), ImportPlan.Resolve turns the
// answers into an ImportOutcome, and CommitImport saves, applies and rolls
// back on failure.

// ProfileConflict is a same-name profile whose assignments differ.
type ProfileConflict struct {
	Name     string
	Local    Profile
	Imported Profile
}

// RoleComparison is one row of a side-by-side profile comparison. Front-ends
// render it with their own "differs" marker.
type RoleComparison struct {
	Role     Role
	Local    Assignment
	Imported Assignment
	Differs  bool
}

// LocalLabel and ImportedLabel render the assignments, unset ones as the
// role's UnsetLabel.
func (r RoleComparison) LocalLabel() string    { return r.Local.Label(r.Role.UnsetLabel()) }
func (r RoleComparison) ImportedLabel() string { return r.Imported.Label(r.Role.UnsetLabel()) }

// Compare returns one row per role, in canonical order.
func (c ProfileConflict) Compare() []RoleComparison {
	rows := make([]RoleComparison, 0, len(roles))
	for _, r := range roles {
		l, i := c.Local.Get(r.ID), c.Imported.Get(r.ID)
		rows = append(rows, RoleComparison{Role: r, Local: l, Imported: i, Differs: l != i})
	}
	return rows
}

// UnsetLabel is how an unassigned role reads: required roles use the
// OpenCode default model, optional ones delegate to the global gentle-ai agent.
func (r Role) UnsetLabel() string {
	if r.Optional {
		return "(global)"
	}
	return "(default)"
}

// ImportPlan classifies imported profiles against the local ones.
type ImportPlan struct {
	File     string
	Info     ExportInfo
	Local    Profiles
	Incoming Profiles
	New      []string          // names not present locally
	Same     []string          // same name, identical assignments
	Conflict []ProfileConflict // same name, different assignments
}

// HasChanges reports whether a merge could change anything.
func (pl ImportPlan) HasChanges() bool { return len(pl.New)+len(pl.Conflict) > 0 }

// ReplaceRemoves lists the local profiles a replace would remove.
func (pl ImportPlan) ReplaceRemoves() []string {
	var out []string
	for _, l := range pl.Local.Profiles {
		if pl.Incoming.Find(l.Name) < 0 {
			out = append(out, l.Name)
		}
	}
	return out
}

// NeedsMode reports whether the user must choose between merge and replace:
// there is something to import and the two modes would give different
// results (a conflict, or a local profile the file doesn't have).
func (pl ImportPlan) NeedsMode() bool {
	return pl.HasChanges() && (len(pl.Conflict) > 0 || len(pl.ReplaceRemoves()) > 0)
}

// ConflictNames lists the names of conflicting profiles.
func (pl ImportPlan) ConflictNames() []string {
	names := make([]string, len(pl.Conflict))
	for i, c := range pl.Conflict {
		names[i] = c.Name
	}
	return names
}

// sameAssignments compares every model assignment of two profiles.
func sameAssignments(a, b Profile) bool {
	for k, v := range a.Models {
		if b.Models[k] != v {
			return false
		}
	}
	for k, v := range b.Models {
		if a.Models[k] != v {
			return false
		}
	}
	return true
}

// sameProfileSet reports whether two profile sets have the same names and
// assignments.
func sameProfileSet(a, b Profiles) bool {
	if len(a.Profiles) != len(b.Profiles) {
		return false
	}
	for _, p := range a.Profiles {
		i := b.Find(p.Name)
		if i < 0 || !sameAssignments(p, b.Profiles[i]) {
			return false
		}
	}
	return true
}

// PlanImport classifies every incoming profile.
func PlanImport(local, incoming Profiles) ImportPlan {
	pl := ImportPlan{Local: local, Incoming: incoming}
	for _, in := range incoming.Profiles {
		i := local.Find(in.Name)
		switch {
		case i < 0:
			pl.New = append(pl.New, in.Name)
		case sameAssignments(local.Profiles[i], in):
			pl.Same = append(pl.Same, in.Name)
		default:
			pl.Conflict = append(pl.Conflict, ProfileConflict{Name: in.Name, Local: local.Profiles[i].Clone(), Imported: in.Clone()})
		}
	}
	return pl
}

// LocalProfiles returns the profiles an import file is combined with: the
// store's, or, when no store exists, the ODD profiles already present in
// opencode.json, so importing never silently drops their agents. An
// unreadable opencode.json yields no profiles (CommitImport reports it).
func LocalProfiles(p Paths) (Profiles, error) {
	if StoreExists(p) {
		s, err := LoadStore(p)
		if err != nil {
			return Profiles{}, err
		}
		return s.Profiles, nil
	}
	_, agents, _, err := ReadOpencode(p)
	if err != nil {
		return Profiles{Version: StoreVersion}, nil
	}
	ps, _ := DetectODDProfiles(agents)
	return ps, nil
}

// LoadImportPlan reads and validates an export file and plans importing it
// into the current local profiles (read fresh from disk).
func LoadImportPlan(p Paths, file string) (ImportPlan, error) {
	data, err := ReadExportFile(file)
	if err != nil {
		return ImportPlan{}, err
	}
	incoming, info, err := ParseExport(data)
	if err != nil {
		return ImportPlan{}, fmt.Errorf("%s: %w", file, err)
	}
	local, err := LocalProfiles(p)
	if err != nil {
		return ImportPlan{}, err
	}
	pl := PlanImport(local, incoming)
	pl.File, pl.Info = file, info
	return pl, nil
}

// ImportMode chooses how imported profiles combine with local ones.
type ImportMode int

const (
	// ImportMerge adds new profiles and resolves same-name conflicts one by one.
	ImportMerge ImportMode = iota
	// ImportReplace makes the imported set the whole profile set.
	ImportReplace
)

// ImportOutcome is the resolved profile set plus what happened to each name.
type ImportOutcome struct {
	Mode        ImportMode
	Profiles    Profiles
	Added       []string
	Overwritten []string
	Skipped     []string
	Unchanged   []string
	Removed     []string // replace only: local profiles not in the import

	base  Profiles  // local profiles the plan was made against
	taken []Profile // profiles taken from the import
}

// Changed reports whether the resolved set differs from the local one.
func (o ImportOutcome) Changed() bool {
	return len(o.Added)+len(o.Overwritten)+len(o.Removed) > 0
}

// Verb is "Merged" or "Replaced".
func (o ImportOutcome) Verb() string {
	if o.Mode == ImportReplace {
		return "Replaced"
	}
	return "Merged"
}

// Summary renders "N added, N overwritten, N skipped, N unchanged" (plus
// removed in replace mode).
func (o ImportOutcome) Summary() string {
	s := fmt.Sprintf("%d added, %d overwritten, %d skipped, %d unchanged", len(o.Added), len(o.Overwritten), len(o.Skipped), len(o.Unchanged))
	if o.Mode == ImportReplace {
		s += fmt.Sprintf(", %d removed", len(o.Removed))
	}
	return s
}

// ImportedModels returns the distinct models assigned by the profiles taken
// from the import (sorted), for checking against this machine's catalog.
func (o ImportOutcome) ImportedModels() []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range o.taken {
		for _, a := range p.Models {
			if a.IsSet() && !seen[a.Model] {
				seen[a.Model] = true
				out = append(out, a.Model)
			}
		}
	}
	sort.Strings(out)
	return out
}

// Resolve applies the user's decisions. In merge mode overwrite[name] says
// whether a conflicting profile is replaced by the imported one; a conflict
// missing from the map is skipped. The local sddCleanup flag is kept.
func (pl ImportPlan) Resolve(mode ImportMode, overwrite map[string]bool) ImportOutcome {
	o := ImportOutcome{Mode: mode, base: pl.Local}
	o.Unchanged = append(o.Unchanged, pl.Same...)
	o.Added = append(o.Added, pl.New...)
	o.Profiles = Profiles{Version: StoreVersion, SDDCleanup: pl.Local.SDDCleanup, Profiles: []Profile{}}

	if mode == ImportReplace {
		for _, p := range pl.Incoming.Profiles {
			o.Profiles.Profiles = append(o.Profiles.Profiles, p.Clone())
			o.taken = append(o.taken, p.Clone())
		}
		o.Overwritten = pl.ConflictNames()
		o.Removed = pl.ReplaceRemoves()
	} else {
		for _, l := range pl.Local.Profiles {
			o.Profiles.Profiles = append(o.Profiles.Profiles, l.Clone())
		}
		for _, name := range pl.New {
			p := pl.Incoming.Profiles[pl.Incoming.Find(name)].Clone()
			o.Profiles.Upsert(p)
			o.taken = append(o.taken, p)
		}
		for _, c := range pl.Conflict {
			if overwrite[c.Name] {
				o.Profiles.Upsert(c.Imported.Clone())
				o.taken = append(o.taken, c.Imported.Clone())
				o.Overwritten = append(o.Overwritten, c.Name)
			} else {
				o.Skipped = append(o.Skipped, c.Name)
			}
		}
	}
	o.Profiles.Sort()
	return o
}

// CommitResult reports what CommitImport wrote.
type CommitResult struct {
	Apply          ApplyResult
	CreatedStore   bool     // the store did not exist and was created
	MovedAside     []string // previous profiles.json kept here (replace, or merge that overwrote)
	MissingSources []string // new store: gentle-ai agents absent from opencode.json
}

// SourceWarnings describes gentle-ai agents that were missing when a new
// store was created.
func (r CommitResult) SourceWarnings() []string {
	var out []string
	for _, name := range r.MissingSources {
		out = append(out, "gentle-ai agent not found (no template snapshot): "+name)
	}
	return out
}

// ErrStoreChanged is returned when the local profiles changed between
// planning and committing an import.
var ErrStoreChanged = errors.New("the store changed during import; run it again")

// CommitImport saves o into the store and applies it to opencode.json.
//
//   - It first re-reads the local profiles and aborts with ErrStoreChanged,
//     writing nothing, if they differ from the ones the plan was made with.
//   - With no store it creates one, snapshotting gentle-ai's live source
//     agents into templates.json as Import does.
//   - In replace mode, or when a merge overwrites profiles, the previous
//     profiles.json is kept as profiles.json.replaced-<time>.
//   - If apply fails, the store files and opencode.json are rolled back (a
//     created store is removed again) and the error says so.
func CommitImport(p Paths, o ImportOutcome) (CommitResult, error) {
	var res CommitResult
	current, err := LocalProfiles(p)
	if err != nil {
		return res, err
	}
	if !sameProfileSet(current, o.base) {
		return res, ErrStoreChanged
	}

	existed := StoreExists(p)
	var write func() (*Store, error)
	if existed {
		write = func() (*Store, error) {
			s, err := LoadStore(p)
			if err != nil {
				return nil, err
			}
			// The sddCleanup flag is store state: keep what is on disk now so
			// a flag cleared since planning is never set again.
			cleanup := s.Profiles.SDDCleanup
			s.Profiles = o.Profiles
			s.Profiles.SDDCleanup = cleanup
			return s, s.SaveProfiles()
		}
	} else {
		_, agents, _, err := ReadOpencode(p)
		if err != nil {
			return res, fmt.Errorf("cannot create the store: %w", err)
		}
		sources := snapshotSources(agents)
		for _, name := range SourceNames() {
			if !sources.Has(name) {
				res.MissingSources = append(res.MissingSources, name)
			}
		}
		write = func() (*Store, error) {
			s := &Store{Paths: p, Profiles: o.Profiles, Sources: sources}
			s.Profiles.SDDCleanup = false
			return s, s.Save()
		}
	}

	aside := ""
	if existed && (o.Mode == ImportReplace || len(o.Overwritten) > 0) {
		previous, err := os.ReadFile(p.ProfilesFile())
		if err != nil {
			return res, err
		}
		aside = asidePath(p.ProfilesFile(), "replaced")
		if err := writeFileAtomic(aside, previous, 0o644); err != nil {
			return res, err
		}
	}

	res.Apply, err = RunTransaction(p, write)
	if err != nil {
		var rb *RolledBackError
		if errors.As(err, &rb) {
			// Verified rollback: the aside copy is no longer needed.
			if aside != "" {
				_ = os.Remove(aside)
			}
			what := "nothing changed"
			if note := rb.IrreversibleNote(); note != "" {
				what = "store and opencode.json restored; " + note
			}
			return CommitResult{}, fmt.Errorf("apply failed, import rolled back (%s): %w", what, rb.Err)
		}
		if aside != "" {
			return CommitResult{}, fmt.Errorf("%w (the previous profiles.json is kept as %s)", err, aside)
		}
		return CommitResult{}, err
	}
	if aside != "" {
		res.MovedAside = []string{aside}
	}
	res.CreatedStore = !existed
	return res, nil
}

// ModelWarnings words the warning for imported models that this machine's
// OpenCode doesn't list.
func ModelWarnings(missing []string) []string {
	var out []string
	for _, m := range missing {
		out = append(out, fmt.Sprintf("model %q is not available in this OpenCode (`opencode models`); its agents will fail until it is", m))
	}
	return out
}

// ModelCheckSkipped words the single soft warning shown when imported models
// could not be checked.
func ModelCheckSkipped(reason string) string {
	return "model check skipped: " + reason
}
