package identity

import (
	"context"
	"testing"
)

func TestClientContext(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	if got := ClientFromContext(ctx); got != (Client{}) {
		t.Fatalf("empty context client = %+v, want zero", got)
	}

	want := Client{IP: "203.0.113.10", UserAgent: "Mozilla/5.0"}
	ctx = WithClient(ctx, want)
	if got := ClientFromContext(ctx); got != want {
		t.Fatalf("client = %+v, want %+v", got, want)
	}
}
