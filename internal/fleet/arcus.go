// Package fleet coordinates remote arcus inspection, dot-repo sync, dry-run previews,
// and preview-bound non-interactive mutations over SSH.
package fleet

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
)

const (
	// ArcusBinaryPackage is where a package puts arcus.
	ArcusBinaryPackage = "/usr/bin/arcus"
	// ArcusBinaryLocal is where arcus is when it was installed without a package.
	ArcusBinaryLocal = "/usr/local/bin/arcus"
	// MaxJobLogBytes caps stdout/stderr stored per fleet job in SQLite.
	MaxJobLogBytes = 256 << 10 // 256 KiB
)

// DotStatus mirrors arcus history.DotStatus JSON output.
type DotStatus struct {
	Tracked    bool     `json:"tracked"`
	RepoRoot   string   `json:"repo_root,omitempty"`
	Branch     string   `json:"branch,omitempty"`
	Commit     string   `json:"commit,omitempty"`
	Dirty      bool     `json:"dirty"`
	DirtyFiles []string `json:"dirty_files,omitempty"`
}

// HostLists mirrors arcus host_before / host_after JSON output.
type HostLists struct {
	Profiles []string `json:"profiles"`
	Modules  []string `json:"modules"`
}

// HostFileInfo mirrors arcus status host_file JSON output.
type HostFileInfo struct {
	Exists   bool     `json:"exists"`
	Path     string   `json:"path"`
	Profiles []string `json:"profiles"`
	Modules  []string `json:"modules"`
}

// ProfileInfo mirrors arcus status profiles[] entries.
type ProfileInfo struct {
	Name    string   `json:"name"`
	On      bool     `json:"on"`
	Modules []string `json:"modules"`
}

// ModuleInfo mirrors arcus status modules[] entries.
type ModuleInfo struct {
	Name        string   `json:"name"`
	Category    string   `json:"category"`
	Status      string   `json:"status"` // on | off | missing
	Rank        int      `json:"rank"`
	Via         string   `json:"via"`
	Files       []string `json:"files"`
	Requires    []string `json:"requires"`
	Description string   `json:"description,omitempty"`
}

// StepInfo mirrors arcus plan steps[] entries.
type StepInfo struct {
	Stage       int      `json:"stage"`
	StageName   string   `json:"stage_name"`
	Root        bool     `json:"root"`
	Op          string   `json:"op"`
	Module      string   `json:"module,omitempty"`
	Names       []string `json:"names,omitempty"`
	Kept        []string `json:"kept,omitempty"`
	Now         bool     `json:"now,omitempty"`
	Changes     []string `json:"changes,omitempty"`
	Description string   `json:"description"`
}

// DiffEntry mirrors arcus plan diffs[] entries.
type DiffEntry struct {
	Path   string `json:"path"`
	Status string `json:"status"` // diff | omitted_private | omitted_binary | truncated | unavailable
	Diff   string `json:"diff,omitempty"`
}

// PlanSummary mirrors arcus status plan object.
type PlanSummary struct {
	PlanHash            string      `json:"plan_hash,omitempty"`
	StepsHash           string      `json:"steps_hash,omitempty"`
	RequiresInteractive bool        `json:"requires_interactive"`
	InteractiveReasons  []string    `json:"interactive_reasons,omitempty"`
	ReviewReasons       []string    `json:"review_reasons,omitempty"`
	Steps               []StepInfo  `json:"steps"`
	Diffs               []DiffEntry `json:"diffs,omitempty"`
	Notes               []string    `json:"notes,omitempty"`
	HoldError           string      `json:"hold_error,omitempty"`
	Error               string      `json:"error,omitempty"`
}

// DoctorSummary mirrors arcus status doctor object.
type DoctorSummary struct {
	Issues     int    `json:"issues"`
	Repairable int    `json:"repairable"`
	Output     string `json:"output"`
	Error      string `json:"error,omitempty"`
}

