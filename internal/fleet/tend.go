package fleet

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/grunclepug/backplane/internal/integrations"
	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
)

const (
	// TendBinaryPackage is the package-managed remote tend path (e.g., Arch own-build).
	TendBinaryPackage = store.TendBinaryPackage
	// TendBinaryLocal is the standalone release remote tend path (e.g., Debian/Ubuntu).
	TendBinaryLocal = store.TendBinaryLocal
	// DefaultAdviseTimeout bounds on-demand AI second-opinion execution (150s per spec).
	DefaultAdviseTimeout = 150 * time.Second
)

// TendFeatures mirrors tend Schema v2 feature flags.
type TendFeatures struct {
	Packages bool   `json:"packages"`
	Dotfiles bool   `json:"dotfiles"`
	Arcus    bool   `json:"arcus"`
	AUR      string `json:"aur,omitempty"`
	DotFetch bool   `json:"dot_fetch"` // tend can compare the dotfiles with their upstream
	Reboot   bool   `json:"reboot"`    // the machine's own file allows restarts
}

// TendServicePending mirrors a watched service needing restart in tend Schema v2.
type TendServicePending struct {
	Name        string `json:"name"`
	Unit        string `json:"unit"`
	HaveVersion string `json:"have_version,omitempty"`
	WantVersion string `json:"want_version,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// TendDotStatus mirrors tend v0.3+ check canonical dotfiles readiness.
type TendDotStatus struct {
	Tracked    bool     `json:"tracked"`
	Branch     string   `json:"branch,omitempty"`
	Commit     string   `json:"commit,omitempty"`
	Dirty      bool     `json:"dirty"`
	DirtyFiles []string `json:"dirty_files,omitempty"`
	Blocked    string   `json:"blocked,omitempty"`
}

// TendRunOptions configures BuildTendRunCmd for Schema v2 hosts.
type TendRunOptions struct {
	SchemaVersion  int
	TendVersion    string
	RunID          string
	Mode           string // "full" (default) | "os_only"
	DotRev         string
	ApproveClean   bool
	ApplySafeArcus bool
	Features       TendFeatures
}

// TendRestartReport mirrors `tend restart <service> --json`.
type TendRestartReport struct {
	SchemaVersion int    `json:"schema_version"`
	TendVersion   string `json:"tend_version,omitempty"`
	Service       string `json:"service,omitempty"`
	Unit          string `json:"unit,omitempty"`
	Status        string `json:"status"`
	Message       string `json:"message,omitempty"`
	Error         string `json:"error,omitempty"`
}

// ResolveTendBin returns the allowlisted remote tend binary path for a host snapshot.
func ResolveTendBin(snap *store.ManagedHostSnapshot) string {
	if snap != nil {
		if store.ValidateTendBin(snap.TendBin) == nil {
			return snap.TendBin
		}
		if snap.TendVersion != "" {
			return TendBinaryLocal
		}
	}
	return TendBinaryPackage
}

// TendProbeOrderFor probes cachedBin first when valid to save an SSH round-trip
// on hosts using /usr/local/bin/tend, falling back to the alternate allowlisted path.
func TendProbeOrderFor(cachedBin string) [2]string {
	if cachedBin == TendBinaryLocal {
		return [2]string{TendBinaryLocal, TendBinaryPackage}
	}
	return [2]string{TendBinaryPackage, TendBinaryLocal}
}

// TendVersionSupportsSafeArcus reports whether tendVersion supports `--apply-safe-arcus` (v0.3.0+ or dev).
func TendVersionSupportsSafeArcus(ver string) bool { return tendIsAtLeast(ver, 3) }

// TendVersionSupportsContainers reports whether tendVersion has `tend containers` (v0.7.0+ or dev).
func TendVersionSupportsContainers(ver string) bool { return tendIsAtLeast(ver, 7) }

// tendIsAtLeast compares a version with 0.<wantMinor>.0. Local builds count as new.
func tendIsAtLeast(ver string, wantMinor int) bool {
	v := strings.TrimSpace(ver)
	if v == "" {
		return false
	}
	if v == "dev" || strings.HasPrefix(v, "dev-") || strings.HasPrefix(v, "dev+") {
		return true
	}
	v = strings.TrimPrefix(v, "v")
	if idx := strings.IndexAny(v, "-+"); idx >= 0 {
		v = v[:idx]
	}
	parts := strings.Split(v, ".")
	if len(parts) < 2 {
		return false
	}
	major, err1 := parseNonNegInt(parts[0])
	minor, err2 := parseNonNegInt(parts[1])
	if err1 != nil || err2 != nil {
		return false
	}
	return major > 0 || minor >= wantMinor
}

func parseNonNegInt(s string) (int, error) {
	if s == "" {
		return 0, errors.New("empty")
	}
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, errors.New("non-digit")
		}
		n = n*10 + int(r-'0')
	}
	return n, nil
}

// TendFlag mirrors tend/aurlock red-flag JSON entries.
type TendFlag struct {
	Group string `json:"group"`
	Text  string `json:"text"`
	At    string `json:"at,omitempty"`
}

// TendAURPending mirrors tend check/run pending AUR package JSON entries.
type TendAURPending struct {
	PkgBase         string     `json:"pkgbase"`
	Names           []string   `json:"names"`
	InstalledVer    string     `json:"installed_version,omitempty"`
	AURVer          string     `json:"aur_version"`
	InstalledCommit string     `json:"installed_commit,omitempty"`
	AURCommit       string     `json:"aur_commit"`
	Approved        bool       `json:"approved"`
	Maintainer      string     `json:"maintainer,omitempty"`
	Flags           []TendFlag `json:"flags,omitempty"`
	Notes           []string   `json:"notes,omitempty"`
	CleanBump       bool       `json:"clean_bump"`
	CleanBumpReason string     `json:"clean_bump_reason,omitempty"`
}

// TendPackageUpdate mirrors tend check pending OS package entries.
type TendPackageUpdate struct {
	Name   string `json:"name"`
	OldVer string `json:"old_version,omitempty"`
	NewVer string `json:"new_version,omitempty"`
	Major  bool   `json:"major,omitempty"`
}

// TendRebuildItem mirrors tend post-check rebuild entries.
type TendRebuildItem struct {
	Package string `json:"package"`
	Hint    string `json:"hint,omitempty"`
}

// TendAdvisories mirrors tend advisories JSON output (Schema v2).
type TendAdvisories struct {
	DoctorIssues      int                  `json:"doctor_issues"`
	DoctorOutput      string               `json:"doctor_output,omitempty"`
	ArcusUpdateAvail  string               `json:"arcus_update_available,omitempty"`
	PacnewFiles       []string             `json:"pacnew_files,omitempty"`
	PacnewPartial     bool                 `json:"pacnew_partial,omitempty"` // there may be more files than listed
	RebuildPackages   []TendRebuildItem    `json:"rebuild_packages,omitempty"`
	RebuildStale      bool                 `json:"rebuild_stale,omitempty"`
	RebuildSkipped    string               `json:"rebuild_skipped,omitempty"`
	RebuildError      string               `json:"rebuild_error,omitempty"`
	RebootRequired    bool                 `json:"reboot_required"`
	RebootReason      string               `json:"reboot_reason,omitempty"`
	ServicesPending   []TendServicePending `json:"services_pending,omitempty"`
	DualBinaryWarning string               `json:"dual_binary_warning,omitempty"`
}

// TendStageResult mirrors tend run stage result entries.
type TendStageResult struct {
	Stage      string `json:"stage"`
	Outcome    string `json:"outcome"`
	Summary    string `json:"summary,omitempty"`
	Detail     string `json:"detail,omitempty"`
	DurationMS int64  `json:"duration_ms"`
}

// TendApprovalSync mirrors tend Stage 7 approval sync outcome.
type TendApprovalSync struct {
	Status    string `json:"status"`
	Message   string `json:"message,omitempty"`
	PushedSHA string `json:"pushed_sha,omitempty"`
}

// TendRunReport mirrors `tend run --json` output.
type TendRunReport struct {
	SchemaVersion int               `json:"schema_version"`
	TendVersion   string            `json:"tend_version"`
	RunID         string            `json:"run_id"`
	Host          string            `json:"host"`
	OSBackend     string            `json:"os_backend"`
	Status        string            `json:"status"` // running, completed, failed, blocked, interrupted
	StartedAt     time.Time         `json:"started_at"`
	FinishedAt    *time.Time        `json:"finished_at,omitempty"`
	Stages        []TendStageResult `json:"stages"`
	Approvals     TendApprovalSync  `json:"approvals"`
	NeedsApproval []TendAURPending  `json:"needs_approval,omitempty"`
	Advisories    TendAdvisories    `json:"advisories"`
	RunStateError string            `json:"run_state_error,omitempty"` // why tend couldn't save this report
	Error         string            `json:"error,omitempty"`
}

// TendCheckReport mirrors `tend check --json` output.
type TendCheckReport struct {
	SchemaVersion   int                 `json:"schema_version"`
	TendVersion     string              `json:"tend_version"`
	TendBin         string              `json:"tend_bin,omitempty"`
	ConfigError     string              `json:"config_error,omitempty"`
	Features        TendFeatures        `json:"features"`
	OSBackend       string              `json:"os_backend"`
	Proxmox         bool                `json:"proxmox"`
	SudoReady       *bool               `json:"sudo_ready,omitempty"`
	Dot             *TendDotStatus      `json:"dot,omitempty"`
	PackagesPending []TendPackageUpdate `json:"packages_pending,omitempty"`
	PackagesCount   int                 `json:"packages_count"`
	PackagesMajor   int                 `json:"packages_major"`
	PackagesError   string              `json:"packages_error,omitempty"`
	AUROutdated     []TendAURPending    `json:"aur_outdated,omitempty"`
	AURError        string              `json:"aur_error,omitempty"`
	Tools           []string            `json:"tools,omitempty"`
	Steps           []string            `json:"steps,omitempty"`
	Advisories      TendAdvisories      `json:"advisories"`
	LockHeld        bool                `json:"lock_held"`
	RunState        *TendRunReport      `json:"run_state,omitempty"`
}

// TendAURDiffReport mirrors `tend diff-aur --json` output.
type TendAURDiffReport struct {
	SchemaVersion   int        `json:"schema_version"`
	PkgBase         string     `json:"pkgbase"`
	Commit          string     `json:"commit"`
	Head            string     `json:"head"`
	IsHead          bool       `json:"is_head"`
	OldVersion      string     `json:"old_version,omitempty"`
	NewVersion      string     `json:"new_version"`
	Maintainer      string     `json:"maintainer,omitempty"`
	OldMaintainer   string     `json:"old_maintainer,omitempty"`
	Approved        bool       `json:"approved"`
	Flags           []TendFlag `json:"flags,omitempty"`
	Notes           []string   `json:"notes,omitempty"`
	CleanBump       bool       `json:"clean_bump"`
	CleanBumpReason string     `json:"clean_bump_reason,omitempty"`
	Diff            string     `json:"diff"`
	Truncated       bool       `json:"truncated"`
}

// TendAURAdviseReport mirrors `tend advise-aur --json` output.
type TendAURAdviseReport struct {
	SchemaVersion int        `json:"schema_version"`
	PkgBase       string     `json:"pkgbase"`
	Commit        string     `json:"commit"`
	Command       string     `json:"command"`
	Advice        string     `json:"advice"`
	Flags         []TendFlag `json:"flags,omitempty"`
}

// TendAURApproveReport mirrors `tend approve-aur --json` output.
type TendAURApproveReport struct {
	SchemaVersion int              `json:"schema_version"`
	TendVersion   string           `json:"tend_version"`
	PkgBase       string           `json:"pkgbase"`
	Commit        string           `json:"commit"`
	Approved      bool             `json:"approved"`
	Approvals     TendApprovalSync `json:"approvals"`
	Status        string           `json:"status"`
	Error         string           `json:"error,omitempty"`
}

// PendingAURItem is a fleet-wide deduplicated AUR update entry grouped by (pkgbase, commit).
type PendingAURItem struct {
	PkgBase                  string
	Commit                   string
	OldVersion               string
	NewVersion               string
	Maintainer               string
	Flags                    []TendFlag
	Notes                    []string
	CleanBump                bool
	CleanBumpReason          string
	ApprovedInDot            bool     // already approved & pushed to dot; remaining hosts need Full Update to pull/install
	WillAutoApprove          bool     // clean bump with zero flags and all affected hosts have auto-approve enabled
	AutoApproveDisabledHosts []string // affected hosts with allow_auto_approve_clean_aur=false
	HostIDs                  []int64
	HostNames                []string
	PrimaryHostID            int64 // preferred opted-in host for diff/advise/approve
	PrimaryHost              string
	CanRemote                bool // at least one affected host has allow_remote_apply
}

// NeedsManualReview reports whether an item requires human review before Full Update can install it.
func (p PendingAURItem) NeedsManualReview() bool {
	return !p.ApprovedInDot && !p.WillAutoApprove
}

var (
	ansiEscapeRe      = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	tendServiceUnitRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9@._:-]*$`)
)

