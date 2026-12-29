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

// HostURL is only the scheme and the host of raw, for alerts. A key can be in the path as well, and
// nothing tells it apart there. It is empty if BareURL is.
func HostURL(raw string) string {
	u, err := url.Parse(BareURL(raw))
	if err != nil {
		return ""
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host}).String()
}

// ShownTarget names the target in alerts. A target that isn't safe to show, such as a URL where a
// host belongs, goes by the name of its probe.
func (p Probe) ShownTarget() string {
	if p.Kind == "http" {
		return cmp.Or(HostURL(WebURL(p.Target)), p.Name)
	}
	if !PlainTarget(p.Target) {
		return p.Name
	}
	return p.Target
}

// PlainTarget reports whether the target of a port check or a ping has nothing in it that belongs to
// a URL, where a password or a key could be.
func PlainTarget(target string) bool { return !strings.ContainsAny(target, "/@?#") }

// SafeAddress is raw for places that hold no secrets, such as the activity log and setup files.
// It only changes an address that can hold one, and is empty if BareURL can't tell where.
func SafeAddress(raw string) string {
	added := ""
	if !strings.Contains(raw, "://") {
		added = "http://"
	}
	bare := strings.TrimPrefix(BareURL(added+raw), added)
	if strings.ContainsAny(raw, "@?#") || (added == "" && bare == "") {
		return bare
	}
	return raw
}

// linkWithoutSignIn is a link that people follow. Its query and fragment say where it leads, so
// they stay. It is empty if an "@" can belong to a password, which the one in https://host/@name can't.
func linkWithoutSignIn(raw string) string {
	if !strings.Contains(raw, "@") {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	signIn := 0
	if u.User != nil {
		signIn = 1
	}
	if strings.Count(raw, "@")-strings.Count(raw, "/@") > signIn {
		return ""
	}
	if u.User == nil {
		return raw
	}
	u.User = nil
	return u.String()
}

// SafeTarget is the target for places that hold no secrets, and whether it had to leave something
// out. Unlike ShownTarget it keeps the path, without which a setup file couldn't bring the probe back.
func (p Probe) SafeTarget() (target string, redacted bool) {
	target = p.Target
	if p.Kind != "http" {
		target = p.ShownTarget()
	} else if bare := BareURL(WebURL(p.Target)); bare == "" || strings.ContainsAny(p.Target, "@?#") {
		target = cmp.Or(bare, p.Name)
	}
	return target, target != p.Target
}

var (
	errBadURL      = errors.New("the address isn't a valid URL")
	errBadRedirect = errors.New("the answer points to an address that isn't a valid URL")
	errUnclearURL  = errors.New("no details, because the address may hold a password. In a password, write / as %2F and @ as %40")
)

// SafeReason is err, unless raw is an address in which a password can't be told from the host.
// Then err could name a part of the password, as in "lookup part-of-it: no such host".
func SafeReason(raw string, err error) error {
	if err == nil || err == errBadURL || !strings.Contains(raw, "@") || BareURL(raw) != "" {
		return err
	}
	return errUnclearURL
}

// WithoutURL is the reason why a request failed, without the URL that the error repeats.
func WithoutURL(err error) error {
	ue, ok := errors.AsType[*url.Error](err)
	switch {
	case !ok:
		return err
	case ue.Op == "parse": // the reason quotes a part of the URL
		return errBadURL
	case strings.HasPrefix(ue.Err.Error(), "failed to parse Location header"):
		return errBadRedirect
	}
	return ue.Err
}
