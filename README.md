# ResLoad —— 服务器 CPU / 内存水位调度服务

> **要直接部署？请优先阅读同目录的 [`部署手册.md`](部署手册.md)**（含部署前检查、逐步命令、验收测试、运维/升级/回滚、故障排查速查）。本 README 侧重设计说明与接口参考。

ResLoad 由一个 **主服务（server，带 Web 控制台）** 和若干 **节点代理（agent）** 组成：Agent 以 DaemonSet 方式跑在每台被管服务器上，每 2 秒向主服务上报宿主机 CPU / 内存 / 磁盘数据，并按主服务下发的"目标区间"自动把整机 CPU、内存占用推到指定水位。

- 默认只依赖宿主机自身的 `/proc`、`syscall.Statfs`，**K8s 里没有任何第三方依赖**；镜像为 `FROM scratch` 的纯静态二进制（约 9 MB），海光 C86（x86_64）+ 麒麟 V10 直接运行。
- Web 控制台端口 **9797**（K8s 里另外用 NodePort `30979` 暴露），单页应用、零外链资源，可完全离线使用。
- 支持全局时段编排、单节点手动水位 / 停止、批量设置、总开关、历史曲线（约 30 分钟）、磁盘使用率查看、节点备注（可编辑）。
- Web 控制台账号体系：默认管理员 `admin / admin`（右上角可改密码）；管理员可**新增用户、重命名用户名、删除用户、改密码**，并可添加**只读普通用户**（只能查看，不能修改）。离线节点自动隐藏。`--token` 仅作为 Agent / 脚本的 API Key。

---

## 发行与开源

- **二进制发行包**：`dist/gams-resload-1.0.1-linux-amd64.tar.gz`（含静态二进制、systemd 服务文件、巡检脚本、K8s YAML、部署手册）；单文件 `bin/resload-linux-amd64` 亦可直接使用。
- **DockerHub 镜像（已发布）**：`alengogogo/gams-resload:0.0.101`、`alengogogo/gams-resload:v1.0.1`、`alengogogo/gams-resload:latest`，均含 `linux/amd64`（海光 C86）+ `linux/arm64` 双架构；`docker pull alengogogo/gams-resload:0.0.101` 即可使用。
- **离线镜像包**：`dist/private-0.0.101/resload-1.0.1-linux-amd64.tar.gz`（`docker load` / `ctr images import`）；`Dockerfile`（`FROM scratch`）+ `docker-compose.yml` 可自行构建。
- **GitHub 开源与自动发版**：`https://github.com/K-Thintime/gams-resload`。`.github/workflows/release.yml` 已配置好 `DOCKERHUB_USERNAME` / `DOCKERHUB_TOKEN` Secrets；执行 `git tag v1.0.3 && git push origin v1.0.3` 即自动跑 `go test`、构建 `linux/amd64` + `linux/arm64` 双架构静态二进制发行包与离线 docker-archive 镜像包、推送多架构镜像到 DockerHub，并自动创建 GitHub Release 上传全部资产与 SHA256 校验和（Releases 页面可直接下载）。
- **无 Docker 环境直推 DockerHub**：`scripts/push-image.py` 可直接把 `build-image.py` 产出的 docker-archive 推到 DockerHub / Registry V2，无需本机安装 Docker。
- **容器里用户管理持久化**：主服务 YAML 已设置 `runAsUser: 0` + `readOnlyRootFilesystem: true` + `cap_drop: ALL`，保证 `hostPath:/var/lib/resload` 可写；即使数据卷只读，服务端也会回退到临时可写目录并在控制台顶部提示，不会导致「改密码/新增用户报 500」。

---

## 一、默认策略

| 时段（服务器本地时间，Asia/Shanghai） | CPU 目标区间 | 内存目标区间 |
| --- | --- | --- |
| 工作日（周一~周五）08:00 – 20:00 | **60% – 70%** | **60% – 70%** |
| 工作日 20:00 – 次日 08:00 | 40% – 50% | 40% – 50% |
| 周六、周日全天 | 40% – 50% | 40% – 50% |