// HistoryEntry mirrors arcus status history[] entries.
type HistoryEntry struct {
	Hash         string    `json:"hash"`
	ShortHash    string    `json:"short_hash"`
	Time         time.Time `json:"time"`
	Subject      string    `json:"subject"`
	DotCommit    string    `json:"dot_commit,omitempty"`
	DotDirty     bool      `json:"dot_dirty,omitempty"`
	ArcusVersion string    `json:"arcus_version,omitempty"`
}

// ArcusStatus mirrors the JSON object emitted by `arcus status -json`.
type ArcusStatus struct {
	SchemaVersion int            `json:"schema_version"`
	ArcusVersion  string         `json:"arcus_version"`
	Exe           string         `json:"exe,omitempty"`
	Hostname      string         `json:"hostname,omitempty"`
	OSBackend     string         `json:"os_backend,omitempty"`
	Busy          bool           `json:"busy"`
	SudoProbed    bool           `json:"sudo_probed"`
	SudoReady     bool           `json:"sudo_ready"`
	ConfigDir     string         `json:"config_dir,omitempty"`
	StateDir      string         `json:"state_dir,omitempty"`
	Dot           DotStatus      `json:"dot"`
	HostFile      HostFileInfo   `json:"host_file"`
	Profiles      []ProfileInfo  `json:"profiles"`
	Modules       []ModuleInfo   `json:"modules"`
	Plan          PlanSummary    `json:"plan"`
	Doctor        DoctorSummary  `json:"doctor"`
	History       []HistoryEntry `json:"history"`
}

// ArcusPreview mirrors the JSON object emitted by `arcus apply|on|off|rollback -n -json`.
type ArcusPreview struct {
	SchemaVersion       int         `json:"schema_version"`
	Action              string      `json:"action"`
	Target              string      `json:"target,omitempty"`
	Force               bool        `json:"force"`
	RollbackRev         string      `json:"rollback_rev,omitempty"`
	PlanHash            string      `json:"plan_hash"`
	StepsHash           string      `json:"steps_hash"`
	RequiresInteractive bool        `json:"requires_interactive"`
	InteractiveReasons  []string    `json:"interactive_reasons,omitempty"`
	ReviewReasons       []string    `json:"review_reasons,omitempty"`
	Dot                 DotStatus   `json:"dot"`
	HostBefore          HostLists   `json:"host_before"`
	HostAfter           HostLists   `json:"host_after"`
	HostChanges         []string    `json:"host_changes"`
	Steps               []StepInfo  `json:"steps"`
	Diffs               []DiffEntry `json:"diffs,omitempty"`
	Notes               []string    `json:"notes,omitempty"`
}

// FetchResult holds the parsed result of a read-only `git fetch --prune` check on a host's dot repo.
type FetchResult struct {
	Branch         string   `json:"branch"`
	LocalCommit    string   `json:"local_commit"`
	UpstreamCommit string   `json:"upstream_commit"`
	Dirty          bool     `json:"dirty"`
	DirtyFiles     []string `json:"dirty_files,omitempty"`
	Behind         int      `json:"behind"`
	Ahead          int      `json:"ahead"`
	IncomingLog    []string `json:"incoming_log,omitempty"`
}

// ParseArcusStatus decodes and validates `arcus status -json` stdout.
func ParseArcusStatus(stdout string) (ArcusStatus, error) {
	var st ArcusStatus
	if err := json.Unmarshal([]byte(stdout), &st); err != nil {
		return ArcusStatus{}, fmt.Errorf("parse arcus status json: %w", err)
	}
	if st.SchemaVersion != 1 {
		return ArcusStatus{}, fmt.Errorf("unsupported arcus status schema_version %d", st.SchemaVersion)
	}
	return st, nil
}

