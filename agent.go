package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	directiveFreshFor = 90 * time.Second // 与主服务失联超过 90s 后自动停止注入（fail-safe）
	memMaxGrowPerTick = 48               // 每个内存 tick 最多分配 48 个 chunk（3 GiB）
)

const burnPeriod = 50 * time.Millisecond

var realFS = map[string]bool{
	"ext2": true, "ext3": true, "ext4": true, "xfs": true, "btrfs": true,
	"f2fs": true, "jfs": true, "reiserfs": true, "vfat": true, "zfs": true,
}

type cpuSample struct {
	busy  uint64
	total uint64
}

type memInfo struct {
	Total     uint64
	Available uint64
	SwapTotal uint64
}

// Agent runs on every node and shapes host CPU / memory towards the directive received from the server.
type Agent struct {
	serverURL string
	node      string
	ip        string
	hostname  string
	token     string
	procDir   string
	rootDir   string
	interval  time.Duration

	cores     int
	chunkSize int

	mu        sync.RWMutex
	directive Directive
	lastOK    time.Time
	hasDir    bool

	dutyBits   atomic.Uint64 // float64 bits
	usageBits  atomic.Uint64 // float64 bits, host CPU usage 0..1
	targetCPUB atomic.Uint64 // float64 bits, percent
	targetMemB atomic.Uint64 // float64 bits, percent
	allocBytes atomic.Int64
	capBytes   atomic.Int64
	noteVal    atomic.Value // string

	// cpu controller state (cpuLoop goroutine only)
	lastCPU   cpuSample
	lastCPUOK bool
	lastUsage float64
	duty      float64
	ctlTarget float64
	ctlUntil  time.Time

	// memory controller state (memLoop goroutine only)
	chunks    [][]byte
	memTarget float64
	memUntil  time.Time
	memCap    int64

	client  *http.Client
	started time.Time

	noteMu sync.Mutex
}

// ---- controller maths ----

func bandTarget(b Band, spreadLo, spreadHi float64) float64 {
	w := b.Max - b.Min
	if w < 0 {
		w = 0
	}
	return (b.Min + w*(spreadLo+rand.Float64()*(spreadHi-spreadLo))) / 100.0
}

func makeChunk(sz int) []byte {
	b := make([]byte, sz)
	for i := 0; i < sz; i += 4096 {
		b[i] = 1
	}
	return b
}

func cgroupMemLimit() int64 {
	for _, p := range []string{"/sys/fs/cgroup/memory.max", "/sys/fs/cgroup/memory/memory.limit_in_bytes"} {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		s := strings.TrimSpace(string(b))
		if s == "" || s == "max" {
			return 0
		}
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil || v <= 0 || v > 1<<48 {
			return 0
		}
		return v
	}
	return 0
}

// ---- /proc parsing ----

func parseFirstUint(s string) uint64 {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return 0
	}
	v, _ := strconv.ParseUint(fields[0], 10, 64)
	return v
}

func readCPUStat(path string) (cpuSample, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return cpuSample{}, 0, err
	}
	defer f.Close()
	var out cpuSample
	cores := 0
	gotAgg := false
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "cpu") {
			continue
		}
		if len(line) > 3 && line[3] >= '0' && line[3] <= '9' {
			cores++
			continue
		}
		if gotAgg {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		var v [10]uint64
		for i := 1; i < len(fields) && i <= 10; i++ {
			n, _ := strconv.ParseUint(fields[i], 10, 64)
			v[i-1] = n
		}
		// user nice system idle iowait irq softirq steal [guest guest_nice(already included)]
		var total uint64
		for i := 0; i < 8; i++ {
			total += v[i]
		}
		idle := v[3] + v[4]
		out.total = total
		if total >= idle {
			out.busy = total - idle
		}
		gotAgg = true
	}
	if err := sc.Err(); err != nil {
		return cpuSample{}, 0, err
	}
	if !gotAgg {
		return cpuSample{}, 0, fmt.Errorf("未在 %s 中找到 cpu 汇总行", path)
	}
	return out, cores, nil
}

