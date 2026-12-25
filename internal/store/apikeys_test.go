package store

import (
	"context"
	"testing"
)

// TestAPIKeyLifecycle covers the lookup the auth middleware depends on: an
// added key validates, an unknown key does not, and a revoked key stops
// validating without disappearing from the table.
func TestAPIKeyLifecycle(t *testing.T) {
	st := newTestStore(t)
	defer st.Close()
	ctx := context.Background()

	if err := st.AddAPIKey(ctx, "ci", "s3cret-key"); err != nil {
		t.Fatalf("add key: %v", err)
	}
	ok, err := st.APIKeyValid(ctx, HashAPIKey("s3cret-key"))
	if err != nil || !ok {
		t.Fatalf("valid key: ok=%v err=%v, want true", ok, err)
	}
	ok, err = st.APIKeyValid(ctx, HashAPIKey("wrong-key"))
	if err != nil || ok {
		t.Fatalf("unknown key: ok=%v err=%v, want false", ok, err)
	}

	if err := st.RevokeAPIKey(ctx, "s3cret-key"); err != nil {
		t.Fatalf("revoke key: %v", err)
	}
	ok, err = st.APIKeyValid(ctx, HashAPIKey("s3cret-key"))
	if err != nil || ok {
		t.Fatalf("revoked key: ok=%v err=%v, want false", ok, err)
	}

	// Re-adding an existing key revives it, which makes rotation idempotent.
	if err := st.AddAPIKey(ctx, "ci", "s3cret-key"); err != nil {
		t.Fatalf("re-add key: %v", err)
	}
	ok, err = st.APIKeyValid(ctx, HashAPIKey("s3cret-key"))
	if err != nil || !ok {
		t.Fatalf("revived key: ok=%v err=%v, want true", ok, err)
	}
}

func TestAddAPIKeyRejectsEmptyInput(t *testing.T) {
	st := newTestStore(t)
	defer st.Close()
	ctx := context.Background()

	if err := st.AddAPIKey(ctx, "empty", "   "); err == nil {
		t.Error("empty key accepted")
	}
	if err := st.AddAPIKey(ctx, "", "key"); err == nil {
		t.Error("empty name accepted")
	}
}