// ParseArcusPreview decodes and validates `arcus <action> -n -json` stdout.
func ParseArcusPreview(stdout string) (ArcusPreview, error) {
	var p ArcusPreview
	if err := json.Unmarshal([]byte(stdout), &p); err != nil {
		return ArcusPreview{}, fmt.Errorf("parse arcus preview json: %w", err)
	}
	if p.SchemaVersion != 1 {
		return ArcusPreview{}, fmt.Errorf("unsupported arcus preview schema_version %d", p.SchemaVersion)
	}
	if err := store.ValidateHexSHA(p.PlanHash, 64); err != nil {
		return ArcusPreview{}, fmt.Errorf("preview missing valid plan_hash: %w", err)
	}
	return p, nil
}

// ArcusProbeOrderFor returns the paths to try for arcus on a host: the one where it was last first.
// They are the only ones Backplane ever starts it from.
func ArcusProbeOrderFor(lastBin string) [2]string {
	if lastBin == ArcusBinaryLocal {
		return [2]string{ArcusBinaryLocal, ArcusBinaryPackage}
	}
	return [2]string{ArcusBinaryPackage, ArcusBinaryLocal}
}

// BuildStatusArgs returns the fixed arguments for `arcus status -json`.
func BuildStatusArgs(probeSudo bool) string {
	if probeSudo {
		return "status -json -probe-sudo"
	}
	return "status -json"
}

// ValidateActionTarget validates an arcus action and its target operand.
func ValidateActionTarget(action, target string, force bool) error {
	switch action {
	case "apply":
		if target != "" {
			return errors.New("apply takes no target")
		}
		return nil
	case "on":
		if force {
			return errors.New("on does not accept -f")
		}
		return store.ValidateArcusTargetRef(target)
	case "off":
		return store.ValidateArcusTargetRef(target)
	case "rollback":
		return store.ValidateHexSHA(target, 40)
	default:
		return fmt.Errorf("unsupported arcus action %q", action)
	}
}

// BuildPreviewArgs returns the validated arcus arguments for a dry-run JSON preview.
func BuildPreviewArgs(action, target string, force bool) (string, error) {
	if err := ValidateActionTarget(action, target, force); err != nil {
		return "", err
	}
	parts := []string{action, "-n", "-json"}
	if force && action != "on" {
		parts = append(parts, "-f")
	}
	if target != "" {
		parts = append(parts, "--", bpssh.ShellQuote(target))
	}
	return strings.Join(parts, " "), nil
}

// BuildApplyArgs returns the validated arcus arguments for a preview-bound non-interactive mutation.
func BuildApplyArgs(action, target, planHash string, force bool) (string, error) {
	if err := ValidateActionTarget(action, target, force); err != nil {
		return "", err
	}
	if err := store.ValidateHexSHA(planHash, 64); err != nil {
		return "", fmt.Errorf("invalid plan_hash: %w", err)
	}
	parts := []string{action, "-non-interactive", "-plan-hash", bpssh.ShellQuote(planHash)}
	if force && action != "on" {
		parts = append(parts, "-f")
	}
	if target != "" {
		parts = append(parts, "--", bpssh.ShellQuote(target))
	}
	return strings.Join(parts, " "), nil
}

// BuildCopyableSSHCommand constructs a validated, POSIX-quoted `ssh -t` command for local manual execution.
// When requiresInteractive is true (AUR / own-build), `-plan-hash` is omitted so interactive arcus
// performs full SrcInfo planning and prompts locally without a reduced-preview hash mismatch.
func BuildCopyableSSHCommand(host store.ManagedHost, action, target, planHash string, force, requiresInteractive bool) (string, error) {
	if err := store.ValidateManagedHostFields(host.Name, host.Address, host.SSHUser, host.SSHPort); err != nil {
		return "", err
	}
	if err := ValidateActionTarget(action, target, force); err != nil {
		return "", err
	}
	remote := []string{"arcus", action}
	if !requiresInteractive && planHash != "" {
		if err := store.ValidateHexSHA(planHash, 64); err != nil {
			return "", err
		}
		remote = append(remote, "-plan-hash", planHash)
	}
	if force && action != "on" {
		remote = append(remote, "-f")
	}
	if target != "" {
		remote = append(remote, "--", target)
	}
	return buildSSHExecLine(host, strings.Join(remote, " ")), nil
}

