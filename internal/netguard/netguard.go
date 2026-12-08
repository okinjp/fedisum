// Package netguard keeps outbound connections to user-named servers
// (Misskey hosts typed at login) away from non-public addresses: an SSRF
// guard. The blocked ranges match fediprobe's spec/addresses.json.
// fedisum does not import fediprobe (SUPPLY_CHAIN.md: the only direct
// dependency is modernc.org/sqlite, everything else is the standard
// library), so the ranges are duplicated here; keep them in step.
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"syscall"
	"time"
)

// blocked are the non-public ranges of fediprobe spec/addresses.json.
var blocked = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8",
		"169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24",
		"192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24",
		"203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
		"::/128", "::1/128", "64:ff9b::/96", "100::/64",
		"2001:db8::/32", "fc00::/7", "fe80::/10", "ff00::/8",
	} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// ErrNonPublic is wrapped by the dial error of a refused connection, so
// callers can tell "refused by the guard" from other network errors.
var ErrNonPublic = errors.New("netguard: non-public address")

// Public reports whether ip may be contacted. An IPv4-mapped IPv6
// address is judged as IPv4.
func Public(ip net.IP) bool {
	a, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	a = a.Unmap()
	for _, p := range blocked {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// Dialer returns a dialer whose Control hook refuses to connect to a
// non-public address. Control runs after DNS resolution, on the exact
// address being dialed, so a name that resolves (or rebinds) to a
// private address is refused at connect time; the TLS handshake still
// uses the original host name. With allowPrivate the guard is off
// (local development / self-hosting on a LAN, explicit config only).
func Dialer(allowPrivate bool) *net.Dialer {
	d := &net.Dialer{Timeout: 10 * time.Second}
	if allowPrivate {
		return d
	}
	d.Control = func(network, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		ip := net.ParseIP(host)
		if ip == nil || !Public(ip) {
			return fmt.Errorf("%w: refusing to connect to %s", ErrNonPublic, address)
		}
		return nil
	}
	return d
}

// HTTPClient is an http.Client guarded by Dialer: no proxy (a proxy
// would resolve and connect elsewhere, past the guard) and no
// redirect following (a 3xx is returned to the caller as-is).
//
// Every client shares the one Transport of its allowPrivate setting
// (Transport), so a client made per request or per run step costs no
// connection pool of its own: before 2026-12-08 each client had its own
// Transport, whose idle connections (a file descriptor and two goroutines
// each) stayed until IdleConnTimeout, and every client redid TLS.
func HTTPClient(timeout time.Duration, allowPrivate bool) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: Transport(allowPrivate),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// Transport returns the process's shared transport for allowPrivate,
// created on first use. The guard is in its dialer's Control hook, which
// judges each address dialed and depends on nothing per host, so one
// transport serves every host. Idle connections are capped in total
// (MaxIdleConns) and per host (MaxIdleConnsPerHost) and closed after
// IdleConnTimeout.
func Transport(allowPrivate bool) *http.Transport {
	i := 0
	if allowPrivate {
		i = 1
	}
	transports[i].once.Do(func() {
		d := Dialer(allowPrivate)
		transports[i].t = &http.Transport{
			Proxy:                 nil,
			DialContext:           d.DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          MaxIdleConns,
			MaxIdleConnsPerHost:   MaxIdleConnsPerHost,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: time.Second,
		}
	})
	return transports[i].t
}

// Idle connection caps of the shared transports.
const (
	MaxIdleConns        = 64
	MaxIdleConnsPerHost = 4
)

// transports are the shared transports: [0] guarded, [1] allowPrivate.
var transports [2]struct {
	once sync.Once
	t    *http.Transport
}

// DialContext is Dialer(allowPrivate).DialContext, for callers that
// build their own transport.
func DialContext(allowPrivate bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return Dialer(allowPrivate).DialContext
}
