package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"giteeai2api/internal/config"
	"giteeai2api/internal/pool"
	"giteeai2api/internal/upstream"
)

const sessionCookie = "g2a_session"

func (s *Server) sign(exp string) string {
	m := hmac.New(sha256.New, s.secret)
	m.Write([]byte(exp))
	return hex.EncodeToString(m.Sum(nil))
}

func (s *Server) adminOK(r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	exp, sig, ok := strings.Cut(c.Value, ".")
	if !ok || !hmac.Equal([]byte(sig), []byte(s.sign(exp))) {
		return false
	}
	ts, _ := strconv.ParseInt(exp, 10, 64)
	return time.Now().Unix() < ts
}

func (s *Server) admin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.adminOK(r) {
			writeErr(w, 401, "authentication_error", "unauthorized", "请先登录")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			limit := adminJSONLimit
			if r.URL.Path == "/admin/api/tokens/batch" || r.URL.Path == "/admin/api/tokens" {
				limit = tokenBatchJSONLimit
			}
			if !s.prepareAdminWrite(w, r, limit) {
				return
			}
		}
		h(w, r)
	}
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !s.allowAdminOrigin(w, r) {
		return
	}
	finish, allowed := s.loginSecurity.begin(loginClientIP(r), time.Now())
	if !allowed {
		w.Header().Set("Retry-After", "300")
		writeErr(w, 429, "rate_limit_error", "login_limited", "登录尝试过多，请稍后重试")
		return
	}
	success := false
	defer func() { finish(success) }()
	var in struct {
		Password string `json:"password"`
	}
	if !decodeAdminJSON(w, r, loginJSONLimit, &in) {
		return
	}
	if subtle.ConstantTimeCompare([]byte(in.Password), []byte(s.cfg.AdminPassword)) != 1 {
		writeErr(w, 401, "authentication_error", "wrong_password", "密码错误")
		return
	}
	success = true
	exp := strconv.FormatInt(time.Now().Add(7*24*time.Hour).Unix(), 10)
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: exp + "." + s.sign(exp), Path: "/",
		HttpOnly: true, Secure: s.secureAdminCookie(r), SameSite: http.SameSiteLaxMode, MaxAge: 7 * 24 * 3600})
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if !s.prepareAdminWrite(w, r, adminJSONLimit) {
		return
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: s.secureAdminCookie(r), SameSite: http.SameSiteLaxMode})
	writeJSON(w, 200, map[string]any{"ok": true})
}

func pathID(r *http.Request) int64 {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id
}

func (s *Server) handleTokenList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"data": s.pool.List(), "summary": s.pool.Summary()})
}

func adminMutationResult(w http.ResponseWriter, found bool, err error, kind string) bool {
	if err != nil {
		writeErr(w, 500, "server_error", "persistence_error", "管理变更持久化失败")
		return false
	}
	if !found {
		writeErr(w, 404, "invalid_request_error", "not_found", kind+" not found")
		return false
	}
	return true
}

func (s *Server) handleTokenAdd(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Tokens     string `json:"tokens"`
		Name       string `json:"name"`
		DailyLimit int    `json:"daily_limit"`
	}
	if !decodeAdminJSON(w, r, tokenBatchJSONLimit, &in) {
		return
	}
	values := strings.Fields(strings.NewReplacer(",", " ", ";", " ").Replace(in.Tokens))
	if len(values) == 0 || in.DailyLimit < 0 {
		writeErr(w, 400, "invalid_request_error", "invalid_payload", "tokens不能为空，daily_limit不得为负数")
		return
	}
	n, err := s.pool.Add(values, in.Name, in.DailyLimit)
	if err != nil {
		writeErr(w, 500, "server_error", "persistence_error", "管理变更持久化失败")
		return
	}
	writeJSON(w, 200, map[string]any{"added": n})
}

