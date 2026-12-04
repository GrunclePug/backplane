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

	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
)

const (
	// TendBinary is the fixed remote tend executable path invoked over SSH.
	TendBinary = "/usr/local/bin/tend"
	// DefaultAdviseTimeout bounds on-demand AI second-opinion execution (150s per spec).
	DefaultAdviseTimeout = 150 * time.Second
)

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

// TendAdvisories mirrors tend advisories JSON output.
type TendAdvisories struct {
	DoctorIssues     int               `json:"doctor_issues"`
	DoctorOutput     string            `json:"doctor_output,omitempty"`
	ArcusUpdateAvail string            `json:"arcus_update_available,omitempty"`
	PacnewFiles      []string          `json:"pacnew_files,omitempty"`
	RebuildPackages  []TendRebuildItem `json:"rebuild_packages,omitempty"`
	RebootRequired   bool              `json:"reboot_required"`
	RebootReason     string            `json:"reboot_reason,omitempty"`
	T3RestartPending bool              `json:"t3_restart_pending"`
	T3HaveVersion    string            `json:"t3_have_version,omitempty"`
	T3WantVersion    string            `json:"t3_want_version,omitempty"`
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
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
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
}

// TendCheckReport mirrors `tend check --json` output.
type TendCheckReport struct {
	SchemaVersion   int                 `json:"schema_version"`
	TendVersion     string              `json:"tend_version"`
	OSBackend       string              `json:"os_backend"`
	Proxmox         bool                `json:"proxmox"`
	SudoReady       *bool               `json:"sudo_ready,omitempty"`
	PackagesPending []TendPackageUpdate `json:"packages_pending,omitempty"`
	PackagesCount   int                 `json:"packages_count"`
	PackagesMajor   int                 `json:"packages_major"`
	PackagesError   string              `json:"packages_error,omitempty"`
	AUROutdated     []TendAURPending    `json:"aur_outdated,omitempty"`
	AURError        string              `json:"aur_error,omitempty"`
	Tools           []string            `json:"tools,omitempty"`
	Advisories      TendAdvisories      `json:"advisories"`
	LockHeld        bool                `json:"lock_held"`
	RunState        *TendRunReport      `json:"run_state,omitempty"`
}

// TendAURDiffReport mirrors `tend diff-aur --json` output.
type TendAURDiffReport struct {
	SchemaVersion int        `json:"schema_version"`
	PkgBase       string     `json:"pkgbase"`
	Commit        string     `json:"commit"`
	Head          string     `json:"head"`
	IsHead        bool       `json:"is_head"`
	OldVersion    string     `json:"old_version,omitempty"`
	NewVersion    string     `json:"new_version"`
	Maintainer    string     `json:"maintainer,omitempty"`
	OldMaintainer string     `json:"old_maintainer,omitempty"`
	Approved      bool       `json:"approved"`
	Flags         []TendFlag `json:"flags,omitempty"`
	Notes         []string   `json:"notes,omitempty"`
	CleanBump     bool       `json:"clean_bump"`
	Diff          string     `json:"diff"`
	Truncated     bool       `json:"truncated"`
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
	InstallState  string           `json:"install_state"`
	InstallError  string           `json:"install_error,omitempty"`
	Approvals     TendApprovalSync `json:"approvals"`
	Status        string           `json:"status"`
	Error         string           `json:"error,omitempty"`
}

// PendingAURItem is a fleet-wide deduplicated AUR update entry grouped by (pkgbase, commit).
type PendingAURItem struct {
	PkgBase       string
	Commit        string
	OldVersion    string
	NewVersion    string
	Maintainer    string
	Flags         []TendFlag
	Notes         []string
	CleanBump     bool
	HostIDs       []int64
	HostNames     []string
	PrimaryHostID int64 // preferred opted-in host for diff/advise/approve
	PrimaryHost   string
	CanRemote     bool // at least one affected host has allow_remote_apply
}

var ansiEscapeRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)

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

// ParseTendCheck decodes and validates `tend check --json` stdout.
func ParseTendCheck(stdout string) (TendCheckReport, error) {
	var rep TendCheckReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		return TendCheckReport{}, fmt.Errorf("parse tend check json: %w", err)
	}
	if rep.SchemaVersion != 1 {
		return TendCheckReport{}, fmt.Errorf("unsupported tend check schema_version %d", rep.SchemaVersion)
	}
	return rep, nil
}

// ParseTendRun decodes and validates `tend run --json` stdout.
func ParseTendRun(stdout string) (TendRunReport, error) {
	var rep TendRunReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		return TendRunReport{}, fmt.Errorf("parse tend run json: %w", err)
	}
	if rep.SchemaVersion != 1 {
		return TendRunReport{}, fmt.Errorf("unsupported tend run schema_version %d", rep.SchemaVersion)
	}
	return rep, nil
}