func capRunes(s string, max int) string {
	if max <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max > 1 {
		return string(runes[:max-1]) + "…"
	}
	return string(runes[:max])
}

func isValidTendServiceUnit(u string) bool {
	return u != "" && len(u) <= 128 && tendServiceUnitRe.MatchString(u) && strings.Contains(u, ".") && !strings.Contains(u, "..")
}

// StripControlChars removes ANSI escape sequences and non-printable control
// characters (keeping '\n' and '\t') before displaying untrusted AUR diffs or
// AI advice in Backplane.
func StripControlChars(s string) string {
	s = ansiEscapeRe.ReplaceAllString(s, "")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\n' || r == '\t' || !unicode.IsControl(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// NewTendRunID generates a collision-free run_id safe for tend --run-id.
func NewTendRunID() string {
	var raw [6]byte
	_, _ = rand.Read(raw[:])
	return fmt.Sprintf("bp-%s-%s", time.Now().UTC().Format("20060102T150405Z"), hex.EncodeToString(raw[:]))
}

func supportedTendSchema(v int) bool {
	return v == 2
}

// supportedAurlockSchema validates JSON passed straight through from `aurlock`
// (`tend diff-aur` and `tend advise-aur`), which uses its own schema v1.
func supportedAurlockSchema(v int) bool {
	return v == 1 || v == 2
}

// ParseTendCheck decodes and validates `tend check --json` stdout.
// Schema v1 payloads are parsed read-only without legacy feature shims so Backplane
// can surface an "upgrade tend" notice while refusing mutations.
func ParseTendCheck(stdout string) (TendCheckReport, error) {
	var raw struct {
		TendCheckReport
		LockHeld *bool `json:"lock_held"`
	}
	if err := json.Unmarshal([]byte(stdout), &raw); err != nil {
		return TendCheckReport{}, fmt.Errorf("parse tend check json: %w", err)
	}
	rep := raw.TendCheckReport
	// Fail closed on missing lock_held: an incomplete report must never claim unlocked.
	rep.LockHeld = raw.LockHeld == nil || *raw.LockHeld
	if rep.SchemaVersion != 1 && rep.SchemaVersion != 2 {
		return TendCheckReport{}, fmt.Errorf("unsupported tend check schema_version %d", rep.SchemaVersion)
	}
	if strings.TrimSpace(rep.TendVersion) == "" {
		return TendCheckReport{}, errors.New("tend check missing tend_version")
	}
	if rep.Dot != nil {
		rep.Dot.Branch = capRunes(StripControlChars(rep.Dot.Branch), 120)
		rep.Dot.Blocked = capRunes(StripControlChars(rep.Dot.Blocked), 240)
		if len(rep.Dot.DirtyFiles) > 50 {
			rep.Dot.DirtyFiles = rep.Dot.DirtyFiles[:50]
		}
		for i := range rep.Dot.DirtyFiles {
			rep.Dot.DirtyFiles[i] = capRunes(StripControlChars(rep.Dot.DirtyFiles[i]), 240)
		}
	}
	rep.ConfigError = capRunes(StripControlChars(rep.ConfigError), 300)
	rep.PackagesError = capRunes(StripControlChars(rep.PackagesError), 300)
	rep.AURError = capRunes(StripControlChars(rep.AURError), 300)
	for i := range rep.AUROutdated {
		for j := range rep.AUROutdated[i].Flags {
			rep.AUROutdated[i].Flags[j].Text = StripControlChars(rep.AUROutdated[i].Flags[j].Text)
			rep.AUROutdated[i].Flags[j].At = StripControlChars(rep.AUROutdated[i].Flags[j].At)
		}
		if rep.AUROutdated[i].CleanBump || len(rep.AUROutdated[i].Flags) > 0 {
			rep.AUROutdated[i].CleanBumpReason = ""
		} else {
			rep.AUROutdated[i].CleanBumpReason = capRunes(StripControlChars(rep.AUROutdated[i].CleanBumpReason), 200)
		}
	}
	rep.Advisories.RebootReason = capRunes(StripControlChars(rep.Advisories.RebootReason), 300)
	rep.Advisories.DualBinaryWarning = capRunes(StripControlChars(rep.Advisories.DualBinaryWarning), 300)
	rep.Advisories.RebuildSkipped = capRunes(StripControlChars(rep.Advisories.RebuildSkipped), 300)
	rep.Advisories.RebuildError = capRunes(StripControlChars(rep.Advisories.RebuildError), 300)
	for i := range rep.Advisories.PacnewFiles {
		rep.Advisories.PacnewFiles[i] = capRunes(StripControlChars(rep.Advisories.PacnewFiles[i]), 300)
	}
	for i := range rep.Advisories.RebuildPackages {
		rep.Advisories.RebuildPackages[i].Package = capRunes(StripControlChars(rep.Advisories.RebuildPackages[i].Package), 120)
		rep.Advisories.RebuildPackages[i].Hint = capRunes(StripControlChars(rep.Advisories.RebuildPackages[i].Hint), 240)
	}
	if len(rep.Advisories.ServicesPending) > 0 {
		valid := make([]TendServicePending, 0, len(rep.Advisories.ServicesPending))
		for _, svc := range rep.Advisories.ServicesPending {
			if store.ValidateTendServiceName(svc.Name) != nil {
				continue
			}
			svc.Unit = StripControlChars(svc.Unit)
			if !isValidTendServiceUnit(svc.Unit) {
				svc.Unit = ""
			}
			svc.HaveVersion = capRunes(StripControlChars(svc.HaveVersion), 80)
			svc.WantVersion = capRunes(StripControlChars(svc.WantVersion), 80)
			svc.Reason = capRunes(StripControlChars(svc.Reason), 240)
			valid = append(valid, svc)
		}
		rep.Advisories.ServicesPending = valid
	}
	return rep, nil
}

// ParseTendRun decodes and validates `tend run --json` stdout (Schema v2).
func ParseTendRun(stdout string) (TendRunReport, error) {
	var rep TendRunReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		return TendRunReport{}, fmt.Errorf("parse tend run json: %w", err)
	}
	if !supportedTendSchema(rep.SchemaVersion) {
		return TendRunReport{}, fmt.Errorf("unsupported tend run schema_version %d", rep.SchemaVersion)
	}
	for i := range rep.NeedsApproval {
		for j := range rep.NeedsApproval[i].Flags {
			rep.NeedsApproval[i].Flags[j].Text = StripControlChars(rep.NeedsApproval[i].Flags[j].Text)
			rep.NeedsApproval[i].Flags[j].At = StripControlChars(rep.NeedsApproval[i].Flags[j].At)
		}
		if rep.NeedsApproval[i].CleanBump || len(rep.NeedsApproval[i].Flags) > 0 {
			rep.NeedsApproval[i].CleanBumpReason = ""
		} else {
			rep.NeedsApproval[i].CleanBumpReason = capRunes(StripControlChars(rep.NeedsApproval[i].CleanBumpReason), 200)
		}
	}
	return rep, nil
}

