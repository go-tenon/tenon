package sms

import (
	"context"
	"log/slog"
	"time"

	"github.com/cockroachdb/errors"

	"github.com/go-tenon/tenon/v2/internal/failover"
)

// DefaultCooldown 是 FailoverOptions.Cooldown 不大于 0 时，一个服务商失败后被排到最后的时长。
const DefaultCooldown = failover.DefaultCooldown

// Named 是 Failover 中的一个服务商，Name 出现在日志和错误中，例如 aliyun、tencent。
type Named struct {
	Name   string
	Sender Sender
}

// FailoverOptions 是 Failover 的选项，零值可用。
type FailoverOptions struct {
	Cooldown time.Duration // 一个服务商失败后被排到最后的时长：这段时间内的短信直接从下一个开始。过后重新按顺序尝试，它恢复了就继续使用。不大于 0 时为 DefaultCooldown。
	Logger   *slog.Logger  // 记录换用后面的服务商和服务商恢复，nil 表示 slog.Default()。
}

// Failover 返回依次尝试 senders 的 Sender：前一个发送失败时换下一个，第一个成功的为准，全部失败时返回合并的错误。
// 用于验证码这类同步发送、用户在等的短信：一个服务商故障、余额不足或签名模板出问题时，短信仍然能经另一家发出。
// 每个服务商都要配置好同名的模板。
//
// 以下情况直接返回错误：短信不合法（ErrInvalid）；服务商拒绝这个号码（ErrRejected），换哪家都发不到；
// 触发了服务商对这个号码的频率限制（ErrLimited），换一家发会绕过防刷保护；ctx 已经取消或超时。
// 失败的服务商在 Cooldown 内排到最后，其他的也都失败时仍然会尝试它。状态只在本进程中。
//
// 换用后面的服务商时，前一个可能其实已经发出（例如响应超时），用户会收到两条。
// senders 为空、名称为空或重复、Sender 为 nil 时 panic。
func Failover(senders []Named, opts FailoverOptions) Sender {
	items := make([]failover.Named[Sender], len(senders))
	for i, s := range senders {
		items[i] = failover.Named[Sender]{Name: s.Name, Target: s.Sender}
	}
	return failoverSender{failover.New(items, failover.Options{
		Cooldown: opts.Cooldown,
		Logger:   opts.Logger,
	}, failover.Config[Sender, Message]{
		Component:    "sms",
		TargetNoun:   "sender",
		FallbackMsg:  "sms sent by a fallback sender",
		RecoveredMsg: "sms sender recovered",
		RecoveredKey: "sender",
		Send:         func(ctx context.Context, s Sender, msg Message) error { return s.Send(ctx, msg) },
		Stop:         final,
	})}
}

// failoverSender 适配 failover.Runner 到 Sender 接口。
type failoverSender struct {
	r *failover.Runner[Sender, Message]
}

// Send 依次用各个发送方发送 msg，第一个成功时返回；遇到与发送方无关的错误时停止。
func (f failoverSender) Send(ctx context.Context, msg Message) error {
	return f.r.Send(ctx, msg)
}

// final 报告 err 是否与服务商无关、换一家也是同样的结果（或者应当就此停止）。
func final(ctx context.Context, err error) bool {
	return errors.Is(err, ErrInvalid) || errors.Is(err, ErrRejected) || errors.Is(err, ErrLimited) || ctx.Err() != nil
}
