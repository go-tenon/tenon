package chat_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"github.com/go-chi/chi/v5"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"

	"github.com/go-tenon/tenon/v2/ai/chat"
	"github.com/go-tenon/tenon/v2/ai/chat/chattest"
	"github.com/go-tenon/tenon/v2/httpx/rest"
)

type chatInput struct {
	Body chat.UIRequest
}

type resumeInput struct {
	ID string `path:"id"`
}

type steerInput struct {
	ID   string `path:"id"`
	Body struct {
		Text string `json:"text"`
	}
}

// chatServer 按 useChat 的约定注册 POST /chat 和 GET /chat/{id}/stream，以及插话接口 POST /chat/{id}/steer。
func chatServer(t *testing.T, rs *chat.Runs) string {
	t.Helper()
	api := rest.New(chi.NewRouter(), rest.Options{})
	post := huma.Operation{OperationID: "chat", Method: http.MethodPost, Path: "/chat"}
	rest.Public()(&post)
	rest.RegisterSSE(api, post, chat.UIEvents, func(ctx context.Context, in *chatInput) (*huma.StreamResponse, error) {
		run, err := rs.Submit(ctx, "u1", in.Body)
		if err != nil {
			return nil, err
		}
		return chat.UIStream(run), nil
	})
	get := huma.Operation{OperationID: "chat-resume", Method: http.MethodGet, Path: "/chat/{id}/stream"}
	rest.Public()(&get)
	rest.RegisterSSE(api, get, chat.UIEvents, func(ctx context.Context, in *resumeInput) (*huma.StreamResponse, error) {
		run, err := rs.Get(ctx, "u1", in.ID)
		if err != nil {
			return nil, err
		}
		return chat.UIResume(run), nil
	})
	steer := huma.Operation{OperationID: "chat-steer", Method: http.MethodPost, Path: "/chat/{id}/steer"}
	rest.Public()(&steer)
	rest.Register(api, steer, func(ctx context.Context, in *steerInput) (*struct{}, error) {
		return nil, rs.Steer(ctx, "u1", in.ID, model.NewUserMessage(in.Body.Text))
	})
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)
	return srv.URL
}

// chunks 读出 UI 消息流，返回各片段的摘要，例如 "text-delta:你好"。
func chunks(t *testing.T, resp *http.Response) []string {
	t.Helper()
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("x-vercel-ai-ui-message-stream") != "v1" {
		t.Fatalf("status %d, headers %v", resp.StatusCode, resp.Header)
	}
	var out []string
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		if data == "[DONE]" {
			return append(out, "[DONE]")
		}
		var c map[string]any
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			t.Fatalf("bad chunk %q: %v", data, err)
		}
		s := c["type"].(string)
		for _, k := range []string{"delta", "toolName", "toolCallId", "finishReason"} {
			if v, ok := c[k]; ok && (k != "toolCallId" || !strings.HasPrefix(s, "tool-input")) {
				s += ":" + v.(string)
			}
		}
		if data, ok := c["data"].(map[string]any); ok {
			s += ":" + data["text"].(string)
		}
		out = append(out, s)
	}
	t.Fatalf("stream ended without [DONE]: %q", out)
	return nil
}

