package deploy

import (
	"context"
	"fmt"
	"io"
	"path"
	"strings"
)

// SetupOptions 控制 tenon deploy setup 的行为。
type SetupOptions struct {
	Role   string // 仅初始化指定角色的主机，留空表示全部角色
	Host   string // 仅初始化指定主机，留空表示全部主机
	HasSSR bool   // 项目是否包含服务端渲染前端；为真时校验目标机带有 glibc
	DryRun bool   // 为真时只打印计划，不修改远端主机
}

// SetupReport 是 tenon deploy setup 的结构化执行结果。
type SetupReport struct {
	App         string   `json:"app"`                    // 构建产物名
	Target      string   `json:"target"`                 // 目标名
	Instance    string   `json:"instance"`               // 远端实例名
	ObserveUser string   `json:"observe_user,omitempty"` // 初始化的只读观测用户
	DryRun      bool     `json:"dry_run"`                // 是否为预演模式
	UnitPath    string   `json:"unit_path"`              // systemd unit 路径
	WrapperPath string   `json:"wrapper_path"`           // 安装在 PATH 中的运维包装脚本路径
	Hosts       []string `json:"hosts"`                  // 已初始化的主机地址列表
}

// Setup 幂等初始化目标主机：检查 Linux/systemd/glibc，创建系统用户、内容寻址目录和可选的环境变量文件骨架，
// 按主机角色写入自包含的 /etc/systemd/system/<instance>.service 与 /usr/local/bin/<instance> 包装脚本并执行 daemon-reload。
func Setup(ctx context.Context, r Runner, t Target, opts SetupOptions, out io.Writer) (*SetupReport, error) {
	hosts, err := t.FilterHosts(opts.Role, opts.Host)
	if err != nil {
		return nil, err
	}
	hasSSR := opts.HasSSR || t.HasSSR
	unitPath := UnitPath(t.Instance)
	wrapperPath := WrapperPath(t.Instance)
	wrapperContent := RenderWrapper(t)
	envDir := path.Dir(t.EnvFile)
	binDir := path.Join(t.Dir, "bin")
	artifactsDir := path.Join(t.Dir, "artifacts")
	releasesDir := path.Join(t.Dir, "releases")
	storageDir := path.Join(t.Dir, "storage")
	report := &SetupReport{
		App:         t.App,
		Target:      t.Name,
		Instance:    t.Instance,
		ObserveUser: t.ObserveUser,
		DryRun:      opts.DryRun,
		UnitPath:    unitPath,
		WrapperPath: wrapperPath,
		Hosts:       make([]string, 0, len(hosts)),
	}

	for _, h := range hosts {
		report.Hosts = append(report.Hosts, h.Addr)
		if h.Role != "" {
			fmt.Fprintf(out, "[%s] 初始化 %s（角色 %s，用户 %s，目录 %s）\n",
				h.Addr, t.DisplayLabel(), h.Role, t.ServiceUser, t.Dir)
		} else {
			fmt.Fprintf(out, "[%s] 初始化 %s（用户 %s，目录 %s）\n",
				h.Addr, t.DisplayLabel(), t.ServiceUser, t.Dir)
		}
		if opts.DryRun {
			fmt.Fprintf(out, "[%s] (dry-run) 写入 %s 与 %s，并创建目录 %s、%s、%s、%s\n",
				h.Addr, unitPath, wrapperPath, binDir, artifactsDir, releasesDir, storageDir)
			continue
		}
		// 1. 检查运行环境：必须为带 systemd 的 Linux；包含 SSR 前端时检查 glibc。
		checkScript := "set -e\n" +
			"test \"$(uname -s)\" = Linux || { echo 'target host must run Linux' >&2; exit 1; }\n" +
			"command -v systemctl >/dev/null || { echo 'systemd (systemctl) is required' >&2; exit 1; }\n"
		if hasSSR {
			checkScript += "ldd --version 2>&1 | grep -qiE 'glibc|gnu libc' || { echo 'SSR frontend requires glibc (musl/Alpine is unsupported)' >&2; exit 1; }\n"
		}
		if _, err := RunCapture(ctx, r, h, checkScript); err != nil {
			return nil, fmt.Errorf("[%s] 环境检查失败: %w", h.Addr, err)
		}

		// 2. 创建系统用户与部署目录；显式配置了 env_file 时同步准备环境变量文件骨架（已有文件不覆盖）。
		var prep strings.Builder
		fmt.Fprintf(&prep, `set -e
if ! id -u %s >/dev/null 2>&1; then
  sudo useradd --system --no-create-home --shell /usr/sbin/nologin %s
fi
sudo install -d -m 755 %s %s %s %s
sudo install -d -m 755 -o %s -g %s %s
`,
			shellQuote(t.ServiceUser), shellQuote(t.ServiceUser),
			shellQuote(t.Dir), shellQuote(binDir), shellQuote(artifactsDir), shellQuote(releasesDir),
			shellQuote(t.ServiceUser), shellQuote(t.ServiceUser), shellQuote(storageDir),
		)
		if t.EnvFileStrict {
			fmt.Fprintf(&prep, `sudo install -d -m 750 -o root -g root %s
if ! sudo test -f %s; then
  sudo install -m 600 -o root -g root /dev/null %s
fi
`, shellQuote(envDir), shellQuote(t.EnvFile), shellQuote(t.EnvFile))
		}
		if t.HasObserveUser() {
			obs := shellQuote(t.ObserveUser)
			// 创建低权限只读观测用户：仅加入 systemd-journal 组以无 sudo 读日志，不授 sudo，不加入服务用户组。
			fmt.Fprintf(&prep, `if ! id -u %s >/dev/null 2>&1; then
  sudo useradd --create-home --shell /bin/sh %s
fi
if getent group systemd-journal >/dev/null 2>&1; then
  sudo usermod -aG systemd-journal %s
fi
obs_home=$(getent passwd %s | cut -d: -f6)
if [ -n "$obs_home" ] && [ -f "$HOME/.ssh/authorized_keys" ] && ! sudo test -f "$obs_home/.ssh/authorized_keys"; then
  sudo install -d -m 700 -o %s -g %s "$obs_home/.ssh"
  sudo install -m 600 -o %s -g %s "$HOME/.ssh/authorized_keys" "$obs_home/.ssh/authorized_keys"
fi
`, obs, obs, obs, obs, obs, obs, obs, obs)
		}
		if _, err := RunCapture(ctx, r, h, prep.String()); err != nil {
			return nil, fmt.Errorf("[%s] 创建用户和目录失败: %w", h.Addr, err)
		}

		// 3. 写入自包含的 systemd unit 并执行 daemon-reload。
		unitContent := RenderUnit(t, h)
		writeUnit := installFromStdinCommand("644", unitPath) + " && sudo systemctl daemon-reload"
		if err := r.Run(ctx, h, writeUnit, strings.NewReader(unitContent), io.Discard, out); err != nil {
			return nil, fmt.Errorf("[%s] 写入 %s 失败: %w", h.Addr, unitPath, err)
		}
		// 4. 在 /usr/local/bin/<instance> 安装运维包装脚本，登录服务器后可在任意目录直接运行实例子命令。
		writeWrapper := "sudo install -d -m 755 -o root -g root /usr/local/bin && " + installFromStdinCommand("755", wrapperPath)
		if err := r.Run(ctx, h, writeWrapper, strings.NewReader(wrapperContent), io.Discard, out); err != nil {
			return nil, fmt.Errorf("[%s] 写入 %s 失败: %w", h.Addr, wrapperPath, err)
		}
		fmt.Fprintf(out, "[%s] 已就绪：%s（命令入口 %s）\n", h.Addr, unitPath, wrapperPath)
	}
	if t.EnvFileStrict {
		fmt.Fprintf(out, "\n初始化完成。下一步：\n  1. 执行 go tool tenon deploy env push <env文件> -t %s\n  2. 执行 go tool tenon deploy -t %s\n", t.Name, t.Name)
	} else {
		fmt.Fprintf(out, "\n初始化完成。下一步：\n  执行 go tool tenon deploy -t %s\n", t.Name)
	}
	return report, nil
}
