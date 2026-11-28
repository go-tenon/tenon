package telemetry_test

import (
	"compress/gzip"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/proto"

	"github.com/go-tenon/tenon/v2/config"
	"github.com/go-tenon/tenon/v2/logging"
	"github.com/go-tenon/tenon/v2/telemetry"
)

// receiver 是记录每个路径收到的请求体和认证头的 OTLP/HTTP 接收端。
type receiver struct {
	mu     sync.Mutex
	bodies map[string][]byte
	auth   map[string]string
}

func (rc *receiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	zr, err := gzip.NewReader(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	body, _ := io.ReadAll(zr)
	rc.mu.Lock()
	rc.bodies[r.URL.Path] = body
	rc.auth[r.URL.Path] = r.Header.Get("Authorization")
	rc.mu.Unlock()
	w.Header().Set("Content-Type", "application/x-protobuf")
}

func resourceAttrs(res *resourcepb.Resource) map[string]string {
	m := map[string]string{}
	for _, kv := range res.GetAttributes() {
		m[kv.GetKey()] = kv.GetValue().GetStringValue()
	}
	return m
}

func TestOpenPushesAllSignals(t *testing.T) {
	rc := &receiver{bodies: map[string][]byte{}, auth: map[string]string{}}
	srv := httptest.NewServer(rc)
	defer srv.Close()

	cfg := telemetry.DefaultConfig()
	cfg.Endpoint = srv.URL + "/api/default/"
	cfg.Headers = map[string]string{"Authorization": "Basic secret"}
	cfg.Service = "blog"
	cfg.Version = "v1.2.3"
	ctx := context.Background()
	tel, err := telemetry.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}

	ctx, span := tel.Tracers.Tracer("test").Start(ctx, "publish")
	counter, err := tel.Meters.Meter("test").Int64Counter("articles.published")
	if err != nil {
		t.Fatal(err)
	}
	counter.Add(ctx, 1)
	logger := logging.New(logging.Config{Writer: io.Discard}, logging.Export(tel.Logs))
	logger.InfoContext(ctx, "published")
	span.End()
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	rc.mu.Lock()
	defer rc.mu.Unlock()
	var traces collectortrace.ExportTraceServiceRequest
	var metrics collectormetrics.ExportMetricsServiceRequest
	var logs collectorlogs.ExportLogsServiceRequest
	signals := []struct {
		path     string
		msg      proto.Message
		resource func() *resourcepb.Resource
	}{
		{"/api/default/v1/traces", &traces, func() *resourcepb.Resource { return traces.GetResourceSpans()[0].GetResource() }},
		{"/api/default/v1/metrics", &metrics, func() *resourcepb.Resource { return metrics.GetResourceMetrics()[0].GetResource() }},
		{"/api/default/v1/logs", &logs, func() *resourcepb.Resource { return logs.GetResourceLogs()[0].GetResource() }},
	}
	for _, s := range signals {
		body, ok := rc.bodies[s.path]
		if !ok {
			t.Fatalf("nothing received at %s (got %v)", s.path, rc.bodies)
		}
		if rc.auth[s.path] != "Basic secret" {
			t.Errorf("%s: Authorization %q", s.path, rc.auth[s.path])
		}
		if err := proto.Unmarshal(body, s.msg); err != nil {
			t.Fatal(err)
		}
		attrs := resourceAttrs(s.resource())
		if attrs["service.name"] != "blog" || attrs["service.version"] != "v1.2.3" || attrs["service.instance.id"] == "" {
			t.Errorf("%s: resource %v", s.path, attrs)
		}
	}

	names := map[string]bool{}
	for _, sm := range metrics.GetResourceMetrics()[0].GetScopeMetrics() {
		for _, m := range sm.GetMetrics() {
			names[m.GetName()] = true
		}
	}
	if !names["articles.published"] || !names["go.goroutine.count"] {
		t.Errorf("metrics %v", names)
	}

	record := logs.GetResourceLogs()[0].GetScopeLogs()[0].GetLogRecords()[0]
	if record.GetBody().GetStringValue() != "published" || string(record.GetTraceId()) != string(traces.GetResourceSpans()[0].GetScopeSpans()[0].GetSpans()[0].GetTraceId()) {
		t.Errorf("log record %v not linked to the span", record)
	}
}