- 20:00 整点即退出高峰（区间为左闭右开 `[08:00, 20:00)`）。
- 规则按从上到下的顺序匹配，命中第一条即生效；都不命中则使用「默认时段」。
- 所有规则都可以在 Web 页面的「全局策略」里增删改（例如改成 09:00–18:00、加一条跨夜规则 22:00→06:00），保存后 2 秒内自动下发到所有「跟随全局」的节点。
- 区间不是死盯一个点：Agent 会在区间内每次随机取一个目标值（落在区间 30%–70% 的位置，例如 60–70% 目标在 63–67% 之间），每 25 秒微调一次，所以曲线看起来像"自然波动"而不是一条直线。

---

## 二、架构

```
                    ┌────────────────────────────────────────────┐
   浏览器 ──:9797──▶ │  resload server（Deployment，1 副本）        │
   (NodePort 30979) │  · Web 控制台（内嵌 HTML/JS）               │
                    │  · 策略计算：全局计划 + 节点覆盖 + 总开关     │
                    │  · 内存态节点表 + 历史曲线（900 个采样点）     │
                    │  · 配置持久化 /data/state.json              │
                    └───────────────▲────────────────────────────┘
                                    │ 每 2s 心跳：上报指标 + 拉取指令（HTTP 9797）
        ┌───────────────────────────┼───────────────────────────┐
        │                           │                           │
┌───────┴────────┐         ┌────────┴───────┐          ┌────────┴───────┐
│ agent (节点1)  │   ...   │ agent (节点2)  │   ...    │ agent (节点N)  │
│ DaemonSet Pod  │         │ DaemonSet Pod  │          │ DaemonSet Pod  │
│ 读 /host/proc  │         │                │          │                │
│ 读 /host/root  │         │                │          │                │
│ CPU 占空比燃烧  │         │                │          │                │
│ 内存分块占用    │         │                │          │                │
└────────────────┘         └────────────────┘          └────────────────┘
```

设计要点：

1. **控制权在主服务**：Agent 只上报数据，目标区间由主服务根据「全局计划 + 节点模式 + 总开关」实时计算后随心跳响应返回，节点本地无状态、无配置，改策略不用重启 Pod。
2. **CPU 注入**：每个 Agent 启动 `核数` 个燃烧协程，按 50ms 为周期做"忙等 duty% 时间 + 睡眠剩余时间"。主服务每秒读一次宿主机 `/proc/stat` 计算整机使用率，用闭环反馈（目标 − 实测）调整 `duty`，只补足差额——业务本身已经占 65% 时 Agent 几乎不烧，业务掉下来时它再补上。
3. **内存注入**：每 2 秒读一次 `/proc/meminfo`（`MemTotal − MemAvailable` 即整机已用），以 64 MiB 为块向系统申请并逐页写入（确保真正占用物理内存，不是虚占），多了就整块释放并 `FreeOSMemory()`。预留安全边界：至少保留 4% 或 256 MiB 的 `MemAvailable`，不足时立即收缩 20%；若容器设置了 cgroup 内存上限，最多只用其 80%。
4. **失效安全（fail-safe）**：Agent 与主服务失联超过 90 秒，自动释放全部内存块并停掉 CPU 燃烧；主服务「总开关」关闭时所有节点立即空闲。
5. **只加不抢**：Agent 只会"往上补"，不会抢占或杀死业务进程。如果业务自身把内存用到了 80%，Agent 不会分配任何内存；如果业务把 CPU 打满，Agent 的 duty 会降到 0。
6. **单二进制**：`resload server` 与 `resload agent` 是同一个二进制（约 9 MB），镜像里只有它和 `/app/resload` 一个文件，时区数据已内嵌（`time/tzdata`）。
7. **主服务宿主行（首行）**：主服务每 2 秒采样自身所在宿主机（`/proc/stat`、`/proc/meminfo`、`statfs`），节点表第一行固定为带「主服务」徽标的宿主行；本机未运行 Agent 时只展示（`source=self`，仅监控、不注入），本机 Agent 以同名节点上报时自动合并为同一行并升级为可调度，Agent 停报 12 秒后回退为仅监控。

