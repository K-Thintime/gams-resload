package main

import (
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

//go:embed web/index.html
var webFS embed.FS

const (
	offlineAfter   = 12 * time.Second
	historyCap     = 900 // ~30 min at 2s heartbeat
	nodeKeepAfter  = 24 * time.Hour
	maxBodyBytes   = 1 << 20
	policyFollow   = "follow"
	policyManual   = "manual"
	policyOff      = "off"
	directiveBands = "bands"
	directiveOff   = "off"
)

// NodePolicy is the per-node override. Empty / "follow" means the node obeys the global plan.
type NodePolicy struct {
	Mode string `json:"mode"` // follow | manual | off
	CPU  Band   `json:"cpu"`
	Mem  Band   `json:"mem"`
}

func (np NodePolicy) normalized() NodePolicy {
	switch np.Mode {
	case policyManual:
		return np
	case policyOff:
		return NodePolicy{Mode: policyOff}
	default:
		return NodePolicy{Mode: policyFollow}
	}
}

// Directive is what the server tells an agent to do right now.
type Directive struct {
	Mode   string `json:"mode"`   // "bands" | "off"
	Policy string `json:"policy"` // follow | manual | off | master-off
	CPU    Band   `json:"cpu"`    // percent, e.g. 60-70
	Mem    Band   `json:"mem"`
	Label  string `json:"label"`
}

// AgentStatus is the self-reported state of an agent.
type AgentStatus struct {
	Duty      float64 `json:"duty"`             // current CPU burn duty, 0..1
	AllocMB   int64   `json:"allocMB"`          // memory currently held by the agent (anonymous RAM, never written to disk)
	CapMB     int64   `json:"capMB"`            // max memory the agent is allowed to hold
	TargetCPU float64 `json:"targetCPU"`        // current controller setpoint, percent
	TargetMem float64 `json:"targetMem"`        // current controller setpoint, percent
	SwapMB    int64   `json:"swapMB,omitempty"` // host swap size; >0 means injected pages could be swapped to disk
	Note      string  `json:"note,omitempty"`
}

// DiskInfo describes one filesystem of a node.
type DiskInfo struct {
	Mount   string  `json:"mount"`
	Device  string  `json:"device,omitempty"`
	FSType  string  `json:"fsType,omitempty"`
	Total   uint64  `json:"total"`
	Used    uint64  `json:"used"`
	Percent float64 `json:"percent"`
}

// HeartbeatReq is sent by agents every interval.
type HeartbeatReq struct {
	Node     string      `json:"node"`
	IP       string      `json:"ip"`
	Hostname string      `json:"hostname"`
	Cores    int         `json:"cores"`
	CPU      float64     `json:"cpu"` // host CPU usage, percent 0..100
	MemTotal uint64      `json:"memTotal"`
	MemUsed  uint64      `json:"memUsed"`
	Disks    []DiskInfo  `json:"disks"`
	Agent    AgentStatus `json:"agent"`
}

// HeartbeatResp is the reply carrying the directive.
type HeartbeatResp struct {
	OK        bool      `json:"ok"`
	Directive Directive `json:"directive"`
	ServerNow int64     `json:"serverNow"`
}

// Sample is one history point of a node.
type Sample struct {
	T    int64   `json:"t"`
	CPU  float64 `json:"cpu"`
	Mem  float64 `json:"mem"`
	Duty float64 `json:"duty"`
}

type nodeState struct {
	Node      string
	IP        string
	Hostname  string
	Cores     int
	Source    string // "agent" = 由 Agent 心跳上报；"self" = 主服务自监控（本机未运行 Agent，仅展示）
	FirstSeen int64
	LastSeen  int64
	CPU       float64
	MemTotal  uint64
	MemUsed   uint64
	Disks     []DiskInfo
	Agent     AgentStatus
	History   []Sample
}

type persistedState struct {
	MasterEnabled bool                   `json:"masterEnabled"`
	Plan          Plan                   `json:"plan"`
	NodePolicies  map[string]NodePolicy  `json:"nodePolicies"`
	NodeRemarks   map[string]string      `json:"nodeRemarks,omitempty"` // 节点备注：用户自定义，显示在节点名后，仅作标识
	Users         map[string]*UserRecord `json:"users,omitempty"`       // Web 登录账号（密码只存加盐摘要）
}

// Server is the control plane.
type Server struct {
	mu           sync.RWMutex
	master       bool
	plan         Plan
	nodePolicies map[string]NodePolicy
	remarks      map[string]string
	users        map[string]*UserRecord
	sessions     map[string]sessionInfo
	sessMu       sync.Mutex
	nodes        map[string]*nodeState
	dataPath     string
	persistNote  string // 持久化异常/回退提示，供控制台展示
	loc          *time.Location
	token        string
	started      time.Time
	httpClient   *http.Client

	// 主服务宿主自监控（始终在节点表中占一行，role=master）
	hostName    string
	monitorSelf bool
	selfProc    string
	selfRoot    string
	selfIP      string
	selfCores   int
}

func newServer(dataPath, tz, token string) (*Server, error) {
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("加载时区 %q 失败: %v", tz, err)
	}
	s := &Server{
		master:       true,
		plan:         DefaultPlan(),
		nodePolicies: map[string]NodePolicy{},
		remarks:      map[string]string{},
		users:        map[string]*UserRecord{},
		sessions:     map[string]sessionInfo{},
		nodes:        map[string]*nodeState{},
		dataPath:     dataPath,
		loc:          loc,
		token:        token,
		started:      time.Now(),
	}
	if dataPath != "" {
		if err := s.load(); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				log.Printf("[server] 读取状态文件 %s 失败, 使用默认配置: %v", dataPath, err)
			}
		} else {
			log.Printf("[server] 已从 %s 恢复配置", dataPath)
		}
	}
	s.seedDefaultAdminLocked()
	return s, nil
}

