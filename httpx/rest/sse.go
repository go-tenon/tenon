package rest

import (
	"context"
	"log/slog"
	"reflect"
	"slices"
	"strings"

	"github.com/cockroachdb/errors"
	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"go.opentelemetry.io/otel/trace"

	"github.com/go-tenon/tenon/v2/httpx"
	"github.com/go-tenon/tenon/v2/logging"
)

// sseLoggerKey 在经 RegisterSSE 登记的端点上下文中传递 API 实例的日志器。
type sseLoggerKey struct{}

// RegisterSSE 登记一个以 text/event-stream 响应的端点。events 的键是事件名，值是该事件数据的类型，
// 用于生成 OpenAPI 文档。
//
// 处理器先完成检查和准备，出错时照常返回错误，客户端收到 Problem Details；
// 准备好后返回 SSE(fn)，fn 在连接上写出事件，脱离 httpx.Timeout 的超时限制。
func RegisterSSE[I any](api *API, op huma.Operation, events map[string]any, handler func(context.Context, *I) (*huma.StreamResponse, error)) {
	if api == nil {
		panic("rest: nil API")
	}
	addEventStream(api, &op, events)
	op.Middlewares = append(op.Middlewares, func(ctx huma.Context, next func(huma.Context)) {
		next(huma.WithContext(ctx, context.WithValue(ctx.Context(), sseLoggerKey{}, api.logger)))
	})
	types := make(map[string]reflect.Type, len(events))
	for name, v := range events {
		types[name] = derefType(reflect.TypeOf(v))
	}
	register(api, op, types, handler)
}

// SSE 返回一个 SSE 响应，fn 用 Stream.SendJSON 写出事件，连接管理见 httpx.SSE。
// 开始写事件之后，fn 返回的错误只记录日志。
func SSE(fn func(s *httpx.Stream) error) *huma.StreamResponse {
	return &huma.StreamResponse{Body: func(hctx huma.Context) {
		r, w := humachi.Unwrap(hctx)
		err := httpx.SSE(w, r, fn)
		if err != nil && !errors.Is(err, context.Canceled) {
			logger, _ := hctx.Context().Value(sseLoggerKey{}).(*slog.Logger)
			if logger == nil {
				logger = logging.Or(nil).With(logging.AttrComponent, "http")
			}
			logger.ErrorContext(hctx.Context(), "event stream failed", "error", err)
			logging.RecordError(trace.SpanFromContext(hctx.Context()), err)
		}
	}}
}

// addEventStream 按 Huma sse 包的格式在 200 响应中描述 text/event-stream。
func addEventStream(api *API, op *huma.Operation, events map[string]any) {
	if op.Responses == nil {
		op.Responses = map[string]*huma.Response{}
	}
	if op.Responses["200"] == nil {
		op.Responses["200"] = &huma.Response{Description: "Server-Sent Events"}
	}
	if op.Responses["200"].Content == nil {
		op.Responses["200"].Content = map[string]*huma.MediaType{}
	}
	registry := api.OpenAPI().Components.Schemas
	var schemas []*huma.Schema
	for name, v := range events {
		t := derefType(reflect.TypeOf(v))
		required := []string{"data"}
		if name != "" && name != "message" {
			// 默认的 message 事件省略 event 字段。
			required = append(required, "event")
		}
		schemas = append(schemas, &huma.Schema{
			Title: "Event " + name,
			Type:  huma.TypeObject,
			Properties: map[string]*huma.Schema{
				"id":    {Type: huma.TypeString, Description: "The event ID."},
				"event": {Type: huma.TypeString, Description: "The event name.", Extensions: map[string]any{"const": name}},
				"data":  registry.Schema(t, true, name),
			},
			Required: required,
		})
	}
	slices.SortFunc(schemas, func(a, b *huma.Schema) int { return strings.Compare(a.Title, b.Title) })
	op.Responses["200"].Content["text/event-stream"] = &huma.MediaType{Schema: &huma.Schema{
		Title:       "Server Sent Events",
		Description: "Each oneOf object represents one possible event, serialized as UTF-8 text according to the SSE specification.",
		Type:        huma.TypeArray,
		Items:       &huma.Schema{Extensions: map[string]any{"oneOf": schemas}},
	}}
}