// ParseTendAURDiff decodes and sanitizes `tend diff-aur --json` stdout.
func ParseTendAURDiff(stdout string) (TendAURDiffReport, error) {
	var rep TendAURDiffReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		return TendAURDiffReport{}, fmt.Errorf("parse tend diff-aur json: %w", err)
	}
	if rep.SchemaVersion != 1 {
		return TendAURDiffReport{}, fmt.Errorf("unsupported tend diff-aur schema_version %d", rep.SchemaVersion)
	}
	rep.Diff = StripControlChars(rep.Diff)
	for i := range rep.Flags {
		rep.Flags[i].Text = StripControlChars(rep.Flags[i].Text)
		rep.Flags[i].At = StripControlChars(rep.Flags[i].At)
	}
	for i := range rep.Notes {
		rep.Notes[i] = StripControlChars(rep.Notes[i])
	}
	return rep, nil
}

// ParseTendAURAdvise decodes and sanitizes `tend advise-aur --json` stdout.
func ParseTendAURAdvise(stdout string) (TendAURAdviseReport, error) {
	var rep TendAURAdviseReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		return TendAURAdviseReport{}, fmt.Errorf("parse tend advise-aur json: %w", err)
	}
	if rep.SchemaVersion != 1 {
		return TendAURAdviseReport{}, fmt.Errorf("unsupported tend advise-aur schema_version %d", rep.SchemaVersion)
	}
	rep.Advice = StripControlChars(rep.Advice)
	rep.Command = StripControlChars(rep.Command)
	return rep, nil
}

// ParseTendAURApprove decodes `tend approve-aur --json` stdout.
func ParseTendAURApprove(stdout string) (TendAURApproveReport, error) {
	var rep TendAURApproveReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		return TendAURApproveReport{}, fmt.Errorf("parse tend approve-aur json: %w", err)
	}
	if rep.SchemaVersion != 1 {
		return TendAURApproveReport{}, fmt.Errorf("unsupported tend approve-aur schema_version %d", rep.SchemaVersion)
	}
	return rep, nil
}