// ParseTendAURDiff decodes and sanitizes `tend diff-aur --json` stdout (aurlock schema v1).
func ParseTendAURDiff(stdout string) (TendAURDiffReport, error) {
	var rep TendAURDiffReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		return TendAURDiffReport{}, fmt.Errorf("parse tend diff-aur json: %w", err)
	}
	if !supportedAurlockSchema(rep.SchemaVersion) {
		return TendAURDiffReport{}, fmt.Errorf("unsupported tend diff-aur schema_version %d", rep.SchemaVersion)
	}
	rep.Diff = StripControlChars(rep.Diff)
	if rep.CleanBump || len(rep.Flags) > 0 {
		rep.CleanBumpReason = ""
	} else {
		rep.CleanBumpReason = capRunes(StripControlChars(rep.CleanBumpReason), 200)
	}
	for i := range rep.Flags {
		rep.Flags[i].Text = StripControlChars(rep.Flags[i].Text)
		rep.Flags[i].At = StripControlChars(rep.Flags[i].At)
	}
	for i := range rep.Notes {
		rep.Notes[i] = StripControlChars(rep.Notes[i])
	}
	return rep, nil
}

// ParseTendAURAdvise decodes and sanitizes `tend advise-aur --json` stdout (aurlock schema v1).
func ParseTendAURAdvise(stdout string) (TendAURAdviseReport, error) {
	var rep TendAURAdviseReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		return TendAURAdviseReport{}, fmt.Errorf("parse tend advise-aur json: %w", err)
	}
	if !supportedAurlockSchema(rep.SchemaVersion) {
		return TendAURAdviseReport{}, fmt.Errorf("unsupported tend advise-aur schema_version %d", rep.SchemaVersion)
	}
	rep.Advice = StripControlChars(rep.Advice)
	rep.Command = StripControlChars(rep.Command)
	return rep, nil
}

