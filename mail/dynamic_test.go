package mail_test

import (
	"context"
	"errors"
	"testing"

	"github.com/go-tenon/tenon/v2/mail"
	"github.com/go-tenon/tenon/v2/mail/mailtest"
)

func TestDynamicMailer(t *testing.T) {
	t.Parallel()
	rec1 := mailtest.New()
	rec2 := mailtest.New()
	current := rec1

	m := mail.NewDynamic(func(context.Context) (mail.Mailer, error) {
		return current, nil
	})
	msg := mail.Message{
		To:      []mail.Address{{Email: "u@example.com"}},
		Subject: "hello",
		Text:    "world",
	}
	if err := m.Send(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	if len(rec1.Sent()) != 1 || len(rec2.Sent()) != 0 {
		t.Fatalf("rec1=%d rec2=%d", len(rec1.Sent()), len(rec2.Sent()))
	}

	// 运行时热切换发送器
	current = rec2
	if err := m.Send(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	if len(rec1.Sent()) != 1 || len(rec2.Sent()) != 1 {
		t.Fatalf("after switch rec1=%d rec2=%d", len(rec1.Sent()), len(rec2.Sent()))
	}

	// 加载返回错误时透传
	boom := errors.New("load failed")
	mErr := mail.NewDynamic(func(context.Context) (mail.Mailer, error) {
		return nil, boom
	})
	if err := mErr.Send(context.Background(), msg); !errors.Is(err, boom) {
		t.Fatalf("err=%v, want boom", err)
	}
}