// BuildDoctorFixSSHCommand constructs a copyable `ssh -t` command to run `arcus doctor -fix` interactively.
func BuildDoctorFixSSHCommand(host store.ManagedHost) string {
	if err := store.ValidateManagedHostFields(host.Name, host.Address, host.SSHUser, host.SSHPort); err != nil {
		return ""
	}
	return buildSSHExecLine(host, "arcus doctor -fix")
}

// BuildDirtyDotSSHCommand constructs a copyable `ssh -t` command to inspect a host's dirty dot checkout.
func BuildDirtyDotSSHCommand(host store.ManagedHost, dotRepoRoot string) string {
	if err := store.ValidateManagedHostFields(host.Name, host.Address, host.SSHUser, host.SSHPort); err != nil {
		return ""
	}
	if err := validateRemoteAbsPath(dotRepoRoot); err != nil {
		return ""
	}
	return buildSSHExecLine(host, "cd "+bpssh.ShellQuote(dotRepoRoot)+" && git status -sb")
}

func buildSSHExecLine(host store.ManagedHost, remoteCmd string) string {
	parts := []string{"ssh", "-t"}
	if host.SSHPort > 0 && host.SSHPort != 22 {
		parts = append(parts, "-p", strconv.Itoa(host.SSHPort))
	}
	dest := host.SSHUser + "@" + host.Address
	parts = append(parts, bpssh.ShellQuote(dest), bpssh.ShellQuote(remoteCmd))
	return strings.Join(parts, " ")
}

func validateRemoteAbsPath(p string) error {
	if p == "" || !path.IsAbs(p) {
		return fmt.Errorf("remote path %q must be absolute", p)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return errors.New("remote path contains control character")
		}
	}
	return nil
}

// BuildFetchScript returns a POSIX shell script sent on stdin to `/bin/sh -s` that performs
// a read-only `git fetch --prune` and reports branch, HEAD, upstream SHA, canonical dirty state
// (tracked changes + untracked files under config/arcus/), and incoming log.
func BuildFetchScript(dotRepoRoot string) (string, error) {
	if err := validateRemoteAbsPath(dotRepoRoot); err != nil {
		return "", fmt.Errorf("invalid dot repo root: %w", err)
	}
	return fmt.Sprintf(`set -eu
root=%s
export GIT_TERMINAL_PROMPT=0
export GIT_SSH_COMMAND='ssh -o BatchMode=yes'
branch=$(git -C "$root" symbolic-ref --short -q HEAD) || { echo "detached HEAD in dot repository" >&2; exit 2; }
git -C "$root" fetch --prune >&2
local_sha=$(git -C "$root" rev-parse -q --verify HEAD)
upstream_sha=$(git -C "$root" rev-parse -q --verify '@{u}') || { echo "no upstream tracking branch configured" >&2; exit 3; }
tracked_out=$(git -C "$root" status --porcelain=v1 --untracked-files=no)
arcus_untracked=""
if [ -d "$root/config/arcus" ]; then
  arcus_untracked=$(git -C "$root" status --porcelain=v1 -unormal -- config/arcus | grep '^?? ' || true)
fi
status_out="$tracked_out"
if [ -n "$arcus_untracked" ]; then
  if [ -n "$status_out" ]; then
    status_out="${status_out}
${arcus_untracked}"
  else
    status_out="$arcus_untracked"
  fi
fi
dirty=0
if [ -n "$status_out" ]; then dirty=1; fi
counts=$(git -C "$root" rev-list --left-right --count "${local_sha}...${upstream_sha}" 2>/dev/null || printf '0 0')
set -- $counts
ahead=${1:-0}
behind=${2:-0}
printf 'BRANCH=%%s\nLOCAL=%%s\nUPSTREAM=%%s\nDIRTY=%%s\nAHEAD=%%s\nBEHIND=%%s\n---DIRTY---\n' "$branch" "$local_sha" "$upstream_sha" "$dirty" "$ahead" "$behind"
if [ -n "$status_out" ]; then printf '%%s\n' "$status_out"; fi
printf -- '---LOG---\n'
git -C "$root" log --oneline --max-count=30 "${local_sha}..${upstream_sha}"
`, bpssh.ShellQuote(dotRepoRoot)), nil
}

