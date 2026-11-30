package core

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Export files move profiles between computers. They carry only the
// profiles (model and variant per role): templates.json holds this machine's
// gentle-ai sources and the sddCleanup flag is local store state, so neither
// is exported. The sha256 field is an integrity check (it detects corruption
// and accidental edits), not proof of who wrote the file.

// ExportFormat is the marker in the "format" field of an export file.
const ExportFormat = "oc-profiles-export"

// ExportSchema is the export document format version.
const ExportSchema = 1

// Limits applied to export files, which may come from another computer.
const (
	MaxExportBytes    = 1 << 20 // 1 MiB
	MaxExportProfiles = 100
	MaxProfileNameLen = 64
	MaxModelLen       = 200
	MaxVariantLen     = 200
)

// ErrExportExists is returned when the export target already exists.
var ErrExportExists = errors.New("file already exists")

// ExportDocument is the on-disk export file.
type ExportDocument struct {
	Format    string          `json:"format"`
	Schema    int             `json:"schema"`
	CreatedAt string          `json:"createdAt"`
	Version   string          `json:"ocProfilesVersion"`
	SHA256    string          `json:"sha256"`
	Payload   json.RawMessage `json:"payload"`
}

type exportPayload struct {
	Profiles json.RawMessage `json:"profiles"`
}

// ExportInfo describes a parsed export file. Both fields are safe to
// display: unparsable values are replaced.
type ExportInfo struct {
	CreatedAt string
	Version   string
}

// CountNoun renders "1 profile" / "N profiles".
func CountNoun(n int, singular string) string {
	if n == 1 {
		return "1 " + singular
	}
	return fmt.Sprintf("%d %ss", n, singular)
}

// PayloadChecksum hashes the compact JSON form of payload, so indentation of
// the enclosing document does not matter. Backup snapshots and export files
// share it.
func PayloadChecksum(payload []byte) (string, error) {
	var buf bytes.Buffer
	if err := json.Compact(&buf, payload); err != nil {
		return "", err
	}
	sum := sha256.Sum256(buf.Bytes())
	return hex.EncodeToString(sum[:]), nil
}

// encodeJSON encodes v without HTML escaping, optionally indented, with a
// trailing newline.
func encodeJSON(v any, indent bool) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if indent {
		enc.SetIndent("", "  ")
	}
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// MarshalExport builds an export document for ps after checking it with
// ValidateTransferable (the rules import applies). The sddCleanup flag is
// never exported.
func MarshalExport(ps Profiles, version string, createdAt time.Time) ([]byte, error) {
	clean := Profiles{Version: StoreVersion, Profiles: []Profile{}}
	for _, p := range ps.Profiles {
		clean.Profiles = append(clean.Profiles, p.Clone())
	}
	if err := ValidateTransferable(&clean); err != nil {
		return nil, fmt.Errorf("cannot export: invalid profiles: %w", err)
	}
	profilesRaw, err := encodeJSON(clean, false)
	if err != nil {
		return nil, err
	}
	payload, err := encodeJSON(exportPayload{Profiles: bytes.TrimSpace(profilesRaw)}, false)
	if err != nil {
		return nil, err
	}
	payload = bytes.TrimSpace(payload)
	sum, err := PayloadChecksum(payload)
	if err != nil {
		return nil, err
	}
	return encodeJSON(ExportDocument{
		Format:    ExportFormat,
		Schema:    ExportSchema,
		CreatedAt: createdAt.UTC().Format(time.RFC3339),
		Version:   version,
		SHA256:    sum,
		Payload:   payload,
	}, true)
}

// decodeStrict decodes one JSON value, rejecting unknown fields and
// trailing data.
func decodeStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	// Anything but a clean end of input after the value is rejected,
	// including stray closing brackets that dec.More would not report.
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("unexpected data after the JSON document")
	}
	return nil
}

