package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

const (
	sessionCookieName = "resload_session"
	sessionTTL        = 12 * time.Hour
	passwordIter      = 20000

	roleAdmin  = "admin"
	roleViewer = "viewer"
)

// UserRecord is the persisted form of an account. Passwords are never stored: only
// salt + iterated HMAC-SHA256 digest.
type UserRecord struct {
	PasswordHash string `json:"passwordHash"`
	Salt         string `json:"salt"`
	Role         string `json:"role"` // admin | viewer
	CreatedAt    int64  `json:"createdAt"`
}

type sessionInfo struct {
	Username string
	Expires  time.Time
}

// PublicUser is the safe view of an account returned by the API.
type PublicUser struct {
	Username  string `json:"username"`
	Role      string `json:"role"`
	CreatedAt int64  `json:"createdAt"`
}

type loginReq struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// ---- password helpers ----

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand 不可用时退化为时间戳（正常系统不会走到这里）
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func derivePassword(password, salt string, iter int) string {
	mac := hmac.New(sha256.New, []byte(password))
	mac.Write([]byte(salt))
	u := mac.Sum(nil)
	for i := 1; i < iter; i++ {
		mac.Reset()
		mac.Write(u)
		u = mac.Sum(u[:0])
	}
	return hex.EncodeToString(u)
}

func newUserRecord(password, role string, now int64) *UserRecord {
	salt := randHex(16)
	return &UserRecord{PasswordHash: derivePassword(password, salt, passwordIter), Salt: salt, Role: role, CreatedAt: now}
}

func (u *UserRecord) checkPassword(password string) bool {
	if u == nil || u.Salt == "" {
		return false
	}
	got := derivePassword(password, u.Salt, passwordIter)
	return subtle.ConstantTimeCompare([]byte(got), []byte(u.PasswordHash)) == 1
}

func validUsername(name string) bool {
	if len(name) < 2 || len(name) > 32 {
		return false
	}
	for _, c := range name {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.' {
			continue
		}
		return false
	}
	return true
}

// seedDefaultAdminIfNeeded creates admin/admin when no account exists (first start / legacy state file).
func (s *Server) seedDefaultAdminLocked() {
	if len(s.users) > 0 {
		return
	}
	s.users["admin"] = newUserRecord("admin", roleAdmin, time.Now().UnixMilli())
}

// isDefaultAdminPassword reports whether admin still uses the shipped default password.
func (s *Server) isDefaultAdminPassword() bool {
	s.mu.RLock()
	rec := s.users["admin"]
	s.mu.RUnlock()
	return rec != nil && rec.checkPassword("admin")
}

// ---- session handling ----

func (s *Server) createSession(username string) (string, time.Time) {
	tok := randHex(32)
	exp := time.Now().Add(sessionTTL)
	s.sessMu.Lock()
	now := time.Now()
	for k, v := range s.sessions {
		if now.After(v.Expires) {
			delete(s.sessions, k)
		}
	}
	s.sessions[tok] = sessionInfo{Username: username, Expires: exp}
	s.sessMu.Unlock()
	return tok, exp
}

func (s *Server) dropSession(tok string) {
	s.sessMu.Lock()
	delete(s.sessions, tok)
	s.sessMu.Unlock()
}

func (s *Server) dropUserSessions(username string) {
	s.sessMu.Lock()
	for k, v := range s.sessions {
		if v.Username == username {
			delete(s.sessions, k)
		}
	}
	s.sessMu.Unlock()
}

func (s *Server) renameUserSessions(oldName, newName string) {
	s.sessMu.Lock()
	for k, v := range s.sessions {
		if v.Username == oldName {
			v.Username = newName
			s.sessions[k] = v
		}
	}
	s.sessMu.Unlock()
}