// ParseTendAURApprove decodes `tend approve-aur --json` stdout (Schema v2).
func ParseTendAURApprove(stdout string) (TendAURApproveReport, error) {
	var rep TendAURApproveReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		return TendAURApproveReport{}, fmt.Errorf("parse tend approve-aur json: %w", err)
	}
	if !supportedTendSchema(rep.SchemaVersion) {
		return TendAURApproveReport{}, fmt.Errorf("unsupported tend approve-aur schema_version %d", rep.SchemaVersion)
	}
	return rep, nil
}

// ParseTendRestart decodes `tend restart <service> --json` stdout (Schema v2).
func ParseTendRestart(stdout string) (TendRestartReport, error) {
	var rep TendRestartReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		return TendRestartReport{}, fmt.Errorf("parse tend restart json: %w", err)
	}
	if !supportedTendSchema(rep.SchemaVersion) {
		return TendRestartReport{}, fmt.Errorf("unsupported tend restart schema_version %d", rep.SchemaVersion)
	}
	rep.Message = StripControlChars(rep.Message)
	rep.Error = StripControlChars(rep.Error)
	return rep, nil
}

// BuildTendCheckCmd builds the allowlisted remote command for `tend check --json`.
func BuildTendCheckCmd(tendBin string, probeSudo bool, runID string) (string, error) {
	if err := store.ValidateTendBin(tendBin); err != nil {
		return "", err
	}
	parts := []string{tendBin, "check", "--json"}
	if probeSudo {
		parts = append(parts, "--probe-sudo")
	}
	if runID != "" {
		if err := store.ValidateTendRunID(runID); err != nil {
			return "", err
		}
		parts = append(parts, "--run-id", bpssh.ShellQuote(runID))
	}
	return strings.Join(parts, " "), nil
}