// ParseExport validates an export document (format marker, schema,
// checksum, profiles schema, names, roles, models and limits) and returns
// its profiles.
func ParseExport(data []byte) (Profiles, ExportInfo, error) {
	if len(data) > MaxExportBytes {
		return Profiles{}, ExportInfo{}, fmt.Errorf("export file is larger than %d bytes", MaxExportBytes)
	}
	var head struct {
		Format string `json:"format"`
	}
	if err := json.NewDecoder(bytes.NewReader(data)).Decode(&head); err != nil || head.Format != ExportFormat {
		return Profiles{}, ExportInfo{}, fmt.Errorf("not an oc-profiles export file (no %q format marker)", ExportFormat)
	}
	var doc ExportDocument
	if err := decodeStrict(data, &doc); err != nil {
		return Profiles{}, ExportInfo{}, fmt.Errorf("invalid export file: %w", err)
	}
	info := ExportInfo{CreatedAt: "an unknown time", Version: "unknown"}
	if t, err := time.Parse(time.RFC3339, doc.CreatedAt); err == nil {
		info.CreatedAt = t.UTC().Format(time.RFC3339)
	}
	if doc.Version != "" && checkToken(doc.Version, 64) == nil {
		info.Version = doc.Version
	}
	if doc.Schema > ExportSchema {
		return Profiles{}, info, fmt.Errorf("export file was written by a newer oc-profiles (export schema %d, this build reads %d)", doc.Schema, ExportSchema)
	}
	if doc.Schema != ExportSchema {
		return Profiles{}, info, fmt.Errorf("unsupported export schema %d", doc.Schema)
	}
	if len(doc.Payload) == 0 {
		return Profiles{}, info, errors.New("export file has no payload")
	}
	sum, err := PayloadChecksum(doc.Payload)
	if err != nil || sum != doc.SHA256 {
		return Profiles{}, info, errors.New("export file checksum mismatch (the file is corrupt or was edited)")
	}
	var payload exportPayload
	if err := decodeStrict(doc.Payload, &payload); err != nil {
		return Profiles{}, info, fmt.Errorf("invalid export payload: %w", err)
	}
	if len(payload.Profiles) == 0 || string(payload.Profiles) == "null" {
		return Profiles{}, info, errors.New("export payload has no profiles")
	}
	ps, err := parseExportProfiles(payload.Profiles)
	if err != nil {
		return Profiles{}, info, fmt.Errorf("invalid profiles in export file: %w", err)
	}
	return ps, info, nil
}

func parseExportProfiles(raw []byte) (Profiles, error) {
	var ps Profiles
	if err := decodeStrict(raw, &ps); err != nil {
		return Profiles{}, err
	}
	if ps.Version > StoreVersion {
		return Profiles{}, fmt.Errorf("%w (schema v%d)", ErrNewerStore, ps.Version)
	}
	if ps.Version != StoreVersion {
		return Profiles{}, fmt.Errorf("unsupported profiles schema v%d", ps.Version)
	}
	ps.SDDCleanup = false
	if err := ValidateTransferable(&ps); err != nil {
		return Profiles{}, err
	}
	return ps, nil
}

// ValidateTransferable applies the export-file rules to a profile set: 1 to
// MaxExportProfiles profiles, valid unique names of at most
// MaxProfileNameLen characters, and ValidateAssignments for each profile.
// Export runs it before writing and import after reading, so a file that
// export writes is always accepted by import. It fills nil model maps and
// sorts the profiles.
func ValidateTransferable(ps *Profiles) error {
	if len(ps.Profiles) == 0 {
		return errors.New("there are no profiles")
	}
	if len(ps.Profiles) > MaxExportProfiles {
		return fmt.Errorf("too many profiles (%d, limit %d)", len(ps.Profiles), MaxExportProfiles)
	}
	for _, p := range ps.Profiles {
		if len(p.Name) > MaxProfileNameLen {
			return fmt.Errorf("profile name %.20q... is longer than %d characters", p.Name, MaxProfileNameLen)
		}
	}
	if err := validateProfileSet(ps); err != nil {
		return err
	}
	for _, p := range ps.Profiles {
		if err := ValidateAssignments(p); err != nil {
			return fmt.Errorf("profile %s: %w", p.Name, err)
		}
	}
	return nil
}