// currentUser resolves the caller: a valid session cookie, or the optional machine token
// (--token / RESLOAD_TOKEN, passed as X-Token) which acts as an admin API key for scripts.
func (s *Server) currentUser(r *http.Request) (*UserRecord, string, bool) {
	if s.token != "" {
		got := r.Header.Get("X-Token")
		if got == "" {
			got = r.URL.Query().Get("token")
		}
		if got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) == 1 {
			return &UserRecord{Role: roleAdmin}, "api-key", true
		}
	}
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return nil, "", false
	}
	s.sessMu.Lock()
	si, ok := s.sessions[c.Value]
	if ok && time.Now().After(si.Expires) {
		delete(s.sessions, c.Value)
		ok = false
	}
	s.sessMu.Unlock()
	if !ok {
		return nil, "", false
	}
	s.mu.RLock()
	rec, exists := s.users[si.Username]
	s.mu.RUnlock()
	if !exists {
		return nil, "", false
	}
	return rec, si.Username, true
}

func (s *Server) requireAuth(w http.ResponseWriter, r *http.Request) (*UserRecord, string, bool) {
	rec, uname, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "未登录或登录已过期，请重新登录"})
		return nil, "", false
	}
	return rec, uname, true
}

func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request) (*UserRecord, string, bool) {
	rec, uname, ok := s.requireAuth(w, r)
	if !ok {
		return nil, "", false
	}
	if rec.Role != roleAdmin {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "当前账号为只读用户，仅可查看，无权修改"})
		return nil, "", false
	}
	return rec, uname, true
}

func (s *Server) authOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, _, ok := s.requireAuth(w, r); !ok {
			return
		}
		h(w, r)
	}
}

func (s *Server) adminOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, _, ok := s.requireAdmin(w, r); !ok {
			return
		}
		h(w, r)
	}
}

