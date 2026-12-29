package integrations

import (
	"errors"
	"testing"

	"github.com/grunclepug/backplane/internal/store"
)

func TestFindGuest(t *testing.T) {
	live := NewLiveStore()
	poll := func(node string) {
		live.ReplaceSuccess(1, 1, store.SnapshotPayload{Guests: []store.LiveGuest{{VMID: 101, NodeName: node, Status: "running"}}})
	}
	find := func(node string, wantNode string, wantStale bool) {
		t.Helper()
		g, ok := live.FindGuest(1, node, 101)
		if ok != (wantNode != "") || g.NodeName != wantNode || g.Stale != wantStale {
			t.Errorf("on %q: %+v, %v", node, g, ok)
		}
	}
	poll("a")
	find("a", "a", false)
	find("", "a", false)
	find("b", "", false)
	poll("b") // it moved
	find("", "b", false)
	find("a", "", false)
	live.MarkFailure(1, 1, errors.New("no answer"))
	find("", "b", true)
	poll("b")
	find("", "b", false)
	if _, ok := live.FindGuest(2, "", 101); ok {
		t.Error("found in another cluster")
	}
}
