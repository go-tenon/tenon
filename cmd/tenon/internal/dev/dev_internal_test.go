package dev

import (
	"github.com/go-tenon/tenon/v2/cmd/tenon/internal/project"

	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWatchersAndBuilds(t *testing.T) {
	cfg := &project.Config{
		URL:       "http://localhost:8080",
		Frontends: []project.Frontend{{Name: "admin", Dir: "apps/admin"}, {Name: "web", Dir: "apps/web"}},
		Tools:     []project.Tool{{Watch: []string{"esbuild", "--watch"}, Build: []string{"esbuild"}}},
	}
	d := dev{cfg: cfg, servers: map[string]string{"admin": "http://localhost:5174", "web": "http://localhost:5173"}}
	front := []string{"API_ORIGIN=http://localhost:8080"}
	want := []watcher{
		{"apps/admin", []string{"bun", "run", "dev", "--port", "5174", "--strictPort"}, front},
		{"apps/web", []string{"bun", "run", "dev", "--port", "5173", "--strictPort"}, front},
		{".", []string{"esbuild", "--watch"}, nil},
	}
	same := func(a, b watcher) bool {
		return a.dir == b.dir && slices.Equal(a.args, b.args) && slices.Equal(a.env, b.env)
	}
	if got := d.watchers(); !slices.EqualFunc(got, want, same) {
		t.Errorf("watchers = %q", got)
	}
	// 停止后不再构建前端：SSR 可执行文件由 go tool tenon build 编译。
	wantBuilds := []watcher{
		{".", []string{"esbuild"}, nil},
	}
	if got := d.builds(); !slices.EqualFunc(got, wantBuilds, same) {
		t.Errorf("builds = %q", got)
	}
}

// 有前端时追加 --config .tenon/dev.yaml，其中按名称写着开发服务器的地址；没有前端时 serve 的参数不变。
func TestDevConfig(t *testing.T) {
	t.Chdir(t.TempDir())
	cfg := &project.Config{Serve: []string{"serve", "--config", "config/app.yaml"}}
	if got := (dev{cfg: cfg}).serveArgs(); strings.Join(got, " ") != "serve --config config/app.yaml" {
		t.Errorf("without frontends: %q", got)
	}
	cfg.Frontends = []project.Frontend{{Name: "web", Dir: "apps/web"}, {Name: "admin", Dir: "apps/admin"}}
	servers, err := devServers(cfg.Frontends)
	if err != nil || len(servers) != 2 || servers["web"] == servers["admin"] || !strings.HasPrefix(servers["web"], "http://localhost:") {
		t.Fatalf("servers %q, %v", servers, err)
	}
	d := dev{cfg: cfg, servers: servers}
	if got := d.serveArgs(); strings.Join(got, " ") != "serve --config config/app.yaml --config "+DevConfig {
		t.Errorf("serve args %q", got)
	}
	if strings.Join(cfg.Serve, " ") != "serve --config config/app.yaml" {
		t.Error("serveArgs changed cfg.Serve")
	}
	if err := writeDevConfig(servers); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(DevConfig)
	want := "dev_servers:\n  admin: " + servers["admin"] + "\n  web: " + servers["web"] + "\n"
	if !strings.HasSuffix(string(b), want) {
		t.Errorf("dev.yaml:\n%s", b)
	}
	if b, _ := os.ReadFile(filepath.Join(filepath.Dir(DevConfig), ".gitignore")); string(b) != "*\n" {
		t.Errorf(".gitignore %q", b)
	}
}

func TestGenerations(t *testing.T) {
	cfg := &project.Config{Client: true, APIs: map[string]*project.API{
		"/api/v1":    {Name: "public", Go: "../api"},
		"/api/admin": {Go: "../admin"},
	}}
	got := Generations(cfg)
	want := [][]string{
		{"client", "--ts", "packages/client/src", "--name", "/api/v1=public"},
		{"client", "--base-path", "/api/admin", "--out", "../admin"},
		{"client", "--base-path", "/api/v1", "--out", "../api"},
	}
	if !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("generations = %q", got)
	}
	if got := Generations(&project.Config{}); got != nil {
		t.Errorf("without client package: %q", got)
	}
}

