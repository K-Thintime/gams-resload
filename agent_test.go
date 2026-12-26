package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const sampleProcStat = `cpu  1000 50 300 9000 80 0 10 5 0 0
cpu0 500 25 150 4500 40 0 5 2 0 0
cpu1 500 25 150 4500 40 0 5 3 0 0
cpu2 0 0 0 0 0 0 0 0 0 0
intr 12345 1 2 3
ctxt 99999
`

const sampleProcMeminfo = `MemTotal:       65536000 kB
MemFree:         8000000 kB
MemAvailable:   20480000 kB
Buffers:          500000 kB
Cached:         10000000 kB
SwapTotal:          2048 kB
SwapCached:            0 kB
Shmem:            200000 kB
SReclaimable:     600000 kB
`

func writeTemp(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReadCPUStat(t *testing.T) {
	p := writeTemp(t, "stat", sampleProcStat)
	s, cores, err := readCPUStat(p)
	if err != nil {
		t.Fatal(err)
	}
	// total = 1000+50+300+9000+80+0+10+5 = 10445 ; idle+iowait = 9080 ; busy = 1365
	if cores != 3 {
		t.Errorf("cores = %d, want 3", cores)
	}
	if s.total != 10445 || s.busy != 1365 {
		t.Errorf("sample = %+v, want total=10445 busy=1365", s)
	}
}

func TestReadCPUStatErrors(t *testing.T) {
	if _, _, err := readCPUStat(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("expected error for missing file")
	}
	p := writeTemp(t, "bad", "cpu0 1 2 3\n")
	if _, _, err := readCPUStat(p); err == nil {
		t.Error("expected error when aggregate cpu line is missing")
	}
}

func TestReadMemInfo(t *testing.T) {
	p := writeTemp(t, "meminfo", sampleProcMeminfo)
	mi, err := readMemInfo(p)
	if err != nil {
		t.Fatal(err)
	}
	if mi.Total != 65536000*1024 {
		t.Errorf("Total = %d, want %d", mi.Total, 65536000*1024)
	}
	if mi.Available != 20480000*1024 {
		t.Errorf("Available = %d, want %d", mi.Available, 20480000*1024)
	}
	if mi.SwapTotal != 2048*1024 {
		t.Errorf("SwapTotal = %d, want %d", mi.SwapTotal, 2048*1024)
	}
}

func TestReadMemInfoFallback(t *testing.T) {
	// 没有 MemAvailable 时按 MemFree+Buffers+Cached+SReclaimable-Shmem 估算
	p := writeTemp(t, "meminfo-old", `MemTotal: 1000000 kB
MemFree: 100000 kB
Buffers: 50000 kB
Cached: 200000 kB
SReclaimable: 30000 kB
Shmem: 10000 kB
`)
	mi, err := readMemInfo(p)
	if err != nil {
		t.Fatal(err)
	}
	want := uint64(100000+50000+200000+30000-10000) * 1024
	if mi.Available != want {
		t.Errorf("fallback Available = %d, want %d", mi.Available, want)
	}
}

func TestUnescapeMount(t *testing.T) {
	if got := unescapeMount(`/mnt/disk\040one`); got != "/mnt/disk one" {
		t.Errorf("got %q", got)
	}
	if got := unescapeMount(`/mnt/a\134b`); got != `/mnt/a\b` {
		t.Errorf("got %q", got)
	}
}

func TestPolicyDirectiveFlowWithHeartbeat(t *testing.T) {
	// 最小闭环：heartbeat 请求 → 返回的 directive 与节点策略一致
	s, err := newServer("", "Asia/Shanghai", "")
	if err != nil {
		t.Fatal(err)
	}
	s.nodePolicies["n1"] = NodePolicy{Mode: policyManual, CPU: Band{20, 25}, Mem: Band{30, 35}}
	d := s.directiveLocked("n1", time.Now())
	if d.Mode != directiveBands || d.CPU != (Band{20, 25}) {
		t.Fatalf("unexpected directive: %+v", d)
	}
}

func TestSaveLockedReportsErrors(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := newServer(filepath.Join(blocker, "state.json"), "Asia/Shanghai", "")
	if err != nil {
		t.Fatal(err)
	}
	s.master = false
	if err := s.saveLocked(); err == nil {
		t.Error("expected an error when the data directory cannot be created")
	}
	// happy path: nested directory is created and a non-empty JSON file is written
	ok := filepath.Join(dir, "nested", "state.json")
	s2, err := newServer(ok, "Asia/Shanghai", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s2.saveLocked(); err != nil {
		t.Fatalf("unexpected save error: %v", err)
	}
	fi, err := os.Stat(ok)
	if err != nil || fi.Size() == 0 {
		t.Fatalf("state file missing or empty: %v", err)
	}
	if _, err := os.Stat(ok + ".tmp"); !os.IsNotExist(err) {
		t.Error("temporary state file should have been renamed away")
	}
}

func TestSelfMonitorRowAndAgentMerge(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(sampleProcStat), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "meminfo"), []byte(sampleProcMeminfo), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := newServer("", "Asia/Shanghai", "")
	if err != nil {
		t.Fatal(err)
	}
	s.hostName = "master-host"
	s.selfProc, s.selfRoot, s.selfIP, s.selfCores = dir, dir, "10.0.0.1", 3

	// 1) 仅启动主服务：自监控产生主服务宿主行，排在第一行，状态在线、来源 self
	s.selfPublish(0.62)
	n := s.nodes["master-host"]
	if n == nil {
		t.Fatal("自监控未创建主服务宿主行")
	}
	if n.Source != "self" || n.CPU != 62 {
		t.Fatalf("self sample wrong: source=%q cpu=%v", n.Source, n.CPU)
	}
	if n.MemTotal != 65536000*1024 || n.MemUsed != (65536000-20480000)*1024 {
		t.Fatalf("self mem wrong: total=%d used=%d", n.MemTotal, n.MemUsed)
	}
	if len(n.History) != 1 {
		t.Fatalf("history = %d, want 1", len(n.History))
	}

	rr := httptest.NewRecorder()
	s.handleOverview(rr, httptest.NewRequest(http.MethodGet, "/api/overview", nil))
	var ov Overview
	if err := json.Unmarshal(rr.Body.Bytes(), &ov); err != nil {
		t.Fatal(err)
	}
	if len(ov.Nodes) != 1 {
		t.Fatalf("overview nodes = %d, want 1", len(ov.Nodes))
	}
	m := ov.Nodes[0]
	if m.Node != "master-host" || m.Role != "master" || m.Source != "self" || !m.Online {
		t.Fatalf("master row view wrong: %+v", m)
	}

	// 2) 同机 Agent 以相同节点名上报：合并为同一行，来源切到 agent，自监控不再覆盖
	hb := `{"node":"master-host","ip":"10.0.0.1","hostname":"master-host","cores":3,"cpu":77.7,"memTotal":1000,"memUsed":500,"disks":[],"agent":{"duty":0.5,"allocMB":128}}`
	rr2 := httptest.NewRecorder()
	s.handleHeartbeat(rr2, httptest.NewRequest(http.MethodPost, "/api/agent/heartbeat", strings.NewReader(hb)))
	if rr2.Code != http.StatusOK {
		t.Fatalf("heartbeat code = %d", rr2.Code)
	}
	s.selfPublish(0.10) // should be ignored while the agent is fresh
	n = s.nodes["master-host"]
	if n.Source != "agent" || n.CPU != 77.7 || len(n.History) != 2 {
		t.Fatalf("agent should own the row: source=%q cpu=%v history=%d", n.Source, n.CPU, len(n.History))
	}
	// 其它节点加入后，主服务行仍排第一
	s.nodes["other-node"] = &nodeState{Node: "other-node", Source: "agent", LastSeen: time.Now().UnixMilli(), CPU: 10}
	rr3 := httptest.NewRecorder()
	s.handleOverview(rr3, httptest.NewRequest(http.MethodGet, "/api/overview", nil))
	ov = Overview{}
	_ = json.Unmarshal(rr3.Body.Bytes(), &ov)
	if len(ov.Nodes) != 2 || ov.Nodes[0].Node != "master-host" || ov.Nodes[0].Role != "master" || ov.Nodes[1].Role == "master" {
		t.Fatalf("master row should sort first: %+v", ov.Nodes)
	}

	// 3) Agent 停止上报超过 12 秒：行回退为自监控（不显示离线），注入信息清零
	s.mu.Lock()
	n.LastSeen = time.Now().Add(-2 * offlineAfter).UnixMilli()
	s.mu.Unlock()
	s.selfPublish(0.35)
	n = s.nodes["master-host"]
	if n.Source != "self" || n.CPU != 35 || n.Agent.Duty != 0 || n.Agent.AllocMB != 0 || len(n.History) != 3 {
		t.Fatalf("fallback to self failed: source=%q cpu=%v duty=%v history=%d", n.Source, n.CPU, n.Agent.Duty, len(n.History))
	}
}

func TestRemarkAPIAndPersistence(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	s, err := newServer(statePath, "Asia/Shanghai", "")
	if err != nil {
		t.Fatal(err)
	}
	h := s.routes()
	// 登录管理员获取会话 Cookie（接口已启用账号鉴权）
	loginRec := httptest.NewRecorder()
	h.ServeHTTP(loginRec, httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"username":"admin","password":"admin"}`)))
	if loginRec.Code != http.StatusOK || len(loginRec.Result().Cookies()) == 0 {
		t.Fatalf("admin login failed: %d %s", loginRec.Code, loginRec.Body.String())
	}
	authCookie := loginRec.Result().Cookies()[0]
	do := func(node, body string) (int, map[string]any) {
		req := httptest.NewRequest(http.MethodPost, "/api/nodes/"+node+"/remark", strings.NewReader(body))
		req.AddCookie(authCookie)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	getOverview := func() Overview {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/overview", nil)
		req.AddCookie(authCookie)
		h.ServeHTTP(rec, req)
		var ov Overview
		if err := json.Unmarshal(rec.Body.Bytes(), &ov); err != nil {
			t.Fatal(err)
		}
		return ov
	}

	// 未知节点 → 404
	if code, _ := do("ghost", `{"remark":"x"}`); code != http.StatusNotFound {
		t.Fatalf("unknown node code = %d, want 404", code)
	}
	s.mu.Lock()
	s.nodes["jq88"] = &nodeState{Node: "jq88", Source: "agent", LastSeen: time.Now().UnixMilli()}
	s.mu.Unlock()

	// 正常设置：首尾空白与换行/制表被规整
	if code, out := do("jq88", `{"remark":"  生产主库\n\t北京机房  "}`); code != http.StatusOK || out["remark"] != "生产主库 北京机房" {
		t.Fatalf("set remark: code=%d out=%v", code, out)
	}
	ov := getOverview()
	if len(ov.Nodes) != 1 || ov.Nodes[0].Remark != "生产主库 北京机房" {
		t.Fatalf("overview remark = %+v", ov.Nodes)
	}

	// 超过 40 个字符 → 400
	long := strings.Repeat("长", 41)
	if code, _ := do("jq88", `{"remark":"`+long+`"}`); code != http.StatusBadRequest {
		t.Fatalf("too long remark code = %d, want 400", code)
	}
	// 恰好 40 个字符允许
	if code, _ := do("jq88", `{"remark":"`+strings.Repeat("长", 40)+`"}`); code != http.StatusOK {
		t.Fatalf("40-char remark should be accepted, got %d", code)
	}
	// 改回普通备注并检查持久化
	if code, _ := do("jq88", `{"remark":"核心交易节点"} `); code != http.StatusOK {
		t.Fatalf("reset remark failed: %d", code)
	}
	raw, err := os.ReadFile(statePath)
	if err != nil || !strings.Contains(string(raw), "nodeRemarks") || !strings.Contains(string(raw), "核心交易节点") {
		t.Fatalf("state file missing remark: err=%v content=%s", err, raw)
	}
	s2, err := newServer(statePath, "Asia/Shanghai", "")
	if err != nil {
		t.Fatal(err)
	}
	if s2.remarks["jq88"] != "核心交易节点" {
		t.Fatalf("remark not restored after reload: %v", s2.remarks)
	}

	// 清空 → 删除备注并持久化
	if code, _ := do("jq88", `{"remark":"   "}`); code != http.StatusOK {
		t.Fatalf("clear remark failed: %d", code)
	}
	if ov := getOverview(); ov.Nodes[0].Remark != "" {
		t.Fatalf("remark should be cleared, got %q", ov.Nodes[0].Remark)
	}
	s3, _ := newServer(statePath, "Asia/Shanghai", "")
	if _, exists := s3.remarks["jq88"]; exists {
		t.Fatalf("cleared remark should not persist: %v", s3.remarks)
	}
}
