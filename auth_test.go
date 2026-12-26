package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testDo(h http.Handler, method, path, cookie, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func testLogin(t *testing.T, h http.Handler, user, pass string) (string, int, string) {
	t.Helper()
	rec := testDo(h, http.MethodPost, "/api/login", "", fmt.Sprintf(`{"username":%q,"password":%q}`, user, pass), nil)
	if rec.Code != http.StatusOK {
		return "", rec.Code, rec.Body.String()
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			return c.Name + "=" + c.Value, rec.Code, rec.Body.String()
		}
	}
	t.Fatalf("login response for %s has no session cookie", user)
	return "", rec.Code, ""
}

func decodeMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("bad json: %v body=%s", err, rec.Body.String())
	}
	return m
}

func TestAuthLoginAndRoles(t *testing.T) {
	s, err := newServer("", "Asia/Shanghai", "")
	if err != nil {
		t.Fatal(err)
	}
	h := s.routes()

	// 未登录：状态接口返回 authenticated=false，业务接口 401
	rec := testDo(h, http.MethodGet, "/api/auth/status", "", "", nil)
	if m := decodeMap(t, rec); m["authenticated"] != false {
		t.Fatalf("status should be unauthenticated: %v", m)
	}
	if rec := testDo(h, http.MethodGet, "/api/overview", "", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth overview code = %d, want 401", rec.Code)
	}
	if rec := testDo(h, http.MethodPost, "/api/plan", "", `{}`, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth plan code = %d, want 401", rec.Code)
	}

	// 默认账号 admin/admin
	if _, code, _ := testLogin(t, h, "admin", "wrong"); code != http.StatusUnauthorized {
		t.Fatalf("wrong password code = %d, want 401", code)
	}
	adminCookie, code, _ := testLogin(t, h, "admin", "admin")
	if code != http.StatusOK || adminCookie == "" {
		t.Fatalf("default admin/admin login failed: %d", code)
	}
	rec = testDo(h, http.MethodGet, "/api/auth/status", adminCookie, "", nil)
	m := decodeMap(t, rec)
	if m["authenticated"] != true || m["defaultAdminPassword"] != true {
		t.Fatalf("admin status wrong: %v", m)
	}
	if u, _ := m["user"].(map[string]any); u["role"] != roleAdmin {
		t.Fatalf("admin role wrong: %v", m["user"])
	}
	if rec := testDo(h, http.MethodGet, "/api/overview", adminCookie, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("admin overview code = %d", rec.Code)
	}

	// 管理员创建只读用户
	rec = testDo(h, http.MethodPost, "/api/users", adminCookie, `{"username":"viewer01","password":"pass123","role":"viewer"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("create viewer: %d %s", rec.Code, rec.Body.String())
	}
	if rec := testDo(h, http.MethodPost, "/api/users", adminCookie, `{"username":"viewer01","password":"pass123"}`, nil); rec.Code != http.StatusConflict {
		t.Fatalf("duplicate user code = %d, want 409", rec.Code)
	}
	if rec := testDo(h, http.MethodPost, "/api/users", adminCookie, `{"username":"中文名","password":"pass123"}`, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad username code = %d, want 400", rec.Code)
	}
	if rec := testDo(h, http.MethodPost, "/api/users", adminCookie, `{"username":"viewer02","password":"123"}`, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("short password code = %d, want 400", rec.Code)
	}

	// 只读用户：可看，不可做任何修改
	viewerCookie, code, _ := testLogin(t, h, "viewer01", "pass123")
	if code != http.StatusOK {
		t.Fatalf("viewer login failed: %d", code)
	}
	m = decodeMap(t, testDo(h, http.MethodGet, "/api/auth/status", viewerCookie, "", nil))
	if m["authenticated"] != true || m["defaultAdminPassword"] != false {
		t.Fatalf("viewer status wrong: %v", m)
	}
	if u, _ := m["user"].(map[string]any); u["role"] != roleViewer {
		t.Fatalf("viewer role wrong: %v", u)
	}
	if rec := testDo(h, http.MethodGet, "/api/overview", viewerCookie, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("viewer overview code = %d, want 200", rec.Code)
	}
	if rec := testDo(h, http.MethodGet, "/api/nodes/ghost/history", viewerCookie, "", nil); rec.Code != http.StatusNotFound {
		// 不存在节点应返回 404（说明已通过鉴权进入业务逻辑），而不是 403/401
		t.Fatalf("viewer history unknown node code = %d, want 404", rec.Code)
	}
	writes := []struct{ method, path, body string }{
		{http.MethodPost, "/api/plan", `{"default":{"cpu":{"min":40,"max":50},"mem":{"min":40,"max":50}},"rules":[]}`},
		{http.MethodPost, "/api/plan/reset", `{}`},
		{http.MethodPost, "/api/master", `{"enabled":false}`},
		{http.MethodPost, "/api/nodes/x/policy", `{"mode":"off"}`},
		{http.MethodPost, "/api/nodes/policy", `{"mode":"off"}`},
		{http.MethodPost, "/api/nodes/x/remark", `{"remark":"x"}`},
		{http.MethodPost, "/api/users", `{"username":"hack","password":"pass123","role":"admin"}`},
		{http.MethodDelete, "/api/users/admin", ``},
		{http.MethodGet, "/api/users", ``},
	}
	for _, w := range writes {
		if rec := testDo(h, w.method, w.path, viewerCookie, w.body, nil); rec.Code != http.StatusForbidden {
			t.Errorf("viewer %s %s code = %d, want 403 (%s)", w.method, w.path, rec.Code, rec.Body.String())
		}
	}

	// 管理员查看用户列表
	rec = testDo(h, http.MethodGet, "/api/users", adminCookie, "", nil)
	var ul struct {
		Users []PublicUser `json:"users"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &ul)
	if len(ul.Users) != 2 || ul.Users[0].Username != "admin" || ul.Users[1].Username != "viewer01" || ul.Users[1].Role != roleViewer {
		t.Fatalf("users list wrong: %+v", ul.Users)
	}
	if strings.Contains(rec.Body.String(), "passwordHash") {
		t.Fatalf("users list must not leak password hashes")
	}

	// 管理员不能删除自己
	if rec := testDo(h, http.MethodDelete, "/api/users/admin", adminCookie, "", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("delete self code = %d, want 400", rec.Code)
	}
	// 删除只读用户后，其会话立即失效
	if rec := testDo(h, http.MethodDelete, "/api/users/viewer01", adminCookie, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("delete viewer code = %d %s", rec.Code, rec.Body.String())
	}
	if rec := testDo(h, http.MethodGet, "/api/overview", viewerCookie, "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("deleted user's session should be rejected, got %d", rec.Code)
	}
	if _, code, _ := testLogin(t, h, "viewer01", "pass123"); code != http.StatusUnauthorized {
		t.Fatalf("deleted user login code = %d, want 401", code)
	}

	// 退出登录后会话失效
	if rec := testDo(h, http.MethodPost, "/api/logout", adminCookie, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("logout code = %d", rec.Code)
	}
	if rec := testDo(h, http.MethodGet, "/api/overview", adminCookie, "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("after logout overview code = %d, want 401", rec.Code)
	}
}