---

## 三、目录结构

```
resload/
├── main.go              入口：server / agent 子命令
├── policy.go            策略模型、校验、时段评估（默认编排在这里）
├── server.go            主服务：状态、心跳处理、REST API、Web 托管
├── agent.go             Agent：/proc 解析、CPU 闭环、内存分块、心跳
├── statfs_linux.go      磁盘容量（Linux statfs）
├── statfs_other.go      非 Linux 占位（仅用于本机调试）
├── policy_test.go       单元测试
├── web/index.html       Web 控制台（内嵌，零外链）
├── Dockerfile           多阶段构建（有 Docker 的机器可用）
├── build-image.py       无 Docker 时直接封装镜像 tar 的脚本（纯标准库）
├── Makefile
├── deploy/k8s.yaml      K8s 清单：Namespace + server(Deployment/Service) + agent(DaemonSet)
├── deploy/private/      私有仓库版清单（镜像地址已替换，按 00/10/20 分步导入 Web 控制台）
├── deploy/binary/       直接二进制（systemd）部署的两个 unit 文件
├── dist/                产出：resload-1.0.0-linux-amd64.tar / .tar.gz
└── bin/                 预编译二进制（linux-amd64 静态、windows-amd64 调试用）
```

---

## 四、快速开始（K8s）

### 1. 导入镜像

`dist/resload-1.0.0-linux-amd64.tar.gz` 是 `docker save` 格式的镜像包（`resload:1.0.0`，linux/amd64），按集群容器运行时选择一种方式：

**方式 A：containerd（kubeadm / 大多数国产化 K8s 发行版）—— 每个要跑 Pod 的节点都要导入**

```bash
# 把 dist/resload-1.0.0-linux-amd64.tar.gz 拷到每个节点后执行：
gunzip -c resload-1.0.0-linux-amd64.tar.gz | ctr -n k8s.io images import -
# 验证
crictl images | grep resload
# 应看到：docker.io/library/resload   1.0.0   xxxxxxxxxxxx   约 9MB
```

> `ctr` 直接认 `docker-archive` 格式，无需解压到目录；如果节点上没有 `ctr`，可用 `crictl` 对应的运行时命令，或走方式 C 的私有仓库。
> 只想先在一台节点试点：只在那台节点导入，并给 DaemonSet 加 `nodeSelector`（见下文「只对部分节点生效」）。

**方式 B：Docker 运行时**

```bash
docker load -i resload-1.0.0-linux-amd64.tar   # 或 gunzip -c xxx.tar.gz | docker load
docker images | grep resload
```

**方式 C：私有镜像仓库（多节点最省事）**

```bash
docker load -i resload-1.0.0-linux-amd64.tar
docker tag resload:1.0.0 harbor.example.com/k8s/resload:1.0.0
docker push harbor.example.com/k8s/resload:1.0.0
# 然后把 deploy/k8s.yaml 里两处 image: resload:1.0.0 改成 harbor.example.com/k8s/resload:1.0.0
```

### 2. 部署

```bash
kubectl apply -f deploy/k8s.yaml
```

包含 4 个对象（都在 `resload` 命名空间）：

| 对象 | 作用 |
| --- | --- |
| `Namespace/resload` | 独立命名空间 |
| `Deployment/gams-resload-server` | 主服务，1 副本，监听 9797，配置持久化到所在节点的 `/var/lib/resload/state.json` |
| `Service/gams-resload-server` | ClusterIP 9797（供 Agent 访问）+ NodePort **30979**（供浏览器访问） |
| `DaemonSet/gams-resload-agent` | 每个节点一个 Agent Pod，`hostPID: true`，只读挂载 `/proc` 与 `/` 到 `/host/proc`、`/host/root` |

### 3. 检查

```bash
kubectl -n resload get pods -o wide
kubectl -n resload get svc gams-resload-server
kubectl -n resload logs deploy/gams-resload-server --tail=20
kubectl -n resload logs ds/gams-resload-agent --tail=20
```

Agent 正常启动的日志类似：

