package store

import (
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestWriteQueueBarrierAndFullQueue(t *testing.T) {
	s := Open(t.TempDir())
	defer s.Close()
	entered, release := make(chan struct{}), make(chan struct{})
	if err := s.AsyncChecked(func(tx *sql.Tx) error { close(entered); <-release; return nil }); err != nil {
		t.Fatal(err)
	}
	<-entered
	for i := 0; i < cap(s.ch); i++ {
		if err := s.Async(func(*sql.Tx) {}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Async(func(*sql.Tx) {}); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("full queue: %v", err)
	}
	result := make(chan error, 1)
	go func() {
		result <- s.Write(func(tx *sql.Tx) error {
			_, err := tx.Exec("INSERT INTO api_keys(name,key,enabled) VALUES('control','test',0)")
			return err
		})
	}()
	select {
	case err := <-result:
		t.Fatalf("control write crossed barrier: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("writer deadlocked")
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	var enabled bool
	if err := s.R.QueryRow("SELECT enabled FROM api_keys WHERE key='test'").Scan(&enabled); err != nil || enabled {
		t.Fatalf("control write lost: %v %v", enabled, err)
	}
	if s.Status().Dropped != 1 {
		t.Fatalf("status: %+v", s.Status())
	}
}

func TestWriteRollbackAndAsyncFailureObservable(t *testing.T) {
	s := Open(t.TempDir())
	sentinel := errors.New("rollback")
	err := s.Write(func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO api_keys(key) VALUES('rolled-back')"); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatal(err)
	}
	var n int
	if err := s.R.QueryRow("SELECT count(*) FROM api_keys").Scan(&n); err != nil || n != 0 {
		t.Fatalf("rollback: %d %v", n, err)
	}
	if err := s.AsyncChecked(func(tx *sql.Tx) error { _, err := tx.Exec("INSERT INTO missing_table VALUES(1)"); return err }); err != nil {
		t.Fatal(err)
	}
	if err := s.Flush(); err == nil {
		t.Fatal("flush hid async failure")
	}
	if s.Status().Failed == 0 {
		t.Fatal("failure not observable")
	}
	if err := s.Close(); err == nil {
		t.Fatal("close hid async failure")
	}
	if err := s.Write(func(*sql.Tx) error { return nil }); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	if err := s.Async(func(*sql.Tx) {}); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
}

func TestConcurrentCloseAndFlush(t *testing.T) {
	dir := t.TempDir()
	s := Open(dir)
	for i := 0; i < 100; i++ {
		if err := s.AsyncChecked(func(tx *sql.Tx) error { _, err := tx.Exec("INSERT INTO logs(ts) VALUES(1)"); return err }); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := s.Flush()
			if err != nil && !errors.Is(err, ErrClosed) {
				t.Error(err)
			}
		}()
	}
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Close(); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	s = Open(dir)
	defer s.Close()
	var count int
	if err := s.R.QueryRow("SELECT count(*) FROM logs").Scan(&count); err != nil || count != 100 {
		t.Fatalf("close did not drain accepted work: %d %v", count, err)
	}
}

func TestCloseReturnsDatabaseFailure(t *testing.T) {
	s := Open(t.TempDir())
	if err := s.W.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Write(func(tx *sql.Tx) error { _, err := tx.Exec("DELETE FROM logs"); return err }); err == nil {
		t.Fatal("write hid begin failure")
	}
	if err := s.Close(); err == nil {
		t.Fatal("close hid checkpoint failure")
	}
}
