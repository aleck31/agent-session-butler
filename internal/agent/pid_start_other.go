//go:build !linux && !darwin

package agent

import "time"

// pidStarted is not looked up on this platform.
func pidStarted(int) (time.Time, bool) { return time.Time{}, false }
