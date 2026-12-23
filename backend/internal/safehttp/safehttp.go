// Package safehttp makes requests to addresses chosen by users (webhooks,
// imports, company sign-in) without letting them reach the internal network.
package safehttp

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"os"
	"syscall"
	"time"
)

// ErrBlocked is returned for private addresses.
var ErrBlocked = errors.New("safehttp: address not allowed")

// AllowPrivate turns the check off, for tests and self-hosted networks.
var AllowPrivate = os.Getenv("BOTLESS_ALLOW_PRIVATE_NETWORK") == "1"

var extra = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("64:ff9b:1::/48"), netip.MustParsePrefix("2002::/16"),
}

// Public says whether an address is on the public internet.
func Public(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsGlobalUnicast() || a.IsPrivate() {
		return false
	}
	for _, p := range extra {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// The check runs on the address actually dialled, after name resolution, so a
// name that changes its answer cannot slip through.
func control(_, address string, _ syscall.RawConn) error {
	if AllowPrivate {
		return nil
	}
	ap, err := netip.ParseAddrPort(address)
	if err != nil || !Public(ap.Addr()) {
		return ErrBlocked
	}
	return nil
}

// Client follows at most five redirects, all checked the same way.
var Client = New(30 * time.Second)

// New returns a client with its own time limit.
func New(timeout time.Duration) *http.Client {
	d := &net.Dialer{Timeout: 10 * time.Second, Control: control}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext:         func(ctx context.Context, n, a string) (net.Conn, error) { return d.DialContext(ctx, n, a) },
			TLSHandshakeTimeout: 10 * time.Second, MaxIdleConns: 50, IdleConnTimeout: time.Minute, ForceAttemptHTTP2: true,
		},
		CheckRedirect: func(_ *http.Request, via []*http.Request) error {
			if len(via) > 5 {
				return errors.New("safehttp: too many redirects")
			}
			return nil
		},
	}
}