func TestPasswordChangeAndPersistence(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	s, err := newServer(statePath, "Asia/Shanghai", "")
	if err != nil {
		t.Fatal(err)
	}
	h := s.routes()
	adminCookie, _, _ := testLogin(t, h, "admin", "admin")

	if rec := testDo(h, http.MethodPost, "/api/account/password", adminCookie, `{"oldPassword":"bad","newPassword":"NewPass9"}`, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("wrong old password code = %d, want 400", rec.Code)
	}
	if rec := testDo(h, http.MethodPost, "/api/account/password", adminCookie, `{"oldPassword":"admin","newPassword":"123"}`, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("short new password code = %d, want 400", rec.Code)
	}
	if rec := testDo(h, http.MethodPost, "/api/account/password", adminCookie, `{"oldPassword":"admin","newPassword":"NewPass9"}`, nil); rec.Code != http.StatusOK {
		t.Fatalf("change password code = %d %s", rec.Code, rec.Body.String())
	}
	// 不再是默认密码
	m := decodeMap(t, testDo(h, http.MethodGet, "/api/auth/status", adminCookie, "", nil))
	if m["defaultAdminPassword"] != false {
		t.Fatalf("defaultAdminPassword should be false after change")
	}
	// 旧密码失效，新密码可登录
	if _, code, _ := testLogin(t, h, "admin", "admin"); code != http.StatusUnauthorized {
		t.Fatalf("old password should fail, code=%d", code)
	}
	if ck, code, _ := testLogin(t, h, "admin", "NewPass9"); code != http.StatusOK || ck == "" {
		t.Fatalf("new password login failed: %d", code)
	}
	// 持久化：state.json 不含明文密码；重启加载后仍用新密码
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "NewPass9") || !strings.Contains(string(raw), "passwordHash") {
		t.Fatalf("state file must store hashed password only")
	}
	s2, err := newServer(statePath, "Asia/Shanghai", "")
	if err != nil {
		t.Fatal(err)
	}
	h2 := s2.routes()
	if _, code, _ := testLogin(t, h2, "admin", "admin"); code != http.StatusUnauthorized {
		t.Fatalf("after reload old password should fail")
	}
	if _, code, _ := testLogin(t, h2, "admin", "NewPass9"); code != http.StatusOK {
		t.Fatalf("after reload new password should work")
	}
}