func (s *Server) handleTokenPatch(w http.ResponseWriter, r *http.Request) {
	var p pool.Patch
	if !decodeAdminJSON(w, r, adminJSONLimit, &p) {
		return
	}
	if pathID(r) <= 0 || (p.Name == nil && p.Enabled == nil && p.DailyLimit == nil && p.Status == nil && !p.ResetUsage) || (p.DailyLimit != nil && *p.DailyLimit < 0) || (p.Status != nil && *p.Status != pool.StatusActive && *p.Status != pool.StatusInvalid && *p.Status != pool.StatusExhausted) {
		writeErr(w, 400, "invalid_request_error", "invalid_payload", "无效的token变更")
		return
	}
	found, err := s.pool.UpdateChecked(pathID(r), p)
	if !adminMutationResult(w, found, err, "token") {
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleTokenBatch(w http.ResponseWriter, r *http.Request) {
	var in struct {
		IDs    []int64 `json:"ids"`
		Action string  `json:"action"`
	}
	if !decodeAdminJSON(w, r, tokenBatchJSONLimit, &in) {
		return
	}
	if len(in.IDs) == 0 || (in.Action != "delete" && in.Action != "enable" && in.Action != "disable" && in.Action != "reset") {
		writeErr(w, 400, "invalid_request_error", "invalid_payload", "需要ids和有效action")
		return
	}
	for _, id := range in.IDs {
		if id <= 0 {
			writeErr(w, 400, "invalid_request_error", "invalid_payload", "ids必须为正整数")
			return
		}
	}
	if in.Action == "delete" {
		n, err := s.pool.DeleteChecked(in.IDs)
		if err != nil {
			writeErr(w, 500, "server_error", "persistence_error", "管理变更持久化失败")
			return
		}
		writeJSON(w, 200, map[string]any{"affected": n})
		return
	}
	enabled, active := in.Action == "enable", pool.StatusActive
	p := pool.Patch{Enabled: &enabled}
	if in.Action == "reset" {
		p = pool.Patch{Status: &active, ResetUsage: true}
	}
	n, err := s.pool.UpdateManyChecked(in.IDs, p)
	if err != nil {
		writeErr(w, 500, "server_error", "persistence_error", "管理变更持久化失败")
		return
	}
	writeJSON(w, 200, map[string]any{"affected": n})
}

var errStaleTokenCheck = errors.New("token changed during check")

func (s *Server) checkToken(ctx context.Context, t *pool.Token) (bool, string, error) {
	checkErr := s.up.Check(ctx, t.Value)
	target := ""
	if checkErr == nil && t.Status == pool.StatusInvalid {
		target = pool.StatusActive
	}
	var ue *upstream.Error
	if errors.As(checkErr, &ue) && ue.Out == pool.OutInvalid {
		target = pool.StatusInvalid
	}
	if target != "" {
		updated, err := s.pool.CompareAndSetStatusSnapshot(t, target)
		if err != nil {
			return false, "", err
		}
		if !updated {
			return false, "", errStaleTokenCheck
		}
	}
	if checkErr == nil {
		return true, "令牌有效", nil
	}
	return false, checkErr.Error(), nil
}

func writeTokenCheckError(w http.ResponseWriter, err error) {
	if errors.Is(err, errStaleTokenCheck) {
		writeErr(w, 409, "conflict_error", "stale_check", "检查期间令牌已变更，请重试")
		return
	}
	writeErr(w, 500, "server_error", "persistence_error", "检查状态持久化失败")
}

func (s *Server) handleTokenCheck(w http.ResponseWriter, r *http.Request) {
	if pathID(r) <= 0 {
		writeErr(w, 400, "invalid_request_error", "invalid_id", "无效的token id")
		return
	}
	t := s.pool.Get(pathID(r))
	if t == nil {
		writeErr(w, 404, "invalid_request_error", "not_found", "token not found")
		return
	}
	ok, msg, err := s.checkToken(r.Context(), t)
	if err != nil {
		writeTokenCheckError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": ok, "message": msg})
}

func (s *Server) handleTokenCheckAll(w http.ResponseWriter, r *http.Request) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	okN, badN := 0, 0
	var resultErr error
	for _, v := range s.pool.List() {
		t := s.pool.Get(v.ID)
		if t == nil {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			ok, _, err := s.checkToken(r.Context(), t)
			mu.Lock()
			defer mu.Unlock()
			if err != nil && (resultErr == nil || !errors.Is(err, errStaleTokenCheck)) {
				resultErr = err
			}
			if ok {
				okN++
			} else {
				badN++
			}
		}()
	}
	wg.Wait()
	if resultErr != nil {
		writeTokenCheckError(w, resultErr)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": okN, "failed": badN})
}

func (s *Server) handleKeyList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"data": s.keys.List(), "static_count": len(s.cfg.APIKeys)})
}

