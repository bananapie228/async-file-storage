package temporal

import "time"

// SetHeartbeatInterval shortens the heartbeat interval for a test; call the returned func to restore it.
func SetHeartbeatInterval(d time.Duration) (restore func()) {
	old := heartbeatInterval
	heartbeatInterval = d
	return func() { heartbeatInterval = old }
}
