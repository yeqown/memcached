package resolver

import "time"

// NextRetry returns a non-nil nextResolveAt of now+interval for transient
// Resolve failures. Non-positive intervals use one second. Prefer this over
// returning a nil schedule on error, which permanently stops client refresh.
func NextRetry(interval time.Duration) *time.Time {
	if interval <= 0 {
		interval = time.Second
	}
	next := time.Now().Add(interval)
	return &next
}
