package realtimetest_test

import (
	"testing"

	"github.com/go-tenon/tenon/v2/realtime"
	"github.com/go-tenon/tenon/v2/realtime/realtimetest"
)

func TestPresence(t *testing.T) {
	realtimetest.TestPresenceStore(t, func(*testing.T) realtime.PresenceStore { return realtimetest.NewPresence() })
}
