package frontend_test

import (
	"strings"
	"testing"

	"github.com/go-tenon/tenon/v2/frontend"
	"github.com/go-tenon/tenon/v2/telemetry"
)

func TestCSPAddTelemetry(t *testing.T) {
	t.Parallel()
	p := frontend.DefaultPolicy("abc")
	p.AddTelemetry(telemetry.BrowserConfig{
		Site:        "https://o2.example.com",
		ClientToken: "tok",
	})
	got := p.String()
	if !strings.Contains(got, "connect-src 'self' https://o2.example.com") || !strings.Contains(got, "worker-src blob:") {
		t.Fatalf("unexpected CSP: %s", got)
	}
}