// BuildTendCheckCmd builds the fixed remote command for `tend check --json`.
func BuildTendCheckCmd(probeSudo bool, runID string) (string, error) {
	parts := []string{TendBinary, "check", "--json"}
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

// BuildTendRunCmd builds the validated remote command for non-interactive `tend run`.
func BuildTendRunCmd(runID, dotRev, planHash string, approveClean, skipPackages bool) (string, error) {
	if err := store.ValidateTendRunID(runID); err != nil {
		return "", err
	}
	if err := store.ValidateHexSHA(dotRev, 40); err != nil {
		return "", fmt.Errorf("invalid dot_rev: %w", err)
	}
	parts := []string{
		TendBinary, "run", "--non-interactive", "--json",
		"--run-id", bpssh.ShellQuote(runID),
		"--dot-rev", bpssh.ShellQuote(dotRev),
	}
	if skipPackages {
		parts = append(parts, "--skip", "packages,aurlock")
	} else {
		if planHash != "" {
			if err := store.ValidateHexSHA(planHash, 64); err != nil {
				return "", fmt.Errorf("invalid plan_hash: %w", err)
			}
			parts = append(parts, "--plan-hash", bpssh.ShellQuote(planHash))
		}
		if approveClean {
			parts = append(parts, "--approve-clean")
		}
	}
	return strings.Join(parts, " "), nil
}

// BuildTendDiffAURCmd builds the validated remote command for `tend diff-aur --json`.
func BuildTendDiffAURCmd(pkgbase, commit string) (string, error) {
	if err := store.ValidateAURPkgBase(pkgbase); err != nil {
		return "", err
	}
	if err := store.ValidateHexSHA(commit, 40); err != nil {
		return "", fmt.Errorf("invalid AUR commit: %w", err)
	}
	return strings.Join([]string{
		TendBinary, "diff-aur", "--json", "--",
		bpssh.ShellQuote(pkgbase), bpssh.ShellQuote(commit),
	}, " "), nil
}

// BuildTendAdviseAURCmd builds the validated remote command for `tend advise-aur --json`.
func BuildTendAdviseAURCmd(pkgbase, commit string) (string, error) {
	if err := store.ValidateAURPkgBase(pkgbase); err != nil {
		return "", err
	}
	if err := store.ValidateHexSHA(commit, 40); err != nil {
		return "", fmt.Errorf("invalid AUR commit: %w", err)
	}
	return strings.Join([]string{
		TendBinary, "advise-aur", "--json", "--",
		bpssh.ShellQuote(pkgbase), bpssh.ShellQuote(commit),
	}, " "), nil
}

// BuildTendApproveAURCmd builds the validated remote command for `tend approve-aur --json`.
func BuildTendApproveAURCmd(pkgbase, commit string, network, install bool) (string, error) {
	if err := store.ValidateAURPkgBase(pkgbase); err != nil {
		return "", err
	}
	if err := store.ValidateHexSHA(commit, 40); err != nil {
		return "", fmt.Errorf("invalid AUR commit: %w", err)
	}
	parts := []string{TendBinary, "approve-aur", "--json"}
	if network {
		parts = append(parts, "--network")
	}
	if install {
		parts = append(parts, "--install")
	}
	parts = append(parts, "--", bpssh.ShellQuote(pkgbase), bpssh.ShellQuote(commit))
	return strings.Join(parts, " "), nil
}

// BuildTendRestartT3Cmd builds the fixed remote command for `tend restart-t3 --json`.
func BuildTendRestartT3Cmd() string {
	return TendBinary + " restart-t3 --json"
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

// DeduplicatePendingAUR aggregates unapproved AUR updates across all Arch hosts,
// deduplicated by (pkgbase, commit), flagging red-flagged items first.
func DeduplicatePendingAUR(hosts []store.ManagedHostWithStatus) []PendingAURItem {
	type key struct {
		pkgbase string
		commit  string
	}
	byKey := map[key]*PendingAURItem{}
	for _, h := range hosts {
		if h.Snapshot == nil || !h.Snapshot.Reachable || h.Snapshot.TendVersion == "" || h.Snapshot.TendJSON == "" || h.Snapshot.TendJSON == "{}" {
			continue
		}
		chk, err := ParseTendCheck(h.Snapshot.TendJSON)
		if err != nil {
			continue
		}
		for _, pkg := range chk.AUROutdated {
			if pkg.Approved {
				continue
			}
			if store.ValidateAURPkgBase(pkg.PkgBase) != nil || store.ValidateHexSHA(pkg.AURCommit, 40) != nil {
				continue
			}
			k := key{pkgbase: pkg.PkgBase, commit: pkg.AURCommit}
			it, ok := byKey[k]
			if !ok {
				it = &PendingAURItem{
					PkgBase:       pkg.PkgBase,
					Commit:        pkg.AURCommit,
					OldVersion:    pkg.InstalledVer,
					NewVersion:    pkg.AURVer,
					Maintainer:    pkg.Maintainer,
					Flags:         pkg.Flags,
					Notes:         pkg.Notes,
					CleanBump:     pkg.CleanBump,
					PrimaryHostID: h.Host.ID,
					PrimaryHost:   h.Host.Name,
					CanRemote:     h.Host.Enabled && h.Host.AllowRemoteApply && !h.Host.NeedsReconcile && h.Host.RackMode != "blueprint",
				}
				byKey[k] = it
			}
			it.HostIDs = append(it.HostIDs, h.Host.ID)
			it.HostNames = append(it.HostNames, h.Host.Name)
			// Prefer an opted-in, non-reconcile live host as primary target for Approve & Install.
			hostRemote := h.Host.Enabled && h.Host.AllowRemoteApply && !h.Host.NeedsReconcile && h.Host.RackMode != "blueprint"
			if hostRemote && !it.CanRemote {
				it.PrimaryHostID = h.Host.ID
				it.PrimaryHost = h.Host.Name
				it.CanRemote = true
			}
			if len(pkg.Flags) > len(it.Flags) {
				it.Flags = pkg.Flags
			}
			if !pkg.CleanBump {
				it.CleanBump = false
			}
		}
	}
	out := make([]PendingAURItem, 0, len(byKey))
	for _, it := range byKey {
		out = append(out, *it)
	}
	slices.SortFunc(out, func(a, b PendingAURItem) int {
		// Red-flagged items first, then non-clean, then alphabetical by pkgbase.
		if len(a.Flags) != len(b.Flags) {
			if len(a.Flags) > len(b.Flags) {
				return -1
			}
			return 1
		}
		if a.CleanBump != b.CleanBump {
			if !a.CleanBump {
				return -1
			}
			return 1
		}
		return strings.Compare(a.PkgBase, b.PkgBase)
	})
	return out
}

func isTendNotInstalledErr(res bpssh.ExecResult, err error) bool {
	if err == nil {
		return false
	}
	if res.ExitCode == 127 {
		return true
	}
	low := strings.ToLower(res.Stderr)
	return strings.Contains(low, strings.ToLower(TendBinary)) &&
		(strings.Contains(low, "no such file or directory") || strings.Contains(low, "not found"))
}