// ---- auth handlers ----

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	rec, uname, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "authenticated": false})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                   true,
		"authenticated":        true,
		"user":                 PublicUser{Username: uname, Role: rec.Role},
		"defaultAdminPassword": rec.Role == roleAdmin && s.isDefaultAdminPassword(),
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req loginReq
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "%v", err)
		return
	}
	uname := strings.TrimSpace(req.Username)
	s.mu.RLock()
	rec := s.users[uname]
	// 复制一份，避免校验时长时间持锁
	var cp UserRecord
	if rec != nil {
		cp = *rec
	}
	s.mu.RUnlock()
	if rec == nil || !cp.checkPassword(req.Password) {
		time.Sleep(150 * time.Millisecond) // 轻微延迟，降低暴力尝试速度
		fail(w, http.StatusUnauthorized, "用户名或密码错误")
		return
	}
	tok, exp := s.createSession(uname)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    tok,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(time.Until(exp).Seconds()),
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "user": PublicUser{Username: uname, Role: cp.Role},
		"defaultAdminPassword": cp.Role == roleAdmin && s.isDefaultAdminPassword(),
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		s.dropSession(c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookieName, Value: "", Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleAccountPassword lets any logged-in user change their own password.
func (s *Server) handleAccountPassword(w http.ResponseWriter, r *http.Request) {
	_, uname, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	var req struct {
		OldPassword string `json:"oldPassword"`
		NewPassword string `json:"newPassword"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "%v", err)
		return
	}
	if uname == "api-key" {
		fail(w, http.StatusBadRequest, "API Key 方式不支持修改密码，请使用账号登录后操作")
		return
	}
	if len(req.NewPassword) < 4 || len(req.NewPassword) > 64 {
		fail(w, http.StatusBadRequest, "新密码长度需在 4~64 个字符之间")
		return
	}
	s.mu.Lock()
	rec := s.users[uname]
	if rec == nil {
		s.mu.Unlock()
		fail(w, http.StatusUnauthorized, "账号不存在")
		return
	}
	if !rec.checkPassword(req.OldPassword) {
		s.mu.Unlock()
		fail(w, http.StatusBadRequest, "原密码不正确")
		return
	}
	nr := newUserRecord(req.NewPassword, rec.Role, rec.CreatedAt)
	*rec = *nr
	perr := s.saveLocked()
	s.mu.Unlock()
	// 即使数据卷只读，密码修改在内存中已立即生效；仅提示无法持久化，避免用户被锁死在默认密码上
	resp := map[string]any{"ok": true}
	if perr != nil {
		resp["warning"] = perr.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

// ---- user management (admin only) ----

func (s *Server) handleUsersList(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	names := make([]string, 0, len(s.users))
	for n := range s.users {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]PublicUser, 0, len(names))
	for _, n := range names {
		u := s.users[n]
		out = append(out, PublicUser{Username: n, Role: u.Role, CreatedAt: u.CreatedAt})
	}
	s.mu.RUnlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "users": out})
}

func (s *Server) handleUsersCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Role     string `json:"role"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "%v", err)
		return
	}
	uname := strings.TrimSpace(req.Username)
	if !validUsername(uname) {
		fail(w, http.StatusBadRequest, "用户名需为 2~32 位字母、数字、下划线、短横线或点（不支持中文与空格）")
		return
	}
	if len(req.Password) < 4 || len(req.Password) > 64 {
		fail(w, http.StatusBadRequest, "密码长度需在 4~64 个字符之间")
		return
	}
	role := strings.TrimSpace(req.Role)
	if role == "" {
		role = roleViewer
	}
	if role != roleViewer && role != roleAdmin {
		fail(w, http.StatusBadRequest, "角色只能为 admin（管理员）或 viewer（只读用户）")
		return
	}
	now := time.Now().UnixMilli()
	s.mu.Lock()
	if _, exists := s.users[uname]; exists {
		s.mu.Unlock()
		fail(w, http.StatusConflict, "用户名 %s 已存在", uname)
		return
	}
	rec := newUserRecord(req.Password, role, now)
	s.users[uname] = rec
	perr := s.saveLocked()
	s.mu.Unlock()
	resp := map[string]any{"ok": true, "user": PublicUser{Username: uname, Role: role, CreatedAt: now}}
	if perr != nil {
		resp["warning"] = perr.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleUsersRename lets an admin rename an account. Active sessions of that account are
// migrated to the new name so the caller is not logged out.
func (s *Server) handleUsersRename(w http.ResponseWriter, r *http.Request) {
	oldName := r.PathValue("name")
	var req struct {
		Username string `json:"username"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "%v", err)
		return
	}
	newName := strings.TrimSpace(req.Username)
	if !validUsername(newName) {
		fail(w, http.StatusBadRequest, "新用户名需为 2~32 位字母、数字、下划线、短横线或点（不支持中文与空格）")
		return
	}
	if oldName == newName {
		fail(w, http.StatusBadRequest, "新用户名与原用户名相同")
		return
	}
	s.mu.Lock()
	rec, exists := s.users[oldName]
	if !exists {
		s.mu.Unlock()
		fail(w, http.StatusNotFound, "用户 %s 不存在", oldName)
		return
	}
	if _, taken := s.users[newName]; taken {
		s.mu.Unlock()
		fail(w, http.StatusConflict, "用户名 %s 已存在", newName)
		return
	}
	delete(s.users, oldName)
	s.users[newName] = rec
	perr := s.saveLocked()
	updated := PublicUser{Username: newName, Role: rec.Role, CreatedAt: rec.CreatedAt}
	s.mu.Unlock()
	s.renameUserSessions(oldName, newName)
	resp := map[string]any{"ok": true, "user": updated}
	if perr != nil {
		resp["warning"] = perr.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleUsersDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	_, self, _ := s.requireAdmin(w, r)
	if name == self {
		fail(w, http.StatusBadRequest, "不能删除当前登录的账号")
		return
	}
	s.mu.Lock()
	rec, exists := s.users[name]
	if !exists {
		s.mu.Unlock()
		fail(w, http.StatusNotFound, "用户 %s 不存在", name)
		return
	}
	if rec.Role == roleAdmin {
		admins := 0
		for _, u := range s.users {
			if u.Role == roleAdmin {
				admins++
			}
		}
		if admins <= 1 {
			s.mu.Unlock()
			fail(w, http.StatusBadRequest, "至少需要保留一个管理员账号")
			return
		}
	}
	delete(s.users, name)
	perr := s.saveLocked()
	s.mu.Unlock()
	s.dropUserSessions(name)
	resp := map[string]any{"ok": true}
	if perr != nil {
		resp["warning"] = perr.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}
