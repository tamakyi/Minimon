package main

import (
	"fmt"
	"log"
	"os"
)

const version = "0.2.0"

func usage() {
	fmt.Fprintf(os.Stderr, `Minimon %s - 轻量服务器状态聚合（单二进制：server + agent）

用法:
  minimon server [-config server.json]
      启动 Dashboard。首次运行会在当前目录生成 server.json（含随机接入 Token 与看板登录密码）。
      看板页面与 /api/servers 需要 HTTP Basic 认证（auth_user / auth_password）；状态保存在 SQLite（db_file）。

  minimon agent -server http://<Dashboard地址>:8080 -token <TOKEN> [-name 名称] [-interval 10s]
                [-ports 80,443,127.0.0.1:6379] [-procs nginx,redis-server]
      在被监控的服务器上运行，定时上报 CPU/内存/磁盘/网络/负载，并执行指定的端口/进程检查。
      也可用环境变量: MINIMON_SERVER / MINIMON_TOKEN / MINIMON_ID / MINIMON_NAME / MINIMON_INTERVAL /
                      MINIMON_ROOT / MINIMON_PORTS / MINIMON_PROCS

  minimon version
      打印版本号

示例:
  ./minimon server -config /etc/minimon/server.json
  ./minimon agent -server http://10.0.0.5:8080 -token 3f9a... -name hk-1 -interval 10s \
                  -ports 80,443,6379 -procs nginx,redis-server
`, version)
}

func main() {
	log.SetFlags(log.LstdFlags)
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	var err error
	switch os.Args[1] {
	case "server":
		err = runServer(os.Args[2:])
	case "agent":
		err = runAgent(os.Args[2:])
	case "version", "-v", "--version":
		fmt.Println("minimon", version)
		return
	case "help", "-h", "--help":
		usage()
		return
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		log.Printf("错误: %v", err)
		os.Exit(1)
	}
}
