// Package netguard keeps outbound requests made on behalf of users (proxy
// forwarding, replay execution) away from the server's own network.
//
// The check runs at dial time on the resolved IP, so it also covers redirects
// and DNS names that resolve (or re-resolve) to an internal address.
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"syscall"
	"time"
)

// ErrBlockedAddress is returned when a destination is not allowed.
var ErrBlockedAddress = errors.New("destination address is not allowed")

// AllowPrivate reports whether private and loopback destinations are allowed.
// Link-local addresses (including cloud metadata 169.254.169.254) are never
// allowed. It is set by the application at startup and by tests.
var AllowPrivate = func() bool { return false }

var cgnat = mustCIDR("100.64.0.0/10")

func mustCIDR(s string) *net.IPNet {
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		panic(err)
	}
	return n
}

// CheckIP returns an error when ip must not be dialed.
func CheckIP(ip net.IP) error {
	if ip == nil {
		return ErrBlockedAddress
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	switch {
	case ip.IsUnspecified(), ip.IsMulticast(), ip.IsInterfaceLocalMulticast(),
		ip.IsLinkLocalUnicast(), ip.IsLinkLocalMulticast():
		return fmt.Errorf("%w: %s", ErrBlockedAddress, ip)
	}
	if ip.IsLoopback() || ip.IsPrivate() || cgnat.Contains(ip) {
		if AllowPrivate() {
			return nil
		}
		return fmt.Errorf("%w: %s is a private or loopback address", ErrBlockedAddress, ip)
	}
	return nil
}

// control is a net.Dialer Control hook: it sees the final IP being dialed.
func control(network, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrBlockedAddress, address)
	}
	return CheckIP(net.ParseIP(host))
}

// Dialer returns a dialer that refuses blocked destinations.
func Dialer() *net.Dialer {
	return &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   control,
	}
}

// DialContext dials through Dialer.
func DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return Dialer().DialContext(ctx, network, address)
}

// Transport returns a clone of http.DefaultTransport that dials through the
// guard. Requests through an HTTP proxy from the environment are not used, so
// the guard always sees the real destination.
func Transport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.DialContext = DialContext
	return t
}