// ValidateAssignments checks that every key is a known role and that models
// and variants are plausible identifiers: model "provider/model", only the
// characters [A-Za-z0-9._:/@+-], bounded length, no variant without a
// model. It is applied to profiles from export files, which may come from
// another computer.
func ValidateAssignments(p Profile) error {
	for role, a := range p.Models {
		if _, ok := RoleByID(role); !ok {
			return fmt.Errorf("unknown role %q", role)
		}
		if a.Model == "" {
			if a.Variant != "" {
				return fmt.Errorf("role %s: variant without a model", role)
			}
			continue
		}
		if err := checkToken(a.Model, MaxModelLen); err != nil {
			return fmt.Errorf("role %s: model: %w", role, err)
		}
		provider, model, ok := strings.Cut(a.Model, "/")
		if !ok || provider == "" || model == "" {
			return fmt.Errorf("role %s: model %q must look like provider/model", role, a.Model)
		}
		if a.Variant != "" {
			if err := checkToken(a.Variant, MaxVariantLen); err != nil {
				return fmt.Errorf("role %s: variant: %w", role, err)
			}
		}
	}
	return nil
}

// tokenChars is the allowlist for model IDs, variants and versions read
// from export files. Anything else (whitespace, control, bidi, zero-width
// or other format characters, non-ASCII) is rejected.
const tokenChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._:/@+-"

func checkToken(s string, maxLen int) error {
	if len(s) > maxLen {
		return fmt.Errorf("longer than %d characters", maxLen)
	}
	for _, r := range s {
		if !strings.ContainsRune(tokenChars, r) {
			return fmt.Errorf("%q contains characters outside [A-Za-z0-9._:/@+-]", s)
		}
	}
	return nil
}

// ReadExportFile reads an export file, refusing anything that is not a
// regular file or is larger than MaxExportBytes.
func ReadExportFile(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxExportBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxExportBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes; not an oc-profiles export file", path, MaxExportBytes)
	}
	return data, nil
}

// ExportTargetExists reports whether path exists as a regular file. An
// existing directory or special file is an error: export never replaces it.
func ExportTargetExists(path string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		if _, lerr := os.Lstat(path); lerr == nil {
			return false, fmt.Errorf("%s is a dangling symlink", path)
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.IsDir() {
		return false, fmt.Errorf("%s is a directory", path)
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("%s is not a regular file", path)
	}
	return true, nil
}

// WriteExport writes an export document atomically (mode 0600). It refuses
// to replace an existing file unless force is set.
func WriteExport(path string, data []byte, force bool) error {
	exists, err := ExportTargetExists(path)
	if err != nil {
		return err
	}
	if exists && !force {
		return fmt.Errorf("%s: %w", path, ErrExportExists)
	}
	if dir := filepath.Dir(path); !dirExists(dir) {
		return fmt.Errorf("directory %s does not exist", dir)
	}
	// Always 0600, even when replacing a file with another mode.
	return writeFileAtomicMode(path, data, 0o600, true)
}

// ExportStore writes the store's profiles to path and returns the exported
// profile names. It never modifies the store.
func ExportStore(p Paths, path, version string, force bool) ([]string, error) {
	s, err := LoadStore(p)
	if err != nil {
		return nil, err
	}
	if len(s.Profiles.Profiles) == 0 {
		return nil, errors.New("the store has no profiles to export")
	}
	data, err := MarshalExport(s.Profiles, version, Now())
	if err != nil {
		return nil, err
	}
	if err := WriteExport(path, data, force); err != nil {
		return nil, err
	}
	return s.Profiles.Names(), nil
}