// ParseFetchOutput parses stdout produced by BuildFetchScript.
func ParseFetchOutput(stdout string) (FetchResult, error) {
	head, logPart, hasLog := strings.Cut(stdout, "---LOG---\n")
	if !hasLog {
		head, logPart, hasLog = strings.Cut(stdout, "---LOG---")
		if !hasLog {
			return FetchResult{}, errors.New("unexpected fetch script output format")
		}
	}
	dirtyPart := ""
	if h, d, hasDirty := strings.Cut(head, "---DIRTY---\n"); hasDirty {
		head = h
		dirtyPart = d
	} else if h, d, hasDirty := strings.Cut(head, "---DIRTY---"); hasDirty {
		head = h
		dirtyPart = d
	}
	var res FetchResult
	sawBehind := false
	for _, line := range strings.Split(strings.TrimSpace(head), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch k {
		case "BRANCH":
			res.Branch = strings.TrimSpace(v)
		case "LOCAL":
			res.LocalCommit = strings.TrimSpace(v)
		case "UPSTREAM":
			res.UpstreamCommit = strings.TrimSpace(v)
		case "DIRTY":
			res.Dirty = strings.TrimSpace(v) == "1"
		case "AHEAD":
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 {
				res.Ahead = n
			}
		case "BEHIND":
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 {
				res.Behind = n
				sawBehind = true
			}
		}
	}
	res.DirtyFiles = strings.Split(dirtyPart, "\n")
	res.IncomingLog = strings.Split(logPart, "\n")
	res, err := cleanFetchResult(res)
	if err == nil && !sawBehind {
		res.Behind = len(res.IncomingLog)
	}
	return res, err
}

// cleanFetchResult checks what a machine said about its dotfiles, and makes the lists safe to show.
func cleanFetchResult(res FetchResult) (FetchResult, error) {
	if res.Branch == "" {
		return FetchResult{}, errors.New("fetch output missing branch")
	}
	if err := store.ValidateHexSHA(res.LocalCommit, 40); err != nil {
		return FetchResult{}, fmt.Errorf("invalid local commit SHA: %w", err)
	}
	if err := store.ValidateHexSHA(res.UpstreamCommit, 40); err != nil {
		return FetchResult{}, fmt.Errorf("invalid upstream commit SHA: %w", err)
	}
	dirty, incoming := res.DirtyFiles, res.IncomingLog
	res.DirtyFiles, res.IncomingLog = nil, nil
	for _, raw := range dirty {
		l := strings.TrimRight(StripControlChars(raw), "\r")
		if strings.TrimSpace(l) == "" {
			continue
		}
		res.DirtyFiles = append(res.DirtyFiles, capRunes(l, 240))
		if len(res.DirtyFiles) >= 50 {
			break
		}
	}
	if len(res.DirtyFiles) > 0 {
		res.Dirty = true
	}
	for _, line := range incoming {
		if l := strings.TrimSpace(StripControlChars(line)); l != "" {
			res.IncomingLog = append(res.IncomingLog, capRunes(l, 200))
		}
	}
	return res, nil
}

