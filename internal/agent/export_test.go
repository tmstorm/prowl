package agent

import (
	"testing"
	"time"
)

// SetUsageTimeout shortens how long Usage waits for Claude Code, for one test.
func SetUsageTimeout(t testing.TB, d time.Duration) {
	old := usageTimeout
	usageTimeout = d
	t.Cleanup(func() { usageTimeout = old })
}
