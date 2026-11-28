package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strconv"

	"github.com/danielgtaylor/huma/v2"
	"go.opentelemetry.io/otel/trace"

	"github.com/go-tenon/tenon/v2/errorx"
	"github.com/go-tenon/tenon/v2/i18n"
	"github.com/go-tenon/tenon/v2/logging"
)

// ErrorDetail 返回面向用户的错误描述：业务错误用 i18n.ErrorMessage 的译文，没有译文时，
// 以及其他错误，一律返回 StatusOf(err) 的状态描述，内部错误信息只留在日志中。
//
// 业务错误码会写入访问日志的 code 字段；有 Locale 但当前语言缺少译文时另外标记 untranslated。
func ErrorDetail(ctx context.Context, err error) string {
	if code := errorx.CodeOf(err); code != "" {
		AddAccessLogAttrs(ctx, slog.String("code", code))
	}
	msg, missing := i18n.ErrorMessage(ctx, err)
	if missing {
		AddAccessLogAttrs(ctx, slog.Bool("untranslated", true))
	}
	if msg == "" {
		return http.StatusText(StatusOf(err))
	}
	return msg
}

type problemDetailField struct {
	huma.ErrorDetail
	Code string `json:"code,omitempty"`
}

type problemResponse struct {
	huma.ErrorModel
	Code   string                `json:"code,omitempty"`
	Params map[string]any        `json:"params,omitempty"`
	Errors []*problemDetailField `json:"errors,omitempty"`
}

// WriteError 在 Huma 之外写出错误响应：
//   - 业务错误（带 errorx 错误码）按请求语言翻译为本地化 Problem Details，携带 code、params、字段 errors 与 Retry-After；
//   - huma.StatusError 保留状态码、响应头与详情；
//   - 其他未识别错误记录日志与链路后返回通用 500。
func WriteError(w http.ResponseWriter, r *http.Request, err error) {
	if err == nil {
		return
	}
	ctx := r.Context()
	if code := errorx.CodeOf(err); code != "" {
		status := StatusOf(err)
		detail := ErrorDetail(ctx, err)
		body := problemResponse{
			ErrorModel: huma.ErrorModel{Status: status, Title: http.StatusText(status), Detail: detail},
			Code:       code,
		}
		if params := errorx.PublicOf(err); len(params) > 0 {
			if _, jerr := json.Marshal(params); jerr != nil {
				componentLogger(nil).WarnContext(ctx, "public error params are not JSON-serializable; omitted from response", "code", code)
			} else {
				body.Params = params
			}
		}
		if f := errorx.FieldOf(err); f != "" {
			body.Errors = []*problemDetailField{{ErrorDetail: huma.ErrorDetail{Message: detail, Location: "body." + f}, Code: code}}
		}
		if d := errorx.RetryAfterOf(err); d > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(d.Seconds()))))
		}
		if status >= 500 {
			componentLogger(nil).ErrorContext(ctx, "request failed", "error", err)
			logging.RecordError(trace.SpanFromContext(ctx), err)
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
		return
	}
	var se huma.StatusError
	if errors.As(err, &se) {
		if he, ok := se.(huma.HeadersError); ok {
			for k, vals := range he.GetHeaders() {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
		}
		ct := "application/problem+json"
		if cf, ok := se.(huma.ContentTypeFilter); ok {
			ct = cf.ContentType("application/json")
		}
		if se.GetStatus() >= 500 {
			componentLogger(nil).ErrorContext(ctx, "request failed", "error", err)
			logging.RecordError(trace.SpanFromContext(ctx), err)
		}
		w.Header().Set("Content-Type", ct)
		w.WriteHeader(se.GetStatus())
		_ = json.NewEncoder(w).Encode(se)
		return
	}
	componentLogger(nil).ErrorContext(ctx, "request failed", "error", err)
	logging.RecordError(trace.SpanFromContext(ctx), err)
	WriteProblem(w, http.StatusInternalServerError, "unexpected error occurred")
}