```
[agent] ResLoad 1.0.0 启动: node=kylin-node-1 ip=10.0.0.11 cores=64 proc=/host/proc root=/host/root server=http://gams-resload-server.resload.svc.cluster.local:9797 interval=2s
```

### 4. 打开控制台

浏览器访问 **`http://<任意节点IP>:30979`**（或在集群内 `kubectl -n resload port-forward svc/gams-resload-server 9797:9797` 后访问 `http://127.0.0.1:9797`）。

> 端口说明：主服务进程/容器监听 **9797**；K8s Service 端口也是 9797；对外 NodePort 是 **30979**（NodePort 必须落在 30000–32767，所以没有直接用 9797 对外）。如果机房防火墙只放通了 9797，用 `port-forward`、或者改成 `hostNetwork: true` 的 Deployment 即可，见 FAQ。

### 5. 生效验证（在任意节点上）

```bash
top -b -n1 | head -5                 # 看 %Cpu(s) 一行；内存看 MiB Mem 行的 used
free -h                              # 看 used 是否落在目标区间
watch -n 2 'cat /proc/loadavg; free -m | sed -n 2p'
```

工作日 10:00 左右，应看到 CPU 与内存稳定在 60–70%（其中包含节点原有业务负载 + Agent 注入）；晚上 20:00 过后 1–2 分钟内回落到 40–50%。

### 6. 只对部分节点生效 / 固定主服务节点

```yaml
# DaemonSet spec.template.spec 里：删除 tolerations，改为给目标节点打标签
kubectl label node kylin-node-1 resload=on
# 然后：
nodeSelector:
  resload: "on"
```

```yaml
# Deployment spec.template.spec 里固定主服务所在节点：
nodeSelector:
  kubernetes.io/hostname: kylin-node-1
```

### 7. 卸载 / 暂停

```bash
# 仅暂停注入：控制台右上角「总开关」，或
curl -X POST http://<节点IP>:30979/api/master -d '{"enabled":false}'
# 彻底卸载（先停 Agent 释放占用，再删）
kubectl delete -f deploy/k8s.yaml
```

---

## 五、控制台使用说明

- **顶部**：连接状态、服务器时间（Asia/Shanghai）、当前全局时段芯片、**总开关**（关闭后所有节点立即停止注入，策略保留）。
- **概览卡片**：在线节点数、当前全局策略（命中的规则名 + CPU/内存区间）、在线节点平均 CPU/内存。
- **全局策略**：
  - 「默认时段」四个数字：未命中任何规则时的 CPU / 内存区间。
  - 每条规则：7 个星期按钮（一~日）、开始/结束时间、CPU 区间、内存区间、删除按钮。
  - 「添加时段规则」→ 修改 →「保存并下发」。有未保存修改时右上角会出现橙色提示，且不会被 2 秒轮询覆盖。
  - 「恢复默认编排」一键回到 工作日 08–20 点 60–70%、其余 40–50%。
- **节点状态表**（每 2 秒刷新）：

| 列 | 含义 |
| --- | --- |
| 节点 | 节点名（`NODE_NAME`）、IP、核数 |
| 状态 | 在线 / 离线（超过 12 秒无心跳即离线） |
| CPU / 内存 / 磁盘 | 当前使用率进度条；蓝色半透明段表示**目标区间**；超过 70% 变黄、超过 85% 变红；内存下方显示已用/总量，磁盘取根文件系统 `/`，有其它数据盘时悬停可看 |
| 实时注入 | Agent 当前的 CPU 燃烧占空比、已占用的内存块大小、当前控制器目标值与上限；异常/失联原因以橙色提示 |
| 应用策略 | 当前实际生效的策略标签（全局规则名 / 手动设定 / 已停止注入 / 全局暂停 / 离线）及区间 |
| 节点模式 | 三段开关：**跟随**（按全局策略）、**手动**（弹窗填区间后生效）、**停止**（不注入） |
| 趋势 | 打开该节点弹窗：CPU/内存 30 分钟曲线（含目标区间阴影）、当前值、手动区间编辑 |

