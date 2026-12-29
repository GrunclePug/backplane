package server

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/grunclepug/backplane/internal/fleet"
	"github.com/grunclepug/backplane/internal/integrations"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

// Everything the fleet and the integrations can do. What changes a machine or a device needs the 2FA code first, if the
// switch for that is on. What only reads, checks or previews never asks.
var (
	changesSomething = []string{
		"EnqueueApplyPreview", "EnqueueAURApprove", "EnqueueFleetUpdate", "EnqueueMergePlan", "EnqueueRestartService",
		"ExecuteAction", "SendWOL",
	}
	changesNothing = []string{
		"CancelJob", "Configured", "DetachJob", "Docker", "EnqueuePreview", "EnqueueRefresh", "FetchAURDiff", "FetchOrRunAURAdvise",
		"LastClosed", "LiveStageForHost", "LiveStages", "NextUpdate", "RecoverOrphans", "Shutdown", "SignIn", "Start", "StopAdmission",
		"CheckUpdates", "InvalidateHardwareCache", "Live", "ReconcileAll", "ReloadIntegration", "SetPollHandler", "SyncAllNow",
		"SyncBoundDeviceHardware", "SyncNow", "SyncOne", "Systems", "TestConnection",
	}
	// The same for the functions of the two packages.
	functionsChangeNothing = []string{
		"BuildAURUpgradeSSHCommand", "BuildCopyableSSHCommand", "BuildDoctorFixSSHCommand", // for the user to copy
		"DeduplicatePendingAUR", "EvaluateHost", "NewCoordinator", "ParseArcusPreview", "ParseArcusStatus", "ParseTargetAUR",
		"ParseTendCheck", "ParseTendRun", "RanSince", "RestartAnswer", "RestartHeldBack", "TendRunResiduals",
		"FormatSNMPProfile", "NewLiveStore", "NewManager", "SortContainers",
	}
)

