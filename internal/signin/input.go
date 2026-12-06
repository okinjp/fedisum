// Package signin reads what a user types into the login form and finds out
// how fedisum can sign them in on that server: MiAuth (Misskey) or OAuth 2.0
// (the Mastodon API). It follows fediprobe's spec (gitlab.com/okin-jp-group/
// fediprobe, spec/SPEC.md sections 1 and 3 to 6) without importing it
// (SUPPLY_CHAIN.md: the standard library only); fediprobe's language-neutral
// test data is copied to testdata/fediprobe (see SOURCE.md there) and run by
// the tests, the same way as internal/netguard shares spec/addresses.json.
package signin

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Input is a user-typed Fediverse identifier interpreted by ParseInput:
// a bare host, an acct (@user@host), a profile URL, or any other URL on
// a server (fediprobe's Input).
type Input struct {
	Host     string // normalized host[:port] (lower-case)
	Username string // as typed, when the input names one; else ""
	Kind     string // "host" | "acct" | "profile-url" | "url"
	Scheme   string // "https" | "http" | "" when the input had none
}

// ErrInput is returned for what the login form cannot read as a server
// (including http:// input, which fedisum does not accept).
var ErrInput = errors.New("signin: cannot tell the server from the input")

// LoginHost is the login form's reading of s: the server's host, from a
// host, an acct or a URL. Only https (or no scheme) is accepted.
func LoginHost(s string) (string, error) {
	in, err := ParseInput(s)
	if err != nil {
		return "", ErrInput
	}
	if in.Scheme != "" && in.Scheme != "https" {
		return "", ErrInput
	}
	return in.Host, nil
}

// ParseInput interprets s as a host, an acct, or a URL (with or without
// a scheme) and extracts the server host and, when present, the username.
// A profile URL of a remote account (https://host/@user@remote) yields
// the remote host, where the account actually lives. http input is not
// rejected: Scheme reports it and the caller decides whether to accept
// it. Userinfo URLs, a bare @user, and non-http(s) schemes are errors.
func ParseInput(s string) (Input, error) {
	t := strings.TrimSpace(s)
	if t == "" || strings.ContainsAny(t, " \t\r\n\x00\x7f") {
		return Input{}, fmt.Errorf("signin: not an input: %q", s)
	}
	switch {
	case strings.Contains(t, "://") || strings.Contains(t, "/"):
		return parseURLInput(t, s)
	case strings.Contains(t, "@"):
		return parseAcctInput(t, s)
	default:
		host, err := NormalizeHost(t)
		if err != nil {
			return Input{}, err
		}
		return Input{Host: host, Kind: "host"}, nil
	}
}

func parseAcctInput(t, orig string) (Input, error) {
	rest := strings.TrimPrefix(t, "@")
	i := strings.LastIndex(rest, "@")
	if i <= 0 {
		return Input{}, fmt.Errorf("signin: not an acct: %q", orig)
	}
	user, hostPart := rest[:i], rest[i+1:]
	if !validUsername(user) {
		return Input{}, fmt.Errorf("signin: not an acct: %q", orig)
	}
	host, err := NormalizeHost(hostPart)
	if err != nil {
		return Input{}, err
	}
	return Input{Host: host, Username: user, Kind: "acct"}, nil
}

