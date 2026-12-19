package auth

import (
	"database/sql"
	"giteeai2api/internal/config"
	"giteeai2api/internal/store"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestDisableReliableAcrossRestartAndFailedUpdates(t *testing.T) {
	dir := t.TempDir()
	s := store.Open(dir)
	ks := New(&config.Config{}, s)
	key, err := ks.Create("original")
	if err != nil {
		t.Fatal(err)
	}
	key.Enabled = false
	key.Name = "external mutation"
	if ks.List()[0].Name != "original" {
		t.Fatal("Create leaked mutable key")
	}
	enabled := false
	if ok, err := ks.UpdateChecked(key.ID, nil, &enabled); !ok || err != nil {
		t.Fatalf("disable: %v %v", ok, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = store.Open(dir)
	defer func() { s.Close() }()
	ks = New(&config.Config{}, s)
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Authorization", "Bearer "+key.Key)
	if _, ok := ks.Auth(req); ok {
		t.Fatal("disabled key accepted after restart")
	}
	if err := s.Write(func(tx *sql.Tx) error {
		_, err := tx.Exec("CREATE TRIGGER reject_update BEFORE UPDATE ON api_keys BEGIN SELECT RAISE(FAIL,'blocked'); END; CREATE TRIGGER reject_delete BEFORE DELETE ON api_keys BEGIN SELECT RAISE(FAIL,'blocked'); END;")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	enabled = true
	name := "changed"
	if ok, err := ks.UpdateChecked(key.ID, &name, &enabled); ok || err == nil {
		t.Fatalf("failed update: %v %v", ok, err)
	}
	if ok, err := ks.DeleteChecked(key.ID); ok || err == nil {
		t.Fatalf("failed delete: %v %v", ok, err)
	}
	if got := ks.List(); len(got) != 1 || got[0].Enabled || got[0].Name != "original" {
		t.Fatalf("failed DB write published: %+v", got)
	}
	if _, ok := ks.Auth(req); ok {
		t.Fatal("failed enable became effective")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = store.Open(dir)
	ks = New(&config.Config{}, s)
	if _, ok := ks.Auth(req); ok {
		t.Fatal("failed enable survived restart")
	}
}

func TestAuthConcurrentCRUDAndCounters(t *testing.T) {
	s := store.Open(t.TempDir())
	defer s.Close()
	ks := New(&config.Config{}, s)
	k, err := ks.Create("key")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				req := httptest.NewRequest("GET", "/", nil)
				req.Header.Set("Authorization", "Bearer "+k.Key)
				ks.Auth(req)
				ks.List()
				ks.Names()
				enabled := j%2 == 0
				ks.UpdateChecked(k.ID, nil, &enabled)
			}
		}()
	}
	wg.Wait()
	if ok, err := ks.DeleteChecked(k.ID); !ok || err != nil {
		t.Fatalf("delete: %v %v", ok, err)
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.R.QueryRow("SELECT count(*) FROM api_keys").Scan(&n); err != nil || n != 0 {
		t.Fatalf("delete not durable: %d %v", n, err)
	}
}
