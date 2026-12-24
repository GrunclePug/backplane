package views

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

// Plural is a count with its noun, as in "2 updates".
func Plural(n int, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return strconv.Itoa(n) + " " + noun
}

// Verb picks the form that goes with n of something.
func Verb(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// NumberWord spells out a small number.
func NumberWord(n int) string {
	words := []string{"no", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine"}
	if n < len(words) {
		return words[n]
	}
	return strconv.Itoa(n)
}

// List joins words as in a sentence: "a, b and c".
func List(items []string) string {
	if len(items) < 2 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}

// Sentence starts text with a capital, unless it starts with a name of its own spelling.
func Sentence(s string) string {
	s = strings.TrimSpace(s)
	word, _, _ := strings.Cut(s, " ")
	switch strings.Trim(word, ":'") {
	case "", "tend", "tend's", "arcus", "arcus's", "aurlock", "git", "ssh", "sudo", "pkgver":
		return s
	}
	r := []rune(s)
	return strings.ToUpper(string(r[0])) + string(r[1:])
}

// FullStop makes a sentence of text that comes from a machine.
func FullStop(s string) string {
	if s = strings.TrimRight(Sentence(s), ". "); s == "" {
		return ""
	}
	return s + "."
}

// Clock names a moment the way someone would say it, in the time zone of now.
func Clock(t, now time.Time) string {
	t = t.In(now.Location())
	day := func(t time.Time) time.Time {
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	}
	switch days := int(day(t).Sub(day(now)).Hours() / 24); {
	case days == 0:
		return "today at " + t.Format("15:04")
	case days == -1:
		return "yesterday at " + t.Format("15:04")
	case days == 1:
		return "tomorrow at " + t.Format("15:04")
	case days < 0 && days > -7:
		return t.Format("Mon 15:04")
	case t.Year() != now.Year():
		return t.Format("2 Jan 2006")
	}
	return t.Format("2 Jan 15:04")
}

// Minutes is a length of time, rounded to minutes.
func Minutes(d time.Duration) string {
	if d < time.Minute {
		return "under a minute"
	}
	return Plural(int(d.Round(time.Minute)/time.Minute), "minute")
}

// DepthClashText says which two devices meet in the middle of the rack and by how much.
func DepthClashText(c store.DepthClash) string {
	return fmt.Sprintf("%s (%d mm) and %s behind it (%d mm) need %d mm. The rack is %d mm deep.",
		c.Front.Name, c.Front.DepthMM, c.Rear.Name, c.Rear.DepthMM, c.Front.DepthMM+c.Rear.DepthMM, c.RackMM)
}
