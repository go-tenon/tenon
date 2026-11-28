package opsmcp

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/redis/go-redis/v9"

	"github.com/go-tenon/tenon/v2/database/dbtest"
)

func TestDBRoleAuditReadOnly(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		audit dbRoleAudit
		want  bool
	}{
		{name: "superuser", audit: dbRoleAudit{Superuser: true, DefaultReadOnly: true, HasTableWritePriv: false}, want: false},
		{name: "default read only overrides table priv", audit: dbRoleAudit{DefaultReadOnly: true, HasTableWritePriv: true}, want: true},
		{name: "no write priv", audit: dbRoleAudit{DefaultReadOnly: false, HasTableWritePriv: false}, want: true},
		{name: "writable role", audit: dbRoleAudit{DefaultReadOnly: false, HasTableWritePriv: true}, want: false},
	}
	for _, tc := range cases {
		if got := tc.audit.ReadOnly(); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestHandleDBQueryAuditsRejectionsAndErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := dbtest.Open(t)
	var logs bytes.Buffer
	k := newKit(Options{
		DB:     db,
		Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	})

	if _, err := k.handleDBQuery(ctx, dbQueryArgs{SQL: "DELETE FROM nonexistent"}); err == nil {
		t.Fatal("expected rejected SQL error")
	}
	if _, err := k.handleDBQuery(ctx, dbQueryArgs{SQL: "SELECT * FROM missing_table_xyz"}); err == nil {
		t.Fatal("expected SQL execution error")
	}
	out := logs.String()
	if !strings.Contains(out, "status=rejected") || !strings.Contains(out, "status=error") {
		t.Fatalf("expected audit logs for rejected and errored queries, got:\n%s", out)
	}
}

func TestHandleRedisScanTruncatedAcrossMultipleRounds(t *testing.T) {
	t.Parallel()
	redisURL := os.Getenv("REDIS_TEST_URL")
	if redisURL == "" {
		t.Fatal("REDIS_TEST_URL is required")
	}
	ropts, err := redis.ParseURL(redisURL)
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(ropts)
	t.Cleanup(func() { _ = rdb.Close() })

	ctx := context.Background()
	prefix := "opsmcp:scan:" + t.Name() + ":"
	keys := make([]string, 0, 5)
	for i := range 5 {
		key := prefix + string(rune('a'+i))
		keys = append(keys, key)
		if err := rdb.Set(ctx, key, "v", 0).Err(); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = rdb.Del(context.Background(), keys...).Err() })

	k := newKit(Options{Redis: rdb, Logger: slog.New(slog.DiscardHandler)})
	res, err := k.handleRedisScan(ctx, redisScanArgs{Pattern: prefix + "*", Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Keys) != 2 || !res.Truncated {
		t.Fatalf("expected 2 keys and truncated=true, got len=%d truncated=%v", len(res.Keys), res.Truncated)
	}
}

func TestRedactQueuePayloadAndMetadata(t *testing.T) {
	t.Parallel()
	k := newKit(Options{MaxCellLen: 500})
	payload := []byte(`{"user":"alice","password":"secret-pw","nested":{"api_key":"sk-123","hash":"$argon2id$abc"}}`)
	gotPayload := k.redactPayload(payload)
	var decoded map[string]any
	if err := json.Unmarshal([]byte(gotPayload), &decoded); err != nil {
		t.Fatalf("decode redacted payload: %v (%s)", err, gotPayload)
	}
	nested := decoded["nested"].(map[string]any)
	if decoded["user"] != "alice" || decoded["password"] != redactedValue || nested["api_key"] != redactedValue || nested["hash"] != redactedValue {
		t.Fatalf("unexpected redacted payload: %+v", decoded)
	}

	gotMeta := k.redactMetadata(map[string]string{
		"tenant":    "acme",
		"api_token": "tok-1",
		"sig":       "$2a$10$hashvalue",
	})
	if gotMeta["tenant"] != "acme" || gotMeta["api_token"] != redactedValue || gotMeta["sig"] != redactedValue {
		t.Fatalf("unexpected redacted metadata: %+v", gotMeta)
	}
}
