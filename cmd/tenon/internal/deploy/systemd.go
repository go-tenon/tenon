package deploy

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"
)

// UnitName 返回目标实例的 systemd unit 名称，例如 acme-router.service。
func UnitName(instance string) string {
	return instance + ".service"
}

// UnitPath 返回 unit 文件在目标机上的路径，例如 /etc/systemd/system/acme-router.service。
func UnitPath(instance string) string {
	return fmt.Sprintf("/etc/systemd/system/%s.service", instance)
}

// WrapperPath 返回安装在目标主机 PATH 中的运维包装脚本路径，例如 /usr/local/bin/acme-router。
func WrapperPath(instance string) string {
	return path.Join("/usr/local/bin", instance)
}

// RenderWrapper 生成安装在 /usr/local/bin/<instance> 的包装脚本：
// 以服务用户、工作目录、环境变量文件和当前部署配置（APP_CONFIG）运行实例二进制；
// 终端交互时自动启用 --pty，管道或非交互场景使用 --pipe；命令行显式传入 --config 时优先级高于 APP_CONFIG。
func RenderWrapper(t Target) string {
	bin := path.Join(t.Dir, "bin", t.Instance)
	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("set -euo pipefail\n")
	fmt.Fprintf(&b, "# 由 tenon deploy 生成，以服务用户、工作目录和部署配置运行实例 %s。\n", t.Instance)
	b.WriteString("run=()\n")
	b.WriteString("[[ $(id -u) -eq 0 ]] || run=(sudo)\n")
	b.WriteString("mode=(--pipe)\n")
	b.WriteString("[[ -t 0 && -t 1 ]] && mode=(--pty)\n")
	b.WriteString("exec \"${run[@]}\" systemd-run --wait --quiet \"${mode[@]}\" \\\n")
	fmt.Fprintf(&b, "  --uid=%s \\\n", shellQuote(t.ServiceUser))
	fmt.Fprintf(&b, "  -p %s \\\n", shellQuote("EnvironmentFile="+t.EnvFileSpec()))
	fmt.Fprintf(&b, "  -p %s \\\n", shellQuote("WorkingDirectory="+t.Dir))
	if cfgFlag := t.ConfigFlagValue(); cfgFlag != "" {
		fmt.Fprintf(&b, "  -p %s \\\n", shellQuote("Environment=APP_CONFIG="+cfgFlag))
	}
	fmt.Fprintf(&b, "  %s \"$@\"\n", shellQuote(bin))
	return b.String()
}

