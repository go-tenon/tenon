package database_test

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/go-tenon/tenon/v2/database"
)

func TestNowAndNewID(t *testing.T) {
	t.Parallel()
	now := database.Now()
	if now.Location() != time.UTC || !now.Equal(now.Truncate(time.Microsecond)) {
		t.Fatalf("unexpected Now(): %v", now)
	}
	id1 := database.NewID()
	id2 := database.NewID()
	u1, err := uuid.Parse(id1)
	if err != nil || u1.Version() != 7 {
		t.Fatalf("invalid UUIDv7 %q: %v", id1, err)
	}
	if id1 == id2 {
		t.Fatal("duplicate NewID")
	}
}