- **批量设置**（节点表右上）：填好 CPU / 内存区间后「全部手动」把所有节点切到同一手动区间；「全部跟随全局」清除所有节点覆盖；「全部停止」让所有节点空闲（带二次确认）。
- 点击任意节点行或「曲线」打开详情弹窗；`Esc` 或点遮罩关闭。

### 节点三种模式 + 总开关的优先级

```
总开关关闭  →  所有节点停止（最高优先级）
   └─ 节点=停止   → 该节点停止
        └─ 节点=手动 → 该节点按手动区间
             └─ 节点=跟随 → 按全局计划评估当前时刻（规则→默认时段）
```

---

## 六、接口（REST，JSON）

网页与管理接口使用账号会话鉴权：默认管理员 `admin / admin`（首次启动自动创建，可在右上角修改密码）；管理员可在「用户管理」添加只读普通用户（`viewer`）或其他管理员。登录成功下发 HttpOnly Cookie `resload_session`（12 小时，主服务重启后需重新登录）。`GET /api/overview`、`GET /api/nodes/{name}/history` 登录即可访问；其余写接口与 `/api/users*` 需要管理员（只读用户 403，未登录 401）。

`--token=xxx`（或环境变量 `RESLOAD_TOKEN`）是机器通道的 API Key：配置后 Agent 心跳必须带 `X-Token`；同时任何携带该 `X-Token` 的脚本请求都被视为管理员。未配置时 Agent 心跳免令牌（网页接口仍需登录）。

| 方法与路径 | 说明 |
| --- | --- |
| `GET /` | Web 控制台 |
| `GET /healthz` | 健康检查 `{"ok":true,"version":"1.0.0","uptimeSec":...}` |
| `GET /api/overview` | 全部节点 + 当前计划 + 当前生效时段 + 总开关 |
| `GET /api/nodes/{name}/history` | 某节点历史采样（最多 900 点，约 30 分钟）与当前指令 |
| `POST /api/plan` | 保存全局计划，body 同 `plan` 结构（见下） |
| `POST /api/plan/reset` | 恢复默认编排 |
| `POST /api/master` | `{"enabled": true|false}` 总开关 |
| `POST /api/nodes/{name}/policy` | `{"mode":"follow|manual|off","cpu":{"min":60,"max":70},"mem":{"min":60,"max":70}}`（manual 时区间必填） |
| `POST /api/nodes/{name}/remark` | 设置/清除节点备注（`{"remark":"…"}`，≤40 字符，空=清除，仅展示不影响策略） |
| `POST /api/login` / `POST /api/logout` / `GET /api/auth/status` | 登录 / 退出 / 登录状态（Cookie 会话） |
| `POST /api/account/password` | 修改自己的密码（`oldPassword`、`newPassword`） |
| `GET /api/users` / `POST /api/users` / `DELETE /api/users/{name}` | 用户管理（仅管理员）：列表 / 添加（`username`、`password`、`role=viewer|admin`）/ 删除 |
| `POST /api/nodes/policy` | 批量：同上字段，可选 `"nodes":["n1","n2"]`，不传则对全部已知节点生效 |
| `POST /api/agent/heartbeat` | Agent 上报心跳，返回 `{"ok":true,"directive":{...}}` |

`plan` 结构示例（即默认编排）：

```json
{
  "default": { "cpu": {"min":40,"max":50}, "mem": {"min":40,"max":50} },
  "rules": [
    { "days":[1,2,3,4,5], "start":"08:00", "end":"20:00",
      "cpu":{"min":60,"max":70}, "mem":{"min":60,"max":70} }
  ]
}
```

`days` 为 ISO 星期（1=周一 … 7=周日）；`start > end` 表示跨夜（如 `22:00`→`06:00`，凌晨部分归属前一天）。

curl 示例：

```bash
# 所有节点切手动 65-75%
curl -s -X POST http://127.0.0.1:9797/api/nodes/policy \
  -H 'Content-Type: application/json' \
  -d '{"mode":"manual","cpu":{"min":65,"max":75},"mem":{"min":65,"max":75}}'
# 单节点恢复跟随全局
curl -s -X POST http://127.0.0.1:9797/api/nodes/kylin-node-1/policy \
  -H 'Content-Type: application/json' -d '{"mode":"follow"}'
```