func TestOpenDisabled(t *testing.T) {
	tel, err := telemetry.Open(context.Background(), telemetry.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	_, span := tel.Tracers.Tracer("test").Start(context.Background(), "op")
	if span.IsRecording() {
		t.Error("span recorded without an endpoint")
	}
	// 导出的日志器不推送，基础输出照常。
	logger := logging.New(logging.Config{Writer: io.Discard}, logging.Export(tel.Logs))
	if !logger.Enabled(context.Background(), slog.LevelInfo) {
		t.Error("base output disabled")
	}
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestValidate(t *testing.T) {
	t.Parallel()
	for name, cfg := range map[string]telemetry.Config{
		"relative endpoint": {Endpoint: "openobserve:5080", SampleRatio: 1},
		"other scheme":      {Endpoint: "grpc://openobserve:4317", SampleRatio: 1},
		"ratio above 1":     {SampleRatio: 1.5},
		"negative ratio":    {SampleRatio: -0.1},
	} {
		if err := cfg.Validate(); err == nil {
			t.Errorf("%s: no error", name)
		}
		if _, err := telemetry.Open(context.Background(), cfg); err == nil {
			t.Errorf("%s: Open accepted it", name)
		}
	}
	for name, cfg := range map[string]telemetry.Config{
		"browser missing token":  {SampleRatio: 1, Browser: telemetry.BrowserConfig{Site: "https://o2.example.com"}},
		"browser missing site":   {SampleRatio: 1, Browser: telemetry.BrowserConfig{ClientToken: "rum-token"}},
		"browser invalid scheme": {SampleRatio: 1, Browser: telemetry.BrowserConfig{Site: "ftp://o2.example.com", ClientToken: "rum-token"}},
		"browser site with path": {SampleRatio: 1, Browser: telemetry.BrowserConfig{Site: "https://o2.example.com/api", ClientToken: "rum-token"}},
	} {
		if err := cfg.Browser.Validate(); err == nil {
			t.Errorf("%s: no error", name)
		}
		if _, err := telemetry.Open(context.Background(), cfg); err == nil {
			t.Errorf("%s: Open accepted it", name)
		}
	}
	if err := (telemetry.Config{Endpoint: "https://api.example.com/otlp", SampleRatio: 0.1}).Validate(); err != nil {
		t.Error(err)
	}
	validBrowser := telemetry.Config{
		Service:     "shop",
		SampleRatio: 1,
		Browser: telemetry.BrowserConfig{
			Site:        "https://o2.example.com",
			ClientToken: "rum-token",
		},
	}
	if err := validBrowser.Validate(); err != nil {
		t.Fatalf("valid browser config: %v", err)
	}
	if got := validBrowser.Browser.Origin(); got != "https://o2.example.com" {
		t.Errorf("origin = %q, want https://o2.example.com", got)
	}
	rt, ok := validBrowser.BrowserRuntime("admin")
	if !ok {
		t.Fatal("BrowserRuntime returned false")
	}
	if rt.Site != "o2.example.com" || rt.ClientToken != "rum-token" || rt.Organization != "default" || rt.Service != "shop-admin" || rt.Environment != "production" || rt.InsecureHTTP {
		t.Errorf("unexpected runtime: %+v", rt)
	}

	httpBrowser := telemetry.Config{
		Service:     "shop",
		SampleRatio: 1,
		Browser: telemetry.BrowserConfig{
			Site:         "http://127.0.0.1:5080/",
			ClientToken:  "rum-token",
			Organization: "acme",
			Environment:  "staging",
		},
	}
	if err := httpBrowser.Validate(); err != nil {
		t.Fatalf("http browser config: %v", err)
	}
	if got := httpBrowser.Browser.Origin(); got != "http://127.0.0.1:5080" {
		t.Errorf("http origin = %q, want http://127.0.0.1:5080", got)
	}
	httpRT, ok := httpBrowser.BrowserRuntime("web")
	if !ok || httpRT.Site != "127.0.0.1:5080" || !httpRT.InsecureHTTP || httpRT.Organization != "acme" || httpRT.Environment != "staging" || httpRT.Service != "shop-web" {
		t.Errorf("unexpected http runtime: ok=%v %+v", ok, httpRT)
	}
	if _, ok := (telemetry.Config{}).BrowserRuntime("web"); ok {
		t.Error("empty browser config should not be enabled")
	}
}

func TestConfigLoadDoesNotDuplicateErrors(t *testing.T) {
	t.Parallel()
	type appConfig struct {
		Telemetry telemetry.Config `yaml:"telemetry"`
	}
	p := filepath.Join(t.TempDir(), "app.yaml")
	if err := os.WriteFile(p, []byte("telemetry:\n  browser:\n    site: https://o2.example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := config.Load[appConfig](p)
	if err == nil {
		t.Fatal("expected error")
	}
	if got := strings.Count(err.Error(), "client_token must both be set"); got != 1 {
		t.Fatalf("expected 1 error, got %d: %v", got, err)
	}
}