func (s *Server) handleKeyCreate(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	if !decodeAdminJSON(w, r, adminJSONLimit, &in) {
		return
	}
	k, err := s.keys.Create(in.Name)
	if err != nil {
		writeErr(w, 500, "server_error", "persistence_error", "管理变更持久化失败")
		return
	}
	writeJSON(w, 200, k)
}

func (s *Server) handleKeyPatch(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name    *string `json:"name"`
		Enabled *bool   `json:"enabled"`
	}
	if !decodeAdminJSON(w, r, adminJSONLimit, &in) {
		return
	}
	if pathID(r) <= 0 || (in.Name == nil && in.Enabled == nil) {
		writeErr(w, 400, "invalid_request_error", "invalid_payload", "需要有效的key变更")
		return
	}
	found, err := s.keys.UpdateChecked(pathID(r), in.Name, in.Enabled)
	if !adminMutationResult(w, found, err, "key") {
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleKeyDelete(w http.ResponseWriter, r *http.Request) {
	if pathID(r) <= 0 {
		writeErr(w, 400, "invalid_request_error", "invalid_id", "无效的key id")
		return
	}
	found, err := s.keys.DeleteChecked(pathID(r))
	if !adminMutationResult(w, found, err, "key") {
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func startOfToday() int64 {
	n := time.Now().In(config.CST)
	return time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, config.CST).Unix()
}

type bucket struct {
	T       int64 `json:"t"`
	Total   int   `json:"total"`
	Success int   `json:"success"`
	Fail    int   `json:"fail"`
}

func (s *Server) series(since, step int64) []bucket {
	n := int((time.Now().Unix()-since)/step) + 1
	out := make([]bucket, n)
	for i := range out {
		out[i].T = since + int64(i)*step
	}
	rows, err := s.store.R.Query(`SELECT (ts-?)/? AS b, COUNT(*), SUM(status=200) FROM logs WHERE ts>=? GROUP BY b`, since, step, since)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var b, total, succ int
		rows.Scan(&b, &total, &succ)
		if b >= 0 && b < n {
			out[b].Total, out[b].Success, out[b].Fail = total, succ, total-succ
		}
	}
	return out
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	today := startOfToday()
	var total, succ, allTotal, allSucc int
	var avgLat float64
	s.store.R.QueryRow(`SELECT COUNT(*), COALESCE(SUM(status=200),0), COALESCE(AVG(CASE WHEN status=200 THEN latency_ms END),0)
		FROM logs WHERE ts>=?`, today).Scan(&total, &succ, &avgLat)
	s.store.R.QueryRow(`SELECT COUNT(*), COALESCE(SUM(status=200),0) FROM logs`).Scan(&allTotal, &allSucc)

	type kv struct {
		Name    string `json:"name"`
		Total   int    `json:"total"`
		Success int    `json:"success"`
	}
	group := func(q string) []kv {
		var out []kv
		rows, err := s.store.R.Query(q, today)
		if err != nil {
			return out
		}
		defer rows.Close()
		for rows.Next() {
			var x kv
			rows.Scan(&x.Name, &x.Total, &x.Success)
			out = append(out, x)
		}
		return out
	}
	models := group(`SELECT model, COUNT(*), SUM(status=200) FROM logs WHERE ts>=? GROUP BY model ORDER BY 2 DESC LIMIT 10`)
	keyRows := group(`SELECT CAST(key_id AS TEXT), COUNT(*), SUM(status=200) FROM logs WHERE ts>=? GROUP BY key_id ORDER BY 2 DESC LIMIT 10`)
	names := s.keys.Names()
	for i := range keyRows {
		id, _ := strconv.ParseInt(keyRows[i].Name, 10, 64)
		if n, ok := names[id]; ok && n != "" {
			keyRows[i].Name = n
		} else {
			keyRows[i].Name = "#" + keyRows[i].Name
		}
	}
	errs := group(`SELECT error, COUNT(*), 0 FROM logs WHERE ts>=? AND status<>200 GROUP BY error ORDER BY 2 DESC LIMIT 8`)

	now := time.Now().Unix()
	writeJSON(w, 200, map[string]any{
		"pool":         s.pool.Summary(),
		"store_writes": s.store.Status(),
		"today": map[string]any{
			"total": total, "success": succ, "fail": total - succ, "avg_latency_ms": int(avgLat),
		},
		"all":    map[string]any{"total": allTotal, "success": allSucc},
		"hourly": s.series(now-now%3600-23*3600, 3600),
		"daily":  s.series(today-13*86400, 86400),
		"models": models,
		"keys":   keyRows,
		"errors": errs,
	})
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	offset, _ := strconv.Atoi(q.Get("offset"))
	where, args := "1=1", []any{}
	switch q.Get("status") {
	case "ok":
		where += " AND status=200"
	case "fail":
		where += " AND status<>200"
	}
	if v := q.Get("token_id"); v != "" {
		where += " AND token_id=?"
		args = append(args, v)
	}
	if v := q.Get("key_id"); v != "" {
		where += " AND key_id=?"
		args = append(args, v)
	}
	var total int
	s.store.R.QueryRow(`SELECT COUNT(*) FROM logs WHERE `+where, args...).Scan(&total)
	rows, err := s.store.R.Query(`SELECT id,ts,key_id,token_id,endpoint,model,upstream_model,size,status,latency_ms,attempts,error
		FROM logs WHERE `+where+` ORDER BY id DESC LIMIT ? OFFSET ?`, append(args, limit, offset)...)
	if err != nil {
		writeErr(w, 500, "server_error", "", err.Error())
		return
	}
	defer rows.Close()
	keyNames := s.keys.Names()
	tokNames := map[int64]string{}
	for _, t := range s.pool.List() {
		tokNames[t.ID] = t.Masked
		if t.Name != "" {
			tokNames[t.ID] = t.Name + " (" + t.Masked + ")"
		}
	}
	var out []map[string]any
	for rows.Next() {
		var id, ts, keyID, tokID, lat int64
		var ep, model, upm, size, errMsg string
		var status, attempts int
		rows.Scan(&id, &ts, &keyID, &tokID, &ep, &model, &upm, &size, &status, &lat, &attempts, &errMsg)
		out = append(out, map[string]any{"id": id, "ts": ts, "key": keyNames[keyID], "token": tokNames[tokID], "token_id": tokID,
			"endpoint": ep, "model": model, "upstream_model": upm, "size": size, "status": status,
			"latency_ms": lat, "attempts": attempts, "error": errMsg})
	}
	writeJSON(w, 200, map[string]any{"data": out, "total": total})
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	c := s.cfg
	writeJSON(w, 200, map[string]any{
		"version": s.build.Version, "commit": s.build.Commit, "build_time": s.build.BuildTime,
		"upstream_base": c.UpstreamBase, "default_model": c.DefaultModel, "edit_model": c.EditModel,
		"model_map": c.ModelMap, "model_catalog": c.ModelCatalog(), "daily_limit": c.DailyLimit, "token_concurrency": c.TokenConcurrency,
		"async_edit_models": c.AsyncEditModels, "sync_edit_models": c.EditModels,
		"async_poll_interval_sec": int(c.AsyncPollInterval.Seconds()), "async_task_timeout_sec": int(c.AsyncTaskTimeout.Seconds()),
		"max_retries": c.MaxRetries, "queue_timeout_sec": int(c.QueueTimeout.Seconds()),
		"upstream_timeout_sec": int(c.UpstreamTimeout.Seconds()), "max_side": c.MaxSide,
		"default_size": c.DefaultSize, "quality_steps": c.QualitySteps,
		"upscale_models": c.UpscaleModels, "upscale_max_side": c.UpscaleOutputSide(),
		"upscale_max_input_side": c.UpscaleOutputSide() / 4,
	})
}
