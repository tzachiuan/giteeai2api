package pool

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"

	"giteeai2api/internal/config"
	"giteeai2api/internal/store"
)

const (
	StatusActive    = "active"
	StatusExhausted = "exhausted" // 今日额度用尽，次日自动恢复
	StatusInvalid   = "invalid"   // 令牌失效（401），需人工处理
)

// Outcome 一次上游调用的结果，决定令牌状态如何变化
type Outcome int

const (
	OutOK        Outcome = iota
	OutQuota             // 额度用尽
	OutInvalid           // 令牌无效
	OutRate              // 被限流，短暂冷却
	OutTransient         // 网络/5xx，短暂冷却
	OutClient            // 请求本身有问题（参数、内容审核），与令牌无关
)

var (
	ErrNoToken = errors.New("no available token in pool")
	ErrBusy    = errors.New("all tokens are busy, please retry later")
)

type Token struct {
	revision     uint64
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	Value        string `json:"-"`
	Masked       string `json:"token"`
	Enabled      bool   `json:"enabled"`
	Status       string `json:"status"`
	DailyLimit   int    `json:"daily_limit"`
	UsedToday    int    `json:"used_today"`
	SuccessTotal int64  `json:"success_total"`
	FailTotal    int64  `json:"fail_total"`
	LastUsedAt   int64  `json:"last_used_at"`
	LastError    string `json:"last_error"`
	CreatedAt    int64  `json:"created_at"`
	Inflight     int    `json:"inflight"`
	Cooldown     int64  `json:"cooldown_until"`
	Limit        int    `json:"limit"`
	Remaining    int    `json:"remaining"`
}

type Pool struct {
	cfg          *config.Config
	store        *store.Store
	mu           sync.Mutex
	tokens       []*Token
	rr           int
	day          string
	wake         chan struct{}
	reservations map[*Token]int
}

func New(cfg *config.Config, s *store.Store) *Pool {
	p := &Pool{cfg: cfg, store: s, wake: make(chan struct{}), reservations: make(map[*Token]int)}
	rows, err := s.R.Query(`SELECT id,name,token,enabled,status,daily_limit,used_today,used_date,
		success_total,fail_total,last_used_at,last_error,created_at FROM tokens ORDER BY id`)
	if err != nil {
		panic(err)
	}
	defer rows.Close()
	today := todayStr()
	for rows.Next() {
		t := &Token{}
		var usedDate string
		rows.Scan(&t.ID, &t.Name, &t.Value, &t.Enabled, &t.Status, &t.DailyLimit, &t.UsedToday, &usedDate,
			&t.SuccessTotal, &t.FailTotal, &t.LastUsedAt, &t.LastError, &t.CreatedAt)
		if usedDate != today {
			t.UsedToday = 0
			if t.Status == StatusExhausted {
				t.Status = StatusActive
			}
		}
		p.tokens = append(p.tokens, t)
	}
	p.day = today
	return p
}

func todayStr() string { return time.Now().In(config.CST).Format("2006-01-02") }

func (p *Pool) limitOf(t *Token) int {
	if t.DailyLimit > 0 {
		return t.DailyLimit
	}
	return p.cfg.DailyLimit
}