func (s *Server) load() error {
	b, err := os.ReadFile(s.dataPath)
	if err != nil {
		return err
	}
	var st persistedState
	if err := json.Unmarshal(b, &st); err != nil {
		return err
	}
	if err := ValidatePlan(&st.Plan); err != nil {
		return fmt.Errorf("状态文件中的计划无效: %v", err)
	}
	NormalizePlan(&st.Plan)
	if st.NodePolicies == nil {
		st.NodePolicies = map[string]NodePolicy{}
	}
	for k, v := range st.NodePolicies {
		st.NodePolicies[k] = v.normalized()
	}
	remarks := map[string]string{}
	for k, v := range st.NodeRemarks {
		if v = strings.TrimSpace(v); v != "" {
			remarks[k] = v
		}
	}
	users := map[string]*UserRecord{}
	for k, v := range st.Users {
		if v != nil && v.PasswordHash != "" && v.Salt != "" && (v.Role == roleAdmin || v.Role == roleViewer) {
			users[k] = v
		}
	}
	s.master = st.MasterEnabled
	s.plan = st.Plan
	s.nodePolicies = st.NodePolicies
	s.remarks = remarks
	s.users = users
	s.seedDefaultAdminLocked()
	return nil
}

// writeStateAtomic writes one bounded JSON file via tmp + rename. It never appends, so disk use
// stays constant regardless of how many configuration changes are made.
func writeStateAtomic(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("创建数据目录 %s 失败: %v", dir, err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return fmt.Errorf("写入 %s 失败: %v", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("替换 %s 失败: %v", path, err)
	}
	return nil
}

// saveLocked atomically rewrites the single state file. If the configured --data path is mounted
// read-only or owned by another UID (typical with Docker/K8s hostPath volumes), it falls back to
// a writable temporary path so user management and policy changes still work, and records a
// visible warning. Callers hold s.mu.
func (s *Server) saveLocked() error {
	if s.dataPath == "" {
		s.persistNote = ""
		return nil
	}
	st := persistedState{MasterEnabled: s.master, Plan: s.plan, NodePolicies: s.nodePolicies, NodeRemarks: s.remarks, Users: s.users}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化配置失败: %v", err)
	}
	if err := writeStateAtomic(s.dataPath, b); err == nil {
		s.persistNote = ""
		return nil
	} else {
		log.Printf("[server] 配置路径 %s 不可写: %v", s.dataPath, err)
		// 仅在权限不足 / 只读文件系统时回退到可写临时目录；路径本身非法则直接报错
		permDenied := errors.Is(err, os.ErrPermission) || strings.Contains(err.Error(), "permission denied") ||
			strings.Contains(err.Error(), "read-only file system") || strings.Contains(err.Error(), "operation not permitted")
		if permDenied {
			fallback := filepath.Join(os.TempDir(), "gams-resload-state.json")
			if fallback != s.dataPath {
				if err2 := writeStateAtomic(fallback, b); err2 == nil {
					log.Printf("[server] 已回退持久化到 %s（重启后可能丢失，请修正数据卷属主或挂载 emptyDir）", fallback)
					s.dataPath = fallback
					s.persistNote = fmt.Sprintf("原数据目录不可写，已临时回退到 %s；请修正数据卷权限（chown 65532:65532）或改用 emptyDir", fallback)
					return nil
				}
			}
		}
		s.persistNote = fmt.Sprintf("配置无法持久化（%s 不可写）；本次修改已生效，但主服务重启后会丢失。请修正数据卷权限（chown 65532:65532）或挂载 emptyDir 到 /data", s.dataPath)
		return fmt.Errorf("%s", s.persistNote)
	}
}