// A new way to change something has to be listed above, and whoever uses one has to check the 2FA code first. That holds for
// the pages, the API and the MCP server.
func TestEveryChangeChecks2FAFirst(t *testing.T) {
	for _, of := range []reflect.Type{reflect.TypeFor[*fleet.Coordinator](), reflect.TypeFor[*integrations.Manager]()} {
		for i := range of.NumMethod() {
			if name := of.Method(i).Name; !slices.Contains(changesSomething, name) && !slices.Contains(changesNothing, name) {
				t.Errorf("%s.%s is new. Add it to changesSomething if it changes a machine or a device, otherwise to changesNothing.", of, name)
			}
		}
	}

	used := map[string]bool{}
	files := token.NewFileSet()
	err := filepath.WalkDir("../..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// Behind these two are the changes themselves.
			if path == filepath.FromSlash("../../internal/fleet") || path == filepath.FromSlash("../../internal/integrations") || d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(files, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, decl := range file.Decls {
			checked := token.Pos(0)
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
				checked = codeChecked(fn.Body)
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					if fn, ok := call.Fun.(*ast.SelectorExpr); ok && !slices.Contains(changesSomething, fn.Sel.Name) && !slices.Contains(functionsChangeNothing, fn.Sel.Name) {
						if pkg, ok := fn.X.(*ast.Ident); ok && (pkg.Name == "fleet" || pkg.Name == "integrations") {
							t.Errorf("%s calls %s.%s, which is new here. Add it to changesSomething if it changes a machine or a device, otherwise to functionsChangeNothing.", files.Position(call.Pos()), pkg.Name, fn.Sel.Name)
						}
					}
				}
				if use, ok := n.(*ast.SelectorExpr); ok && slices.Contains(changesSomething, use.Sel.Name) {
					used[use.Sel.Name] = true
					if checked == 0 || use.Pos() < checked {
						t.Errorf("%s uses %s without verifyOptionalFleet2FA before it", files.Position(use.Pos()), use.Sel.Name)
					}
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range changesSomething {
		if !used[name] && name != "SendWOL" { // which only ExecuteAction uses
			t.Errorf("nothing uses %s", name)
		}
	}
}

// codeChecked is the place in a function from which on the 2FA code is checked, whichever way it got there, or 0.
func codeChecked(body *ast.BlockStmt) token.Pos {
	for _, stmt := range body.List {
		check, ok := stmt.(*ast.IfStmt)
		if !ok || check.Init != nil || len(check.Body.List) == 0 {
			continue
		}
		not, ok := check.Cond.(*ast.UnaryExpr)
		if !ok || not.Op != token.NOT {
			continue
		}
		call, ok := not.X.(*ast.CallExpr)
		if !ok {
			continue
		}
		fn, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || fn.Sel.Name != "verifyOptionalFleet2FA" {
			continue
		}
		if _, ok := check.Body.List[len(check.Body.List)-1].(*ast.ReturnStmt); ok {
			return check.End()
		}
	}
	return 0
}

// actionsLab is a demo rack with a machine on one of its virtual machines.
type actionsLab struct {
	*homeEnv
	demo        store.Integration
	sw, pdu, pv store.Device
	machine     store.ManagedHost
	code        func() string
}

func newActionsLab(t *testing.T, asks bool) actionsLab {
	t.Helper()
	e := newHomeEnv(t, true, nil)
	lab := actionsLab{homeEnv: e}
	lab.demo, lab.pv = e.demoLab()
	devices, err := e.st.ListAllDevices(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range devices {
		switch d.ExternalID {
		case "demo-sw-24":
			lab.sw = d
		case "demo-pdu-01":
			lab.pdu = d
		}
	}
	lab.sw.MAC = "not-a-mac" // so that no packet goes out, but the attempt is in the audit log
	if err := e.st.UpdateDevice(t.Context(), lab.sw); err != nil {
		t.Fatal(err)
	}
	m := box(1, "harbor")
	m.Host.Guest = &store.GuestRef{IntegrationID: lab.demo.ID, VMID: 101}
	lab.machine = e.add(m)
	lab.code = e.enable2FA()
	if !asks {
		if err := e.st.UpdateAuthPolicies(t.Context(), e.userID, store.AuthPolicyUpdate{TOTPOnLogin: true, TOTPOnUnlock: true, TOTPOnSensitive: true, IdleLockMinutes: 15}, lab.code()); err != nil {
			t.Fatal(err)
		}
	}
	return lab
}

// deviceAction is a button that sends a command to a device, a virtual machine or a client.
type deviceAction struct {
	path, field, value string // where the form goes, and the field that says which way
	audited            string
}

func (l actionsLab) actions() []deviceAction {
	device := func(d store.Device, rest string) string { return fmt.Sprintf("/actions/devices/%d/%s", d.ID, rest) }
	client := fmt.Sprintf("/actions/clients/%d/demo-wifi-laptop/", l.demo.ID)
	all := []deviceAction{
		{device(l.sw, "restart"), "", "", "restart_device"},
		{device(l.sw, "locate"), "enable", "1", "locate_device"},
		{device(l.sw, "locate"), "enable", "0", "locate_device"},
		{device(l.sw, "wol"), "", "", "wol"},
		{device(l.sw, "ports/1/power-cycle"), "", "", "power_cycle_port"},
		{device(l.sw, "ports/1/poe"), "state", "off", "toggle_poe_port"},
		{device(l.sw, "ports/1/poe"), "state", "on", "toggle_poe_port"},
		{device(l.sw, "ports/1/admin"), "state", "disable", "toggle_port_admin"},
		{device(l.sw, "ports/1/admin"), "state", "enable", "toggle_port_admin"},
		{device(l.pdu, "outlets/10/power-cycle"), "", "", "power_cycle_outlet"},
		{device(l.pdu, "outlets/10/toggle"), "state", "off", "toggle_outlet"},
		{device(l.pdu, "outlets/10/toggle"), "state", "on", "toggle_outlet"},
		{client + "reconnect", "", "", "reconnect_client"},
		{client + "block", "state", "block", "block_client"},
		{client + "block", "state", "unblock", "unblock_client"},
	}
	for _, op := range []string{"vm_start", "vm_reboot", "vm_shutdown", "vm_stop"} {
		all = append(all,
			deviceAction{device(l.pv, "vm"), "op", op, op},
			deviceAction{fmt.Sprintf("/actions/machines/%d/vm", l.machine.ID), "op", op, op})
	}
	return all
}

// name is the route of an action and which way it goes, as in "POST /actions/devices/{devId}/ports/{portIdx}/poe off".
func (l actionsLab) name(path, value string) string {
	l.t.Helper()
	req, err := http.NewRequest(http.MethodPost, path, nil)
	if err != nil {
		l.t.Fatal(err)
	}
	_, route := l.srv.mux.Handler(req)
	return strings.TrimSpace(route + " " + value)
}

// Every command to a device asks for a code when the switch is on, and never when it's off.
func TestDeviceActions2FA(t *testing.T) {
	source, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	missing := map[string]bool{}
	for _, m := range regexp.MustCompile(`"([A-Z]+ )?(/actions/[^"]*)"`).FindAllStringSubmatch(string(source), -1) {
		missing[m[1]+m[2]] = true
	}
	lab := newActionsLab(t, false)
	for _, a := range lab.actions() {
		delete(missing, lab.name(a.path, ""))
	}
	for route := range missing {
		t.Errorf("%s isn't in the list of actions", route)
	}

	for i, a := range lab.actions() {
		for _, asks := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s switch %t", lab.name(a.path, a.value), asks), func(t *testing.T) {
				t.Parallel()
				lab := newActionsLab(t, asks) // codes work once, so each action gets its own
				a := lab.actions()[i]
				form := url.Values{"vmid": {"101"}, "runs_on": {views.RunsOn(lab.machine)}}
				if a.field != "" {
					form.Set(a.field, a.value)
				}
				if asks {
					rec := lab.do(http.MethodPost, a.path, form, "HX-Request")
					if told := rec.Header().Get("HX-Trigger"); rec.Code != http.StatusNoContent || !strings.Contains(told, "2FA") || !strings.Contains(told, `"isError":true`) {
						t.Errorf("without a code: %d %s", rec.Code, told)
					}
					form.Set("totp_code", "000000")
					if told := lab.post(a.path, form); told != "err: Invalid 2FA verification code." {
						t.Errorf("with a wrong code: %s", told)
					}
					if n := lab.audited(a.audited); n != 0 {
						t.Errorf("%d went out without a code", n)
					}
					form.Set("totp_code", lab.code())
				}
				rec := lab.do(http.MethodPost, a.path, form, "HX-Request")
				if n := lab.audited(a.audited); n != 1 {
					t.Errorf("%d went out, want 1: %d %s", n, rec.Code, rec.Body)
				}
			})
		}
	}
}

// The buttons know about the switch as well, so that the question before a command has a field for the code.
func TestDeviceButtons2FA(t *testing.T) {
	var (
		forms   = regexp.MustCompile(`(?s)<form ([^>]*)>(.*?)</form>`)
		target  = regexp.MustCompile(`(?:hx-post|action)="(/actions/[^"]*)"`)
		field   = regexp.MustCompile(`<input type="hidden" name="(?:enable|state|op)" value="([^"]*)"`)
		confirm = regexp.MustCompile(`(?:hx|data)-confirm="[^"]+"`)
	)
	for _, asks := range []bool{false, true} {
		t.Run(fmt.Sprintf("switch %t", asks), func(t *testing.T) {
			lab := newActionsLab(t, asks)
			ports, err := lab.st.ListDevicePorts(t.Context(), lab.sw.ID)
			if err != nil {
				t.Fatal(err)
			}
			port := ports[slices.IndexFunc(ports, func(p store.DevicePort) bool { return p.PortIdx == 1 })]
			inspector := func(d store.Device) string { return fmt.Sprintf("/racks/%d/devices/%d/inspector", d.RackID, d.ID) }
			pages := []string{
				inspector(lab.sw), inspector(lab.pdu), inspector(lab.pv),
				fmt.Sprintf("/racks/%d/devices/%d/ports/%d/inspector", lab.sw.RackID, lab.sw.ID, port.ID),
				fmt.Sprintf("/racks/%d/fragment?face=front", lab.sw.RackID),
				"/clients", fmt.Sprintf("/machines/%d", lab.machine.ID),
			}
			seen := map[string]bool{}
			look := func() {
				for _, page := range pages {
					found := false
					for _, form := range forms.FindAllStringSubmatch(lab.page(page), -1) {
						to := target.FindStringSubmatch(form[1])
						if to == nil {
							continue
						}
						value := ""
						if m := field.FindStringSubmatch(form[2]); m != nil {
							value = m[1]
						}
						name := lab.name(to[1], value)
						seen[name], found = true, true
						if got := strings.Contains(form[1], `data-confirm-totp="true"`); got != asks {
							t.Errorf("%s: %s asks for a code: %t", page, name, got)
						}
						if asked := confirm.MatchString(form[1]); asks && !asked {
							t.Errorf("%s: %s has no question, so it can't ask for a code", page, name)
						} else if !asks && asked && strings.Contains(to[1], "/locate") {
							t.Errorf("%s: %s takes more than a click", page, name)
						}
					}
					if !found {
						t.Errorf("%s has no buttons", page)
					}
				}
			}
			look()
			// The other way round.
			for _, a := range []integrations.ActionRequest{
				{Action: "locate_device", ExternalID: lab.sw.ExternalID, Enable: true},
				{Action: "toggle_poe_port", ExternalID: lab.sw.ExternalID, PortIdx: 1},
				{Action: "toggle_port_admin", ExternalID: lab.sw.ExternalID, PortIdx: 1},
				{Action: "toggle_outlet", ExternalID: lab.pdu.ExternalID, OutletIdx: 10},
				{Action: "block_client", ClientID: "demo-wifi-laptop"},
				{Action: "vm_stop", ExternalID: lab.pv.ExternalID, VMID: 101},
			} {
				if _, err := lab.srv.ints.ExecuteAction(t.Context(), "admin", lab.demo.ID, "", a); err != nil {
					t.Fatal(err)
				}
			}
			if err := lab.srv.ints.SyncOne(t.Context(), lab.demo); err != nil {
				t.Fatal(err)
			}
			look()

			want := map[string]bool{}
			for _, a := range lab.actions() {
				want[lab.name(a.path, a.value)] = true
			}
			if !maps.Equal(seen, want) {
				t.Errorf("buttons:\n%s\nwant:\n%s", strings.Join(slices.Sorted(maps.Keys(seen)), "\n"), strings.Join(slices.Sorted(maps.Keys(want)), "\n"))
			}
		})
	}
}

// Not every button is on a page of the demo rack, so this looks at all of them in the templates.
func TestDeviceButtonsInTemplates2FA(t *testing.T) {
	templates, err := filepath.Glob("../views/*.templ")
	if err != nil {
		t.Fatal(err)
	}
	asks := regexp.MustCompile(`data-confirm-totp=\{ strconv\.FormatBool\((data\.Require2FAOnFleet|needCode)\) \}`)
	tags := 0
	for _, path := range templates {
		source, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, tag := range regexp.MustCompile(`<\w+\s[^<>]*/actions/[^<>]*>`).FindAllString(string(source), -1) {
			tags++
			if !(asks.MatchString(tag) && strings.Contains(tag, "-confirm={ ")) && !strings.Contains(tag, "{ locateQuestion(data)... }") {
				t.Errorf("%s: this doesn't ask for a code: %s", path, tag)
			}
		}
	}
	if tags == 0 {
		t.Error("no buttons found")
	}
}