func (p *Pool) resetIfNewDay() {
	today := todayStr()
	if today == p.day {
		return
	}
	p.day = today
	for _, t := range p.tokens {
		t.UsedToday = 0
		t.revision++
		if t.Status == StatusExhausted {
			t.Status = StatusActive
		}
	}
	p.store.AsyncChecked(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE tokens SET used_today=0, used_date=?,
			status=CASE WHEN status='exhausted' THEN 'active' ELSE status END`, today)
		return err
	})
	p.notify()
}

func (p *Pool) notify() {
	close(p.wake)
	p.wake = make(chan struct{})
}

func (p *Pool) pick(exclude map[int64]bool) (best *Token, busy bool) {
	n := len(p.tokens)
	now := time.Now().Unix()
	for i := 0; i < n; i++ {
		t := p.tokens[(p.rr+i)%n]
		if !t.Enabled || t.Status != StatusActive || exclude[t.ID] {
			continue
		}
		limit := p.limitOf(t)
		if limit > 0 && t.UsedToday+t.Inflight >= limit {
			if t.Inflight > 0 {
				busy = true
			}
			continue
		}
		if t.Inflight >= p.cfg.TokenConcurrency || t.Cooldown > now {
			busy = true
			continue
		}
		if best == nil || t.Inflight < best.Inflight {
			best = t
		}
	}
	p.rr++
	return
}

func (p *Pool) Acquire(ctx context.Context, exclude map[int64]bool) (*Token, error) {
	timer := time.NewTimer(p.cfg.QueueTimeout)
	defer timer.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p.mu.Lock()
		if err := ctx.Err(); err != nil {
			p.mu.Unlock()
			return nil, err
		}
		p.resetIfNewDay()
		t, busy := p.pick(exclude)
		if t != nil {
			if err := ctx.Err(); err != nil {
				p.mu.Unlock()
				return nil, err
			}
			p.reservations[t]++
			t.Inflight++
			t.LastUsedAt = time.Now().Unix()
			p.mu.Unlock()
			return t, nil
		}
		wake := p.wake
		p.mu.Unlock()
		if !busy {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, ErrNoToken
		}
		select {
		case <-wake:
		case <-time.After(time.Second):
		case <-timer.C:
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, ErrBusy
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (p *Pool) Release(t *Token, out Outcome, msg string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if t == nil || p.reservations[t] == 0 {
		return
	}
	p.reservations[t]--
	if p.reservations[t] == 0 {
		delete(p.reservations, t)
	}
	if t.Inflight > 0 {
		t.Inflight--
	}
	t.revision++
	now := time.Now().Unix()
	switch out {
	case OutOK:
		t.UsedToday++
		t.SuccessTotal++
	case OutQuota:
		t.Status = StatusExhausted
	case OutInvalid:
		t.Status = StatusInvalid
	case OutRate:
		t.Cooldown = now + 15
	case OutTransient:
		t.Cooldown = now + 5
	}
	if out != OutOK && out != OutClient {
		t.FailTotal++
		t.LastError = truncate(msg, 300)
	}
	for _, current := range p.tokens {
		if current == t {
			p.persist(t)
			break
		}
	}
	p.notify()
}

func (p *Pool) persist(t *Token) {
	used, day, status, st, ft, lu, le := t.UsedToday, p.day, t.Status, t.SuccessTotal, t.FailTotal, t.LastUsedAt, t.LastError
	id := t.ID
	p.store.AsyncChecked(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE tokens SET used_today=?,used_date=?,status=?,success_total=?,fail_total=?,
			last_used_at=?,last_error=? WHERE id=?`, used, day, status, st, ft, lu, le, id)
		return err
	})
}

func (p *Pool) List() []Token {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resetIfNewDay()
	out := make([]Token, 0, len(p.tokens))
	for _, t := range p.tokens {
		v := *t
		v.Masked = mask(t.Value)
		v.Limit = p.limitOf(t)
		v.Remaining = -1
		if v.Limit > 0 {
			v.Remaining = max(v.Limit-v.UsedToday, 0)
		}
		out = append(out, v)
	}
	return out
}

func (p *Pool) Get(id int64) *Token {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, t := range p.tokens {
		if t.ID == id {
			snapshot := *t
			return &snapshot
		}
	}
	return nil
}

func (p *Pool) Add(values []string, name string, limit int) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	exist := map[string]bool{}
	for _, t := range p.tokens {
		exist[t.Value] = true
	}
	var added []*Token
	now, day := time.Now().Unix(), p.day
	for _, v := range values {
		v = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(v), "Bearer "))
		if v == "" || exist[v] {
			continue
		}
		added = append(added, &Token{Name: name, Value: v, Enabled: true, Status: StatusActive, DailyLimit: limit, CreatedAt: now})
		exist[v] = true
	}
	if len(added) == 0 {
		return 0, nil
	}
	err := p.store.Write(func(tx *sql.Tx) error {
		for _, t := range added {
			res, err := tx.Exec("INSERT INTO tokens(name,token,daily_limit,used_date,created_at) VALUES(?,?,?,?,?)", t.Name, t.Value, t.DailyLimit, day, t.CreatedAt)
			if err != nil {
				return err
			}
			t.ID, err = res.LastInsertId()
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	p.tokens = append(p.tokens, added...)
	p.notify()
	return len(added), nil
}

type Patch struct {
	Name       *string `json:"name"`
	Enabled    *bool   `json:"enabled"`
	DailyLimit *int    `json:"daily_limit"`
	Status     *string `json:"status"`
	ResetUsage bool    `json:"reset_usage"`
}

func (p *Pool) Update(id int64, f Patch) bool {
	ok, _ := p.UpdateChecked(id, f)
	return ok
}

// updateLocked publishes mutable fields only: ID and Value of reservations never change.
func (p *Pool) updateLocked(t *Token, f Patch) error {
	next, day := *t, p.day
	if f.Name != nil {
		next.Name = *f.Name
	}
	if f.Enabled != nil {
		next.Enabled = *f.Enabled
	}
	if f.DailyLimit != nil {
		next.DailyLimit = *f.DailyLimit
	}
	if f.Status != nil {
		next.Status = *f.Status
		next.Cooldown = 0
	}
	if f.ResetUsage {
		next.UsedToday = 0
	}
	err := p.store.Write(func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE tokens SET name=?,enabled=?,daily_limit=?,status=?,used_today=?,used_date=? WHERE id=?", next.Name, next.Enabled, next.DailyLimit, next.Status, next.UsedToday, day, next.ID)
		return err
	})
	if err != nil {
		return err
	}
	t.Name, t.Enabled, t.DailyLimit = next.Name, next.Enabled, next.DailyLimit
	t.Status, t.Cooldown, t.UsedToday = next.Status, next.Cooldown, next.UsedToday
	t.revision++
	p.notify()
	return nil
}

func (p *Pool) UpdateChecked(id int64, f Patch) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, t := range p.tokens {
		if t.ID == id {
			if err := p.updateLocked(t, f); err != nil {
				return false, err
			}
			return true, nil
		}
	}
	return false, nil
}

