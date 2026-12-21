package integration

import "beo-echo/backend/src/netguard"

// The tests here forward to local httptest servers on 127.0.0.1.
func init() {
	netguard.AllowPrivate = func() bool { return true }
}
