package netguard

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCheckIP(t *testing.T) {
	AllowPrivate = func() bool { return false }
	defer func() { AllowPrivate = func() bool { return false } }()

	blocked := []string{"169.254.169.254", "127.0.0.1", "::1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "100.64.0.1", "0.0.0.0", "fe80::1", "fd00::1", "::ffff:127.0.0.1", "::ffff:169.254.169.254"}
	for _, s := range blocked {
		if err := CheckIP(net.ParseIP(s)); err == nil {
			t.Errorf("%s should be blocked", s)
		}
	}
	for _, s := range []string{"8.8.8.8", "1.1.1.1", "2606:4700:4700::1111"} {
		if err := CheckIP(net.ParseIP(s)); err != nil {
			t.Errorf("%s should be allowed: %v", s, err)
		}
	}

	AllowPrivate = func() bool { return true }
	for _, s := range []string{"127.0.0.1", "10.1.2.3", "192.168.1.1"} {
		if err := CheckIP(net.ParseIP(s)); err != nil {
			t.Errorf("%s should be allowed when private targets are enabled: %v", s, err)
		}
	}
	for _, s := range []string{"169.254.169.254", "fe80::1", "0.0.0.0"} {
		if err := CheckIP(net.ParseIP(s)); err == nil {
			t.Errorf("%s must stay blocked even when private targets are enabled", s)
		}
	}
}

func TestTransportBlocksLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()

	AllowPrivate = func() bool { return false }
	defer func() { AllowPrivate = func() bool { return false } }()

	client := &http.Client{Transport: Transport()}
	_, err := client.Get(srv.URL)
	if err == nil || !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("expected blocked error, got %v", err)
	}

	AllowPrivate = func() bool { return true }
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("expected success with private allowed, got %v", err)
	}
	resp.Body.Close()
}