// BuildTendRunCmd builds the validated remote command for non-interactive `tend run` (Schema v2).
func BuildTendRunCmd(tendBin string, opts TendRunOptions) (string, error) {
	if err := store.ValidateTendBin(tendBin); err != nil {
		return "", err
	}
	if opts.SchemaVersion < 2 {
		return "", fmt.Errorf("unsupported tend schema v%d; upgrade tend to v0.2+", opts.SchemaVersion)
	}
	if err := store.ValidateTendRunID(opts.RunID); err != nil {
		return "", err
	}
	mode := opts.Mode
	if mode == "" {
		mode = "full"
	}
	if mode != "full" && mode != "os_only" {
		return "", fmt.Errorf("invalid tend run mode %q", mode)
	}

	parts := []string{
		tendBin, "run", "--non-interactive", "--json",
		"--run-id", bpssh.ShellQuote(opts.RunID),
	}
	if mode == "os_only" {
		if !opts.Features.Packages {
			return "", errors.New("os_only mode requires packages feature enabled in tend config")
		}
		parts = append(parts, "--only", "packages,post-checks")
		return strings.Join(parts, " "), nil
	}

	if opts.Features.Dotfiles {
		if err := store.ValidateHexSHA(opts.DotRev, 40); err != nil {
			return "", fmt.Errorf("invalid dot_rev: %w", err)
		}
		parts = append(parts, "--dot-rev", bpssh.ShellQuote(opts.DotRev))
	}
	// If Backplane checked the host with packages = false and waived the
	// sudo gate, explicitly skip packages so a concurrent config change on
	// the host cannot escalate this run into a privileged OS upgrade.
	if !opts.Features.Packages {
		parts = append(parts, "--skip", "packages")
	}
	if opts.Features.Arcus {
		if opts.ApplySafeArcus && opts.Features.Dotfiles && TendVersionSupportsSafeArcus(opts.TendVersion) {
			parts = append(parts, "--apply-safe-arcus")
		}
	}
	if opts.ApproveClean && opts.Features.AUR == "aurlock" {
		parts = append(parts, "--approve-clean")
	}
	return strings.Join(parts, " "), nil
}