// BuildMergeScript returns a POSIX shell script sent on stdin to `/bin/sh -s` that holds
// an exclusive flock on `$state_dir/.lock` (rejecting symlinks and never truncating before lock)
// ONLY across branch/clean-tree checks and `git merge --ff-only <pinnedSHA>`, then releases the
// lock before exiting so the follow-up `arcus apply -n -json` can acquire it cleanly.
func BuildMergeScript(dotRepoRoot, stateDir, pinnedSHA, expectedBranch string) (string, error) {
	if err := validateRemoteAbsPath(dotRepoRoot); err != nil {
		return "", fmt.Errorf("invalid dot repo root: %w", err)
	}
	if err := validateRemoteAbsPath(stateDir); err != nil {
		return "", fmt.Errorf("invalid arcus state_dir: %w", err)
	}
	if err := store.ValidateHexSHA(pinnedSHA, 40); err != nil {
		return "", fmt.Errorf("invalid pinned commit SHA: %w", err)
	}
	for _, r := range expectedBranch {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("invalid expected branch name")
		}
	}
	return fmt.Sprintf(`set -eu
root=%s
state_dir=%s
pinned=%s
expected_branch=%s
export GIT_TERMINAL_PROMPT=0
export GIT_SSH_COMMAND='ssh -o BatchMode=yes'
umask 077
mkdir -p "$state_dir"
lock_file="$state_dir/.lock"
if [ -L "$lock_file" ] || { [ -e "$lock_file" ] && [ ! -f "$lock_file" ]; }; then
  echo "invalid arcus lock path" >&2
  exit 10
fi
(
  flock -n 9 || { echo "arcus lock is busy" >&2; exit 10; }
  branch=$(git -C "$root" symbolic-ref --short -q HEAD) || { echo "detached HEAD in dot repository" >&2; exit 11; }
  if [ -n "$expected_branch" ] && [ "$branch" != "$expected_branch" ]; then
    echo "dot repository branch changed since fetch" >&2
    exit 15
  fi
  pre_status=$(git -C "$root" status --porcelain -unormal)
  if [ -n "$pre_status" ]; then echo "dot repository has uncommitted changes" >&2; exit 12; fi
  before_sha=$(git -C "$root" rev-parse -q --verify HEAD)
  git -C "$root" merge --ff-only "$pinned" >&2
  after_sha=$(git -C "$root" rev-parse -q --verify HEAD)
  if [ "$after_sha" != "$pinned" ]; then echo "HEAD after merge does not match pinned commit" >&2; exit 13; fi
  post_status=$(git -C "$root" status --porcelain -unormal)
  if [ -n "$post_status" ]; then echo "dot repository dirty after merge" >&2; exit 14; fi
  printf 'BRANCH=%%s\nBEFORE=%%s\nAFTER=%%s\n' "$branch" "$before_sha" "$after_sha"
) 9>>"$lock_file"
`, bpssh.ShellQuote(dotRepoRoot), bpssh.ShellQuote(stateDir), bpssh.ShellQuote(pinnedSHA), bpssh.ShellQuote(expectedBranch)), nil
}

// ParseMergeOutput extracts BEFORE and AFTER commit SHAs from BuildMergeScript stdout.
func ParseMergeOutput(stdout string) (beforeSHA, afterSHA string, err error) {
	for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch k {
		case "BEFORE":
			beforeSHA = strings.TrimSpace(v)
		case "AFTER":
			afterSHA = strings.TrimSpace(v)
		}
	}
	if err := store.ValidateHexSHA(beforeSHA, 40); err != nil {
		return "", "", fmt.Errorf("invalid before commit SHA: %w", err)
	}
	if err := store.ValidateHexSHA(afterSHA, 40); err != nil {
		return "", "", fmt.Errorf("invalid after commit SHA: %w", err)
	}
	return beforeSHA, afterSHA, nil
}

// CapJobLog truncates s to MaxJobLogBytes so job logs cannot bloat SQLite.
func CapJobLog(s string) string {
	if len(s) <= MaxJobLogBytes {
		return s
	}
	const suffix = "\n...[truncated at 256 KiB]"
	return s[:MaxJobLogBytes-len(suffix)] + suffix
}