---

## 七、命令行参数

```
resload server
  --listen  :9797                 监听地址
  --data    data/state.json       配置持久化文件（空字符串 = 不持久化）；K8s 里用 /data/state.json
  --tz      Asia/Shanghai         策略评估时区
  --token   $RESLOAD_TOKEN        机器接口 API Key（Agent 心跳与脚本 X-Token）；网页控制台始终使用账号登录
  --monitor-self  true            采集主服务所在宿主机的 CPU/内存/磁盘，在节点表首行显示「主服务」行
  --host-name     NODE_NAME/主机名 主服务宿主行的节点名；与本机 Agent 同名时自动合并为一行
  --host-proc     自动探测         宿主机 /proc 路径（K8s 传 /host/proc）
  --host-root     自动探测         宿主机根目录（K8s 传 /host/root）

resload agent
  --server  http://127.0.0.1:9797 主服务地址
  --node    $NODE_NAME / 主机名    节点标识（同一节点重启保持同名即可）
  --ip      $NODE_IP / 自动探测    节点 IP
  --token   $RESLOAD_TOKEN        与主服务一致的令牌
  --host-proc  自动探测           宿主机 /proc 挂载点（K8s 中传 /host/proc）
  --host-root  自动探测           宿主机根目录挂载点（K8s 中传 /host/root）
  --interval   2s                 心跳间隔（最小 500ms）
```

---

## 八、本地构建（可选）

需要 Go 1.24+，项目**零第三方依赖**（只用标准库），离线也能编译。

```bash
# 跑单元测试（策略评估、校验、指令优先级等）
make test

# 交叉编译目标平台静态二进制 → bin/resload-linux-amd64
make build-linux

# 生成镜像包 → dist/resload-1.0.0-linux-amd64.tar 与 .tar.gz（无需 Docker）
make image
```

有 Docker 的机器也可以直接：

```bash
docker build -t resload:1.0.0 .
docker save resload:1.0.0 | gzip > resload-1.0.0-linux-amd64.tar.gz
```

---

## 九、不用 K8s 时的直接部署（systemd 示例）

主服务（一台机器）：

```bash
install -m 0755 bin/resload-linux-amd64 /usr/local/bin/resload
mkdir -p /var/lib/resload
/usr/local/bin/resload server --listen=:9797 --data=/var/lib/resload/state.json
```

```ini
# /etc/systemd/system/gams-resload-server.service
[Unit]
Description=ResLoad Server
After=network.target
[Service]
ExecStart=/usr/local/bin/resload server --listen=:9797 --data=/var/lib/resload/state.json
Restart=always
RestartSec=3
[Install]
WantedBy=multi-user.target
```

各节点 Agent：

```ini
# /etc/systemd/system/gams-resload-agent.service
[Unit]
Description=ResLoad Agent
After=network.target
[Service]
ExecStart=/usr/local/bin/resload agent --server=http://10.0.0.10:9797 --node=%H --token=ChangeMe_2026
Restart=always
RestartSec=3
LimitMEMLOCK=infinity
[Install]
WantedBy=multi-user.target
```

```bash
systemctl daemon-reload && systemctl enable --now gams-resload-server gams-resload-agent
```

> 裸机部署时 Agent 直接读 `/proc` 与 `/`，自动探测即可，不需要传 `--host-proc/--host-root`。

---

## 十、磁盘足迹：不会持续占用、不会增量写盘

**结论：ResLoad 不会随时间越写越多，也没有任何会持续增长的文件；正常运行时 Agent 对本地磁盘的写入量为 0。**

