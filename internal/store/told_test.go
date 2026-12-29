package store

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestTellDecisions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := openTestStore(t)
	for _, name := range []string{"good", "dead"} {
		if err := st.CreateAlertWebhook(ctx, name, "generic", "https://hooks.example.invalid/"+name, ""); err != nil {
			t.Fatal(err)
		}
	}
	night := time.Now().UTC()
	open := func(keys ...string) (out []Decision) {
		for _, k := range keys {
			name, known := strings.CutPrefix(k, "known ")
			out = append(out, Decision{Key: name, Source: "host:1", Text: name, Known: known})
		}
		return out
	}
	// next tells the decisions of another night and returns what each webhook gets.
	next := func(settled bool, list []Decision) string {
		t.Helper()
		night = night.Add(24 * time.Hour)
		if _, err := st.TellDecisions(ctx, night, list, func(string) bool { return settled }, func(texts []string) (string, string) {
			return "t", strings.Join(texts, " ")
		}); err != nil {
			t.Fatal(err)
		}
		due, err := st.DueAlertDeliveries(ctx, time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, d := range due {
			got = append(got, d.Webhook.Name+": "+d.Message)
			lastErr := ""
			if d.Webhook.Name == "dead" {
				lastErr = "HTTP 404"
			}
			if err := st.FinishAlertDelivery(ctx, d, lastErr); err != nil {
				t.Fatal(err)
			}
		}
		slices.Sort(got)
		return strings.Join(got, ", ")
	}
	for _, step := range []struct {
		name    string
		settled bool
		open    []Decision
		want    string
	}{
		{"both are new", true, open("a", "b"), "dead: a b, good: a b"},
		{"only the dead webhook hears it again", true, open("a", "b"), "dead: a b"},
		{"one more, and one that an alert has told", true, open("a", "b", "c", "known d"), "dead: a b c, good: c"},
		{"that one is told the next day if it's still there", true, open("a", "b", "c", "d"), "dead: a b c d, good: d"},
		{"gone, but the machine is off", false, open("a"), "dead: a"},
		{"back again", true, open("a", "b", "c"), "dead: a b c"},
		{"gone for sure", true, open("a"), "dead: a"},
		{"back again after that", true, open("a", "b"), "dead: a b, good: b"},
		{"nothing", true, nil, ""},
	} {
		if got := next(step.settled, step.open); got != step.want {
			t.Errorf("%s: %q, want %q", step.name, got, step.want)
		}
	}

	// The same night is told once, and a new webhook starts with everything that is open.
	next(true, open("a"))
	if err := st.CreateAlertWebhook(ctx, "new", "generic", "https://hooks.example.invalid/new", ""); err != nil {
		t.Fatal(err)
	}
	if n, err := st.TellDecisions(ctx, time.Now().UTC().Add(-time.Hour), open("a", "z"), func(string) bool { return true }, func([]string) (string, string) { return "t", "m" }); n != 0 || err != nil {
		t.Errorf("%d messages about a night from before, %v", n, err)
	}
	if got := next(true, open("a")); got != "dead: a, new: a" {
		t.Errorf("with a new webhook: %q", got)
	}

	// Nobody can tell for a month whether it's still open.
	if _, err := st.write.ExecContext(ctx, `UPDATE told_decisions SET seen_at = ?`, time.Now().UTC().Add(-toldFor)); err != nil {
		t.Fatal(err)
	}
	next(false, nil)
	if got := next(true, open("a")); got != "dead: a, good: a, new: a" {
		t.Errorf("after a month: %q", got)
	}
}