// directiveLocked computes the directive for a node. Callers must hold s.mu.
func (s *Server) directiveLocked(node string, now time.Time) Directive {
	if !s.master {
		return Directive{Mode: directiveOff, Policy: "master-off", Label: "全局总开关已关闭"}
	}
	np := s.nodePolicies[node].normalized()
	switch np.Mode {
	case policyOff:
		return Directive{Mode: directiveOff, Policy: policyOff, Label: "已停止注入"}
	case policyManual:
		return Directive{Mode: directiveBands, Policy: policyManual, CPU: np.CPU, Mem: np.Mem, Label: "手动设定"}
	default:
		ev := Evaluate(s.plan, now)
		return Directive{Mode: directiveBands, Policy: policyFollow, CPU: ev.CPU, Mem: ev.Mem, Label: ev.Label}
	}
}

// ---- HTTP wiring ----

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	// ---- 公开 ----
	mux.HandleFunc("GET /", s.handleIndex)
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		s.mu.RLock()
		note := s.persistNote
		s.mu.RUnlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "version": version, "uptimeSec": int(time.Since(s.started).Seconds()),
			"stateFileBytes": s.dataFileBytes(), "persistWarning": note,
		})
	})
	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("GET /api/auth/status", s.handleAuthStatus)
	// Agent 机器通道：不开用户会话，沿用 --token（X-Token）校验
	mux.HandleFunc("POST /api/agent/heartbeat", s.handleHeartbeat)

	// ---- 已登录即可（管理员、只读用户）----
	mux.HandleFunc("POST /api/logout", s.authOnly(s.handleLogout))
	mux.HandleFunc("POST /api/account/password", s.handleAccountPassword) // 内部自校验登录态
	mux.HandleFunc("GET /api/overview", s.authOnly(s.handleOverview))
	mux.HandleFunc("GET /api/nodes/{name}/history", s.authOnly(s.handleHistory))

	// ---- 仅管理员 ----
	mux.HandleFunc("POST /api/plan", s.adminOnly(s.handlePlan))
	mux.HandleFunc("POST /api/plan/reset", s.adminOnly(s.handlePlanReset))
	mux.HandleFunc("POST /api/master", s.adminOnly(s.handleMaster))
	mux.HandleFunc("POST /api/nodes/{name}/policy", s.adminOnly(s.handleNodePolicy))
	mux.HandleFunc("POST /api/nodes/{name}/remark", s.adminOnly(s.handleRemark))
	mux.HandleFunc("POST /api/nodes/policy", s.adminOnly(s.handleBulkPolicy))
	mux.HandleFunc("GET /api/users", s.adminOnly(s.handleUsersList))
	mux.HandleFunc("POST /api/users", s.adminOnly(s.handleUsersCreate))
	mux.HandleFunc("POST /api/users/{name}/rename", s.adminOnly(s.handleUsersRename))
	mux.HandleFunc("DELETE /api/users/{name}", s.adminOnly(s.handleUsersDelete))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		mux.ServeHTTP(w, r)
	})
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	b, err := webFS.ReadFile("web/index.html")
	if err != nil {
		http.Error(w, "web ui missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func readJSON(r *http.Request, v any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, maxBodyBytes))
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("请求体不是有效的 JSON: %v", err)
	}
	return nil
}