func parseURLInput(t, orig string) (Input, error) {
	scheme := ""
	raw := t
	if i := strings.Index(t, "://"); i >= 0 {
		scheme = strings.ToLower(t[:i])
		if scheme != "https" && scheme != "http" {
			return Input{}, fmt.Errorf("signin: not an input: %q", orig)
		}
	} else {
		raw = "https://" + t
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil {
		return Input{}, fmt.Errorf("signin: not an input: %q", orig)
	}
	host, err := canonicalHost(u.Host)
	if err != nil {
		return Input{}, fmt.Errorf("signin: not an input: %q", orig)
	}
	in := Input{Host: host, Kind: "url", Scheme: scheme}
	trimmed := strings.Trim(u.EscapedPath(), "/")
	if trimmed == "" {
		return in, nil
	}
	parts := strings.Split(trimmed, "/")
	segs := make([]string, len(parts))
	for i, p := range parts {
		seg, err := url.PathUnescape(p)
		if err != nil {
			return Input{}, fmt.Errorf("signin: not an input: %q", orig)
		}
		segs[i] = seg
	}
	profile := func(user string, exact int) (Input, error) {
		if !validUsername(user) {
			return Input{}, fmt.Errorf("signin: not an input: %q", orig)
		}
		in.Username = user
		if len(segs) == exact {
			in.Kind = "profile-url"
		}
		return in, nil
	}
	switch {
	case strings.HasPrefix(segs[0], "@"):
		rest := segs[0][1:]
		if i := strings.LastIndex(rest, "@"); i >= 0 {
			host, err := NormalizeHost(rest[i+1:])
			if err != nil {
				return Input{}, err
			}
			in.Host = host
			return profile(rest[:i], 1)
		}
		return profile(rest, 1)
	case (segs[0] == "users" || segs[0] == "profile" || segs[0] == "u") && len(segs) >= 2:
		return profile(segs[1], 2)
	default:
		return in, nil
	}
}

// validUsername is deliberately loose: no existence or per-implementation
// charset check, just a single non-empty name without @ or separators.
func validUsername(u string) bool {
	return u != "" && u != "." && u != ".." && !strings.ContainsAny(u, "@/\\: \t\r\n\x00\x7f")
}

// NormalizeHost turns "Host", "https://host/", "@user@host" or "user@host"
// into a bare lower-case host[:port]. It rejects paths, userinfo and empty input.
func NormalizeHost(in string) (string, error) {
	s := strings.TrimSpace(in)
	s = strings.TrimPrefix(s, "@")
	if i := strings.LastIndex(s, "@"); i >= 0 && !strings.Contains(s, "/") {
		s = s[i+1:]
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || strings.Contains(s, "#") {
		return "", fmt.Errorf("signin: not a host: %q", in)
	}
	h, err := canonicalHost(u.Host)
	if err != nil {
		return "", fmt.Errorf("signin: not a host: %q", in)
	}
	return h, nil
}

// canonicalHost makes one cache key per server (spec/SPEC.md section 1):
// lower case, no trailing dot, no :443, and non-ASCII labels as Punycode
// (RFC 3492, "xn--"). No UTS 46 mapping or Unicode normalization: the same
// simple algorithm runs in every implementation so the keys agree.
// hostport is what url.URL.Host holds: host, host:port or [v6]:port.
func canonicalHost(hostport string) (string, error) {
	host, port := hostport, ""
	if strings.HasPrefix(hostport, "[") {
		i := strings.Index(hostport, "]")
		if i < 0 {
			return "", errors.New("bad host")
		}
		host, port = hostport[:i+1], strings.TrimPrefix(hostport[i+1:], ":")
		if port == "443" {
			port = ""
		}
		host = strings.ToLower(host)
	} else {
		if i := strings.LastIndex(hostport, ":"); i >= 0 {
			host, port = hostport[:i], hostport[i+1:]
		}
		if port == "443" {
			port = ""
		}
		host = strings.TrimSuffix(host, ".")
		if host == "" {
			return "", errors.New("bad host")
		}
		labels := strings.Split(host, ".")
		for i, l := range labels {
			l = strings.ToLower(l)
			if l == "" {
				return "", errors.New("empty label")
			}
			if !isASCII(l) {
				p, err := punycode(l)
				if err != nil {
					return "", err
				}
				l = "xn--" + p
			}
			if len(l) > 63 || strings.ContainsAny(l, " \t\r\n\x00\x7f/\\@:?#%[]") {
				return "", errors.New("bad label")
			}
			labels[i] = l
		}
		host = strings.Join(labels, ".")
	}
	if port != "" {
		return host + ":" + port, nil
	}
	return host, nil
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// punycode encodes one label (RFC 3492 section 6.3).
func punycode(label string) (string, error) {
	const (
		base, tMin, tMax, skew, damp = 36, 1, 26, 38, 700
		initialBias, initialN        = 72, 128
	)
	var out []byte
	runes := []rune(label)
	for _, r := range runes {
		if r < 0x80 {
			out = append(out, byte(r))
		} else if !unicode.IsPrint(r) {
			return "", errors.New("bad rune")
		}
	}
	b := len(out)
	h := b
	if b > 0 {
		out = append(out, '-')
	}
	n, delta, bias := rune(initialN), 0, initialBias
	digit := func(d int) byte {
		if d < 26 {
			return byte('a' + d)
		}
		return byte('0' + d - 26)
	}
	adapt := func(delta, numPoints int, first bool) int {
		if first {
			delta /= damp
		} else {
			delta /= 2
		}
		delta += delta / numPoints
		k := 0
		for delta > ((base-tMin)*tMax)/2 {
			delta /= base - tMin
			k += base
		}
		return k + (base-tMin+1)*delta/(delta+skew)
	}
	for h < len(runes) {
		m := rune(0x7fffffff)
		for _, r := range runes {
			if r >= n && r < m {
				m = r
			}
		}
		delta += int(m-n) * (h + 1)
		n = m
		for _, r := range runes {
			if r < n {
				delta++
			}
			if r == n {
				q := delta
				for k := base; ; k += base {
					t := k - bias
					if t < tMin {
						t = tMin
					} else if t > tMax {
						t = tMax
					}
					if q < t {
						break
					}
					out = append(out, digit(t+(q-t)%(base-t)))
					q = (q - t) / (base - t)
				}
				out = append(out, digit(q))
				bias = adapt(delta, h+1, h == b)
				delta = 0
				h++
			}
		}
		delta++
		n++
	}
	return string(out), nil
}
