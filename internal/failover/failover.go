// Package failover 提供带失败冷却的通用故障转移调度，供 mail 和 sms 共用。
package failover

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/cockroachdb/errors"

	"github.com/go-tenon/tenon/v2/logging"
)

// DefaultCooldown 是 Options.Cooldown 不大于 0 时，一个目标失败后被排到最后的时长。
const DefaultCooldown = time.Minute

// Named 是故障转移列表中的一个目标。
type Named[T any] struct {
	Name   string
	Target T
}

// Options 是 New 的可选配置。
type Options struct {
	Cooldown time.Duration
	Logger   *slog.Logger
}

// Config 描述一个故障转移器实例的错误前缀、日志字段和停止重试条件。
type Config[T, M any] struct {
	Component    string // 日志组件名和错误前缀，例如 "mail" 或 "sms"
	TargetNoun   string // panic 信息中的目标名词，例如 "mailer" 或 "sender"
	FallbackMsg  string // 使用备用目标成功发送时的 Warn 日志消息
	RecoveredMsg string // 主目标恢复成功发送时的 Info 日志消息
	RecoveredKey string // 恢复日志中记录目标名称的字段名
	Send         func(ctx context.Context, target T, msg M) error
	Stop         func(ctx context.Context, err error) bool
}

// Runner 按顺序尝试多个目标，失败的目标冷却一段时间后再试。
type Runner[T, M any] struct {
	cfg       Config[T, M]
	items     []Named[T]
	cooldown  time.Duration
	logger    *slog.Logger
	mu        sync.Mutex
	downUntil []time.Time
}

// New 创建 Runner；items 为空、名称为空或重复、Target 为 nil 时 panic。
func New[T, M any](items []Named[T], opts Options, cfg Config[T, M]) *Runner[T, M] {
	if len(items) == 0 {
		panic(cfg.Component + ": failover needs at least one " + cfg.TargetNoun)
	}
	seen := make(map[string]bool, len(items))
	for _, it := range items {
		switch {
		case it.Name == "":
			panic(cfg.Component + ": failover " + cfg.TargetNoun + " name is required")
		case any(it.Target) == nil:
			panic(cfg.Component + ": failover " + cfg.TargetNoun + " " + it.Name + " is nil")
		case seen[it.Name]:
			panic(cfg.Component + ": duplicate failover " + cfg.TargetNoun + " " + it.Name)
		}
		seen[it.Name] = true
	}
	cooldown := opts.Cooldown
	if cooldown <= 0 {
		cooldown = DefaultCooldown
	}
	return &Runner[T, M]{
		cfg:       cfg,
		items:     append([]Named[T](nil), items...),
		cooldown:  cooldown,
		logger:    logging.Or(opts.Logger).With(logging.AttrComponent, cfg.Component),
		downUntil: make([]time.Time, len(items)),
	}
}

// Send 依次尝试各个目标发送 msg，第一个成功时返回；遇到 Stop 返回 true 的错误时立即停止。
func (r *Runner[T, M]) Send(ctx context.Context, msg M) error {
	var errs []error
	var failed []string
	for _, i := range r.order() {
		it := r.items[i]
		err := r.cfg.Send(ctx, it.Target, msg)
		if err == nil {
			r.succeeded(ctx, i, failed, errs)
			return nil
		}
		errs = append(errs, errors.Wrapf(err, "%s: %s", r.cfg.Component, it.Name))
		if r.cfg.Stop(ctx, err) {
			break
		}
		failed = append(failed, it.Name)
		r.mu.Lock()
		r.downUntil[i] = time.Now().Add(r.cooldown)
		r.mu.Unlock()
	}
	return errors.Join(errs...)
}

// order 返回本次尝试的下标顺序：按配置顺序，冷却中的目标排到最后。
func (r *Runner[T, M]) order() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	order := make([]int, 0, len(r.items))
	var cooling []int
	for i := range r.items {
		if now.Before(r.downUntil[i]) {
			cooling = append(cooling, i)
		} else {
			order = append(order, i)
		}
	}
	return append(order, cooling...)
}

// succeeded 记录第 i 个目标成功发送：此前失败过时记录恢复；前面有目标失败时记录降级切换。
func (r *Runner[T, M]) succeeded(ctx context.Context, i int, failed []string, errs []error) {
	r.mu.Lock()
	recovered := !r.downUntil[i].IsZero()
	r.downUntil[i] = time.Time{}
	r.mu.Unlock()
	name := r.items[i].Name
	if len(failed) > 0 {
		r.logger.WarnContext(ctx, r.cfg.FallbackMsg, "sent_by", name, "failed", failed, "error", errors.Join(errs...))
	}
	if recovered {
		r.logger.InfoContext(ctx, r.cfg.RecoveredMsg, r.cfg.RecoveredKey, name)
	}
}