// BuildTendDiffAURCmd builds the validated remote command for `tend diff-aur --json`.
func BuildTendDiffAURCmd(tendBin, pkgbase, commit string) (string, error) {
	if err := store.ValidateTendBin(tendBin); err != nil {
		return "", err
	}
	if err := store.ValidateAURPkgBase(pkgbase); err != nil {
		return "", err
	}
	if err := store.ValidateHexSHA(commit, 40); err != nil {
		return "", fmt.Errorf("invalid AUR commit: %w", err)
	}
	return strings.Join([]string{
		tendBin, "diff-aur", "--json", "--",
		bpssh.ShellQuote(pkgbase), bpssh.ShellQuote(commit),
	}, " "), nil
}

// BuildTendAdviseAURCmd builds the validated remote command for `tend advise-aur --json`.
func BuildTendAdviseAURCmd(tendBin, pkgbase, commit string) (string, error) {
	if err := store.ValidateTendBin(tendBin); err != nil {
		return "", err
	}
	if err := store.ValidateAURPkgBase(pkgbase); err != nil {
		return "", err
	}
	if err := store.ValidateHexSHA(commit, 40); err != nil {
		return "", fmt.Errorf("invalid AUR commit: %w", err)
	}
	return strings.Join([]string{
		tendBin, "advise-aur", "--json", "--",
		bpssh.ShellQuote(pkgbase), bpssh.ShellQuote(commit),
	}, " "), nil
}

// BuildTendApproveAURCmd builds the validated remote command for `tend approve-aur --json`.
func BuildTendApproveAURCmd(tendBin, pkgbase, commit string, network bool) (string, error) {
	if err := store.ValidateTendBin(tendBin); err != nil {
		return "", err
	}
	if err := store.ValidateAURPkgBase(pkgbase); err != nil {
		return "", err
	}
	if err := store.ValidateHexSHA(commit, 40); err != nil {
		return "", fmt.Errorf("invalid AUR commit: %w", err)
	}
	parts := []string{tendBin, "approve-aur", "--json"}
	if network {
		parts = append(parts, "--network")
	}
	parts = append(parts, "--", bpssh.ShellQuote(pkgbase), bpssh.ShellQuote(commit))
	return strings.Join(parts, " "), nil
}

// BuildTendDotFetchCmd builds the remote command that compares the dotfiles with their upstream.
func BuildTendDotFetchCmd(tendBin string) (string, error) {
	if err := store.ValidateTendBin(tendBin); err != nil {
		return "", err
	}
	return tendBin + " dot-fetch --json", nil
}

// ParseTendDotFetch decodes `tend dot-fetch --json` stdout.
func ParseTendDotFetch(stdout string) (FetchResult, error) {
	var rep struct {
		SchemaVersion int `json:"schema_version"`
		FetchResult
	}
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		return FetchResult{}, fmt.Errorf("parse tend dot-fetch json: %w", err)
	}
	if !supportedTendSchema(rep.SchemaVersion) {
		return FetchResult{}, fmt.Errorf("unsupported tend dot-fetch schema_version %d", rep.SchemaVersion)
	}
	return cleanFetchResult(rep.FetchResult)
}

// BuildTendContainersCmd builds the remote command that lists the Docker containers of a machine.
func BuildTendContainersCmd(tendBin string) (string, error) {
	if err := store.ValidateTendBin(tendBin); err != nil {
		return "", err
	}
	return tendBin + " containers --json", nil
}

// TendContainersReport mirrors `tend containers --json`.
type TendContainersReport struct {
	SchemaVersion int                            `json:"schema_version"`
	Status        string                         `json:"status"` // ok, not_installed, not_running, not_allowed, no_answer, blocked
	Containers    []integrations.DockerContainer `json:"containers"`
	Error         string                         `json:"error"`
}

