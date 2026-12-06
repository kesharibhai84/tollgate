package store_test

// Integration tests against a real Postgres. They run when
// TOLLGATE_TEST_DATABASE_URL is set (CI sets it; locally: make up, then
// export it), and are skipped otherwise.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kesharibhai84/tollgate/internal/auth"
	"github.com/kesharibhai84/tollgate/internal/store"
)

func openDB(t *testing.T) *store.DB {
	t.Helper()
	url := os.Getenv("TOLLGATE_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TOLLGATE_TEST_DATABASE_URL not set")
	}
	db, err := store.Open(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	return db
}

// tenant returns a tenant name no other test uses.
func tenant(t *testing.T) string {
	return fmt.Sprintf("test-%d-%s", time.Now().UnixNano(), strings.ToLower(strings.ReplaceAll(t.Name(), "/", "-")))
}

// Several instances starting at once must not fight over migrations.
func TestMigrateConcurrentlyAndTwice(t *testing.T) {
	db := openDB(t)
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for range 3 {
		wg.Go(func() { errs <- db.Migrate(t.Context()) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
}

func TestKeyLifecycle(t *testing.T) {
	db := openDB(t)
	ctx := t.Context()
	ten := tenant(t)
	k, err := db.CreateKey(ctx, ten, "laptop")
	if err != nil {
		t.Fatal(err)
	}
	r, err := db.LookupKey(ctx, auth.Hash(k.Secret))
	if err != nil {
		t.Fatal(err)
	}
	if r.TenantID != ten || r.Prefix != k.Prefix || r.Revoked || r.ID == "" {
		t.Errorf("record = %+v", r)
	}

	if err := db.RevokeKey(ctx, k.Prefix); err != nil {
		t.Fatal(err)
	}
	if err := db.RevokeKey(ctx, k.Prefix); err != nil {
		t.Errorf("revoking twice: %v", err)
	}
	if r, err := db.LookupKey(ctx, auth.Hash(k.Secret)); err != nil || !r.Revoked {
		t.Errorf("after revoke: %+v, %v", r, err)
	}

	keys, err := db.ListKeys(ctx, ten)
	if err != nil || len(keys) != 1 || keys[0].Prefix != k.Prefix || keys[0].Name != "laptop" || keys[0].RevokedAt == nil {
		t.Errorf("ListKeys = %+v, %v", keys, err)
	}
}

func TestUnknownKeyAndPrefix(t *testing.T) {
	db := openDB(t)
	k, _ := auth.GenerateKey()
	if _, err := db.LookupKey(t.Context(), k.Hash); !errors.Is(err, auth.ErrNotFound) {
		t.Errorf("LookupKey(unknown) err = %v, want auth.ErrNotFound", err)
	}
	if err := db.RevokeKey(t.Context(), k.Prefix); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("RevokeKey(unknown) err = %v, want store.ErrNotFound", err)
	}
}

// The secret must not be stored anywhere in the row, in any form but its
// hash.
func TestSecretIsNotStored(t *testing.T) {
	db := openDB(t)
	ten := tenant(t)
	k, err := db.CreateKey(t.Context(), ten, "")
	if err != nil {
		t.Fatal(err)
	}
	row, err := db.RawKeyRow(context.Background(), k.Prefix)
	if err != nil {
		t.Fatal(err)
	}
	secretPart := k.Secret[len("sk-gw-")+len(k.Prefix)+1:]
	if bytes.Contains(row, []byte(secretPart)) || bytes.Contains(row, []byte(k.Secret)) {
		t.Errorf("the key's secret appears in its stored row: %s", row)
	}
}