func TestAgentTokenAndAPIKey(t *testing.T) {
	hb := `{"node":"n1","ip":"10.0.0.9","hostname":"n1","cores":8,"cpu":10,"memTotal":1000,"memUsed":500,"disks":[],"agent":{}}`

	// 配置了 --token：Agent 必须带 X-Token；同时该 token 可作管理员级 API Key
	s, err := newServer("", "Asia/Shanghai", "secret")
	if err != nil {
		t.Fatal(err)
	}
	h := s.routes()
	if rec := testDo(h, http.MethodPost, "/api/agent/heartbeat", "", hb, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("heartbeat without token code = %d, want 401", rec.Code)
	}
	if rec := testDo(h, http.MethodPost, "/api/agent/heartbeat", "", hb, map[string]string{"X-Token": "wrong"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("heartbeat wrong token code = %d, want 401", rec.Code)
	}
	if rec := testDo(h, http.MethodPost, "/api/agent/heartbeat", "", hb, map[string]string{"X-Token": "secret"}); rec.Code != http.StatusOK {
		t.Fatalf("heartbeat with token code = %d, want 200", rec.Code)
	}
	if rec := testDo(h, http.MethodPost, "/api/agent/heartbeat?token=secret", "", hb, nil); rec.Code != http.StatusOK {
		t.Fatalf("heartbeat query token code = %d, want 200", rec.Code)
	}
	// API Key 可直接读接口与写入
	if rec := testDo(h, http.MethodGet, "/api/overview", "", "", map[string]string{"X-Token": "secret"}); rec.Code != http.StatusOK {
		t.Fatalf("apikey overview code = %d, want 200", rec.Code)
	}
	if rec := testDo(h, http.MethodPost, "/api/master", "", `{"enabled":false}`, map[string]string{"X-Token": "secret"}); rec.Code != http.StatusOK {
		t.Fatalf("apikey master code = %d, want 200", rec.Code)
	}
	// 无会话、错误 API Key 仍 401
	if rec := testDo(h, http.MethodGet, "/api/overview", "", "", map[string]string{"X-Token": "bad"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad apikey overview code = %d, want 401", rec.Code)
	}

	// 未配置 --token（默认）：Agent 心跳免令牌（兼容内网旧行为），浏览器接口仍需登录
	s2, _ := newServer("", "Asia/Shanghai", "")
	h2 := s2.routes()
	if rec := testDo(h2, http.MethodPost, "/api/agent/heartbeat", "", hb, nil); rec.Code != http.StatusOK {
		t.Fatalf("heartbeat with empty token code = %d, want 200", rec.Code)
	}
	if rec := testDo(h2, http.MethodGet, "/api/overview", "", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("overview without login code = %d, want 401", rec.Code)
	}
}

func TestOfflineNodesHidden(t *testing.T) {
	s, err := newServer("", "Asia/Shanghai", "")
	if err != nil {
		t.Fatal(err)
	}
	h := s.routes()
	adminCookie, _, _ := testLogin(t, h, "admin", "admin")
	hb := `{"node":"tmp-node","ip":"10.0.0.9","hostname":"tmp-node","cores":8,"cpu":12,"memTotal":1000,"memUsed":500,"disks":[],"agent":{}}`
	if rec := testDo(h, http.MethodPost, "/api/agent/heartbeat", "", hb, nil); rec.Code != http.StatusOK {
		t.Fatalf("heartbeat code = %d", rec.Code)
	}
	nodeNames := func() []string {
		rec := testDo(h, http.MethodGet, "/api/overview", adminCookie, "", nil)
		var ov Overview
		if err := json.Unmarshal(rec.Body.Bytes(), &ov); err != nil {
			t.Fatal(err)
		}
		names := make([]string, 0, len(ov.Nodes))
		for _, n := range ov.Nodes {
			names = append(names, n.Node)
		}
		return names
	}
	if names := nodeNames(); len(names) != 1 || names[0] != "tmp-node" {
		t.Fatalf("online node should be listed: %v", names)
	}
	// 模拟超过 12 秒未上报 → 列表中不再出现
	s.mu.Lock()
	s.nodes["tmp-node"].LastSeen = time.Now().Add(-2 * offlineAfter).UnixMilli()
	s.mu.Unlock()
	if names := nodeNames(); len(names) != 0 {
		t.Fatalf("offline node must be hidden, got %v", names)
	}
	// 重新上报 → 2 秒内自动恢复显示
	if rec := testDo(h, http.MethodPost, "/api/agent/heartbeat", "", hb, nil); rec.Code != http.StatusOK {
		t.Fatalf("heartbeat code = %d", rec.Code)
	}
	if names := nodeNames(); len(names) != 1 || names[0] != "tmp-node" {
		t.Fatalf("node should reappear after heartbeat: %v", names)
	}
}

func TestUserRenameMigratesSessionAndPersists(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	s, err := newServer(path, "Asia/Shanghai", "")
	if err != nil {
		t.Fatal(err)
	}
	h := s.routes()
	adminCookie, _, _ := testLogin(t, h, "admin", "admin")

	rec := testDo(h, http.MethodPost, "/api/users", adminCookie,
		`{"username":"viewer01","password":"view1234","role":"viewer"}`, nil)
	if rec.Code != http.StatusOK || decodeMap(t, rec)["ok"] != true {
		t.Fatalf("create user failed: %d %s", rec.Code, rec.Body.String())
	}
	viewerCookie, _, _ := testLogin(t, h, "viewer01", "view1234")

	rec = testDo(h, http.MethodPost, "/api/users/viewer01/rename", adminCookie, `{"username":"viewer02"}`, nil)
	if rec.Code != http.StatusOK || decodeMap(t, rec)["ok"] != true {
		t.Fatalf("rename failed: %d %s", rec.Code, rec.Body.String())
	}
	// 旧会话自动迁移，无需重新登录
	if rec := testDo(h, http.MethodGet, "/api/overview", viewerCookie, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("renamed user session should stay valid: %d", rec.Code)
	}
	// 旧用户名已不可登录，新用户名可用原密码登录
	if _, code, _ := testLogin(t, h, "viewer01", "view1234"); code != http.StatusUnauthorized {
		t.Fatalf("old username should no longer login: %d", code)
	}
	if _, code, _ := testLogin(t, h, "viewer02", "view1234"); code != http.StatusOK {
		t.Fatalf("new username should login: %d", code)
	}
	// 重启后仍保留新用户名
	s2, err := newServer(path, "Asia/Shanghai", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, code, _ := testLogin(t, s2.routes(), "viewer02", "view1234"); code != http.StatusOK {
		t.Fatalf("renamed username should persist after restart: %d", code)
	}
}

func TestUserManagementWorksWhenStatePathUnwritable(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocked")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := newServer(filepath.Join(blocker, "state.json"), "Asia/Shanghai", "")
	if err != nil {
		t.Fatal(err)
	}
	h := s.routes()
	adminCookie, _, _ := testLogin(t, h, "admin", "admin")

	// 数据卷只读时，新增用户与改密码仍应在内存中生效，并返回 warning
	rec := testDo(h, http.MethodPost, "/api/users", adminCookie,
		`{"username":"viewer03","password":"view1234","role":"viewer"}`, nil)
	if rec.Code != http.StatusOK || decodeMap(t, rec)["ok"] != true {
		t.Fatalf("create user should succeed in memory: %d %s", rec.Code, rec.Body.String())
	}
	if _, code, _ := testLogin(t, h, "viewer03", "view1234"); code != http.StatusOK {
		t.Fatalf("new user should be able to login immediately: %d", code)
	}
	rec = testDo(h, http.MethodPost, "/api/account/password", adminCookie,
		`{"oldPassword":"admin","newPassword":"newpass2026"}`, nil)
	if rec.Code != http.StatusOK || decodeMap(t, rec)["ok"] != true {
		t.Fatalf("password change should succeed in memory: %d %s", rec.Code, rec.Body.String())
	}
	if _, code, _ := testLogin(t, h, "admin", "newpass2026"); code != http.StatusOK {
		t.Fatalf("new password should work immediately: %d", code)
	}
	rec = testDo(h, http.MethodGet, "/api/overview", adminCookie, "", nil)
	var ov Overview
	if err := json.Unmarshal(rec.Body.Bytes(), &ov); err != nil {
		t.Fatal(err)
	}
	if ov.PersistWarning == "" {
		t.Fatal("overview should expose persistWarning")
	}
}
