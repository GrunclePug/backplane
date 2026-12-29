package fleet

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
)

// TestRefreshDotFetch checks how a refresh asks about the dotfiles: with tend where it says that it
// can, otherwise with the script.
func TestRefreshDotFetch(t *testing.T) {
	local, upstream := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, tc := range []struct {
		name, features, dotFetch string
		refuseScript             bool
		tendFails                bool
		wantCmd, wantErr         string
	}{
		{
			name:     "tend",
			features: `{"dotfiles":true,"dot_fetch":true}`,
			dotFetch: `{"schema_version":2,"branch":"master","local_commit":"` + local + `","upstream_commit":"` + upstream + `","dirty":true,"dirty_files":[" M approved"],"behind":1,"ahead":0,"incoming_log":["bbbbbbb \u001b[31mbump"]}`,
			wantCmd:  "/usr/bin/tend dot-fetch --json",
		},
		{name: "older tend", features: `{"dotfiles":true}`, wantCmd: "/bin/sh -s"},
		{name: "tend without dotfiles", features: `{"dotfiles":false,"dot_fetch":false}`, wantCmd: "/bin/sh -s"},
		{
			name: "gate, but tend without dotfiles", features: `{"dotfiles":false,"dot_fetch":false}`,
			refuseScript: true, wantCmd: "/bin/sh -s", wantErr: "set `dotfiles` in its config.toml",
		},
		{name: "gate, but tend doesn't answer", tendFails: true, refuseScript: true, wantCmd: "/bin/sh -s", wantErr: "tend didn't answer"},
		{
			name: "gate, but tend can't read its settings", features: `{},"config_error":"line 3 is wrong"`,
			refuseScript: true, wantCmd: "/bin/sh -s", wantErr: "line 3 is wrong",
		},
		{
			name:     "not a commit",
			features: `{"dotfiles":true,"dot_fetch":true}`,
			dotFetch: `{"schema_version":2,"branch":"master","local_commit":"` + local + `","upstream_commit":"HEAD","behind":1}`,
			wantCmd:  "/usr/bin/tend dot-fetch --json",
			wantErr:  "invalid upstream commit",
		},
		{
			name:     "unknown schema",
			features: `{"dotfiles":true,"dot_fetch":true}`,
			dotFetch: `{"schema_version":9}`,
			wantCmd:  "/usr/bin/tend dot-fetch --json",
			wantErr:  "schema_version 9",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var mu sync.Mutex
			var asked []string
			dialer := &fakeDialer{fn: func(_ context.Context, _ bpssh.Target, cmd string, _ bpssh.ExecOptions) (bpssh.ExecResult, error) {
				switch {
				case strings.HasPrefix(cmd, ArcusBinaryLocal+" status"):
					return bpssh.ExecResult{Stdout: `{"schema_version":1,"arcus_version":"0.23.0","os_backend":"arch","dot":{"tracked":true,"repo_root":"/opt/dot","branch":"master","commit":"` + local + `","dirty":false},"plan":{"steps":[]},"doctor":{"issues":0}}`}, nil
				case strings.Contains(cmd, " check --json") && tc.tendFails:
					return bpssh.ExecResult{ExitCode: 1}, errors.New("Process exited with status 1")
				case strings.Contains(cmd, " check --json"):
					return bpssh.ExecResult{Stdout: `{"schema_version":2,"tend_version":"0.7.0","tend_bin":"/usr/bin/tend","os_backend":"pacman","lock_held":false,"dot":{"branch":"master","dirty":false},"features":` + tc.features + `}`}, nil
				}
				mu.Lock()
				defer mu.Unlock()
				asked = append(asked, cmd)
				if tc.refuseScript {
					return bpssh.ExecResult{Stderr: "tend gate: this SSH key may not run that command\n", ExitCode: 126}, errors.New("Process exited with status 126")
				}
				if cmd == "/bin/sh -s" {
					return bpssh.ExecResult{Stdout: "BRANCH=master\nLOCAL=" + local + "\nUPSTREAM=" + upstream + "\nDIRTY=1\nAHEAD=0\nBEHIND=1\n---DIRTY---\n M approved\n---LOG---\nbbbbbbb bump\n"}, nil
				}
				return bpssh.ExecResult{Stdout: tc.dotFetch}, nil
			}}
			st, coord, _, _ := openFleetTestEnv(t, dialer)
			host, err := st.CreateManagedHost(ctx, store.ManagedHost{Name: "arch", Address: "192.0.2.31", SSHPort: 22, SSHUser: "ops", Enabled: true})
			if err != nil {
				t.Fatal(err)
			}
			job, err := coord.EnqueueRefresh(ctx, host.ID, "admin", true)
			if err != nil {
				t.Fatal(err)
			}
			if done := waitJobTerminal(t, st, job.ID); done.Status != "succeeded" {
				t.Fatalf("refresh: %+v", done)
			}
			if len(asked) != 1 || !strings.HasPrefix(asked[0], tc.wantCmd) {
				t.Errorf("asked with %q, want only %q", asked, tc.wantCmd)
			}
			snap, err := st.GetManagedHostSnapshot(ctx, host.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantErr != "" {
				if !strings.Contains(snap.DotFetchError, tc.wantErr) {
					t.Errorf("error %q, want %q", snap.DotFetchError, tc.wantErr)
				}
				return
			}
			// Changes that tend commits by itself don't count, so tend has the last word.
			if snap.DotDirty {
				t.Errorf("dirty because of %q", snap.DotDirtyFiles)
			}
			if snap.DotFetchError != "" || snap.DotBehind != 1 || snap.DotUpstreamCommit != upstream ||
				!strings.Contains(snap.DotIncomingJSON, "bump") || strings.Contains(snap.DotIncomingJSON, "u001b") {
				t.Errorf("snapshot: %+v", snap)
			}
		})
	}
}

