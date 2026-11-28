package exports

import (
	"context"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"

	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/httpx"
	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/operation"
)

// BroadcastSaved 返回保存进度回调，在每次导出进度事务提交后向 operation.Topic(exp.ID) 广播刷新信号。
// hub 为 nil 时返回 nil。
func BroadcastSaved(hub *broadcast.Hub) func(context.Context, database.Tx, *Export) error {
	if hub == nil {
		return nil
	}
	return func(_ context.Context, tx database.Tx, exp *Export) error {
		topic := operation.Topic(exp.ID)
		tx.AfterCommit(func(ctx context.Context) error {
			return hub.Publish(ctx, topic, nil)
		})
		return nil
	}
}

// ProgressOptions 配置 ProgressSSE 的行为。
type ProgressOptions struct {
	Format func(context.Context, *Export) Progress // 可选：格式化进度并补充私有盘下载地址；为空时调用 exp.Progress(ctx)
}

// ProgressSSE 为发起人 owner 返回导出 id 的进度事件流（事件名 progress），先检查权限与存在性，
// 随后订阅 hub 实时推送每次进度更新直到导出结束。
func (s *Service) ProgressSSE(ctx context.Context, hub *broadcast.Hub, owner identity.Subject, id uuid.UUID, opts ...ProgressOptions) (*huma.StreamResponse, error) {
	if _, err := s.Get(database.Primary(ctx), owner, id); err != nil {
		return nil, err
	}
	var format func(context.Context, *Export) Progress
	if len(opts) > 0 && opts[0].Format != nil {
		format = opts[0].Format
	}
	return rest.SSE(func(stream *httpx.Stream) error {
		var events *broadcast.Subscription
		if hub != nil {
			events = hub.Subscribe(operation.Topic(id))
			defer events.Close()
		}
		for {
			exp, err := s.Get(database.Primary(stream.Context()), owner, id)
			if err != nil {
				return err
			}
			var p Progress
			if format != nil {
				p = format(stream.Context(), exp)
			} else {
				p = exp.Progress(stream.Context())
			}
			if err := stream.SendJSON(httpx.Event{Name: "progress"}, p); err != nil || exp.Finished() {
				return nil
			}
			if events == nil {
				return nil
			}
			select {
			case <-stream.Done():
				return nil
			case _, ok := <-events.C():
				if !ok {
					return nil
				}
			}
		}
	}), nil
}
