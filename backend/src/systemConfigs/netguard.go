package systemConfig

import (
	"os"
	"strings"

	"beo-echo/backend/src/database"
	"beo-echo/backend/src/lib"
	"beo-echo/backend/src/netguard"
)

func init() {
	netguard.AllowPrivate = allowPrivateNetworkTargets
}

// allowPrivateNetworkTargets decides whether user-driven outbound requests may
// reach private/loopback addresses. The desktop app always may (it talks to
// the user's own machine); a server needs the env var or the system config.
func allowPrivateNetworkTargets() bool {
	if lib.IS_DESKTOP_APP || lib.IS_TEST {
		return true
	}
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("ALLOW_PRIVATE_NETWORK_TARGETS"))); v == "true" || v == "1" {
		return true
	}
	if database.DB == nil {
		return false
	}
	allowed, err := GetSystemConfigWithType[bool](ALLOW_PRIVATE_NETWORK_TARGETS)
	return err == nil && allowed
}
