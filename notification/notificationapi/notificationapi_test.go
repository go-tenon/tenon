package notificationapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/go-tenon/tenon/v2/broadcast"
	"github.com/go-tenon/tenon/v2/broadcast/broadcasttest"
	"github.com/go-tenon/tenon/v2/database"
	"github.com/go-tenon/tenon/v2/database/dbtest"
	"github.com/go-tenon/tenon/v2/httpx/rest"
	"github.com/go-tenon/tenon/v2/identity"
	"github.com/go-tenon/tenon/v2/notification"
	"github.com/go-tenon/tenon/v2/notification/notificationapi"
)

func TestNotificationAPIListReadAndBroadcast(t *testing.T) {
	t.Parallel()
	db := dbtest.Open(t, notification.Migrations())
	hub := broadcast.New(broadcasttest.NewBackend())
	t.Cleanup(func() { _ = hub.Close() })

	alice := identity.Subject{ID: "a1", Type: "admin"}
	me := notification.RecipientOf(alice)
	if got := notificationapi.Topic(me); got != "inbox:platform:admin:a1" {
		t.Fatalf("Topic = %q", got)
	}
	if got := notificationapi.Topic(notification.Recipient{Tenant: "platform", Ref: me.Ref}); got == "inbox:platform:admin:a1" {
		t.Fatalf("tenant \"platform\" collided with platform scope topic %q", got)
	}

	sub := hub.Subscribe(notificationapi.Topic(me))
	defer sub.Close()

	var sent []notification.Notification
	err := database.RunInTx(context.Background(), db, nil, func(ctx context.Context, tx database.Tx) error {
		var err error
		sent, err = notificationapi.Send(ctx, tx, hub, notification.Notification{
			Event: "ticket.assigned",
			Data:  map[string]any{"href": "/tickets/1", "id": "1"},
		}, me)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 {
		t.Fatalf("sent = %d", len(sent))
	}
	// 提交后已触发广播
	broadcasttest.Receive(t, sub)

	r := chi.NewRouter()
	api := rest.New(r, rest.Options{
		Accounts: identity.Accounts{"admin": nil},
		Validate: func(context.Context, string) (identity.Subject, error) { return alice, nil },
	})
	notificationapi.Register(api, api.RequireToken(), db, hub, notificationapi.Options{
		Format: func(_ context.Context, n notification.Notification) (string, string, string) {
			return "Assigned", "Body", n.Data["href"].(string)
		},
	})

	req := httptest.NewRequest(http.MethodGet, "/notifications", nil)
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", rec.Code, rec.Body.String())
	}
	var listed notificationapi.ListOutput
	if err := json.Unmarshal(rec.Body.Bytes(), &listed.Body); err != nil {
		t.Fatal(err)
	}
	if len(listed.Body.Items) != 1 || listed.Body.Items[0].Title != "Assigned" || listed.Body.Items[0].Read {
		t.Fatalf("unexpected items: %+v", listed.Body.Items)
	}

	var buf bytes.Buffer
	_ = json.NewEncoder(&buf).Encode(map[string]any{"ids": []string{sent[0].ID.String()}})
	req = httptest.NewRequest(http.MethodPost, "/notifications/read", &buf)
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("read status=%d body=%s", rec.Code, rec.Body.String())
	}

	n, err := notification.UnreadCount(context.Background(), db, me)
	if err != nil || n != 0 {
		t.Fatalf("unread=%d err=%v, want 0", n, err)
	}

	// 非法游标返回 422。
	req = httptest.NewRequest(http.MethodGet, "/notifications?before=not-a-uuid", nil)
	req.Header.Set("Authorization", "Bearer tok")
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid before status=%d, want 422 (body=%s)", rec.Code, rec.Body.String())
	}

	// 默认格式化器过滤 // 与 /\ 前缀，防止开放重定向。
	rDefault := chi.NewRouter()
	apiDefault := rest.New(rDefault, rest.Options{
		Accounts: identity.Accounts{"admin": nil},
		Validate: func(context.Context, string) (identity.Subject, error) { return alice, nil },
	})
	notificationapi.Register(apiDefault, apiDefault.RequireToken(), db, hub)
	if _, err := notification.Send(context.Background(), db, notification.Notification{
		Event: "open.redirect.1",
		Data:  map[string]any{"href": "//evil.example/path"},
	}, me); err != nil {
		t.Fatal(err)
	}
	if _, err := notification.Send(context.Background(), db, notification.Notification{
		Event: "open.redirect.2",
		Data:  map[string]any{"href": `/\evil.example/path`},
	}, me); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodGet, "/notifications", nil)
	req.Header.Set("Authorization", "Bearer tok")
	rec = httptest.NewRecorder()
	rDefault.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("default list status=%d body=%s", rec.Code, rec.Body.String())
	}
	var defaultOut notificationapi.ListOutput
	if err := json.Unmarshal(rec.Body.Bytes(), &defaultOut.Body); err != nil {
		t.Fatal(err)
	}
	for _, it := range defaultOut.Body.Items {
		if it.Href == "//evil.example/path" || it.Href == `/\evil.example/path` {
			t.Fatalf("unsafe href was not stripped: %+v", it)
		}
	}
}