func readMemInfo(path string) (memInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return memInfo{}, err
	}
	defer f.Close()
	var mi memInfo
	var free, buffers, cached, sreclaim, shmem uint64
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		val := parseFirstUint(v) * 1024
		switch k {
		case "MemTotal":
			mi.Total = val
		case "MemAvailable":
			mi.Available = val
		case "SwapTotal":
			mi.SwapTotal = val
		case "MemFree":
			free = val
		case "Buffers":
			buffers = val
		case "Cached":
			cached = val
		case "SReclaimable":
			sreclaim = val
		case "Shmem":
			shmem = val
		}
	}
	if err := sc.Err(); err != nil {
		return memInfo{}, err
	}
	if mi.Available == 0 {
		// 内核 < 3.14 的兜底估算
		est := free + buffers + cached + sreclaim
		if shmem < est {
			est -= shmem
		}
		mi.Available = est
	}
	if mi.Available > mi.Total {
		mi.Available = mi.Total
	}
	if mi.Total == 0 {
		return memInfo{}, fmt.Errorf("%s 中缺少 MemTotal", path)
	}
	return mi, nil
}

func unescapeMount(s string) string {
	r := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	return r.Replace(s)
}

func diskPct(used, total uint64) float64 {
	if total == 0 {
		return 0
	}
	return float64(used) / float64(total) * 100
}

// scanDisks reports the host root filesystem plus up to 6 real mounted data filesystems.
func scanDisks(rootDir, procDir string) []DiskInfo {
	out := []DiskInfo{}
	seen := map[string]bool{}
	if total, used, err := statfsPath(rootDir); err == nil && total > 0 {
		seen["/"] = true
		out = append(out, DiskInfo{Mount: "/", Device: "host-root", FSType: "rootfs", Total: total, Used: used, Percent: diskPct(used, total)})
	}
	mountsPath := filepath.Join(procDir, "mounts")
	if _, err := os.Stat(mountsPath); err != nil {
		mountsPath = "/proc/self/mounts"
	}
	f, err := os.Open(mountsPath)
	if err != nil {
		return out
	}
	defer f.Close()
	var extra []DiskInfo
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 3 {
			continue
		}
		dev, mnt, fs := unescapeMount(fields[0]), unescapeMount(fields[1]), fields[2]
		if !realFS[fs] || seen[mnt] || mnt == "/" {
			continue
		}
		if strings.HasPrefix(mnt, "/proc") || strings.HasPrefix(mnt, "/sys") || strings.HasPrefix(mnt, "/dev") ||
			strings.HasPrefix(mnt, "/run") || strings.HasPrefix(mnt, "/snap") {
			continue
		}
		hostPath := filepath.Join(rootDir, strings.TrimPrefix(mnt, "/"))
		total, used, err := statfsPath(hostPath)
		if err != nil || total == 0 {
			continue
		}
		seen[mnt] = true
		extra = append(extra, DiskInfo{Mount: mnt, Device: dev, FSType: fs, Total: total, Used: used, Percent: diskPct(used, total)})
	}
	sort.Slice(extra, func(i, j int) bool { return extra[i].Used > extra[j].Used })
	if len(extra) > 6 {
		extra = extra[:6]
	}
	return append(out, extra...)
}

// ---- Agent runtime ----

// setNote records the current problem (shown in the console) and logs only on state transitions,
// so a persistent fault produces a single log line instead of one per heartbeat.
func (a *Agent) setNote(s string) {
	a.noteMu.Lock()
	defer a.noteMu.Unlock()
	prev, _ := a.noteVal.Load().(string)
	if prev == s {
		return
	}
	a.noteVal.Store(s)
	if s != "" {
		log.Printf("[agent] 异常: %s", s)
	} else if prev != "" {
		log.Printf("[agent] 已恢复正常")
	}
}

func (a *Agent) note() string {
	if v, ok := a.noteVal.Load().(string); ok {
		return v
	}
	return ""
}

func (a *Agent) currentDirective() (Directive, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.directive, a.hasDir && time.Since(a.lastOK) < directiveFreshFor
}

func (a *Agent) setDirective(d Directive) {
	a.mu.Lock()
	a.directive = d
	a.lastOK = time.Now()
	a.hasDir = true
	a.mu.Unlock()
}

