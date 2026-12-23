package safehttp

import (
	"errors"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestPrivateAddressesAreBlocked(t *testing.T) {
	for in, want := range map[string]bool{"8.8.8.8": true, "2606:4700::1": true, "127.0.0.1": false, "10.1.1.1": false, "169.254.169.254": false, "::1": false,
		"::ffff:127.0.0.1": false, "fd00::1": false, "100.64.0.1": false, "0.0.0.0": false, "64:ff9b::7f00:1": false, "fe80::1": false} {
		if Public(netip.MustParseAddr(in)) != want {
			t.Errorf("%s: want %v", in, want)
		}
	}
	s := httptest.NewServer(nil)
	defer s.Close()
	if _, err := Client.Get(s.URL); !errors.Is(err, ErrBlocked) {
		t.Error(err)
	}
}
