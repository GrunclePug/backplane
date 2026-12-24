package fleet

import (
	"cmp"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

// LiveStageProgress tracks live `==> [stage]` progress parsed from stderr of a running tend_run job.
type LiveStageProgress struct {
	JobID     int64
	HostID    int64
	Stage     string
	Stages    []string
	UpdatedAt time.Time
}

// StepperSlot describes one step in the inline progress bar of a host update.
type StepperSlot struct {
	Key   string
	Label string
	State string // "done" | "active" | "pending"
}

var tendStageMarkerRe = regexp.MustCompile(`^==> \[([a-z0-9_:-]+)\]( \([a-z]+\))?$`)

// ParseTendStageMarker parses a strict `==> [stage]` or `==> [stage] (tool)` marker line from tend stderr.
// Makepkg's own `==> ` lines do not match bracketed stage identifiers.
func ParseTendStageMarker(line string) (string, bool) {
	m := tendStageMarkerRe.FindStringSubmatch(strings.TrimSpace(line))
	if m == nil {
		return "", false
	}
	return m[1], true
}

// StepperSlots lists the steps an update of this host has, and how far it is.
func (v HostVerdict) StepperSlots() []StepperSlot {
	p := v.LiveStage
	type step struct{ key, label string }
	var canonical []step
	for _, s := range []struct {
		step
		has bool
	}{
		{step{"dot-pull", "Dot"}, v.Features.Dotfiles},
		{step{"packages", "OS"}, v.Features.Packages},
		{step{"arcus", "Arcus"}, v.Features.Arcus},
		{step{"aur", "AUR"}, v.Features.AUR != ""},
		{step{"steps", "Steps"}, true},
		{step{"post-checks", "Check"}, true},
	} {
		if s.has {
			canonical = append(canonical, s.step)
		}
	}
	norm := func(stage string) string {
		switch {
		case stage == "dot-pull", stage == "dotfiles":
			return "dot-pull"
		case stage == "packages":
			return "packages"
		case stage == "arcus":
			return "arcus"
		case stage == "aur", stage == "aurlock", stage == "approvals":
			return "aur"
		case stage == "post-checks", stage == "doctor":
			return "post-checks"
		case stage == "tools", strings.HasPrefix(stage, "step"):
			return "steps"
		default:
			return ""
		}
	}
	activeKey := ""
	seen := map[string]bool{}
	if p != nil {
		activeKey = norm(p.Stage)
		for _, s := range p.Stages {
			if k := norm(s); k != "" {
				seen[k] = true
			}
		}
	}
	activeIdx := -1
	for i, c := range canonical {
		if c.key == activeKey {
			activeIdx = i
			break
		}
	}
	out := make([]StepperSlot, len(canonical))
	for i, c := range canonical {
		state := "pending"
		if i == activeIdx {
			state = "active"
		} else if (activeIdx >= 0 && i < activeIdx) || (activeIdx < 0 && seen[c.key]) {
			state = "done"
		}
		out[i] = StepperSlot{Key: c.key, Label: c.label, State: state}
	}
	return out
}

// HostVerdict is the single source of truth for a managed host's operational status,
// update eligibility, dirty/review reasons, and UI tone.
type HostVerdict struct {
	State string // reconcile | updating | offline | error | dirty | ready | review | restart | clean | unchecked | disabled
	Label string // short human label for badge
	Tone  string // green | blue | amber | red | muted

	Profiles              []string // arcus profiles that are on
	HasTend               bool
	TendSchemaVersion     int
	TendSchemaUnsupported bool
	TendConfigError       string
	CheckError            string // tend couldn't look for updates
	TendProxmox           bool
	TendSafeArcusCapable  bool
	Features              TendFeatures

	DotProblem       string // why the dotfiles can't be brought up to date
	DotDirty         bool
	DotDirtyFiles    []string
	DotDiverged      bool
	DotBlockedReason string
	DotBehind        int
	DotAhead         int
	DotIncomingLog   []string
	PinnedDotRev     string

	PackagesCount         int
	PackagesMajor         int
	AURNeedsReviewCount   int
	AURCleanAutoCount     int
	AURApprovedInDotCount int
	ArcusSteps            int
	ArcusHasReview        bool
	ArcusReviewReasons    []string
	ServicesPending       []TendServicePending
	RebootRequired        bool
	RebootReason          string
	DoctorIssues          int
	DoctorRepairable      int

	// UpdateMode is the update that can run now, asked for or nightly: "full", "os_only", or ""
	// when none can. UpdateBlocked says why it isn't a full one.
	UpdateMode    string
	UpdateBlocked string

	HasAutomatedWork bool // an update would have something to install
	UpdateEligible   bool // and can run now
	NeedsHumanAction bool // needs the user

	DirtySSHCommand string
	LiveStage       *LiveStageProgress
}

// EvaluateHost computes the unified HostVerdict for a host from its snapshot, active job,
// fleet-wide approved AUR map, and live stage progress.
func EvaluateHost(item store.ManagedHostWithStatus, approvedInDot map[string]bool, live *LiveStageProgress) HostVerdict {
	h := item.Host
	snap := item.Snapshot
	v := HostVerdict{
		LiveStage: live,
	}

	if !h.Enabled {
		v.State, v.Label, v.Tone = "disabled", "Disabled", "muted"
		v.UpdateBlocked = "it's disabled"
		return v
	}
	if h.RackMode == "blueprint" {
		v.State, v.Label, v.Tone = "disabled", "Blueprint", "muted"
		v.UpdateBlocked = "it's linked to a Blueprint rack"
		return v
	}

	var arcusSt *ArcusStatus
	var tendChk *TendCheckReport
	if snap != nil {
		if snap.StatusJSON != "" && snap.StatusJSON != "{}" {
			if st, err := ParseArcusStatus(snap.StatusJSON); err == nil {
				arcusSt = &st
				for _, p := range st.Profiles {
					if p.On {
						v.Profiles = append(v.Profiles, p.Name)
					}
				}
			}
		}
		if snap.TendVersion != "" {
			v.HasTend = true
			v.TendSafeArcusCapable = TendVersionSupportsSafeArcus(snap.TendVersion)
			v.TendProxmox = snap.TendProxmox
			v.PackagesCount = snap.TendPackagesCount
			v.PackagesMajor = snap.TendPackagesMajor
			v.RebootRequired = snap.TendRebootRequired
			if snap.TendJSON != "" && snap.TendJSON != "{}" {
				if chk, err := ParseTendCheck(snap.TendJSON); err == nil {
					tendChk = &chk
					v.TendSchemaVersion = chk.SchemaVersion
					v.TendSchemaUnsupported = chk.SchemaVersion < 2
					v.TendConfigError = chk.ConfigError
					v.CheckError = cmp.Or(chk.PackagesError, chk.AURError)
					v.Features = chk.Features
					v.ServicesPending = chk.Advisories.ServicesPending
					v.RebootReason = chk.Advisories.RebootReason
					for _, pkg := range chk.AUROutdated {
						if store.ValidateAURPkgBase(pkg.PkgBase) != nil || store.ValidateHexSHA(pkg.AURCommit, 40) != nil {
							continue
						}
						isApproved := pkg.Approved || approvedInDot[pkg.PkgBase+"@"+pkg.AURCommit]
						if isApproved {
							v.AURApprovedInDotCount++
						} else if pkg.CleanBump && len(pkg.Flags) == 0 && h.AllowAutoApproveCleanAUR {
							v.AURCleanAutoCount++
						} else {
							v.AURNeedsReviewCount++
						}
					}
				}
			}
		}

		// Dotfiles state: prefer canonical tend check dot readiness when available.
		v.DotBehind = snap.DotBehind
		v.DotAhead = snap.DotAhead
		v.DotDiverged = snap.DotAhead > 0 && snap.DotBehind > 0
		v.DotDirty = snap.DotDirty
		v.DotDirtyFiles = splitDirtyFiles(snap.DotDirtyFiles)
		if len(v.DotDirtyFiles) == 0 && arcusSt != nil && len(arcusSt.Dot.DirtyFiles) > 0 {
			v.DotDirtyFiles = append([]string(nil), arcusSt.Dot.DirtyFiles...)
		}
		if tendChk != nil && tendChk.Dot != nil {
			v.DotDirty = tendChk.Dot.Dirty
			if len(tendChk.Dot.DirtyFiles) > 0 {
				v.DotDirtyFiles = append([]string(nil), tendChk.Dot.DirtyFiles...)
			}
			v.DotBlockedReason = tendChk.Dot.Blocked
		}
		if snap.DotIncomingJSON != "" {
			_ = json.Unmarshal([]byte(snap.DotIncomingJSON), &v.DotIncomingLog)
		}
		if snap.DotRepoRoot != "" {
			v.DirtySSHCommand = BuildDirtyDotSSHCommand(h, snap.DotRepoRoot)
		}

		// Arcus plan state.
		v.ArcusSteps = snap.PendingSteps
		v.DoctorIssues = snap.DoctorIssues
		v.DoctorRepairable = snap.DoctorRepairable
		if arcusSt != nil {
			if len(arcusSt.Plan.ReviewReasons) > 0 {
				v.ArcusReviewReasons = append([]string(nil), arcusSt.Plan.ReviewReasons...)
			} else if len(arcusSt.Plan.InteractiveReasons) > 0 {
				v.ArcusReviewReasons = append([]string(nil), arcusSt.Plan.InteractiveReasons...)
			}
		}
		v.ArcusHasReview = v.ArcusSteps > 0 && (len(v.ArcusReviewReasons) > 0 || snap.RequiresInteractive)
	}

	// A full update would pull, and may push, the dotfiles.
	v.DotProblem = v.dotProblem(snap)
	dotBlocked := v.DotProblem != ""
	if snap != nil && v.HasTend && !v.TendSchemaUnsupported && v.Features.Dotfiles && snap.DotTracked && !dotBlocked {
		if snap.DotUpstreamCommit != "" && snap.DotFetchedAt != nil {
			v.PinnedDotRev = snap.DotUpstreamCommit
		} else if snap.DotCommit != "" {
			v.PinnedDotRev = snap.DotCommit
		}
	}

	v.UpdateMode, v.UpdateBlocked = v.updateMode(item)

	// Automated work an update would do.
	if v.HasTend && !v.TendSchemaUnsupported && v.TendConfigError == "" {
		v.HasAutomatedWork = v.Features.Packages && !v.TendProxmox && v.PackagesCount > 0 ||
			v.Features.Dotfiles && !dotBlocked && v.DotBehind > 0 ||
			v.Features.Arcus && v.ArcusSteps > 0 && !v.ArcusHasReview && v.TendSafeArcusCapable && !dotBlocked ||
			v.Features.AUR == "aurlock" && !dotBlocked && v.AURCleanAutoCount+v.AURApprovedInDotCount > 0
	}
	v.UpdateEligible = v.UpdateMode != "" && v.HasAutomatedWork

	// Compute primary state & tone (strict 4-color semantics: green, blue, amber, red).
	switch {
	case h.NeedsReconcile:
		v.State, v.Label, v.Tone = "reconcile", "Reconcile", "red"
		v.NeedsHumanAction = true
	case item.ActiveJob.Changing():
		v.State, v.Label, v.Tone = "updating", "Updating", "blue"
		if item.ActiveJob.Status == "queued" {
			v.Label = "Queued"
		}
	case snap == nil:
		v.State, v.Label, v.Tone = "unchecked", "Unchecked", "muted"
	case !snap.Reachable:
		v.State, v.Label, v.Tone = "offline", "Offline", "red"
	case snap.Busy || snap.TendLockHeld && !snap.TendUnknown:
		v.State, v.Label, v.Tone = "updating", "Busy", "blue"
	case snap.TendUnknown:
		v.State, v.Label, v.Tone = "error", "Unknown", "red"
	case !v.HasTend && snap.ArcusVersion == "":
		v.State, v.Label, v.Tone = "error", "No tend", "red"
		v.NeedsHumanAction = true
	case v.TendSchemaUnsupported:
		v.State, v.Label, v.Tone = "error", "Upgrade tend", "red"
		v.NeedsHumanAction = true
	case v.TendConfigError != "":
		v.State, v.Label, v.Tone = "error", "Config error", "red"
		v.NeedsHumanAction = true
	case dotBlocked:
		v.State, v.Label, v.Tone = "dirty", "Dotfiles", "amber"
		v.NeedsHumanAction = true
	case v.UpdateEligible:
		v.State, v.Label, v.Tone = "ready", "Ready", "blue"
		v.NeedsHumanAction = v.needsReview(h, snap) || v.needsRestart()
	case v.needsReview(h, snap):
		v.State, v.Label, v.Tone = "review", "Needs review", "amber"
		v.NeedsHumanAction = true
	case v.needsRestart():
		v.State, v.Label, v.Tone = "restart", "Restart", "amber"
		if v.HasAutomatedWork && !h.AllowRemoteApply {
			v.State, v.Label = "review", "Needs review"
		}
		v.NeedsHumanAction = true
	case v.HasAutomatedWork && !h.AllowRemoteApply:
		v.State, v.Label, v.Tone = "readonly", "Read-only", "amber"
	case !v.HasTend && v.ArcusSteps > 0:
		v.State, v.Label, v.Tone = "ready", "Ready", "blue"
	default:
		v.State, v.Label, v.Tone = "clean", "Clean", "green"
	}

	return v
}

// dotProblem says why the dotfiles can't be brought up to date, or returns "".
func (v HostVerdict) dotProblem(snap *store.ManagedHostSnapshot) string {
	switch {
	case snap == nil || v.HasTend && !v.Features.Dotfiles:
		return ""
	case v.DotDirty && len(v.DotDirtyFiles) > 0:
		return fmt.Sprintf("%s in the dotfiles", plural(len(v.DotDirtyFiles), "unsaved change"))
	case v.DotDirty:
		return "unsaved changes in the dotfiles"
	case v.DotDiverged:
		return fmt.Sprintf("dotfiles have diverged (%d ahead, %d behind)", v.DotAhead, v.DotBehind)
	case v.DotAhead > 0:
		return plural(v.DotAhead, "unpushed commit") + " in the dotfiles"
	case v.DotBlockedReason != "":
		return v.DotBlockedReason
	case v.HasTend && snap.DotTracked && snap.DotFetchError != "":
		// The upstream commit on record may be from before an approval.
		return "couldn't fetch the dotfiles"
	}
	return ""
}

// updateMode picks the update that can run on a host now, for a click and the nightly run alike.
func (v HostVerdict) updateMode(item store.ManagedHostWithStatus) (mode, blocked string) {
	h, snap, dotProblem := item.Host, item.Snapshot, v.DotProblem
	switch {
	case !h.AllowRemoteApply:
		return "", "remote apply is off"
	case h.NeedsReconcile:
		return "", "contact was lost during the last change"
	case snap == nil:
		return "", "it hasn't been checked yet"
	case !snap.Reachable && !snap.Answered:
		return "", "it's off"
	case !snap.Reachable:
		return "", "it can't be checked"
	case item.ActiveJob.Changing() || snap.Busy || snap.TendLockHeld && !snap.TendUnknown:
		return "", "something else is running on it"
	case snap.TendUnknown:
		return "", "tend didn't answer the last check"
	case !v.HasTend:
		return "", "tend isn't installed"
	case v.TendSchemaUnsupported:
		return "", "tend is too old"
	case v.TendConfigError != "":
		return "", "tend's config has an error"
	case v.Features.Packages && v.TendProxmox:
		return "", "Proxmox VE is updated by hand"
	case v.Features.Packages && !snap.TendSudoProbed:
		return "", "tend's sudo rule hasn't been tested"
	case v.Features.Packages && !snap.TendSudoReady:
		return "", "tend's sudo rule is missing"
	case v.Features.Dotfiles && dotProblem == "" && v.PinnedDotRev == "":
		dotProblem = "the dotfiles have no known commit"
	}
	switch {
	case !v.Features.Dotfiles || dotProblem == "":
		return "full", ""
	case v.Features.Packages:
		return "os_only", dotProblem
	}
	return "", dotProblem
}

func plural(n int, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return fmt.Sprintf("%d %s", n, noun)
}

// needsReview reports whether something on a host has to be looked at or done by hand.
func (v HostVerdict) needsReview(h store.ManagedHost, snap *store.ManagedHostSnapshot) bool {
	return v.AURNeedsReviewCount > 0 || v.ArcusHasReview || v.DoctorIssues > 0 ||
		v.HasTend && v.Features.Arcus && v.ArcusSteps > 0 && !v.TendSafeArcusCapable ||
		v.HasTend && v.Features.Packages && v.TendProxmox && v.PackagesCount > 0 ||
		v.HasTend && v.Features.Packages && !v.TendProxmox && h.AllowRemoteApply && !snap.TendSudoReady
}

func (v HostVerdict) needsRestart() bool { return len(v.ServicesPending) > 0 || v.RebootRequired }

func splitDirtyFiles(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for _, line := range strings.Split(raw, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		out = append(out, line)
	}
	return out
}
