package mail

import (
	"context"
	"log/slog"
	"time"

	"github.com/cockroachdb/errors"

	"github.com/go-tenon/tenon/v2/internal/failover"
)

// DefaultCooldown 是 FailoverOptions.Cooldown 不大于 0 时，一个发送器失败后被排到最后的时长。
const DefaultCooldown = failover.DefaultCooldown

// Named 是 Failover 中的一个发送器，Name 出现在日志和错误中，例如 resend、ses。
type Named struct {
	Name   string
	Mailer Mailer
}

// FailoverOptions 是 Failover 的选项，零值可用。
type FailoverOptions struct {
	Cooldown time.Duration // 一个发送器失败后被排到最后的时长：这段时间内的邮件直接从下一个发送器开始。过后重新按顺序尝试，它恢复了就继续使用。不大于 0 时为 DefaultCooldown。
	Logger   *slog.Logger  // 记录换用后面的发送器和发送器恢复，nil 表示 slog.Default()。
}

// Failover 返回依次尝试 mailers 的 Mailer：前一个发送失败时换下一个，第一个成功的为准，全部失败时返回合并的错误。
// 用于验证码这类同步发送、有人在等的邮件：主要的服务故障、限流或额度用完时，邮件仍然能经备用的服务发出。
//
// 邮件本身不合法（ErrInvalid）或 ctx 已经取消、超时时直接返回错误。
// 失败的发送器在 Cooldown 内排到最后，这期间先用其他发送器；其他的也都失败时仍然会尝试它。
// 状态只在本进程中，用于省掉对已知故障的服务的等待。
//
// 换用后面的发送器时，前面的服务可能其实已经收下了邮件（例如响应超时），收件人会收到两封。
// 每个发送器使用自己配置的默认发件人，备用服务的发件域名同样需要配置 SPF 和 DKIM。
//
// mailers 为空、名称为空或重复、Mailer 为 nil 时 panic。
func Failover(mailers []Named, opts FailoverOptions) Mailer {
	items := make([]failover.Named[Mailer], len(mailers))
	for i, m := range mailers {
		items[i] = failover.Named[Mailer]{Name: m.Name, Target: m.Mailer}
	}
	return failoverMailer{failover.New(items, failover.Options{
		Cooldown: opts.Cooldown,
		Logger:   opts.Logger,
	}, failover.Config[Mailer, Message]{
		Component:    "mail",
		TargetNoun:   "mailer",
		FallbackMsg:  "mail sent by a fallback mailer",
		RecoveredMsg: "mailer recovered",
		RecoveredKey: "mailer",
		Send:         func(ctx context.Context, m Mailer, msg Message) error { return m.Send(ctx, msg) },
		Stop:         func(ctx context.Context, err error) bool { return errors.Is(err, ErrInvalid) || ctx.Err() != nil },
	})}
}

// failoverMailer 适配 failover.Runner 到 Mailer 接口。
type failoverMailer struct {
	r *failover.Runner[Mailer, Message]
}

// Send 依次用各个发送方发送 msg，第一个成功时返回；全部失败时返回每个发送方的错误。
func (f failoverMailer) Send(ctx context.Context, msg Message) error {
	return f.r.Send(ctx, msg)
}
