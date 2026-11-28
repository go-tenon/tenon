package mail

import (
	"context"

	"github.com/cockroachdb/errors"
)

// DynamicMailer 在每次发送时经 load 动态获取最新的 Mailer 实例，适用于运行时修改邮件服务配置无需重启进程的场景。
type DynamicMailer struct {
	load func(context.Context) (Mailer, error)
}

// NewDynamic 返回一个按每次发送动态解析底层 Mailer 的发送器；load 为 nil 时 panic。
func NewDynamic(load func(context.Context) (Mailer, error)) *DynamicMailer {
	if load == nil {
		panic("mail: nil dynamic mailer loader")
	}
	return &DynamicMailer{load: load}
}

// Send 获取当前最新的 Mailer 并发送 msg。
func (m *DynamicMailer) Send(ctx context.Context, msg Message) error {
	sender, err := m.load(ctx)
	if err != nil {
		return err
	}
	if sender == nil {
		return errors.New("mail: dynamic loader returned nil mailer")
	}
	return sender.Send(ctx, msg)
}