// burner spins for duty*period and sleeps for the rest of each 50ms period.
func (a *Agent) burner(stop <-chan struct{}, sink *atomic.Uint64) {
	var x uint64 = 0x9e3779b97f4a7c15 ^ uint64(rand.Uint64())
	for {
		select {
		case <-stop:
			return
		default:
		}
		start := time.Now()
		duty := math.Float64frombits(a.dutyBits.Load())
		end := start.Add(burnPeriod)
		if duty > 0 {
			burnUntil := start.Add(time.Duration(duty * float64(burnPeriod)))
			for i := 0; ; i++ {
				x ^= x << 13
				x ^= x >> 7
				x ^= x << 17
				if i&1023 == 1023 && !time.Now().Before(burnUntil) {
					break
				}
			}
			sink.Add(x | 1)
		}
		if rest := time.Until(end); rest > 0 {
			time.Sleep(rest)
		}
	}
}

func (a *Agent) cpuLoop(stop <-chan struct{}) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-stop:
			a.dutyBits.Store(math.Float64bits(0))
			return
		case now := <-t.C:
			a.cpuStep(now)
		}
	}
}

func (a *Agent) cpuStep(now time.Time) {
	dir, fresh := a.currentDirective()
	if s, _, err := readCPUStat(filepath.Join(a.procDir, "stat")); err != nil {
		a.setNote("读取 CPU 统计失败: " + err.Error())
	} else {
		if a.lastCPUOK {
			dt := s.total - a.lastCPU.total
			db := s.busy - a.lastCPU.busy
			if dt > 0 && s.total >= a.lastCPU.total && s.busy >= a.lastCPU.busy {
				inst := clampFloat(float64(db)/float64(dt), 0, 1)
				a.lastUsage = inst
				a.usageBits.Store(math.Float64bits(inst))
			}
		}
		a.lastCPU = s
		a.lastCPUOK = true
	}
	if !fresh || dir.Mode != directiveBands {
		a.duty = 0
		a.ctlTarget = 0
		a.ctlUntil = time.Time{}
		a.dutyBits.Store(math.Float64bits(0))
		a.targetCPUB.Store(math.Float64bits(0))
		return
	}
	if now.After(a.ctlUntil) {
		a.ctlTarget = bandTarget(dir.CPU, 0.30, 0.70)
		a.ctlUntil = now.Add(25 * time.Second)
	}
	a.targetCPUB.Store(math.Float64bits(a.ctlTarget * 100))
	errv := a.ctlTarget - a.lastUsage
	if errv > 0.015 || errv < -0.015 {
		a.duty += 0.6 * errv
	}
	a.duty = clampFloat(a.duty, 0, 0.92)
	a.dutyBits.Store(math.Float64bits(a.duty))
}

func (a *Agent) memLoop(stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	a.memStep(time.Now())
	for {
		select {
		case <-stop:
			a.releaseAll()
			return
		case now := <-t.C:
			a.memStep(now)
		}
	}
}

func (a *Agent) allocNow() int64 { return int64(len(a.chunks)) * int64(a.chunkSize) }

func (a *Agent) memStep(now time.Time) {
	dir, fresh := a.currentDirective()
	if !fresh || dir.Mode != directiveBands {
		a.releaseAll()
		a.memTarget = 0
		a.memUntil = time.Time{}
		a.targetMemB.Store(math.Float64bits(0))
		return
	}
	mi, err := readMemInfo(filepath.Join(a.procDir, "meminfo"))
	if err != nil {
		a.setNote("读取内存信息失败: " + err.Error())
		return
	}
	total := float64(mi.Total)
	avail := float64(mi.Available)
	if now.After(a.memUntil) {
		a.memTarget = bandTarget(dir.Mem, 0.30, 0.70)
		a.memUntil = now.Add(25 * time.Second)
		capB := int64(total * 0.90)
		if lim := cgroupMemLimit(); lim > 0 && lim < capB {
			capB = int64(float64(lim) * 0.80)
		}
		a.memCap = capB
		a.capBytes.Store(capB)
	}
	a.targetMemB.Store(math.Float64bits(a.memTarget * 100))

	used := total - avail
	cur := float64(a.allocNow())
	targetUsed := a.memTarget * total
	desired := cur + (targetUsed - used)
	if desired < 0 {
		desired = 0
	}
	if desired > float64(a.memCap) {
		desired = float64(a.memCap)
	}
	// 至少要给系统留出的可用内存
	keep := math.Max(0.04*total, 256<<20)
	if avail < keep {
		// 系统内存吃紧：主动收缩，避免触发 OOM
		desired = cur * 0.80
	} else if desired > cur {
		maxGrow := avail - keep
		if desired-cur > maxGrow {
			desired = cur + maxGrow
		}
	}
	a.reconcile(desired)
}

