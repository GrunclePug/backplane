package store

import (
	"cmp"
	"errors"
	"net/url"
	"strings"
)

// An address can hold a password (http://user:password@host) or a key (?key=...). Whatever leaves
// the app, such as an alert, names it through these functions.

// WebURL is the URL that a web check asks: plain http unless the target says otherwise.
func WebURL(target string) string {
	if strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") {
		return target
	}
	return "http://" + target
}

// BareURL is raw without its sign-in, query and fragment. It is empty if they can't be told apart:
// a password with a "/" in it, for one, reads as a path.
func BareURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	signIn := 0
	if u.User != nil {
		signIn = 1
	}
	if strings.Count(raw, "@") > signIn {
		return ""
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}).String()
}

// ShownTarget names the target in alerts. A target that isn't safe to show, such as a URL where a
// host belongs, goes by the name of its probe.
func (p Probe) ShownTarget() string {
	if p.Kind == "http" {
		return cmp.Or(BareURL(WebURL(p.Target)), p.Name)
	}
	if !PlainTarget(p.Target) {
		return p.Name
	}
	return p.Target
}

// PlainTarget reports whether the target of a port check or a ping has nothing in it that belongs to
// a URL, where a password or a key could be.
func PlainTarget(target string) bool { return !strings.ContainsAny(target, "/@?#") }

// WithoutURL is the reason why a request failed, without the URL that the error repeats.
func WithoutURL(err error) error {
	ue, ok := errors.AsType[*url.Error](err)
	switch {
	case !ok:
		return err
	case ue.Op == "parse": // the reason quotes a part of the URL
		return errors.New("the address isn't a valid URL")
	case strings.HasPrefix(ue.Err.Error(), "failed to parse Location header"):
		return errors.New("the answer points to an address that isn't a valid URL")
	}
	return ue.Err
}
