package fleet

import (
	"flag"
	"os"
	"slices"
	"strings"
	"testing"
)

var updateCommands = flag.Bool("update", false, "rewrite testdata/commands.txt")

// TestRemoteCommands keeps testdata/commands.txt, one line for every shape of command that
// Backplane runs on a machine. A forced command on the machine has to let all of them through, so
// its tests read a copy of this file. Add a line here for every new command. The only ones missing are
// the two scripts for the dotfiles, which go to `/bin/sh -s` where tend can't do that.
func TestRemoteCommands(t *testing.T) {
	const (
		file = "testdata/commands.txt"
		run  = "bp-20260102T030405Z-0123456789ab"
	)
	commit, plan := strings.Repeat("0a", 20), strings.Repeat("1b", 32)
	var got []string
	add := func(cmd string, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, cmd)
	}

	add(signInCmd, nil)
	for _, bin := range ArcusProbeOrderFor("") {
		addArgs := func(args string, err error) {
			t.Helper()
			add(bin+" "+args, err)
		}
		addArgs(BuildStatusArgs(false), nil)
		addArgs(BuildStatusArgs(true), nil)
		for _, a := range []struct{ action, target string }{
			{"apply", ""},
			{"on", "some-module"},
			{"off", "some_module"},
			{"rollback", commit},
		} {
			addArgs(BuildPreviewArgs(a.action, a.target, false)) // no page asks for force
			addArgs(BuildApplyArgs(a.action, a.target, plan, false))
		}
	}
	for _, bin := range TendProbeOrderFor("") {
		add(BuildTendCheckCmd(bin, false, ""))
		add(BuildTendCheckCmd(bin, true, run))
		all := TendRunOptions{
			SchemaVersion: 2, TendVersion: "0.4.0", RunID: run, DotRev: commit, ApproveClean: true, ApplySafeArcus: true,
			Features: TendFeatures{Packages: true, Dotfiles: true, Arcus: true, AUR: "aurlock"},
		}
		add(BuildTendRunCmd(bin, all))
		noPackages := all
		noPackages.Features.Packages = false
		add(BuildTendRunCmd(bin, noPackages))
		osOnly := all
		osOnly.Mode = "os_only"
		add(BuildTendRunCmd(bin, osOnly))
		add(BuildTendRunCmd(bin, TendRunOptions{SchemaVersion: 2, RunID: run, Features: TendFeatures{Packages: true}}))
		add(BuildTendDiffAURCmd(bin, "some.pkg+git", commit))
		add(BuildTendAdviseAURCmd(bin, "some-pkg", commit))
		add(BuildTendApproveAURCmd(bin, "some-pkg", commit, false))
		add(BuildTendApproveAURCmd(bin, "some-pkg", commit, true))
		add(BuildTendRestartServiceCmd(bin, 2, "some-service"))
		add(BuildTendDotFetchCmd(bin))
		add(BuildTendContainersCmd(bin))
		add(BuildTendRebootCmd(bin))
	}

	if *updateCommands {
		if err := os.WriteFile(file, []byte(strings.Join(got, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Split(strings.TrimSpace(string(raw)), "\n"); !slices.Equal(got, want) {
		t.Errorf("the commands changed: run `go test ./internal/fleet -run TestRemoteCommands -update`, and check that tend still lets all of them through\ngot:\n%s", strings.Join(got, "\n"))
	}
}