func (a *Agent) reconcile(desired float64) {
	chunk := int64(a.chunkSize)
	cur := int64(len(a.chunks)) * chunk
	want := (int64(desired) / chunk) * chunk
	if want > cur {
		grow := (want - cur) / chunk
		if grow > memMaxGrowPerTick {
			grow = memMaxGrowPerTick
		}
		for i := int64(0); i < grow; i++ {
			a.chunks = append(a.chunks, makeChunk(a.chunkSize))
		}
		a.allocBytes.Store(int64(len(a.chunks)) * chunk)
		return
	}
	if want < cur {
		drop := (cur - want) / chunk
		if drop <= 0 {
			return
		}
		if drop > int64(len(a.chunks)) {
			drop = int64(len(a.chunks))
		}
		n := int64(len(a.chunks)) - drop
		for i := n; i < int64(len(a.chunks)); i++ {
			a.chunks[i] = nil
		}
		a.chunks = a.chunks[:n]
		a.allocBytes.Store(n * chunk)
		runtime.GC()
		debug.FreeOSMemory()
	}
}

func (a *Agent) releaseAll() {
	if len(a.chunks) == 0 {
		a.allocBytes.Store(0)
		return
	}
	for i := range a.chunks {
		a.chunks[i] = nil
	}
	a.chunks = nil
	a.allocBytes.Store(0)
	runtime.GC()
	debug.FreeOSMemory()
}

func (a *Agent) buildHeartbeat() HeartbeatReq {
	mi, _ := readMemInfo(filepath.Join(a.procDir, "meminfo"))
	used := uint64(0)
	if mi.Total >= mi.Available {
		used = mi.Total - mi.Available
	}
	return HeartbeatReq{
		Node:     a.node,
		IP:       a.ip,
		Hostname: a.hostname,
		Cores:    a.cores,
		CPU:      math.Float64frombits(a.usageBits.Load()) * 100,
		MemTotal: mi.Total,
		MemUsed:  used,
		Disks:    scanDisks(a.rootDir, a.procDir),
		Agent: AgentStatus{
			Duty:      math.Float64frombits(a.dutyBits.Load()),
			AllocMB:   a.allocBytes.Load() >> 20,
			CapMB:     a.capBytes.Load() >> 20,
			TargetCPU: math.Float64frombits(a.targetCPUB.Load()),
			TargetMem: math.Float64frombits(a.targetMemB.Load()),
			SwapMB:    int64(mi.SwapTotal >> 20),
			Note:      a.note(),
		},
	}
}

func (a *Agent) heartbeat() {
	body, err := json.Marshal(a.buildHeartbeat())
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	url := strings.TrimRight(a.serverURL, "/") + "/api/agent/heartbeat"
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		a.setNote("构造心跳失败: " + err.Error())
		return
	}
	hreq.Header.Set("Content-Type", "application/json")
	if a.token != "" {
		hreq.Header.Set("X-Token", a.token)
	}
	resp, err := a.client.Do(hreq)
	if err != nil {
		a.setNote("无法连接主服务: " + err.Error())
		return
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		a.setNote(fmt.Sprintf("主服务返回 %d: %s", resp.StatusCode, strings.TrimSpace(string(rb))))
		return
	}
	var out HeartbeatResp
	if err := json.Unmarshal(rb, &out); err != nil || !out.OK {
		a.setNote("主服务响应异常")
		return
	}
	a.setDirective(out.Directive)
	a.setNote("")
}

func (a *Agent) heartbeatLoop(stop <-chan struct{}) {
	a.heartbeat()
	t := time.NewTicker(a.interval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			a.heartbeat()
		}
	}
}