// BuildTendRestartServiceCmd builds the validated remote command for restarting a
// watched service on tend Schema v2 (`tend restart --json -- <name>`).
func BuildTendRestartServiceCmd(tendBin string, schemaVersion int, serviceName string) (string, error) {
	if err := store.ValidateTendBin(tendBin); err != nil {
		return "", err
	}
	if schemaVersion < 2 {
		return "", fmt.Errorf("unsupported tend schema v%d; upgrade tend to v0.2+", schemaVersion)
	}
	if err := store.ValidateTendServiceName(serviceName); err != nil {
		return "", err
	}
	return strings.Join([]string{tendBin, "restart", "--json", "--", bpssh.ShellQuote(serviceName)}, " "), nil
}

// TendRunResiduals derives concise follow-up items left over after a completed tend run
// from stage outcomes and post-check advisories (no tend schema changes required).
func TendRunResiduals(rep TendRunReport) []string {
	var out []string
	for _, st := range rep.Stages {
		switch st.Outcome {
		case "needs_review", "blocked", "needs_approval", "needs_restart", "failed":
			label := st.Stage
			if st.Summary != "" {
				label += ": " + capRunes(StripControlChars(st.Summary), 120)
			} else {
				label += " (" + st.Outcome + ")"
			}
			out = append(out, label)
		}
	}
	if len(rep.NeedsApproval) > 0 {
		names := make([]string, 0, len(rep.NeedsApproval))
		for _, p := range rep.NeedsApproval {
			names = append(names, p.PkgBase)
		}
		out = append(out, fmt.Sprintf("AUR approval needed: %s", strings.Join(names, ", ")))
	}
	if rep.Approvals.Status == "push_failed" || rep.Approvals.Status == "push_skipped" {
		msg := rep.Approvals.Status
		if rep.Approvals.Message != "" {
			msg += ": " + capRunes(StripControlChars(rep.Approvals.Message), 100)
		}
		out = append(out, "approval push "+msg)
	}
	for _, svc := range rep.Advisories.ServicesPending {
		out = append(out, "restart "+svc.Name)
	}
	if rep.Advisories.RebootRequired {
		out = append(out, "reboot required")
	}
	if rep.Advisories.DoctorIssues > 0 {
		out = append(out, fmt.Sprintf("%d doctor issue(s)", rep.Advisories.DoctorIssues))
	}
	if rep.RunStateError != "" {
		out = append(out, "tend couldn't save its report of this update on the machine: "+capRunes(StripControlChars(rep.RunStateError), 300))
	}
	return out
}

// BuildAURUpgradeSSHCommand constructs a copyable `ssh -t` command to review AUR updates locally.
func BuildAURUpgradeSSHCommand(host store.ManagedHost) string {
	if err := store.ValidateManagedHostFields(host.Name, host.Address, host.SSHUser, host.SSHPort); err != nil {
		return ""
	}
	return buildSSHExecLine(host, "aurlock upgrade")
}

// ParseTargetAUR splits a fleet job target_ref formatted as "<pkgbase>@<40-hex-commit>".
func ParseTargetAUR(targetRef string) (pkgbase, commit string, err error) {
	idx := strings.LastIndexByte(targetRef, '@')
	if idx <= 0 || idx == len(targetRef)-1 {
		return "", "", errors.New("invalid AUR job target format")
	}
	pkgbase, commit = targetRef[:idx], targetRef[idx+1:]
	if err := store.ValidateAURPkgBase(pkgbase); err != nil {
		return "", "", err
	}
	if err := store.ValidateHexSHA(commit, 40); err != nil {
		return "", "", err
	}
	return pkgbase, commit, nil
}