// RenderUnit 为单台主机生成自包含的 /etc/systemd/system/<instance>.service 内容：
// 按 instance 隔离 unit、RuntimeDirectory 与二进制名，启用 Type=notify-reload 支持 command.Daemon 零停机热升级；
// 角色级或顶层的 stop_timeout 与 env 直接写入 unit，不再拆分 drop-in。
func RenderUnit(t Target, h Host) string {
	bin := path.Join(t.Dir, "bin", t.Instance)
	storage := path.Join(t.Dir, "storage")
	desc := t.Instance
	if h.Role != "" {
		desc = fmt.Sprintf("%s (%s)", t.Instance, h.Role)
	}
	execParts := []string{bin}
	if cfgFlag := t.ConfigFlagValue(); cfgFlag != "" {
		execParts = append(execParts, "--config", cfgFlag)
	}
	execParts = append(execParts, "serve")
	execParts = append(execParts, h.Parts...)
	execStart := strings.Join(execParts, " ")

	stopTimeout := h.StopTimeout
	if stopTimeout == "" {
		stopTimeout = "45s"
	}

	var envLines strings.Builder
	if len(h.Env) > 0 {
		keys := make([]string, 0, len(h.Env))
		for k := range h.Env {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			escaped := strings.ReplaceAll(h.Env[k], `\`, `\\`)
			escaped = strings.ReplaceAll(escaped, `"`, `\"`)
			fmt.Fprintf(&envLines, "Environment=\"%s=%s\"\n", k, escaped)
		}
	}

	return fmt.Sprintf(`[Unit]
Description=%s
After=network-online.target
Wants=network-online.target

[Service]
Type=notify-reload
NotifyAccess=all
RuntimeDirectory=%s
PIDFile=/run/%s/daemon.pid
User=%s
WorkingDirectory=%s
EnvironmentFile=%s
%sExecStart=%s
Restart=on-failure
RestartSec=5s
RestartPreventExitStatus=2 3
TimeoutStopSec=%s
NoNewPrivileges=yes
ProtectSystem=strict
ReadWritePaths=%s
PrivateTmp=yes

[Install]
WantedBy=multi-user.target
`, desc, t.Instance, t.Instance, t.ServiceUser, t.Dir, t.EnvFileSpec(), envLines.String(), execStart, stopTimeout, storage)
}

// runRemoteTempScript 将 content 写入远端安全临时文件并执行 body 脚本；action 用于错误信息，例如 "同步"。
func runRemoteTempScript(ctx context.Context, r Runner, h Host, action, targetPath, content, body string) (string, error) {
	script := fmt.Sprintf("set -e\numask 077\ntmp=$(mktemp)\ntrap 'rm -f \"$tmp\"' EXIT\ncat > \"$tmp\"\n%s", body)
	var out, errBuf strings.Builder
	if err := r.Run(ctx, h, script, strings.NewReader(content), &out, &errBuf); err != nil {
		msg := strings.TrimSpace(errBuf.String())
		if msg != "" {
			return "", fmt.Errorf("[%s] %s %s 失败: %w: %s", h.Addr, action, targetPath, err, msg)
		}
		return "", fmt.Errorf("[%s] %s %s 失败: %w", h.Addr, action, targetPath, err)
	}
	return strings.TrimSpace(out.String()), nil
}

// syncUnit 在目标主机按需同步 systemd unit 文件，内容变化时写入并执行 daemon-reload，返回是否发生了更新。
func syncUnit(ctx context.Context, r Runner, t Target, h Host) (bool, error) {
	unitPath := UnitPath(t.Instance)
	q := shellQuote(unitPath)
	body := fmt.Sprintf(`if ! sudo cmp -s "$tmp" %s; then
  sudo install -m 644 -o root -g root "$tmp" %s
  sudo systemctl daemon-reload
  echo updated
fi`, q, q)
	out, err := runRemoteTempScript(ctx, r, h, "同步", unitPath, RenderUnit(t, h), body)
	if err != nil {
		return false, err
	}
	return out == "updated", nil
}

// syncWrapper 在目标主机按需同步 /usr/local/bin/<instance> 运维包装脚本，内容变化时覆盖安装并返回是否更新。
func syncWrapper(ctx context.Context, r Runner, t Target, h Host) (bool, error) {
	wp := WrapperPath(t.Instance)
	q := shellQuote(wp)
	body := fmt.Sprintf(`if ! sudo cmp -s "$tmp" %s; then
  sudo install -d -m 755 -o root -g root /usr/local/bin
  sudo install -m 755 -o root -g root "$tmp" %s
  echo updated
fi`, q, q)
	out, err := runRemoteTempScript(ctx, r, h, "同步", wp, RenderWrapper(t), body)
	if err != nil {
		return false, err
	}
	return out == "updated", nil
}

// installFromStdinCommand 构造把标准输入写入远端目标文件的命令：经 0600 临时文件中转并自动清理，
// 兼容 GNU coreutils 与 Ubuntu 26.04 uutils coreutils 重复覆盖已存在文件。
func installFromStdinCommand(mode, target string) string {
	return fmt.Sprintf(`umask 077 && tmp=$(mktemp) && trap 'rm -f "$tmp"' EXIT && cat > "$tmp" && sudo install -m %s -o root -g root "$tmp" %s`,
		mode, shellQuote(target))
}

// systemdRunCommand 构造以服务用户、环境变量文件和工作目录运行一次性命令的 shell 语句；
// 配置了 config_files 且调用方未显式传入 --config 时自动附加 --config 参数。
func systemdRunCommand(t Target, workDir string, argv ...string) string {
	parts := []string{
		"sudo", "systemd-run", "--wait", "--pipe", "--quiet",
		"--uid=" + shellQuote(t.ServiceUser),
		"-p", "EnvironmentFile=" + shellQuote(t.EnvFileSpec()),
		"-p", "WorkingDirectory=" + shellQuote(workDir),
	}
	if len(argv) > 0 {
		parts = append(parts, shellQuote(argv[0]))
		if cfgFlag := t.ConfigFlagValue(); cfgFlag != "" && !hasConfigFlag(argv[1:]) {
			parts = append(parts, shellQuote("--config"), shellQuote(cfgFlag))
		}
		for _, a := range argv[1:] {
			parts = append(parts, shellQuote(a))
		}
	}
	return strings.Join(parts, " ")
}

// hasConfigFlag 报告参数列表中是否已显式传入 --config 选项。
func hasConfigFlag(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "--config" || strings.HasPrefix(a, "--config=") {
			return true
		}
	}
	return false
}