// 影响应用编译的文件：.go（测试除外）、go.mod、go.sum，以及与带 //go:embed 的 .go 文件在同一个目录中的文件；
// 跳过隐藏目录、node_modules、testdata、dist。
func TestGoInputsSnapshot(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"main.go": "x", "go.mod": "x", "go.sum": "x", "a_test.go": "x", "README.md": "x", "internal/x.go": "x",
		"internal/notes.md": "x", ".git/x.go": "x", "apps/web/node_modules/y.go": "x", "testdata/z.go": "x",
		"apps/web/dist/w.go": "x", "apps/dist/v.go": "x",
		// 嵌入的翻译和迁移：与带 //go:embed 的 embed.go 在同一个目录。
		"locales/embed.go": "package locales\n\n//go:embed *.yaml\nvar FS embed.FS\n", "locales/zh-CN.yaml": "x",
		"migrations/embed.go": "package migrations\n\n//go:embed *\nvar FS embed.FS\n", "migrations/1_init.sql": "x",
		// apps.go 嵌入 dist：前端的源码在子目录中，不算。
		"apps/apps.go": "package apps\n\n//go:embed all:dist\nvar Dist embed.FS\n", "apps/web/src/page.tsx": "x",
		// 测试文件中的 //go:embed 不算。
		"fixtures/fixtures_test.go": "//go:embed *.json", "fixtures/a.json": "x",
	}
	for f, content := range files {
		path := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	snap := snapshot(dir, goInputs())
	var got []string
	for _, line := range strings.Split(strings.TrimSpace(snap), "\n") {
		rel, _ := filepath.Rel(dir, strings.Fields(line)[0])
		got = append(got, filepath.ToSlash(rel))
	}
	want := []string{"apps/apps.go", "go.mod", "go.sum", "internal/x.go", "locales/embed.go", "locales/zh-CN.yaml",
		"main.go", "migrations/1_init.sql", "migrations/embed.go"}
	if !slices.Equal(got, want) {
		t.Errorf("files = %q", got)
	}
}

func TestWatch(t *testing.T) {
	dir := t.TempDir()
	var n atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	state := func() string { return snapshot(filepath.Join(dir, "static"), nil) }
	go func() { done <- watch(ctx, state, 10*time.Millisecond, func() { n.Add(1) }) }()

	time.Sleep(40 * time.Millisecond)
	if n.Load() != 0 {
		t.Fatal("changed without a change")
	}
	// 目录稍后才出现：新文件算一次变化。
	if err := os.MkdirAll(filepath.Join(dir, "static", "css"), 0o755); err != nil {
		t.Fatal(err)
	}
	css := filepath.Join(dir, "static", "css", "app.css")
	if err := os.WriteFile(css, []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	// WriteFile 先清空再写入，轮询可能落在两步之间，把一次写入算成两次变化。
	waitUntil(t, func() bool { return n.Load() >= 1 })
	before := n.Load()
	if err := os.WriteFile(css, []byte("ab"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return n.Load() > before })
	cancel()
	if err := <-done; err != context.Canceled {
		t.Errorf("watch returned %v", err)
	}
}

func waitUntil(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("timed out")
}

// devLog 去掉颜色后写进 LogFile，超过上限时清空，从头写起。
func TestDevLog(t *testing.T) {
	t.Chdir(t.TempDir())
	l, err := openLog()
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	msg := []byte("\x1b[2m2026-11-19\x1b[0m \x1b[91mERR\x1b[0m boom\n")
	if n, err := l.Write(msg); err != nil || n != len(msg) {
		t.Fatalf("write = %d, %v", n, err)
	}
	if b, _ := os.ReadFile(LogFile); string(b) != "2026-11-19 ERR boom\n" {
		t.Fatalf("log = %q", b)
	}
	l.size = logLimit + 1
	if _, err := l.Write([]byte("after\n")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(LogFile); string(b) != "after\n" {
		t.Fatalf("log after the limit = %q", b)
	}
}

// SetupWorktree 在设置了 EnvWorktreeSetup 且缺少 config/local.yaml 时执行初始化脚本；
// 环境变量为空或 config/local.yaml 已存在时跳过，脚本失败时返回错误。
func TestSetupWorktree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script")
	}
	dir := t.TempDir()
	var out, errOut bytes.Buffer

	// 未设置环境变量时直接跳过。
	t.Setenv(EnvWorktreeSetup, "")
	if err := SetupWorktree(t.Context(), dir, &out, &errOut); err != nil {
		t.Fatalf("unset env: %v", err)
	}

	// 设置初始化脚本且缺少 config/local.yaml 时执行脚本。
	marker := filepath.Join(dir, "runs")
	script := filepath.Join(t.TempDir(), "wt-setup.sh")
	body := "#!/bin/sh\nset -e\necho run >> " + marker + "\nmkdir -p config\nprintf 'http:\\n  addr: \":18080\"\\n' > config/local.yaml\necho ok\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvWorktreeSetup, script)
	if err := SetupWorktree(t.Context(), dir, &out, &errOut); err != nil {
		t.Fatalf("first run: %v", err)
	}
	if !strings.Contains(out.String(), "ok") {
		t.Errorf("stdout = %q, want ok", out.String())
	}
	if got, _ := os.ReadFile(marker); strings.TrimSpace(string(got)) != "run" {
		t.Fatalf("marker = %q, want single run", got)
	}

	// config/local.yaml 已存在时直接跳过。
	if err := SetupWorktree(t.Context(), dir, &out, &errOut); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if got, _ := os.ReadFile(marker); strings.TrimSpace(string(got)) != "run" {
		t.Fatalf("marker after second run = %q, want unchanged", got)
	}

	// 脚本退出非零时向上返回错误。
	failDir := t.TempDir()
	failScript := filepath.Join(t.TempDir(), "fail.sh")
	if err := os.WriteFile(failScript, []byte("#!/bin/sh\necho boom >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvWorktreeSetup, failScript)
	if err := SetupWorktree(t.Context(), failDir, &out, &errOut); err == nil {
		t.Fatal("expected error from failing setup script")
	}
}
