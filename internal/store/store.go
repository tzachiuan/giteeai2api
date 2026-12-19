package store

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"

	_ "modernc.org/sqlite"
)

// migrations 按顺序执行，索引 i 对应将数据库升级到 user_version = i+1。
var migrations = []string{
	// v1: 初始表结构
	`
CREATE TABLE IF NOT EXISTS tokens(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL DEFAULT '',
  token TEXT NOT NULL UNIQUE,
  enabled INTEGER NOT NULL DEFAULT 1,
  status TEXT NOT NULL DEFAULT 'active',
  daily_limit INTEGER NOT NULL DEFAULT 0,
  used_today INTEGER NOT NULL DEFAULT 0,
  used_date TEXT NOT NULL DEFAULT '',
  success_total INTEGER NOT NULL DEFAULT 0,
  fail_total INTEGER NOT NULL DEFAULT 0,
  last_used_at INTEGER NOT NULL DEFAULT 0,
  last_error TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS api_keys(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL DEFAULT '',
  key TEXT NOT NULL UNIQUE,
  enabled INTEGER NOT NULL DEFAULT 1,
  used_total INTEGER NOT NULL DEFAULT 0,
  last_used_at INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS logs(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  ts INTEGER NOT NULL,
  key_id INTEGER NOT NULL DEFAULT 0,
  token_id INTEGER NOT NULL DEFAULT 0,
  endpoint TEXT NOT NULL DEFAULT '',
  model TEXT NOT NULL DEFAULT '',
  upstream_model TEXT NOT NULL DEFAULT '',
  size TEXT NOT NULL DEFAULT '',
  status INTEGER NOT NULL DEFAULT 0,
  latency_ms INTEGER NOT NULL DEFAULT 0,
  attempts INTEGER NOT NULL DEFAULT 0,
  error TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_logs_ts ON logs(ts);
`,
}

// Store 读写分离的 SQLite 存储。异步写入走单协程批量事务，避免高并发下锁竞争。
type Store struct {
	R         *sql.DB
	W         *sql.DB
	ch        chan writeRequest
	done      chan struct{}
	closeOnce sync.Once
	mu        sync.RWMutex
	closed    bool
	closeErr  error
	statusMu  sync.Mutex
	status    WriteStatus
	asyncErr  error
}

type writeRequest struct {
	fn   func(*sql.Tx) error
	done chan error
}

// WriteStatus makes best-effort telemetry loss and writer failures observable.
type WriteStatus struct {
	Accepted  uint64
	Dropped   uint64
	Failed    uint64
	LastError string
}

var (
	ErrClosed    = errors.New("store is closed")
	ErrQueueFull = errors.New("store write queue full")
)

func LatestSchemaVersion() int { return len(migrations) }

func Open(dir string) *Store {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Fatal(err)
	}
	dsn := "file:" + filepath.Join(dir, "data.db") +
		"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	w, err := sql.Open("sqlite", dsn)
	if err != nil {
		log.Fatal(err)
	}
	w.SetMaxOpenConns(1)
	if err := migrate(w); err != nil {
		log.Fatal("migrate db: ", err)
	}
	r, err := sql.Open("sqlite", dsn)
	if err != nil {
		log.Fatal(err)
	}
	r.SetMaxOpenConns(8)
	s := &Store{R: r, W: w, ch: make(chan writeRequest, 8192), done: make(chan struct{})}
	go s.writer()
	return s
}

func migrate(db *sql.DB) error {
	var cur int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&cur); err != nil {
		return err
	}
	if cur > len(migrations) {
		return fmt.Errorf("database schema version %d is newer than binary (%d), please upgrade", cur, len(migrations))
	}
	for i := cur; i < len(migrations); i++ {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration v%d failed: %w", i+1, err)
		}
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, i+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		log.Printf("db migrated to schema v%d", i+1)
	}
	return nil
}

// Async preserves the legacy callback API. Errors in legacy callbacks must be logged
// by the callback (ExecTx does so); use AsyncChecked to observe transaction failures.
func (s *Store) Async(fn func(*sql.Tx)) error {
	return s.AsyncChecked(func(tx *sql.Tx) error { fn(tx); return nil })
}

// AsyncChecked is best effort, for logs and counters only. Control writes use Write.
func (s *Store) AsyncChecked(fn func(*sql.Tx) error) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var err error
	if s.closed {
		err = ErrClosed
	} else {
		select {
		case s.ch <- writeRequest{fn: fn}:
			s.statusMu.Lock()
			s.status.Accepted++
			s.statusMu.Unlock()
			return nil
		default:
			err = ErrQueueFull
		}
	}
	s.statusMu.Lock()
	s.status.Dropped++
	s.status.LastError = err.Error()
	s.statusMu.Unlock()
	log.Printf("store: asynchronous write rejected: %v", err)
	return err
}

// Write commits an isolated transaction in FIFO order after all previously accepted
// async writes. A full queue blocks instead of dropping a control-plane operation.
// Callbacks must capture values only and must not acquire caller locks or call Store.
func (s *Store) Write(fn func(*sql.Tx) error) error {
	done := make(chan error, 1)
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return ErrClosed
	}
	s.ch <- writeRequest{fn: fn, done: done}
	s.mu.RUnlock()
	return <-done
}

// Flush waits for a FIFO barrier and reports any earlier asynchronous DB failure.
func (s *Store) Flush() error {
	if err := s.Write(nil); err != nil {
		return err
	}
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	return s.asyncErr
}

func (s *Store) Status() WriteStatus {
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	return s.status
}

// Close drains accepted work before closing connections. Concurrent callers wait
// for the same close result; unlike the legacy implementation failures are returned.
func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		close(s.ch)
		s.mu.Unlock()
		<-s.done
		s.statusMu.Lock()
		s.closeErr = s.asyncErr
		s.statusMu.Unlock()
		_, err := s.W.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
		s.closeErr = errors.Join(s.closeErr, err, s.R.Close(), s.W.Close())
	})
	return s.closeErr
}

func (s *Store) writer() {
	defer close(s.done)
	var pending *writeRequest
	for {
		var req writeRequest
		if pending != nil {
			req = *pending
			pending = nil
		} else {
			var ok bool
			req, ok = <-s.ch
			if !ok {
				return
			}
		}
		batch := []writeRequest{req}
		// Preserve async batching but never consume a synchronous barrier into its
		// predecessor's transaction: its result must describe its own isolated commit.
		if req.done == nil {
		drain:
			for len(batch) < 500 {
				select {
				case next, ok := <-s.ch:
					if !ok {
						break drain
					}
					if next.done != nil {
						pending = &next
						break drain
					}
					batch = append(batch, next)
				default:
					break drain
				}
			}
		}
		var err error
		if req.fn != nil {
			var tx *sql.Tx
			tx, err = s.W.Begin()
			if err == nil {
				for _, item := range batch {
					if err = item.fn(tx); err != nil {
						break
					}
				}
				if err != nil {
					_ = tx.Rollback()
				} else {
					err = tx.Commit()
				}
			}
		}
		if err != nil {
			log.Printf("store: write failed: %v", err)
			s.statusMu.Lock()
			s.status.Failed += uint64(len(batch))
			s.status.LastError = err.Error()
			if req.done == nil {
				s.asyncErr = err
			}
			s.statusMu.Unlock()
		}
		if req.done != nil {
			req.done <- err
		}
	}
}

func ExecTx(tx *sql.Tx, q string, args ...any) {
	if _, err := tx.Exec(q, args...); err != nil {
		log.Println("store exec:", err, q)
	}
}