| 组件 | 是否写盘 | 说明 |
| --- | --- | --- |
| Agent 内存注入 | **否（0 字节）** | 用匿名内存（`make([]byte)` 逐页写入）占用 RAM，不创建文件、不落临时文件、不写数据文件；K8s 清单已开启 `readOnlyRootFilesystem: true`（镜像本身是 `scratch`，连 shell 都没有），容器层物理上不可写 |
| Agent 日志 | 否（仅 2 行） | 只在启动 / 退出各打 1 行到 stdout；心跳失败、读取异常只写进 `note` 字段随心跳上报，由控制台标黄，不按秒刷日志 |
| 主服务 配置 | 仅"改配置"时覆盖写 1 个 JSON | `/data/state.json`：先写 `state.json.tmp` 再 `rename` 原子替换；**只覆盖、不追加**，无数据库、无 WAL、无日志文件。大小只取决于规则条数（≤32）与节点覆盖数，通常 1–3 KB，有明确上界 |
| 主服务 历史曲线 | **否，纯内存** | 每个节点 900 点环形数组（约 30 分钟），不落盘，重启即清空 |
| 主服务 日志 | 极少 | 仅启动、恢复配置等少量 stdout 行，由 kubelet 日志轮转兜底（默认 10Mi × 5 个文件封顶） |
| Web 控制台 | 否 | HTML/CSS/JS 全部内嵌在二进制中，零外链、零本地缓存（响应头 `no-store`） |

页面底部有一行**实时"磁盘足迹"**：显示 `state.json` 当前字节数、内存中历史点数，并注明"整文件覆盖写、不追加"。

**关于 Swap（唯一可能让"内存注入"变成磁盘写入的情况）：**

- 注入的是匿名内存页。只要宿主机没开 swap（K8s 节点默认要求 `swapoff`），这些页只会留在 RAM，不会产生任何磁盘 IO。
- 若宿主机开了 swap，内存吃紧时内核可能把注入页换出到 swap 分区（占用 swap 空间、产生磁盘写）。
- Agent 启动时会读取 `/proc/meminfo` 的 `SwapTotal`：大于 0 时在日志里打印告警，并在控制台「实时注入」列显示黄色提示 `⚠ 宿主机启用了 Swap…`。建议对注入节点执行 `swapoff -a`，或至少 `sysctl -w vm.swappiness=0`；ResLoad 不会主动去写 swap 分区。

**自行验证（3 条命令）：**

```bash
# 1) 主服务：连续观察，state.json 只在改配置那一刻变化，其余时间大小恒定
watch -n 5 'ls -l /var/lib/resload/; du -sh /var/lib/resload/'

# 2) 节点上：观察 Agent 进程的累计写字节数，等待 60 秒后应几乎不变（仅运行时极少量元数据）
pid=$(pgrep -f 'resload agent' | head -1)
grep write_bytes /proc/$pid/io; sleep 60; grep write_bytes /proc/$pid/io

# 3) 或者直接看节点磁盘占用：整机 used 不应随时间持续上涨（内存水位变化不算磁盘占用）
df -h / /var/lib/resload
```

> 说明：内存水位推高后，`free`/`top` 的 used 会上升，这是 RAM 占用（预期行为），不是磁盘占用；两者请勿混淆。

---

## 十一、注意事项与 FAQ

**1. 为什么强调 Agent 不要设置 CPU / memory limits？**
- 内存：容器 memory limit 是硬顶，Agent 只能在自己的 limit 内分配内存。比如节点 128 GB、目标 70%，需要 Agent 持有约 80 GB，若 limit 只有 8 GB 则最多只能把整机推到"原有占用 + 8 GB"。
- CPU：cgroup CPU limit 会给容器配额限流，燃烧协程被 throttle 后无法达到目标百分比。
- 因此清单里 Agent 只写了 `requests`。如果集群装了 LimitRange 会给容器自动补默认 limits，请用下面命令确认并处理（把 `resload` 放到没有 LimitRange 的命名空间，或单独建一个 `LimitRange` 把 limits 调大，例如 `memory: 100Gi, cpu: "1000"`）：

```bash
kubectl -n resload get limitrange
kubectl -n resload describe pod -l app=gams-resload-agent | grep -A5 Limits
```
- Agent 自己也做了上限保护：若检测到 cgroup 内存上限，最多只用上限的 80%；`--host-proc` 读不到时才会报错退出，不会瞎猜。