// A check that is cancelled while it asks about the dotfiles leaves tend unknown, so that no update
// starts from half a check.
func TestCancelledDotFetch(t *testing.T) {
	commit := strings.Repeat("a", 40)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := false
	dialer := &fakeDialer{fn: func(ctx context.Context, _ bpssh.Target, cmd string, _ bpssh.ExecOptions) (bpssh.ExecResult, error) {
		switch {
		case strings.HasPrefix(cmd, ArcusBinaryLocal+" status"):
			return bpssh.ExecResult{Stdout: `{"schema_version":1,"arcus_version":"0.23.0","os_backend":"arch","dot":{"tracked":true,"repo_root":"/opt/dot","branch":"master","commit":"` + commit + `"},"plan":{"steps":[]},"doctor":{"issues":0}}`}, nil
		case strings.Contains(cmd, " check --json"):
			return bpssh.ExecResult{Stdout: `{"schema_version":2,"tend_version":"0.7.0","tend_bin":"/usr/bin/tend","os_backend":"pacman","features":{"dotfiles":true,"dot_fetch":true}}`}, nil
		case stop:
			cancel()
			return bpssh.ExecResult{}, ctx.Err()
		}
		return bpssh.ExecResult{Stdout: `{"schema_version":2,"branch":"master","local_commit":"` + commit + `","upstream_commit":"` + commit + `"}`}, nil
	}}
	st, coord, _, _ := openFleetTestEnv(t, dialer)
	host, err := st.CreateManagedHost(ctx, store.ManagedHost{Name: "arch", Address: "192.0.2.31", SSHPort: 22, SSHUser: "ops", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, unknown := range []bool{false, true} {
		stop = unknown
		if _, _, err := coord.check(ctx, host, false); err != nil {
			t.Fatal(err)
		}
		snap, err := st.GetManagedHostSnapshot(context.Background(), host.ID)
		if err != nil || snap.TendUnknown != unknown {
			t.Errorf("cancelled=%v: %v, tend unknown=%v", unknown, err, snap.TendUnknown)
		}
	}
}
