package chat_test

import (
	"context"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"

	"github.com/go-tenon/tenon/ai/chat"
	"github.com/go-tenon/tenon/ai/chat/chattest"
)

func TestRequireApprovalFuncPerConversation(t *testing.T) {
	t.Parallel()
	m1 := chattest.NewModel(
		chattest.Reply{Calls: []chattest.Call{{ID: "c1-call", Name: "refund_order", Args: orderArgs{"A1"}}}},
		chattest.Text("已退款"),
	)
	m2 := chattest.NewModel(
		chattest.Reply{Calls: []chattest.Call{{ID: "c2-call", Name: "refund_order", Args: orderArgs{"A2"}}}},
		chattest.Text("自动完成"),
	)
	var r1, r2 refunds
	e := &employees{agents: map[string]agent.Agent{
		"need-approve": employee("bot1", m1, r1.tool()),
		"auto-run":     employee("bot2", m2, r2.tool()),
	}}

	sessions := inmemory.NewSessionService()
	t.Cleanup(func() { _ = sessions.Close() })
	rs := chat.NewRuns("test", nil, sessions,
		chat.AgentFor(e.choose),
		chat.RequireApprovalFunc(func(_ context.Context, c chat.Conversation) ([]string, error) {
			if c.ID == "need-approve" {
				return []string{"refund_order"}, nil
			}
			return nil, nil
		}),
	)
	t.Cleanup(func() { _ = rs.Close() })
	ctx := context.Background()

	// 会话 need-approve 命中动态审批规则并拦截，审批后执行
	run1, err := rs.Start(ctx, "u1", "need-approve", model.NewUserMessage("退款 A1"))
	if err != nil {
		t.Fatal(err)
	}
	<-run1.Done()
	if len(r1.done) != 0 {
		t.Fatal("tool ran before approval")
	}
	ui, err := rs.UIMessages(ctx, "u1", "need-approve")
	if err != nil || len(ui) < 2 {
		t.Fatalf("ui=%+v err=%v", ui, err)
	}
	lastPart := ui[len(ui)-1].Parts[len(ui[len(ui)-1].Parts)-1]
	if lastPart.State != "approval-requested" {
		t.Fatalf("lastPart=%+v, want approval-requested", lastPart)
	}

	next, err := rs.Approve(ctx, "u1", "need-approve", "c1-call")
	if err != nil || next == nil {
		t.Fatalf("approve err=%v", err)
	}
	if got := answer(t, next); got != "已退款" || len(r1.done) != 1 {
		t.Fatalf("got=%q done=%v", got, r1.done)
	}

	// 会话 auto-run 不在动态审批名单中，直接执行完成
	run2, err := rs.Start(ctx, "u1", "auto-run", model.NewUserMessage("退款 A2"))
	if err != nil {
		t.Fatal(err)
	}
	if got := answer(t, run2); got != "自动完成" || len(r2.done) != 1 {
		t.Fatalf("auto-run got=%q done=%v", got, r2.done)
	}
}