func fail(w http.ResponseWriter, code int, format string, a ...any) {
	writeJSON(w, code, map[string]any{"ok": false, "error": fmt.Sprintf(format, a...)})
}

// ---- Agent facing ----

func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	// Agent 通道的鉴权：仅当主服务配置了 --token / RESLOAD_TOKEN 时要求 X-Token 一致
	if s.token != "" {
		got := r.Header.Get("X-Token")
		if got == "" {
			got = r.URL.Query().Get("token")
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "访问令牌无效，请检查 Agent 的 --token 与主服务是否一致"})
			return
		}
	}
	var req HeartbeatReq
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "%v", err)
		return
	}
	req.Node = strings.TrimSpace(req.Node)
	if req.Node == "" {
		req.Node = strings.TrimSpace(req.IP)
	}
	if req.Node == "" {
		fail(w, http.StatusBadRequest, "缺少 node 字段")
		return
	}
	req.Node = truncate(req.Node, 128)
	now := time.Now()
	nowMs := now.UnixMilli()

	// sanitise numbers
	req.CPU = clampFloat(req.CPU, 0, 100)
	req.Agent.Duty = clampFloat(req.Agent.Duty, 0, 1)
	if req.MemTotal == 0 {
		req.MemTotal = 1
	}
	if req.MemUsed > req.MemTotal {
		req.MemUsed = req.MemTotal
	}
	memPct := float64(req.MemUsed) / float64(req.MemTotal) * 100

	s.mu.Lock()
	n, ok := s.nodes[req.Node]
	if !ok {
		n = &nodeState{Node: req.Node, FirstSeen: nowMs}
		s.nodes[req.Node] = n
	}
	n.IP = req.IP
	n.Hostname = truncate(req.Hostname, 128)
	n.Cores = req.Cores
	n.Source = "agent"
	n.LastSeen = nowMs
	n.CPU = req.CPU
	n.MemTotal = req.MemTotal
	n.MemUsed = req.MemUsed
	n.Disks = req.Disks
	n.Agent = req.Agent
	n.History = append(n.History, Sample{T: nowMs, CPU: req.CPU, Mem: memPct, Duty: req.Agent.Duty * 100})
	if over := len(n.History) - historyCap; over > 0 {
		n.History = append([]Sample(nil), n.History[over:]...)
	}
	// prune very old nodes (never prune from agent path aggressively; only nodes gone > 24h)
	for name, st := range s.nodes {
		if nowMs-st.LastSeen > nodeKeepAfter.Milliseconds() {
			delete(s.nodes, name)
		}
	}
	dir := s.directiveLocked(req.Node, now)
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, HeartbeatResp{OK: true, Directive: dir, ServerNow: nowMs})
}

// ---- UI facing ----

type NodeView struct {
	Node     string      `json:"node"`
	IP       string      `json:"ip"`
	Hostname string      `json:"hostname"`
	Online   bool        `json:"online"`
	Source   string      `json:"source"`         // agent | self
	Role     string      `json:"role,omitempty"` // master = 主服务所在宿主机
	LastSeen int64       `json:"lastSeen"`
	Cores    int         `json:"cores"`
	CPU      float64     `json:"cpu"`
	MemTotal uint64      `json:"memTotal"`
	MemUsed  uint64      `json:"memUsed"`
	MemPct   float64     `json:"memPct"`
	Disks    []DiskInfo  `json:"disks"`
	Agent    AgentStatus `json:"agent"`
	Policy   NodePolicy  `json:"policy"`
	Applied  Directive   `json:"applied"`
	Remark   string      `json:"remark,omitempty"` // 用户自定义备注（显示在节点名后）
}

// Footprint exposes the (bounded) on-disk footprint of the control plane.
// ResLoad never appends to files: the only persisted artifact is one small JSON state file that is
// atomically overwritten on configuration changes; metric history lives in RAM only.
type Footprint struct {
	StateFile      string `json:"stateFile,omitempty"`
	StateFileBytes int64  `json:"stateFileBytes"`
	HistoryPoints  int    `json:"historyPoints"`
	PersistEnabled bool   `json:"persistEnabled"`
}

