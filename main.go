package main

import (
	"fmt"
	"os"
	"time"
	_ "time/tzdata" // 内嵌时区数据库，scratch / 精简镜像中也能正确加载 Asia/Shanghai
)

const version = "1.0.2"

func usage() {
	fmt.Fprintf(os.Stderr, `ResLoad %s - 服务器 CPU / 内存水位调度服务

用法:
  resload server [选项]   启动主服务（Web 控制台 + API，默认端口 9797）
  resload agent  [选项]   启动节点代理（按主服务下发的区间注入 CPU / 内存占用）
  resload version         打印版本

常用示例:
  resload server --listen=:9797 --data=/data/state.json
  resload agent  --server=http://gams-resload-server.resload.svc.cluster.local:9797

各子命令选项:
  resload server -h
  resload agent  -h
`, version)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "server":
		runServer(os.Args[2:])
	case "agent":
		runAgent(os.Args[2:])
	case "version", "-v", "--version":
		fmt.Printf("resload %s (%s)\n", version, time.Now().Format("2006-01-02"))
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "未知子命令 %q\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
}
