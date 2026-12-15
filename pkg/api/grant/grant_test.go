package grant_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rushteam/beauty/pkg/api/grant"
	"github.com/rushteam/beauty/pkg/store/kvstore"
)

func TestGrantLifecycle(t *testing.T) {
	ctx := context.Background()
	store := kvstore.NewMemory()
	defer store.Stop()
	issuer, reader := grant.New(store), grant.New(store)
	token, err := issuer.Issue(ctx, []byte("opaque payload"), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	value, err := reader.Lookup(ctx, token)
	if err != nil || string(value.Data) != "opaque payload" || !value.ExpiresAt.After(time.Now()) {
		t.Fatalf("lookup = %+v, %v", value, err)
	}
	for range 2 {
		if err := issuer.Revoke(ctx, token); err != nil {
			t.Fatal(err)
		}
	}
	for _, invalid := range []string{token, "malformed"} {
		if _, err := reader.Lookup(ctx, invalid); !errors.Is(err, grant.ErrInvalid) {
			t.Fatalf("invalid lookup: %v", err)
		}
	}
	expired, err := issuer.Issue(ctx, nil, time.Nanosecond)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Lookup(ctx, expired); !errors.Is(err, grant.ErrInvalid) {
		t.Fatalf("expired lookup: %v", err)
	}
}