type Overview struct {
	Now            int64      `json:"now"`
	NowText        string     `json:"nowText"`
	Weekday        string     `json:"weekday"`
	MasterEnabled  bool       `json:"masterEnabled"`
	Plan           Plan       `json:"plan"`
	Current        Effective  `json:"current"` // plan evaluation at server time
	Nodes          []NodeView `json:"nodes"`
	Version        string     `json:"version"`
	OfflineAfterMs int64      `json:"offlineAfterMs"`
	AuthRequired   bool       `json:"authRequired"`
	Footprint      Footprint  `json:"footprint"`
	PersistWarning string     `json:"persistWarning,omitempty"`
}

// dataFileBytes returns the size of the persisted state file (0 when persistence is disabled).
func (s *Server) dataFileBytes() int64 {
	if s.dataPath == "" {
		return 0
	}
	if fi, err := os.Stat(s.dataPath); err == nil {
		return fi.Size()
	}
	return 0
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	now := time.Now().In(s.loc)
	nowMs := now.UnixMilli()
	s.mu.RLock()
	fp := Footprint{StateFile: s.dataPath, StateFileBytes: s.dataFileBytes(), PersistEnabled: s.dataPath != ""}
	ov := Overview{
		Footprint:      fp,
		Now:            nowMs,
		NowText:        now.Format("2006-01-02 15:04:05"),
		Weekday:        dayNames[isoWeekday(now)],
		MasterEnabled:  s.master,
		Plan:           s.plan,
		Current:        Evaluate(s.plan, now),
		Version:        version,
		OfflineAfterMs: offlineAfter.Milliseconds(),
		AuthRequired:   s.token != "",
		PersistWarning: s.persistNote,
	}
	for _, n := range s.nodes {
		online := nowMs-n.LastSeen <= offlineAfter.Milliseconds()
		if !online {
			// 离线节点不再展示（也不计入在线列表）；记录保留在内存里，若重新上报 2 秒内自动恢复显示
			continue
		}
		ov.Footprint.HistoryPoints += len(n.History)
		np := s.nodePolicies[n.Node].normalized()
		applied := s.directiveLocked(n.Node, now)
		memPct := 0.0
		if n.MemTotal > 0 {
			memPct = float64(n.MemUsed) / float64(n.MemTotal) * 100
		}
		disks := n.Disks
		if disks == nil {
			disks = []DiskInfo{}
		}
		src := n.Source
		if src == "" {
			src = "agent"
		}
		role := ""
		if s.hostName != "" && n.Node == s.hostName {
			role = "master"
		}
		ov.Nodes = append(ov.Nodes, NodeView{
			Node: n.Node, IP: n.IP, Hostname: n.Hostname, Online: online, Source: src, Role: role, LastSeen: n.LastSeen,
			Cores: n.Cores, CPU: n.CPU, MemTotal: n.MemTotal, MemUsed: n.MemUsed, MemPct: memPct,
			Disks: disks, Agent: n.Agent, Policy: np, Applied: applied, Remark: s.remarks[n.Node],
		})
	}
	s.mu.RUnlock()
	sort.Slice(ov.Nodes, func(i, j int) bool {
		mi, mj := ov.Nodes[i].Role == "master", ov.Nodes[j].Role == "master"
		if mi != mj {
			return mi
		}
		if ov.Nodes[i].Online != ov.Nodes[j].Online {
			return ov.Nodes[i].Online
		}
		return ov.Nodes[i].Node < ov.Nodes[j].Node
	})
	writeJSON(w, http.StatusOK, ov)
}

