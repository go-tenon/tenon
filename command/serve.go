package command

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/cockroachdb/errors"
	"github.com/spf13/cobra"

	"github.com/go-tenon/tenon/v2/cleanup"
)

// Part 是常驻进程中的一个运行部分，例如 HTTP 服务、RPC 服务、队列 worker、定时任务调度器。
type Part struct {
	Name       string // serve 命令中的名字，例如 http、worker
	Short      string // 一句话说明，出现在 serve --help 中
	Standalone bool   // 只单独运行：serve 不带参数运行全部部分时不包含它，例如单独承接 WebSocket 的部分
	// Start 装配这个部分并用 d.Listen 取得监听端口，返回运行它的函数；run 一直运行到 ctx 被取消。
	Start func(d *Daemon) (run func(context.Context) error, err error)
}

// Serve 构造 serve 命令，运行常驻进程：不带参数时运行 parts 中全部不是 Standalone 的部分，
// 带参数时在一个进程中运行指定的部分，例如 serve worker 或 serve worker scheduler。
//
// 执行时加载配置，用 open 打开各部分共用的资源，再用打开的资源调用 parts，按声明顺序调用选中部分的 Start；
// 全部装配成功后用 Daemon.Run 同时运行它们，直到收到停止信号，最后按相反顺序关闭 open 登记的资源。
// 任何一个部分装配失败时，没有部分开始运行。
//
// 构造命令时，parts 收到指向零值 D 的指针，只用来列出部分的名字和说明，所以 parts 中只取方法值，不使用依赖。
// 名字为空、重复、含空白，以及 Start 为 nil 时 panic。
func Serve[C, D any](open func(ctx context.Context, cfg C, stack *cleanup.Stack) (*D, error), parts func(*D) []Part) *cobra.Command {
	declared := parts(new(D))
	names := make([]string, 0, len(declared))
	var list strings.Builder
	for _, p := range declared {
		if p.Name == "" || strings.ContainsAny(p.Name, " \t") || slices.Contains(names, p.Name) || p.Start == nil {
			panic(fmt.Sprintf("command: invalid or duplicate part %q", p.Name))
		}
		names = append(names, p.Name)
		short := p.Short
		if p.Standalone {
			short += "（只单独运行）"
		}
		fmt.Fprintf(&list, "\n  %-12s %s", p.Name, short)
	}
	cmd := &cobra.Command{
		Use:   "serve [part...]",
		Short: "运行常驻进程：不带参数时运行全部部分，带参数时只运行指定的部分",
		Long:  "运行常驻进程：不带参数时运行全部非 Standalone 部分，带参数时在一个进程中运行指定的部分。\n\n部分：" + list.String(),
		Args: func(_ *cobra.Command, args []string) error {
			seen := make(map[string]bool, len(args))
			for _, arg := range args {
				if !slices.Contains(names, arg) {
					return AsExitError(ExitUsage, errors.Newf("unknown part %q, want one of %s", arg, strings.Join(names, ", ")))
				}
				if seen[arg] {
					return AsExitError(ExitUsage, errors.Newf("duplicate part %q", arg))
				}
				seen[arg] = true
			}
			return nil
		},
		ValidArgs: slices.Clone(names),
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			cfg, err := LoadConfig[C](cmd)
			if err != nil {
				return err
			}
			d, err := NewDaemon(nil)
			if err != nil {
				return err
			}
			defer d.Stop()

			var stack cleanup.Stack
			defer func() { err = stack.CloseWith(context.Background(), err) }()
			deps, err := open(cmd.Context(), cfg, &stack)
			if err != nil {
				return err
			}

			// 选出要运行的部分：带参数时运行指定的部分，否则运行全部非 Standalone 的部分。
			wanted := make(map[string]bool, len(args))
			for _, arg := range args {
				wanted[arg] = true
			}
			var selected []Part
			for _, p := range parts(deps) {
				if (len(args) == 0 && !p.Standalone) || wanted[p.Name] {
					selected = append(selected, p)
				}
			}
			if len(selected) == 0 {
				return errors.Newf("command: serve: no part to run")
			}

			// 先装配全部部分，再同时运行：端口被占用这类错误在任何部分开始运行之前返回。
			runs := make([]func(context.Context) error, len(selected))
			for i, p := range selected {
				if runs[i], err = p.Start(d); err != nil {
					return errors.Wrapf(err, "command: start %s", p.Name)
				}
				if runs[i] == nil {
					return errors.Newf("command: start %s returned no run function", p.Name)
				}
			}
			return d.Run(cmd.Context(), runs...)
		},
	}
	return InGroup(cmd, GroupRun)
}