// UpdateManyChecked applies one control-plane patch atomically. Missing IDs are ignored,
// duplicate IDs are counted once, and in-memory snapshots publish only after commit.
func (p *Pool) UpdateManyChecked(ids []int64, f Patch) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	wanted := make(map[int64]bool, len(ids))
	for _, id := range ids {
		wanted[id] = true
	}
	staged := make([]struct {
		current *Token
		next    Token
	}, 0, len(wanted))
	for _, t := range p.tokens {
		if !wanted[t.ID] {
			continue
		}
		next := *t
		if f.Name != nil {
			next.Name = *f.Name
		}
		if f.Enabled != nil {
			next.Enabled = *f.Enabled
		}
		if f.DailyLimit != nil {
			next.DailyLimit = *f.DailyLimit
		}
		if f.Status != nil {
			next.Status, next.Cooldown = *f.Status, 0
		}
		if f.ResetUsage {
			next.UsedToday = 0
		}
		staged = append(staged, struct {
			current *Token
			next    Token
		}{t, next})
	}
	if len(staged) == 0 {
		return 0, nil
	}
	if err := p.store.Write(func(tx *sql.Tx) error {
		for _, item := range staged {
			if _, err := tx.Exec("UPDATE tokens SET name=?,enabled=?,daily_limit=?,status=?,used_today=?,used_date=? WHERE id=?", item.next.Name, item.next.Enabled, item.next.DailyLimit, item.next.Status, item.next.UsedToday, p.day, item.next.ID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return 0, err
	}
	for _, item := range staged {
		t, n := item.current, item.next
		t.Name, t.Enabled, t.DailyLimit = n.Name, n.Enabled, n.DailyLimit
		t.Status, t.Cooldown, t.UsedToday = n.Status, n.Cooldown, n.UsedToday
		t.revision++
	}
	p.notify()
	return len(staged), nil
}

func (p *Pool) CompareAndSetStatus(id int64, from, to string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, t := range p.tokens {
		if t.ID == id && t.Status == from {
			if err := p.updateLocked(t, Patch{Status: &to}); err != nil {
				return false, err
			}
			return true, nil
		}
	}
	return false, nil
}

// CompareAndSetStatusSnapshot also detects same-state control edits and ABA while
// a network check ran. The revision is in-process only; no schema change is needed.
func (p *Pool) CompareAndSetStatusSnapshot(snapshot *Token, to string) (bool, error) {
	if snapshot == nil {
		return false, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, t := range p.tokens {
		if t.ID == snapshot.ID && t.revision == snapshot.revision && t.Status == snapshot.Status {
			if err := p.updateLocked(t, Patch{Status: &to}); err != nil {
				return false, err
			}
			return true, nil
		}
	}
	return false, nil
}

func (p *Pool) Delete(ids []int64) int {
	n, _ := p.DeleteChecked(ids)
	return n
}

func (p *Pool) DeleteChecked(ids []int64) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	del := map[int64]bool{}
	for _, id := range ids {
		del[id] = true
	}
	var kept []*Token
	var removed []int64
	for _, t := range p.tokens {
		if del[t.ID] {
			removed = append(removed, t.ID)
		} else {
			kept = append(kept, t)
		}
	}
	if len(removed) == 0 {
		return 0, nil
	}
	err := p.store.Write(func(tx *sql.Tx) error {
		for _, id := range removed {
			if _, err := tx.Exec("DELETE FROM tokens WHERE id=?", id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	p.tokens = kept
	p.notify()
	return len(removed), nil
}

type Summary struct {
	Total          int `json:"total"`
	Active         int `json:"active"`
	Exhausted      int `json:"exhausted"`
	Invalid        int `json:"invalid"`
	Disabled       int `json:"disabled"`
	Inflight       int `json:"inflight"`
	UsedToday      int `json:"used_today"`
	RemainingToday int `json:"remaining_today"`
}

func (p *Pool) Summary() Summary {
	var s Summary
	unlimited := false
	for _, t := range p.List() {
		s.Total++
		s.Inflight += t.Inflight
		s.UsedToday += t.UsedToday
		switch {
		case !t.Enabled:
			s.Disabled++
			continue
		case t.Status == StatusExhausted:
			s.Exhausted++
		case t.Status == StatusInvalid:
			s.Invalid++
		default:
			s.Active++
			if t.Remaining < 0 {
				unlimited = true
			} else {
				s.RemainingToday += t.Remaining
			}
		}
	}
	if unlimited {
		s.RemainingToday = -1
	}
	return s
}

func mask(s string) string {
	if len(s) <= 10 {
		return "****"
	}
	return s[:4] + "****" + s[len(s)-4:]
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