**2. 节点列表为空 / 某几台不出现？**
```bash
kubectl -n resload get pods -o wide | grep agent        # 看 Agent Pod 是否 Running，是否在该节点
kubectl -n resload logs ds/gams-resload-agent --tail=30      # 看是否 "无法连接主服务" 或 401
kubectl -n resload exec deploy/gams-resload-server -- wget -qO- http://127.0.0.1:9797/healthz
```
- `ImagePullBackOff`：该节点没导入镜像，且 `imagePullPolicy: IfNotPresent` 找不到本地镜像 → 按「方式 A」在每个节点 `ctr -n k8s.io images import`，或改用私有仓库地址。
- 401：主服务和 Agent 的 `--token` 不一致。

**3. CPU 到不了目标区间？**
- 业务本身 CPU 已经高于目标上限 → Agent 只能不烧，不能降低，属预期（"只加不抢"）。
- 低于目标但上不去：检查 Agent 是否被 LimitRange 限流、节点是否有离线/亚健康核（`kubectl describe node`）、是否开了 CPU 节能 governor（`cpupower frequency-info`）。
- 机器核数很多、区间很窄（如 60–61%）时，每次 1% 的校正粒度约等于 1 个核，曲线会略微锯齿，属于正常。

**4. 内存到不了 / 会不会把我业务搞 OOM？**
- 到不了目标：多为 Agent Pod 被设置了 memory limit（见第 1 条），或节点 `MemAvailable` 本来就很低（业务已占 75% 以上）。
- 防 OOM 机制：始终为系统预留至少 `max(4% × MemTotal, 256 MiB)` 的 `MemAvailable`；可用内存跌破该阈值时立即主动收缩 20%；Agent 单价 64 MiB 分配、按页写入，释放时整块归还内核。
- 但请理解：**在 60–70% 水位运行的机器本就没有 30–40% 的余量**，如果业务本身有突发内存尖峰，建议把目标上限调低（如 55–60%）或给关键业务留足 `requests/limits`。

**5. 主服务 Pod 重建后策略丢了？**
配置写在 `/data/state.json`，K8s 中通过 hostPath 落盘到主服务所在节点的 `/var/lib/resload/state.json`，Pod 重建不丢；如果 Pod 漂移到另一台节点则会回到默认编排（可给 Deployment 加 `nodeSelector` 固定节点，或把 hostPath 换成共享存储 PVC）。

**6. 控制台访问不了 30979？**
- 云上/机房安全组、防火墙只放通了某几个端口时：`kubectl -n resload port-forward svc/gams-resload-server 9797:9797 --address 0.0.0.0`，或把 Deployment 改成 `hostNetwork: true` + `dnsPolicy: ClusterFirstWithHostNet` 并直接监听 9797（此时把 Service 的 `targetPort` 改为 9797 即可）。
- 容器内 `TZ=Asia/Shanghai` 已设置，页面上的"服务器时间"是主服务时区时间。

**7. 海光 C86 / 麒麟 V10 兼容性**
- 海光 C86 是 x86_64 架构：`uname -m` 输出 `x86_64`，使用 `linux-amd64` 镜像/二进制。
- 二进制静态链接（`CGO_ENABLED=0`），不依赖 glibc 版本，不依赖内核 5.x；麒麟 V10（4.19 内核，cgroup v1 或 v2）均可运行；时区数据内嵌，精简容器中也能正确判定 `Asia/Shanghai`。

**8. 想验证注入是否真的生效？**
```bash
# 在宿主机上观测（也可以在控制台看「实时注入」列的 CPU 燃烧 xx% / 内存块 xx GB）
watch -n 2 'head -1 /proc/stat; grep -E "MemTotal|MemAvailable" /proc/meminfo'
# 或直接看 Agent Pod 日志
kubectl -n resload logs ds/gams-resload-agent --tail=20
```
Agent 镜像基于 `scratch`（只有二进制，没有 shell），所以 `kubectl exec` 进容器执行 `sh`/`top` 会报错，这是正常现象，排查请以日志和宿主机命令为准。
