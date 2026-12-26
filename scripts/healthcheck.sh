#!/usr/bin/env bash
# ResLoad 部署后一键巡检脚本
# 用法:
#   ./healthcheck.sh [控制台地址] [用户名] [密码]      # 账号登录（默认 admin/admin）
#   RESLOAD_TOKEN=xxx ./healthcheck.sh [控制台地址]    # 用 --token 作为 API Key（X-Token）
# 依赖: curl、python3（麒麟 V10 默认自带）
set -u

BASE="${1:-http://127.0.0.1:30979}"
USER_NAME="${2:-admin}"
PASSWORD="${3:-admin}"
TOKEN="${RESLOAD_TOKEN:-}"
HEADER=()
JAR=""
if [ -n "$TOKEN" ]; then
  HEADER=(-H "X-Token: $TOKEN")
else
  JAR=$(mktemp 2>/dev/null || echo "/tmp/resload-healthcheck-cookie.$$")
  trap 'rm -f "$JAR"' EXIT
fi

command -v curl >/dev/null 2>&1 || { echo "缺少 curl"; exit 2; }
command -v python3 >/dev/null 2>&1 || { echo "缺少 python3"; exit 2; }

echo "== [1/3] 健康检查: $BASE/healthz"
if ! HZ=$(curl -sS -m 8 "${HEADER[@]}" "$BASE/healthz" 2>&1); then
  echo "  [FAIL] 无法访问 $BASE/healthz"
  echo "         请检查：主服务 Pod 是否 Running、NodePort 30979 是否被防火墙/安全组放通"
  exit 2
fi
echo "  OK   $HZ"

echo "== [2/3] 登录: $BASE/api/login"
if [ -n "$TOKEN" ]; then
  echo "  使用 API Key（X-Token）鉴权"
else
  LOGIN_BODY=$(python3 -c 'import json,sys; print(json.dumps({"username":sys.argv[1],"password":sys.argv[2]}))' "$USER_NAME" "$PASSWORD")
  LOGIN_RESP=$(curl -sS -m 8 -c "$JAR" -H 'Content-Type: application/json' -d "$LOGIN_BODY" "$BASE/api/login" 2>&1) || {
    echo "  [FAIL] 无法访问登录接口: $LOGIN_RESP"; exit 2; }
  if ! printf '%s' "$LOGIN_RESP" | python3 -c 'import json,sys; d=json.load(sys.stdin); sys.exit(0 if d.get("ok") else 1)'; then
    echo "  [FAIL] 登录失败: $LOGIN_RESP"
    echo "         默认管理员为 admin/admin；密码被改过时请用：$0 $BASE <用户名> <密码>"
    exit 2
  fi
  ROLE=$(printf '%s' "$LOGIN_RESP" | python3 -c 'import json,sys; print(json.load(sys.stdin).get("user",{}).get("role","?"))')
  echo "  OK   已登录账号 $USER_NAME（角色: $ROLE）"
fi
CURL_AUTH=("${HEADER[@]}")
if [ -n "$JAR" ]; then CURL_AUTH=(-b "$JAR"); fi

echo "== [3/3] 节点与策略概览: $BASE/api/overview"
OV=$(curl -sS -m 8 "${CURL_AUTH[@]}" "$BASE/api/overview" 2>&1) || {
  echo "  [FAIL] /api/overview 访问失败: $OV"
  exit 2
}

printf '%s' "$OV" | python3 -c '
import json, sys
try:
    d = json.load(sys.stdin)
except Exception as e:
    print("  [FAIL] 返回内容不是 JSON（可能被鉴权拦截）:", e)
    sys.exit(2)
if not d.get("ok", True):
    print("  [FAIL] /api/overview 返回错误:", d.get("error", "?"))
    sys.exit(2)

print("  服务器时间  : %s (%s)" % (d.get("nowText", "?"), d.get("weekday", "?")))
print("  总开关      : %s" % ("开启" if d.get("masterEnabled") else "关闭（全部节点停止注入）"))
c = d.get("current", {})
cpu, mem = c.get("cpu", {}), c.get("mem", {})
print("  当前全局策略: %s | CPU %.0f-%.0f%% | 内存 %.0f-%.0f%%" % (
    c.get("label", "?"), cpu.get("min", 0), cpu.get("max", 0), mem.get("min", 0), mem.get("max", 0)))
fp = d.get("footprint") or {}
print("  磁盘足迹    : state.json %s B，内存历史 %s 点（不落盘）" % (fp.get("stateFileBytes", "?"), fp.get("historyPoints", "?")))

nodes = d.get("nodes") or []
online = [n for n in nodes if n.get("online")]
print("  节点        : %d 台在线（离线节点自动隐藏）" % len(online))
print("  %-18s %-4s %7s %7s %7s %-7s %-16s %s" % ("节点", "状态", "CPU", "内存", "磁盘", "模式", "应用策略", "提示"))
for n in nodes:
    ap = n.get("applied") or {}
    ag = n.get("agent") or {}
    warns = []
    if not n.get("online"):
        warns.append("节点离线")
    else:
        if ag.get("note"):
            warns.append("Agent 上报: " + str(ag["note"]))
        if (ag.get("swapMB") or 0) > 0:
            warns.append("宿主机启用 Swap %d MB，注入内存可能落盘" % ag["swapMB"])
        if ap.get("mode") == "bands":
            cpu_lo = (ap.get("cpu") or {}).get("min", 0)
            if n.get("cpu", 0) < cpu_lo - 5:
                warns.append("CPU 低于目标下限 %.0f%%（可能被 limits 限流或业务负载不足）" % cpu_lo)
    disk = (n.get("disks") or [{}])[0].get("percent", 0) or 0
    print("  %-18s %-4s %6.1f%% %6.1f%% %6.1f%% %-7s %-16s %s" % (
        n.get("node", "?"), "在线" if n.get("online") else "离线",
        n.get("cpu", 0), n.get("memPct", 0), disk,
        (n.get("policy") or {}).get("mode", "?"), ap.get("label", "-"),
        ("; ".join(warns) if warns else "OK")))
    for w in warns:
        print("      ⚠ %s" % w)

if not nodes:
    print("  [FAIL] 暂无任何节点上报：请确认 Agent 已部署且节点已导入镜像")
    sys.exit(1)
if not online:
    print("  [FAIL] 没有任何在线节点")
    sys.exit(1)
if not d.get("masterEnabled"):
    print("  [提示] 总开关处于关闭状态：所有节点当前不会注入")
print("  [OK] 巡检完成：%d 台节点在线" % len(online))
'
