package main

import (
	"net"
	"runtime"
	"strings"
	"testing"
)

func TestParsePortList(t *testing.T) {
	ports, err := parsePortList("6379, 127.0.0.1:80, 6379, 10.0.0.5:443, :8080")
	if err != nil {
		t.Fatalf("parsePortList: %v", err)
	}
	want := []string{"127.0.0.1:6379", "127.0.0.1:80", "10.0.0.5:443", "127.0.0.1:8080"}
	if strings.Join(ports, ",") != strings.Join(want, ",") {
		t.Fatalf("parsePortList = %v, want %v", ports, want)
	}
	for _, bad := range []string{"abc", "70000", "1.2.3.4:0", "1.2.3.4:", "host:port"} {
		if _, err := parsePortList(bad); err == nil {
			t.Errorf("parsePortList(%q) 应报错", bad)
		}
	}
	if ports, err := parsePortList(" , "); err != nil || len(ports) != 0 {
		t.Errorf("空列表应返回空切片: %v %v", ports, err)
	}
}

func TestParseNameList(t *testing.T) {
	got := parseNameList(" nginx, Redis-Server ,nginx, ,redis-server ")
	want := []string{"nginx", "Redis-Server"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("parseNameList = %v, want %v", got, want)
	}
}

func TestCheckPortOpenAndClosed(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("无法监听本地端口: %v", err)
	}
	addr := ln.Addr().String()
	res := checkPort(addr)
	if !res.OK || res.Kind != KindPort || res.Target != addr || res.Detail != "" {
		t.Fatalf("监听中的端口应检查通过: %+v", res)
	}
	_ = ln.Close()
	res = checkPort(addr)
	if res.OK || res.Detail == "" {
		t.Fatalf("已关闭的端口应检查失败并带原因: %+v", res)
	}
}

func TestProcNameMatch(t *testing.T) {
	if !procNameMatch("nginx", "nginx") || !procNameMatch("NGINX", "nginx") {
		t.Fatalf("同名进程应匹配（忽略大小写）")
	}
	if procNameMatch("nginx", "redis") {
		t.Fatalf("不同名不应匹配")
	}
	if runtime.GOOS == "windows" {
		if !procNameMatch("nginx.exe", "nginx") || !procNameMatch("nginx", "nginx.exe") {
			t.Fatalf("Windows 下 nginx 与 nginx.exe 应等价")
		}
	} else if !procNameMatch("verylongprocess", "verylongprocessname") {
		t.Fatalf("Linux comm 截断到 15 字符时应匹配")
	}
}

func TestRunChecksOrderAndProc(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("无法监听本地端口: %v", err)
	}
	defer ln.Close()
	ports := []string{ln.Addr().String()}
	procs := []string{"definitely-not-a-real-process-xyz"}
	res := runChecks(ports, procs)
	if len(res) != 2 || res[0].Kind != KindPort || !res[0].OK || res[1].Kind != KindProc || res[1].OK {
		t.Fatalf("runChecks 结果不正确: %+v", res)
	}
	if res[1].Target != procs[0] {
		t.Fatalf("进程检查 target 不正确: %+v", res[1])
	}
	if got := runChecks(nil, nil); got != nil {
		t.Fatalf("没有检查项时应返回 nil，实际 %v", got)
	}
}