func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	s.mu.RLock()
	n, ok := s.nodes[name]
	var samples []Sample
	var applied Directive
	if ok {
		samples = append(samples, n.History...)
		applied = s.directiveLocked(name, time.Now())
	}
	s.mu.RUnlock()
	if !ok {
		fail(w, http.StatusNotFound, "节点 %s 不存在", name)
		return
	}
	if samples == nil {
		samples = []Sample{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": name, "samples": samples, "applied": applied})
}

func validatePolicy(np *NodePolicy) error {
	np.Mode = strings.TrimSpace(np.Mode)
	switch np.Mode {
	case policyFollow, policyOff:
		return nil
	case policyManual:
		if err := ValidateBand("CPU", np.CPU); err != nil {
			return err
		}
		if err := ValidateBand("内存", np.Mem); err != nil {
			return err
		}
		return nil
	default:
		return fmt.Errorf("无效的模式 %q（可选 follow / manual / off）", np.Mode)
	}
}

func (s *Server) handleNodePolicy(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var np NodePolicy
	if err := readJSON(r, &np); err != nil {
		fail(w, http.StatusBadRequest, "%v", err)
		return
	}
	if err := validatePolicy(&np); err != nil {
		fail(w, http.StatusBadRequest, "%v", err)
		return
	}
	np = np.normalized()
	now := time.Now()
	s.mu.Lock()
	if _, ok := s.nodes[name]; !ok {
		if _, exists := s.nodePolicies[name]; !exists {
			s.mu.Unlock()
			fail(w, http.StatusNotFound, "节点 %s 不存在", name)
			return
		}
	}
	if np.Mode == policyFollow {
		delete(s.nodePolicies, name)
	} else {
		s.nodePolicies[name] = np
	}
	perr := s.saveLocked()
	dir := s.directiveLocked(name, now)
	s.mu.Unlock()
	if perr != nil {
		fail(w, http.StatusInternalServerError, "设置已生效，但持久化失败（主服务重启后会丢失）: %v", perr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": name, "policy": np, "directive": dir})
}

// handleRemark sets or clears the user-editable remark shown after a node's name.
// It is a pure label: it never affects scheduling, injection or node state.
func (s *Server) handleRemark(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var req struct {
		Remark string `json:"remark"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "%v", err)
		return
	}
	rm := strings.TrimSpace(req.Remark)
	// 去掉控制字符（换行/制表等），只保留一行可显示文本
	rm = strings.Map(func(c rune) rune {
		if c < 0x20 || c == 0x7f {
			return ' '
		}
		return c
	}, rm)
	rm = strings.Join(strings.Fields(rm), " ")
	if utf8.RuneCountInString(rm) > 40 {
		fail(w, http.StatusBadRequest, "备注最长 40 个字符（当前 %d 个）", utf8.RuneCountInString(rm))
		return
	}
	s.mu.Lock()
	known := false
	if _, ok := s.nodes[name]; ok {
		known = true
	}
	if _, ok := s.nodePolicies[name]; ok {
		known = true
	}
	if _, ok := s.remarks[name]; ok {
		known = true
	}
	if !known {
		s.mu.Unlock()
		fail(w, http.StatusNotFound, "节点 %s 不存在", name)
		return
	}
	if rm == "" {
		delete(s.remarks, name)
	} else {
		s.remarks[name] = rm
	}
	perr := s.saveLocked()
	s.mu.Unlock()
	if perr != nil {
		fail(w, http.StatusInternalServerError, "备注已生效，但持久化失败（主服务重启后会丢失）: %v", perr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": name, "remark": rm})
}

type bulkReq struct {
	Mode  string   `json:"mode"`
	CPU   Band     `json:"cpu"`
	Mem   Band     `json:"mem"`
	Nodes []string `json:"nodes"` // empty = all known nodes
}

func (s *Server) handleBulkPolicy(w http.ResponseWriter, r *http.Request) {
	var req bulkReq
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "%v", err)
		return
	}
	np := NodePolicy{Mode: req.Mode, CPU: req.CPU, Mem: req.Mem}
	if err := validatePolicy(&np); err != nil {
		fail(w, http.StatusBadRequest, "%v", err)
		return
	}
	np = np.normalized()
	s.mu.Lock()
	targets := map[string]bool{}
	if len(req.Nodes) > 0 {
		for _, n := range req.Nodes {
			targets[n] = true
		}
	} else {
		for n := range s.nodes {
			targets[n] = true
		}
		for n := range s.nodePolicies {
			targets[n] = true
		}
	}
	affected := make([]string, 0, len(targets))
	for n := range targets {
		affected = append(affected, n)
		if np.Mode == policyFollow {
			delete(s.nodePolicies, n)
		} else {
			s.nodePolicies[n] = np
		}
	}
	perr := s.saveLocked()
	s.mu.Unlock()
	sort.Strings(affected)
	if perr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "affected": affected,
			"error": fmt.Sprintf("设置已生效，但持久化失败（主服务重启后会丢失）: %v", perr)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "affected": affected})
}

func (s *Server) handlePlan(w http.ResponseWriter, r *http.Request) {
	var p Plan
	if err := readJSON(r, &p); err != nil {
		fail(w, http.StatusBadRequest, "%v", err)
		return
	}
	NormalizePlan(&p)
	if err := ValidatePlan(&p); err != nil {
		fail(w, http.StatusBadRequest, "%v", err)
		return
	}
	now := time.Now().In(s.loc)
	s.mu.Lock()
	s.plan = p
	perr := s.saveLocked()
	ev := Evaluate(s.plan, now)
	s.mu.Unlock()
	if perr != nil {
		fail(w, http.StatusInternalServerError, "新策略已生效，但持久化失败（主服务重启后会丢失）: %v", perr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "plan": p, "current": ev})
}

func (s *Server) handlePlanReset(w http.ResponseWriter, r *http.Request) {
	now := time.Now().In(s.loc)
	s.mu.Lock()
	s.plan = DefaultPlan()
	perr := s.saveLocked()
	ev := Evaluate(s.plan, now)
	plan := s.plan
	s.mu.Unlock()
	if perr != nil {
		fail(w, http.StatusInternalServerError, "已恢复默认编排，但持久化失败（主服务重启后会丢失）: %v", perr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "plan": plan, "current": ev})
}

func (s *Server) handleMaster(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "%v", err)
		return
	}
	s.mu.Lock()
	s.master = req.Enabled
	perr := s.saveLocked()
	s.mu.Unlock()
	if perr != nil {
		fail(w, http.StatusInternalServerError, "总开关状态已生效，但持久化失败（主服务重启后会丢失）: %v", perr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "masterEnabled": req.Enabled})
}

// ---- small helpers ----

func isoWeekday(t time.Time) int {
	wd := int(t.Weekday())
	if wd == 0 {
		wd = 7
	}
	return wd
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// selfPublish records one sample of the host running the server. The master host always occupies
// the first row of the console. While an Agent on the same host (same node name) is reporting,
// its heartbeat data wins and the self sample is skipped; if that Agent stops, the row falls back
// to monitor-only mode instead of going offline.
func (s *Server) selfPublish(usage float64) {
	nowMs := time.Now().UnixMilli()
	mi, err := readMemInfo(filepath.Join(s.selfProc, "meminfo"))
	if err != nil {
		return
	}
	var usedMem uint64
	if mi.Total >= mi.Available {
		usedMem = mi.Total - mi.Available
	}
	disks := scanDisks(s.selfRoot, s.selfProc)
	cpuPct := clampFloat(usage*100, 0, 100)
	memPct := 0.0
	if mi.Total > 0 {
		memPct = float64(usedMem) / float64(mi.Total) * 100
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[s.hostName]
	if !ok {
		n = &nodeState{Node: s.hostName, FirstSeen: nowMs, Source: "self", IP: s.selfIP, Hostname: s.hostName, Cores: s.selfCores}
		s.nodes[s.hostName] = n
	}
	if n.Source == "agent" && nowMs-n.LastSeen <= offlineAfter.Milliseconds() {
		return // Agent 在线：以 Agent 上报为准（同一台机器只保留一行）
	}
	n.Source = "self"
	if n.IP == "" {
		n.IP = s.selfIP
	}
	n.Hostname = s.hostName
	n.Cores = s.selfCores
	n.LastSeen = nowMs
	n.CPU = cpuPct
	n.MemTotal = mi.Total
	n.MemUsed = usedMem
	n.Disks = disks
	n.Agent = AgentStatus{} // 自监控模式没有注入信息
	n.History = append(n.History, Sample{T: nowMs, CPU: cpuPct, Mem: memPct, Duty: 0})
	if over := len(n.History) - historyCap; over > 0 {
		n.History = append([]Sample(nil), n.History[over:]...)
	}
}

// selfLoop samples the server host every 2 seconds until stop is closed.
func (s *Server) selfLoop(stop <-chan struct{}) {
	statPath := filepath.Join(s.selfProc, "stat")
	prev, cores, err := readCPUStat(statPath)
	if err != nil {
		log.Printf("[server] 主服务自监控不可用（读取 %s 失败: %v），节点表不会自动出现主服务宿主行", statPath, err)
		return
	}
	s.selfCores = cores
	// 先等 500ms 采第二个点得到首个 CPU 使用率，之后每 2 秒一次
	select {
	case <-stop:
		return
	case <-time.After(500 * time.Millisecond):
	}
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		cur, _, err := readCPUStat(statPath)
		if err == nil {
			usage := 0.0
			if dt := cur.total - prev.total; dt > 0 && cur.total >= prev.total && cur.busy >= prev.busy {
				usage = clampFloat(float64(cur.busy-prev.busy)/float64(dt), 0, 1)
			}
			prev = cur
			s.selfPublish(usage)
		}
		select {
		case <-stop:
			return
		case <-t.C:
		}
	}
}

func runServer(args []string) {
	fs := flag.NewFlagSet("server", flag.ExitOnError)
	listen := fs.String("listen", ":9797", "监听地址")
	dataPath := fs.String("data", "data/state.json", "配置持久化文件路径，留空则不持久化")
	tz := fs.String("tz", "Asia/Shanghai", "策略评估使用的时区")
	token := fs.String("token", os.Getenv("RESLOAD_TOKEN"), "访问令牌（可选，非空时所有 API 需要 X-Token 请求头）")
	monitorSelf := fs.Bool("monitor-self", true, "同时采集主服务所在宿主机的 CPU/内存/磁盘，作为节点表首行展示（Linux 有效）")
	hostName := fs.String("host-name", "", "主服务宿主行的节点名；默认取 NODE_NAME 环境变量，否则主机名。与本机 Agent 同名时会合并为一行")
	hostProc := fs.String("host-proc", "", "宿主机 /proc 路径（K8s 中传 /host/proc；留空自动探测）")
	hostRoot := fs.String("host-root", "", "宿主机根目录路径（K8s 中传 /host/root；留空自动探测）")
	_ = fs.Parse(args)

	srv, err := newServer(*dataPath, *tz, *token)
	if err != nil {
		log.Fatalf("[server] 启动失败: %v", err)
	}
	// 主服务宿主行：节点名 + 采集路径
	srv.hostName = strings.TrimSpace(*hostName)
	if srv.hostName == "" {
		srv.hostName = envOr("NODE_NAME", "")
	}
	if srv.hostName == "" {
		if h, err := os.Hostname(); err == nil {
			srv.hostName = h
		}
	}
	if srv.hostName == "" {
		srv.hostName = "gams-resload-server"
	}
	procDir := strings.TrimSpace(*hostProc)
	if procDir == "" {
		if pathExists("/host/proc/stat") {
			procDir = "/host/proc"
		} else {
			procDir = "/proc"
		}
	}
	rootDir := strings.TrimSpace(*hostRoot)
	if rootDir == "" {
		if pathExists("/host/root") {
			rootDir = "/host/root"
		} else {
			rootDir = "/"
		}
	}
	srv.monitorSelf = *monitorSelf
	srv.selfProc, srv.selfRoot = procDir, rootDir
	srv.selfIP = localIP()
	if srv.monitorSelf {
		go srv.selfLoop(make(chan struct{}))
	}

	addr := *listen
	if strings.HasPrefix(addr, ":") {
		addr = "0.0.0.0" + addr
	}
	httpSrv := &http.Server{
		Addr:              *listen,
		Handler:           srv.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	log.Printf("[server] ResLoad %s 控制台已启动: http://%s (时区 %s, 数据文件 %q, 令牌=%v, 主服务宿主行=%q, 自监控=%v)", version, addr, *tz, *dataPath, *token != "", srv.hostName, srv.monitorSelf)
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("[server] HTTP 服务异常退出: %v", err)
	}
}
