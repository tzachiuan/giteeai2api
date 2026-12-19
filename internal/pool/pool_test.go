package pool

import (
	"context"
	"database/sql"
	"errors"
	"giteeai2api/internal/config"
	"giteeai2api/internal/store"
	"sync"
	"testing"
	"time"
)

func testPool(t *testing.T) (*Pool, *store.Store) {
	t.Helper()
	s := store.Open(t.TempDir())
	t.Cleanup(func() { s.Close() })
	p := New(&config.Config{TokenConcurrency: 4, QueueTimeout: time.Second}, s)
	if n, err := p.Add([]string{"test-token"}, "original", 0); n != 1 || err != nil {
		t.Fatalf("add: %d %v", n, err)
	}
	return p, s
}

func TestGetSnapshotCASAndReservations(t *testing.T) {
	p, s := testPool(t)
	id := p.List()[0].ID
	snap := p.Get(id)
	snap.Name = "mutated"
	snap.Inflight = -100
	if p.Get(id).Name != "original" {
		t.Fatal("Get leaked token")
	}
	p.Release(snap, OutOK, "")
	if p.Get(id).UsedToday != 0 || p.Get(id).Inflight != 0 {
		t.Fatal("snapshot released a reservation")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if token, err := p.Acquire(ctx, nil); token != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled acquire: %v %v", token, err)
	}
	tok, err := p.Acquire(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	p.Release(tok, OutOK, "")
	p.Release(tok, OutOK, "")
	if got := p.Get(id); got.Inflight != 0 || got.UsedToday != 1 {
		t.Fatalf("duplicate Release: %+v", got)
	}
	invalid := StatusInvalid
	if ok, err := p.UpdateChecked(id, Patch{Status: &invalid}); !ok || err != nil {
		t.Fatal(ok, err)
	}
	old := p.Get(id)
	disabled := false
	if ok, err := p.UpdateChecked(id, Patch{Enabled: &disabled}); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := p.CompareAndSetStatusSnapshot(old, StatusActive); ok || err != nil {
		t.Fatalf("stale CAS: %v %v", ok, err)
	}
	old = p.Get(id)
	if ok, err := p.CompareAndSetStatus(id, StatusInvalid, StatusActive); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := p.CompareAndSetStatus(id, StatusActive, StatusInvalid); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := p.CompareAndSetStatusSnapshot(old, StatusActive); ok || err != nil {
		t.Fatalf("ABA CAS: %v %v", ok, err)
	}
	if ok, err := p.CompareAndSetStatusSnapshot(p.Get(id), StatusActive); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := s.R.QueryRow("SELECT status FROM tokens WHERE id=?", id).Scan(&status); err != nil || status != StatusActive {
		t.Fatal(status, err)
	}
}

func TestControlWriteBarrierAndDBFailures(t *testing.T) {
	p, s := testPool(t)
	id := p.List()[0].ID
	tok, err := p.Acquire(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	p.Release(tok, OutOK, "") // queued full persistence must precede ResetUsage/status.
	invalid := StatusInvalid
	disabled := false
	if ok, err := p.UpdateChecked(id, Patch{Status: &invalid, ResetUsage: true, Enabled: &disabled}); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	var used int
	var status string
	if err := s.R.QueryRow("SELECT used_today,status FROM tokens WHERE id=?", id).Scan(&used, &status); err != nil || used != 0 || status != invalid {
		t.Fatalf("old async overrode control: %d %s %v", used, status, err)
	}
	if err := s.Write(func(tx *sql.Tx) error {
		_, err := tx.Exec("CREATE TRIGGER reject_update BEFORE UPDATE ON tokens BEGIN SELECT RAISE(FAIL,'blocked'); END; CREATE TRIGGER reject_delete BEFORE DELETE ON tokens BEGIN SELECT RAISE(FAIL,'blocked'); END; CREATE TRIGGER reject_insert BEFORE INSERT ON tokens BEGIN SELECT RAISE(FAIL,'blocked'); END;")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	active := StatusActive
	enabled := true
	name := "changed"
	if ok, err := p.UpdateChecked(id, Patch{Name: &name, Enabled: &enabled, Status: &active}); ok || err == nil {
		t.Fatalf("update: %v %v", ok, err)
	}
	if ok, err := p.CompareAndSetStatus(id, invalid, active); ok || err == nil {
		t.Fatalf("CAS: %v %v", ok, err)
	}
	if n, err := p.DeleteChecked([]int64{id}); n != 0 || err == nil {
		t.Fatalf("delete: %d %v", n, err)
	}
	if n, err := p.Add([]string{"another"}, "new", 0); n != 0 || err == nil {
		t.Fatalf("add: %d %v", n, err)
	}
	if got := p.Get(id); got.Name != "original" || got.Enabled || got.Status != invalid {
		t.Fatalf("failed write changed memory: %+v", got)
	}
}

func TestAddAtomicRollback(t *testing.T) {
	p, s := testPool(t)
	if err := s.Write(func(tx *sql.Tx) error {
		_, err := tx.Exec("CREATE TRIGGER reject_bad BEFORE INSERT ON tokens WHEN NEW.token='bad' BEGIN SELECT RAISE(FAIL,'blocked'); END;")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := p.Add([]string{"good", "bad"}, "batch", 0); n != 0 || err == nil {
		t.Fatalf("batch: %d %v", n, err)
	}
	var count int
	if err := s.R.QueryRow("SELECT count(*) FROM tokens").Scan(&count); err != nil || count != 1 || len(p.List()) != 1 {
		t.Fatalf("partial batch leaked: %d %v", count, err)
	}
}

func TestConcurrentSnapshotsAndActiveReservations(t *testing.T) {
	p, s := testPool(t)
	id := p.List()[0].ID
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				snapshot := p.Get(id)
				if snapshot == nil {
					t.Error("missing token")
					return
				}
				snapshot.Name = "local copy"
				if _, err := p.CompareAndSetStatusSnapshot(snapshot, StatusActive); err != nil {
					t.Error(err)
					return
				}
				token, err := p.Acquire(context.Background(), nil)
				if err != nil {
					t.Error(err)
					return
				}
				// These are the only fields the request path reads outside the pool lock.
				if token.ID != id || token.Value != "test-token" {
					t.Error("reservation identity changed")
				}
				name := "control update"
				if ok, err := p.UpdateChecked(id, Patch{Name: &name}); !ok || err != nil {
					t.Error(ok, err)
				}
				p.Release(token, OutOK, "")
				p.List()
			}
		}()
	}
	wg.Wait()
	got := p.Get(id)
	if got.Inflight != 0 || got.SuccessTotal != 160 || got.UsedToday != 160 {
		t.Fatalf("reservation accounting: %+v", got)
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentGetCASDeleteAndRelease(t *testing.T) {
	p, s := testPool(t)
	id := p.List()[0].ID
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 30; j++ {
				snapshot := p.Get(id)
				if snapshot != nil {
					snapshot.Name = "local"
					p.CompareAndSetStatusSnapshot(snapshot, StatusActive)
				}
				token, err := p.Acquire(context.Background(), nil)
				if err == nil {
					_ = token.Value
					_ = token.ID
					p.Release(token, OutOK, "")
				}
				name := "updated"
				p.UpdateChecked(id, Patch{Name: &name})
				p.List()
			}
		}()
	}
	wg.Add(1)
	go func() { defer wg.Done(); p.DeleteChecked([]int64{id}) }()
	wg.Wait()
	if p.Get(id) != nil {
		t.Fatal("deleted token present")
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.R.QueryRow("SELECT count(*) FROM tokens").Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
	if ok, err := p.CompareAndSetStatus(id, StatusActive, StatusInvalid); ok || err != nil {
		t.Fatal(ok, err)
	}
}

func TestDeleteWhileReservedDoesNotResurrect(t *testing.T) {
	p, s := testPool(t)
	token, err := p.Acquire(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	id := token.ID
	if n, err := p.DeleteChecked([]int64{id}); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	p.Release(token, OutInvalid, "expired")
	p.Release(token, OutOK, "")
	if token.Inflight != 0 {
		t.Fatal("negative inflight", token.Inflight)
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.R.QueryRow("SELECT count(*) FROM tokens").Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
}
func TestUpdateManyCheckedIsAtomic(t *testing.T) {
	p, s := testPool(t)
	if n, err := p.Add([]string{"second"}, "second", 0); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	tokens := p.List()
	if len(tokens) != 2 {
		t.Fatalf("tokens: %d", len(tokens))
	}
	if err := s.Write(func(tx *sql.Tx) error {
		_, err := tx.Exec("CREATE TRIGGER reject_second BEFORE UPDATE ON tokens WHEN OLD.name='second' BEGIN SELECT RAISE(FAIL,'blocked'); END;")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	disabled, name := false, "changed"
	if n, err := p.UpdateManyChecked([]int64{tokens[0].ID, tokens[1].ID, tokens[0].ID}, Patch{Enabled: &disabled, Name: &name}); n != 0 || err == nil {
		t.Fatalf("batch: %d %v", n, err)
	}
	for _, token := range p.List() {
		if !token.Enabled || token.Name == "changed" {
			t.Fatalf("partial in-memory publish: %+v", token)
		}
	}
	var count int
	if err := s.R.QueryRow("SELECT count(*) FROM tokens WHERE enabled=0 OR name='changed'").Scan(&count); err != nil || count != 0 {
		t.Fatalf("partial DB commit: %d %v", count, err)
	}
	if n, err := p.UpdateManyChecked([]int64{tokens[0].ID, tokens[1].ID, tokens[0].ID}, Patch{Enabled: &disabled, Name: &name}); n != 0 || err == nil {
		t.Fatalf("trigger should continue rejecting: %d %v", n, err)
	}
}
