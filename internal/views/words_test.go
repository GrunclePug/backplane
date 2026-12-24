package views

import (
	"testing"
	"time"
)

func TestClock(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip(err)
	}
	now := time.Date(2026, 3, 29, 0, 5, 0, 0, berlin) // the night the clocks go forward
	for _, tt := range []struct {
		at   time.Time
		want string
	}{
		{now, "today at 00:05"},
		{now.Add(-10 * time.Minute), "yesterday at 23:55"},
		{time.Date(2026, 3, 28, 22, 59, 0, 0, time.UTC), "yesterday at 23:59"},
		{time.Date(2026, 3, 28, 23, 1, 0, 0, time.UTC), "today at 00:01"},
		{time.Date(2026, 3, 29, 23, 59, 0, 0, berlin), "today at 23:59"},
		{time.Date(2026, 3, 30, 4, 0, 0, 0, berlin), "tomorrow at 04:00"},
		{time.Date(2026, 3, 31, 4, 0, 0, 0, berlin), "31 Mar 04:00"},
		{time.Date(2026, 3, 23, 9, 0, 0, 0, berlin), "Mon 09:00"},
		{time.Date(2026, 3, 22, 9, 0, 0, 0, berlin), "22 Mar 09:00"},
		{time.Date(2025, 12, 24, 9, 0, 0, 0, berlin), "24 Dec 2025"},
	} {
		if got := Clock(tt.at, now); got != tt.want {
			t.Errorf("Clock(%s) = %q, want %q", tt.at, got, tt.want)
		}
	}
}

func TestWords(t *testing.T) {
	for _, tt := range []struct{ got, want string }{
		{List(nil), ""},
		{List([]string{"a"}), "a"},
		{List([]string{"a", "b"}), "a and b"},
		{List([]string{"a", "b", "c"}), "a, b and c"},
		{Plural(0, "update"), "0 updates"},
		{Plural(1, "update"), "1 update"},
		{Plural(2, "update"), "2 updates"},
		{Sentence(" some text "), "Some text"},
		{Sentence("tend's config has an error"), "tend's config has an error"},
		{Sentence("tends to fail"), "Tends to fail"},
		{Sentence("ssh: no key"), "ssh: no key"},
		{Sentence("örtlich"), "Örtlich"},
		{Sentence(""), ""},
		{FullStop("no upstream"), "No upstream."},
		{FullStop("no upstream. "), "No upstream."},
		{FullStop(" "), ""},
		{Sentence(NumberWord(1)), "One"},
		{Sentence(NumberWord(9)), "Nine"},
		{Sentence(NumberWord(10)), "10"},
		{Minutes(20 * time.Second), "under a minute"},
		{Minutes(70 * time.Second), "1 minute"},
		{Minutes(12*time.Minute + 40*time.Second), "13 minutes"},
	} {
		if tt.got != tt.want {
			t.Errorf("got %q, want %q", tt.got, tt.want)
		}
	}
}