func postChat(t *testing.T, url string, body any) *http.Response {
	t.Helper()
	b, _ := json.Marshal(body)
	resp, err := http.Post(url+"/chat", "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// postSteer 调用插话接口，返回状态码和错误码。
func postSteer(t *testing.T, url, id, text string) (int, string) {
	t.Helper()
	b, _ := json.Marshal(map[string]string{"text": text})
	resp, err := http.Post(url+"/chat/"+id+"/steer", "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var problem struct {
		Code string `json:"code"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&problem)
	return resp.StatusCode, problem.Code
}

func userMessage(text string) map[string]any {
	return map[string]any{"id": "m1", "role": "user", "parts": []any{map[string]any{"type": "text", "text": text}}}
}

func TestUIStreamWithApproval(t *testing.T) {
	t.Parallel()
	m := chattest.NewModel(
		chattest.Reply{Reasoning: "先查", Text: "好的", Calls: []chattest.Call{
			{ID: "g1", Name: "get_order", Args: orderArgs{"C3"}},
			{ID: "r1", Name: "refund_order", Args: orderArgs{"A1"}},
		}},
		chattest.Text("已退款"),
	)
	var refunded refunds
	refund := refunded.tool()
	rs := newRuns(t, m, []tool.Tool{refund, getOrder(0)}, chat.RequireApproval(refund))
	url := chatServer(t, rs)

	// useChat 只发送最后一条消息（prepareSendMessagesRequest）。
	got := chunks(t, postChat(t, url, map[string]any{"id": "c1", "message": userMessage("退款 A1")}))
	want := []string{
		"start", "start-step",
		"reasoning-start", "reasoning-delta:先查", "reasoning-end",
		"text-start", "text-delta:好的", "text-end",
		"tool-input-available:get_order", "tool-input-available:refund_order",
		"tool-output-available:g1",
		"tool-approval-request:r1",
		"finish-step", "finish:tool-calls", "[DONE]",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got  %q\nwant %q", got, want)
	}

	// 页面重新打开时的历史：退款等待审批。
	history, err := rs.UIMessages(context.Background(), "u1", "c1")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(history)
	for _, s := range []string{`"role":"user"`, `"type":"tool-refund_order","state":"approval-requested","toolCallId":"r1"`, `"approval":{"id":"r1"}`, `"type":"tool-get_order","state":"output-available","toolCallId":"g1"`, `"type":"reasoning","text":"先查"`} {
		if !strings.Contains(string(b), s) {
			t.Fatalf("history lacks %s: %s", s, b)
		}
	}

	// useChat 按默认设置发送全部消息，最后一条是带审批结果的助手消息。
	var approved map[string]any
	_ = json.Unmarshal(b, &[]any{nil, &approved})
	for _, p := range approved["parts"].([]any) {
		part := p.(map[string]any)
		if part["toolCallId"] == "r1" {
			part["state"] = "approval-responded"
			part["approval"] = map[string]any{"id": "r1", "approved": true}
		}
	}
	got = chunks(t, postChat(t, url, map[string]any{"id": "c1", "messages": []any{userMessage("退款 A1"), approved}, "trigger": "submit-message"}))
	want = []string{"start", "tool-output-available:r1", "start-step", "text-start", "text-delta:已退款", "text-end", "finish-step", "finish:stop", "[DONE]"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("after approval got %q", got)
	}
	if len(refunded.done) != 1 {
		t.Fatalf("refunded %v", refunded.done)
	}
}

func TestUIStreamRejectAndSteer(t *testing.T) {
	t.Parallel()
	m := chattest.NewModel(
		chattest.Calls(chattest.Call{ID: "g1", Name: "get_order", Args: orderArgs{"A1"}}),
		chattest.Calls(chattest.Call{ID: "r1", Name: "refund_order", Args: orderArgs{"A1"}}),
		chattest.Text("好的，不退了"),
	)
	var refunded refunds
	refund := refunded.tool()
	rs := newRuns(t, m, []tool.Tool{refund, getOrder(300 * time.Millisecond)}, chat.RequireApproval(refund))
	url := chatServer(t, rs)

	resp := postChat(t, url, map[string]any{"id": "c1", "message": userMessage("查 A1")})
	time.Sleep(100 * time.Millisecond)
	if status, code := postSteer(t, url, "c1", "顺便退款"); status != http.StatusNoContent {
		t.Fatalf("steer: %d %s", status, code)
	}
	got := chunks(t, resp)
	want := []string{
		"start", "start-step", "tool-input-available:get_order", "tool-output-available:g1",
		"finish-step", "data-steering:顺便退款",
		"start-step", "tool-input-available:refund_order", "tool-approval-request:r1",
		"finish-step", "finish:tool-calls", "[DONE]",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got  %q\nwant %q", got, want)
	}

	reject := map[string]any{"id": "a1", "role": "assistant", "parts": []any{map[string]any{
		"type": "tool-refund_order", "toolCallId": "r1", "state": "approval-responded", "input": map[string]any{"order_id": "A1"},
		"approval": map[string]any{"id": "r1", "approved": false, "reason": "不需要"},
	}}}
	got = chunks(t, postChat(t, url, map[string]any{"id": "c1", "message": reject}))
	if strings.Join(got[:2], "|") != "start|tool-output-denied:r1" || len(refunded.done) != 0 {
		t.Fatalf("after reject got %q, refunded %v", got, refunded.done)
	}

	// 回答已经结束：插话得到 409 ai.finished，前端改为发送新消息。
	if status, code := postSteer(t, url, "c1", "太晚了"); status != http.StatusConflict || code != "ai.finished" {
		t.Fatalf("steer after finish: %d %q", status, code)
	}
	if status, code := postSteer(t, url, "c9", "没有这个对话"); status != http.StatusConflict || code != "ai.finished" {
		t.Fatalf("steer without run: %d %q", status, code)
	}

	history, _ := rs.UIMessages(context.Background(), "u1", "c1")
	b, _ := json.Marshal(history)
	for _, s := range []string{`"type":"data-steering","id":`, `"data":{"text":"顺便退款"}`, `"state":"output-denied"`, `"approval":{"id":"r1","approved":false,"reason":"不需要"}`} {
		if !strings.Contains(string(b), s) {
			t.Fatalf("history lacks %s: %s", s, b)
		}
	}
	if n := strings.Count(string(b), `"role":"assistant"`); n != 1 {
		t.Fatalf("steering should stay inside one assistant message, got %d: %s", n, b)
	}
}

func TestUIResume(t *testing.T) {
	t.Parallel()
	m := chattest.NewModel(chattest.Reply{Text: "慢 回答", Delay: 300 * time.Millisecond})
	rs := newRuns(t, m, nil)
	url := chatServer(t, rs)

	resp, err := http.Get(url + "/chat/c1/stream")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("no run: status %d", resp.StatusCode)
	}

	first := postChat(t, url, map[string]any{"id": "c1", "message": userMessage("hi")})
	first.Body.Close() // 断线
	resp, err = http.Get(url + "/chat/c1/stream")
	if err != nil {
		t.Fatal(err)
	}
	// 续传从头重放整次运行。
	if got := strings.Join(chunks(t, resp), "|"); got != "start|start-step|text-start|text-delta:慢 |text-delta:回答|text-end|finish-step|finish:stop|[DONE]" {
		t.Fatalf("resumed %s", got)
	}
	resp, _ = http.Get(url + "/chat/c1/stream")
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("finished run: status %d", resp.StatusCode)
	}
}

func TestSubmitRejectsBadRequests(t *testing.T) {
	t.Parallel()
	rs := newRuns(t, chattest.NewModel(), nil)
	url := chatServer(t, rs)
	for _, body := range []any{
		map[string]any{"id": "c1"},
		map[string]any{"id": "c1", "message": userMessage("")},
		map[string]any{"id": "c1", "message": map[string]any{"id": "a", "role": "assistant", "parts": []any{}}},
	} {
		resp := postChat(t, url, body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnprocessableEntity {
			t.Errorf("body %v: status %d", body, resp.StatusCode)
		}
	}
}

func TestSubmitWithFiles(t *testing.T) {
	t.Parallel()
	m := chattest.NewModel(chattest.Text("是一只猫"), chattest.Text("收到"))
	rs := newRuns(t, m, nil)
	url := chatServer(t, rs)

	png := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("PNG"))
	pdf := "data:application/pdf;base64," + base64.StdEncoding.EncodeToString([]byte("%PDF"))
	msg := map[string]any{"id": "m1", "role": "user", "parts": []any{
		map[string]any{"type": "text", "text": "这是什么？"},
		map[string]any{"type": "file", "mediaType": "image/png", "filename": "cat.png", "url": png},
		map[string]any{"type": "file", "mediaType": "application/pdf", "filename": "a.pdf", "url": pdf},
		map[string]any{"type": "file", "mediaType": "image/jpeg", "url": "https://example.com/b.jpg"},
		map[string]any{"type": "file", "mediaType": "audio/mpeg", "url": "data:audio/mpeg;base64," + base64.StdEncoding.EncodeToString([]byte("ID3"))},
	}}
	chunks(t, postChat(t, url, map[string]any{"id": "c1", "message": msg}))

	reqs := m.LastRequest()
	got := reqs[len(reqs)-1]
	// trpc-agent-go 在请求模型前加上一段列出附件的文字，这里只看文件。
	var files []model.ContentPart
	for _, p := range got.ContentParts {
		if p.Type != model.ContentTypeText {
			files = append(files, p)
		}
	}
	if got.Content != "这是什么？" || len(files) != 4 {
		t.Fatalf("model got %+v", got)
	}
	img, file, link, audio := files[0], files[1], files[2], files[3]
	if img.Type != model.ContentTypeImage || string(img.Image.Data) != "PNG" || img.Image.Format != "image/png" {
		t.Errorf("image %+v", img.Image)
	}
	if file.Type != model.ContentTypeFile || string(file.File.Data) != "%PDF" || file.File.Name != "a.pdf" || file.File.MimeType != "application/pdf" {
		t.Errorf("file %+v", file.File)
	}
	if link.Type != model.ContentTypeImage || link.Image.URL != "https://example.com/b.jpg" || len(link.Image.Data) != 0 {
		t.Errorf("link %+v", link.Image)
	}
	if audio.Type != model.ContentTypeAudio || audio.Audio.Format != "mp3" || string(audio.Audio.Data) != "ID3" {
		t.Errorf("audio %+v", audio.Audio)
	}

	// 只发文件、不带文字也可以。
	only := map[string]any{"id": "m2", "role": "user", "parts": []any{map[string]any{"type": "file", "mediaType": "image/png", "url": png}}}
	chunks(t, postChat(t, url, map[string]any{"id": "c1", "message": only}))

	history, err := rs.UIMessages(context.Background(), "u1", "c1")
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 4 {
		t.Fatalf("history %+v", history)
	}
	want := []chat.UIPart{
		{Type: "text", Text: "这是什么？"},
		{Type: "file", MediaType: "image/png", URL: png},
		{Type: "file", MediaType: "application/pdf", Filename: "a.pdf", URL: pdf},
		{Type: "file", MediaType: "image/jpeg", URL: "https://example.com/b.jpg"},
		{Type: "file", MediaType: "audio/mpeg", URL: "data:audio/mpeg;base64," + base64.StdEncoding.EncodeToString([]byte("ID3"))},
	}
	if !reflect.DeepEqual(history[0].Parts, want) {
		t.Errorf("history parts\ngot  %+v\nwant %+v", history[0].Parts, want)
	}
	if want := []chat.UIPart{{Type: "file", MediaType: "image/png", URL: png}}; !reflect.DeepEqual(history[2].Parts, want) {
		t.Errorf("file-only history %+v", history[2].Parts)
	}
}

func TestSubmitRejectsBadFiles(t *testing.T) {
	t.Parallel()
	rs := newRuns(t, chattest.NewModel(), nil)
	url := chatServer(t, rs)
	for _, part := range []map[string]any{
		{"type": "file", "mediaType": "image/png", "url": "blob:http://localhost/1"},
		{"type": "file", "mediaType": "image/png", "url": "data:image/png;base64,***"},
		{"type": "file", "url": "https://example.com/x"},
	} {
		msg := map[string]any{"id": "m1", "role": "user", "parts": []any{part}}
		resp := postChat(t, url, map[string]any{"id": "c1", "message": msg})
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnprocessableEntity {
			t.Errorf("part %v: status %d", part, resp.StatusCode)
		}
	}
}