// DeduplicatePendingAUR aggregates AUR updates across all Arch
// hosts, tagging entries already approved in dot (from succeeded pushed
// tend_approve_aur jobs or another host's snapshot) and strict clean bumps that
// will auto-approve during Full Update.
func DeduplicatePendingAUR(hosts []store.ManagedHostWithStatus, approvedInDot map[string]bool) []PendingAURItem {
	type key struct {
		pkgbase string
		commit  string
	}
	approvedByAnyHost := map[key]bool{}
	parsedByHost := make(map[int64]TendCheckReport, len(hosts))
	for _, h := range hosts {
		if h.Snapshot == nil || !h.Snapshot.Reachable || h.Snapshot.TendVersion == "" || h.Snapshot.TendJSON == "" || h.Snapshot.TendJSON == "{}" {
			continue
		}
		chk, err := ParseTendCheck(h.Snapshot.TendJSON)
		if err != nil {
			continue
		}
		parsedByHost[h.Host.ID] = chk
		for _, pkg := range chk.AUROutdated {
			if pkg.Approved && store.ValidateAURPkgBase(pkg.PkgBase) == nil && store.ValidateHexSHA(pkg.AURCommit, 40) == nil {
				approvedByAnyHost[key{pkgbase: pkg.PkgBase, commit: pkg.AURCommit}] = true
			}
		}
	}

	byKey := map[key]*PendingAURItem{}
	for _, h := range hosts {
		chk, ok := parsedByHost[h.Host.ID]
		if !ok {
			continue
		}
		for _, pkg := range chk.AUROutdated {
			if store.ValidateAURPkgBase(pkg.PkgBase) != nil || store.ValidateHexSHA(pkg.AURCommit, 40) != nil {
				continue
			}
			k := key{pkgbase: pkg.PkgBase, commit: pkg.AURCommit}
			it, ok := byKey[k]
			if !ok {
				initReason := ""
				if !pkg.CleanBump && len(pkg.Flags) == 0 {
					initReason = pkg.CleanBumpReason
				}
				it = &PendingAURItem{
					PkgBase:         pkg.PkgBase,
					Commit:          pkg.AURCommit,
					OldVersion:      pkg.InstalledVer,
					NewVersion:      pkg.AURVer,
					Maintainer:      pkg.Maintainer,
					Flags:           pkg.Flags,
					Notes:           pkg.Notes,
					CleanBump:       pkg.CleanBump,
					CleanBumpReason: initReason,
					ApprovedInDot:   pkg.Approved || approvedByAnyHost[k] || approvedInDot[pkg.PkgBase+"@"+pkg.AURCommit],
					PrimaryHostID:   h.Host.ID,
					PrimaryHost:     h.Host.Name,
					CanRemote:       h.Host.Enabled && h.Host.AllowRemoteApply && !h.Host.NeedsReconcile && h.Host.RackMode != "blueprint",
				}
				byKey[k] = it
			} else if pkg.Approved {
				it.ApprovedInDot = true
			}
			it.HostIDs = append(it.HostIDs, h.Host.ID)
			it.HostNames = append(it.HostNames, h.Host.Name)
			if !h.Host.AllowAutoApproveCleanAUR {
				it.AutoApproveDisabledHosts = append(it.AutoApproveDisabledHosts, h.Host.Name)
			}
			// Prefer an opted-in, non-reconcile live host as primary target for Approve & Install.
			hostRemote := h.Host.Enabled && h.Host.AllowRemoteApply && !h.Host.NeedsReconcile && h.Host.RackMode != "blueprint"
			if hostRemote && !it.CanRemote {
				it.PrimaryHostID = h.Host.ID
				it.PrimaryHost = h.Host.Name
				it.CanRemote = true
			}
			if len(pkg.Flags) > 0 {
				it.Flags = unionTendFlags(it.Flags, pkg.Flags)
			}
			if !pkg.CleanBump {
				it.CleanBump = false
				if it.CleanBumpReason == "" && pkg.CleanBumpReason != "" {
					it.CleanBumpReason = pkg.CleanBumpReason
				}
			}
		}
	}
	out := make([]PendingAURItem, 0, len(byKey))
	for _, it := range byKey {
		if it.CleanBump || len(it.Flags) > 0 {
			it.CleanBumpReason = ""
		}
		it.WillAutoApprove = !it.ApprovedInDot && it.CleanBump && len(it.Flags) == 0 && len(it.AutoApproveDisabledHosts) == 0
		out = append(out, *it)
	}
	rank := func(it PendingAURItem) int {
		switch {
		case it.NeedsManualReview() && len(it.Flags) > 0:
			return 0
		case it.NeedsManualReview() && !it.CleanBump:
			return 1
		case it.NeedsManualReview():
			return 2
		case it.WillAutoApprove:
			return 3
		default: // ApprovedInDot
			return 4
		}
	}
	slices.SortFunc(out, func(a, b PendingAURItem) int {
		ra, rb := rank(a), rank(b)
		if ra != rb {
			if ra < rb {
				return -1
			}
			return 1
		}
		if len(a.Flags) != len(b.Flags) {
			if len(a.Flags) > len(b.Flags) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.PkgBase, b.PkgBase)
	})
	return out
}

func unionTendFlags(existing, incoming []TendFlag) []TendFlag {
	if len(incoming) == 0 {
		return existing
	}
	out := make([]TendFlag, 0, len(existing)+len(incoming))
	seen := make(map[string]bool, len(existing)+len(incoming))
	for _, fl := range existing {
		k := fl.Group + "\x00" + fl.Text + "\x00" + fl.At
		if !seen[k] {
			seen[k] = true
			out = append(out, fl)
		}
	}
	for _, fl := range incoming {
		k := fl.Group + "\x00" + fl.Text + "\x00" + fl.At
		if !seen[k] {
			seen[k] = true
			out = append(out, fl)
		}
	}
	return out
}

// isNotInstalledErr reports whether a command failed because its program doesn't exist on the host.
// Every shell exits with 127 then.
func isNotInstalledErr(res bpssh.ExecResult, err error) bool {
	return err != nil && res.ExitCode == 127
}