// ---- startup helpers ----

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func localIP() string {
	if c, err := net.Dial("udp4", "10.255.255.255:9"); err == nil {
		defer c.Close()
		if ua, ok := c.LocalAddr().(*net.UDPAddr); ok && ua.IP != nil && !ua.IP.IsLoopback() {
			return ua.IP.String()
		}
	}
	addrs, err := net.InterfaceAddrs()
	if err == nil {
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && !ipn.IP.IsLoopback() && ipn.IP.To4() != nil {
				return ipn.IP.String()
			}
		}
	}
	return "127.0.0.1"
}

func runAgent(args []string) {
	fs := flag.NewFlagSet("agent", flag.ExitOnError)
	serverURL := fs.String("server", "http://127.0.0.1:9797", "主服务地址，如 http://resload-server.resload.svc.cluster.local:9797")
	node := fs.String("node", envOr("NODE_NAME", ""), "节点名称，默认取主机名")
	ip := fs.String("ip", envOr("NODE_IP", ""), "节点 IP，默认自动探测")
	token := fs.String("token", os.Getenv("RESLOAD_TOKEN"), "访问令牌（可选，需与主服务一致）")
	hostProc := fs.String("host-proc", "", "宿主机 /proc 挂载路径，留空自动探测")
	hostRoot := fs.String("host-root", "", "宿主机根目录挂载路径，留空自动探测")
	interval := fs.Duration("interval", 2*time.Second, "心跳间隔")
	_ = fs.Parse(args)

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
	statPath := filepath.Join(procDir, "stat")
	_, coreCount, err := readCPUStat(statPath)
	if err != nil {
		log.Fatalf("[agent] 无法读取 %s: %v（请确认已挂载宿主机 /proc，或使用 --host-proc 指定）", statPath, err)
	}
	bootMem, err := readMemInfo(filepath.Join(procDir, "meminfo"))
	if err != nil {
		log.Fatalf("[agent] 无法读取 %s: %v", filepath.Join(procDir, "meminfo"), err)
	}
	if bootMem.SwapTotal > 0 {
		log.Printf("[agent] 警告: 检测到宿主机启用了 Swap（%d MB）。注入的内存为匿名内存，正常情况下不会写盘；"+
			"若发生换出会落到 swap 分区并产生磁盘 IO，建议对注入节点关闭 swap 或设置 vm.swappiness=0。", bootMem.SwapTotal>>20)
	}
	if coreCount <= 0 {
		coreCount = runtime.NumCPU()
	}
	runtime.GOMAXPROCS(coreCount)

	nodeName := strings.TrimSpace(*node)
	if nodeName == "" {
		if h, err := os.Hostname(); err == nil && h != "" {
			nodeName = h
		} else {
			nodeName = "node-" + localIP()
		}
	}
	nodeIP := strings.TrimSpace(*ip)
	if nodeIP == "" {
		nodeIP = localIP()
	}
	if *interval < 500*time.Millisecond {
		*interval = 500 * time.Millisecond
	}

	a := &Agent{
		serverURL: strings.TrimSpace(*serverURL),
		node:      nodeName,
		ip:        nodeIP,
		hostname:  nodeName,
		token:     *token,
		procDir:   procDir,
		rootDir:   rootDir,
		interval:  *interval,
		cores:     coreCount,
		chunkSize: 64 << 20,
		client:    &http.Client{Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 2, IdleConnTimeout: 30 * time.Second}},
		started:   time.Now(),
	}
	a.noteVal.Store("")
	if h, err := os.Hostname(); err == nil && h != "" {
		a.hostname = h
	}
	log.Printf("[agent] ResLoad %s 启动: node=%s ip=%s cores=%d proc=%s root=%s server=%s interval=%s",
		version, a.node, a.ip, a.cores, a.procDir, a.rootDir, a.serverURL, a.interval)

	stop := make(chan struct{})
	var sink atomic.Uint64
	for i := 0; i < a.cores; i++ {
		go a.burner(stop, &sink)
	}
	go a.cpuLoop(stop)
	memDone := make(chan struct{})
	go a.memLoop(stop, memDone)
	go a.heartbeatLoop(stop)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	s := <-sig
	log.Printf("[agent] 收到信号 %v，释放资源并退出…", s)
	close(stop)
	select {
	case <-memDone:
	case <-time.After(5 * time.Second):
	}
	log.Printf("[agent] 已退出")
}
