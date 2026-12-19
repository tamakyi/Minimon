package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/shirou/gopsutil/v3/cpu"
	"github.com/shirou/gopsutil/v3/disk"
	"github.com/shirou/gopsutil/v3/host"
	"github.com/shirou/gopsutil/v3/load"
	"github.com/shirou/gopsutil/v3/mem"
	gnet "github.com/shirou/gopsutil/v3/net"
	"github.com/shirou/gopsutil/v3/process"
)

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func parseInterval(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 10 * time.Second, nil
	}
	if d, err := time.ParseDuration(s); err == nil {
		return d, nil
	}
	if secs, err := strconv.Atoi(s); err == nil {
		return time.Duration(secs) * time.Second, nil
	}
	return 0, fmt.Errorf("无法解析间隔 %q（示例: 10s、30s、1m）", s)
}

func round1(v float64) float64 { return math.Round(clampPct(v)*10) / 10 }

func clampPct(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

// collector 负责采集本机指标。非并发安全，由 Agent 单 goroutine 调用。
type collector struct {
	root            string
	prevIn, prevOut uint64
	prevAt          time.Time
}

func (c *collector) collect() (Metrics, error) {
	var m Metrics

	// 传一个很短的真实采样窗口，避免首次调用返回“开机至今”的平均值
	pcts, err := cpu.Percent(500*time.Millisecond, false)
	if err != nil {
		return m, fmt.Errorf("cpu: %w", err)
	}
	if len(pcts) > 0 {
		m.CPU = round1(pcts[0])
	}

	vm, err := mem.VirtualMemory()
	if err != nil {
		return m, fmt.Errorf("mem: %w", err)
	}
	m.Mem = round1(vm.UsedPercent)

	du, err := disk.Usage(c.root)
	if err != nil {
		return m, fmt.Errorf("disk(%s): %w", c.root, err)
	}
	m.Disk = round1(du.UsedPercent)

	// 负载在部分平台（如 Windows）不可用，取不到就保持 0
	if la, err := load.Avg(); err == nil && la != nil {
		m.Load1 = math.Round(la.Load1*100) / 100
	}

	now := time.Now()
	if counters, err := gnet.IOCounters(false); err == nil && len(counters) > 0 {
		in, out := counters[0].BytesRecv, counters[0].BytesSent
		if !c.prevAt.IsZero() && now.After(c.prevAt) {
			elapsed := now.Sub(c.prevAt).Seconds()
			if in >= c.prevIn {
				m.NetIn = float64(in-c.prevIn) / elapsed
			}
			if out >= c.prevOut {
				m.NetOut = float64(out-c.prevOut) / elapsed
			}
		}
		c.prevIn, c.prevOut, c.prevAt = in, out, now
	}

	return m, nil
}

func defaultDiskRoot() string {
	if runtime.GOOS == "windows" {
		drive := strings.TrimSpace(os.Getenv("SystemDrive"))
		if drive == "" {
			drive = "C:"
		}
		return drive + `\`
	}
	return "/"
}

// ---------- 端口 / 进程检查 ----------

const checkTimeout = 1500 * time.Millisecond

// normalizePort 把 "6379" 规范成 "127.0.0.1:6379"，也接受 "host:port" 形式。
func normalizePort(entry string) (string, error) {
	entry = strings.TrimSpace(entry)
	if entry == "" {
		return "", errors.New("端口不能为空")
	}
	if !strings.Contains(entry, ":") {
		entry = "127.0.0.1:" + entry
	}
	host, port, err := net.SplitHostPort(entry)
	if err != nil {
		return "", fmt.Errorf("端口格式错误 %q（示例: 6379 或 127.0.0.1:6379）", entry)
	}
	if host == "" {
		host = "127.0.0.1"
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("端口号无效 %q（应为 1-65535）", port)
	}
	return net.JoinHostPort(host, strconv.Itoa(n)), nil
}

func parsePortList(s string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		target, err := normalizePort(part)
		if err != nil {
			return nil, err
		}
		if seen[target] {
			continue
		}
		seen[target] = true
		out = append(out, target)
	}
	return out, nil
}

func parseNameList(s string) []string {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(s, ",") {
		part = truncateRunes(strings.TrimSpace(part), 64)
		if part == "" {
			continue
		}
		key := strings.ToLower(part)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, part)
	}
	return out
}

func checkPort(target string) CheckResult {
	conn, err := net.DialTimeout("tcp", target, checkTimeout)
	if err != nil {
		return CheckResult{Kind: KindPort, Target: target, OK: false, Detail: err.Error()}
	}
	_ = conn.Close()
	return CheckResult{Kind: KindPort, Target: target, OK: true}
}

func procNameMatch(got, want string) bool {
	got, want = strings.TrimSpace(got), strings.TrimSpace(want)
	if got == "" || want == "" {
		return false
	}
	if strings.EqualFold(got, want) {
		return true
	}
	if runtime.GOOS == "windows" {
		if strings.EqualFold(got, want+".exe") || strings.EqualFold(got+".exe", want) {
			return true
		}
	}
	// Linux 的 comm 最多 15 个字符，较长的进程名会按前 15 位截断
	if got == string([]byte(want)[:minInt(len(want), 15)]) {
		return true
	}
	return false
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// processRunning 判断是否存在指定名称的进程。
// 先按进程名匹配（Windows 下 nginx 与 nginx.exe 等价），非 Windows 平台再用命令行首参数兜底。
func processRunning(name string) (bool, error) {
	procs, err := process.Processes()
	if err != nil {
		return false, err
	}
	for _, p := range procs {
		if n, err := p.Name(); err == nil && procNameMatch(n, name) {
			return true, nil
		}
	}
	if runtime.GOOS == "windows" {
		return false, nil
	}
	for _, p := range procs {
		args, err := p.CmdlineSlice()
		if err != nil || len(args) == 0 {
			continue
		}
		base := filepath.Base(strings.ReplaceAll(args[0], "\\", "/"))
		if procNameMatch(base, name) {
			return true, nil
		}
	}
	return false, nil
}

func checkProc(name string) CheckResult {
	ok, err := processRunning(name)
	if err != nil {
		return CheckResult{Kind: KindProc, Target: name, OK: false, Detail: err.Error()}
	}
	return CheckResult{Kind: KindProc, Target: name, OK: ok}
}

// runChecks 执行全部端口/进程检查：端口拨号并发进行（各 1.5s 超时），进程检查顺序执行。
func runChecks(ports, procs []string) []CheckResult {
	total := len(ports) + len(procs)
	if total == 0 {
		return nil
	}
	results := make([]CheckResult, total)
	var wg sync.WaitGroup
	for i, target := range ports {
		wg.Add(1)
		go func(i int, target string) {
			defer wg.Done()
			results[i] = checkPort(target)
		}(i, target)
	}
	for j, name := range procs {
		results[len(ports)+j] = checkProc(name)
	}
	wg.Wait()
	return results
}

func runAgent(args []string) error {
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	server := fs.String("server", os.Getenv("MINIMON_SERVER"), "Dashboard 地址，例如 http://1.2.3.4:8080")
	token := fs.String("token", os.Getenv("MINIMON_TOKEN"), "接入 Token（与 server.json 中一致）")
	id := fs.String("id", os.Getenv("MINIMON_ID"), "服务器唯一 ID（默认主机名，注册后请保持稳定）")
	name := fs.String("name", os.Getenv("MINIMON_NAME"), "页面显示名称（默认等于 ID）")
	intervalStr := fs.String("interval", envOr("MINIMON_INTERVAL", "10s"), "上报间隔，如 10s、30s")
	root := fs.String("root", os.Getenv("MINIMON_ROOT"), "磁盘监控挂载点（Linux 默认 /，Windows 默认系统盘）")
	portsStr := fs.String("ports", os.Getenv("MINIMON_PORTS"), "要检查的端口，逗号分隔；可写 6379 或 127.0.0.1:6379（只写端口默认连 127.0.0.1）")
	procsStr := fs.String("procs", os.Getenv("MINIMON_PROCS"), "要检查的进程名，逗号分隔，例如 nginx,redis-server")
	once := fs.Bool("once", false, "采集并上报一次后退出（调试用）")
	verbose := fs.Bool("verbose", false, "打印每次上报结果")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*server) == "" || strings.TrimSpace(*token) == "" {
		return errors.New("必须提供 -server 和 -token（或设置环境变量 MINIMON_SERVER / MINIMON_TOKEN）")
	}
	interval, err := parseInterval(*intervalStr)
	if err != nil {
		return err
	}
	if interval < time.Second {
		return fmt.Errorf("上报间隔不能小于 1s（当前 %s）", interval)
	}
	ports, err := parsePortList(*portsStr)
	if err != nil {
		return err
	}
	procs := parseNameList(*procsStr)

	hostname, _ := os.Hostname()
	srvID := strings.TrimSpace(*id)
	if srvID == "" {
		srvID = hostname
	}
	if srvID == "" {
		srvID = "unknown"
	}
	dispName := strings.TrimSpace(*name)
	if dispName == "" {
		dispName = srvID
	}
	diskRoot := strings.TrimSpace(*root)
	if diskRoot == "" {
		diskRoot = defaultDiskRoot()
	}

	c := &collector{root: diskRoot}
	endpoint := strings.TrimRight(strings.TrimSpace(*server), "/") + "/api/report"
	client := &http.Client{Timeout: 8 * time.Second}

	push := func() error {
		m, err := c.collect()
		if err != nil {
			return fmt.Errorf("采集失败: %w", err)
		}
		checks := runChecks(ports, procs)
		if *verbose {
			for _, ck := range checks {
				if !ck.OK {
					log.Printf("检查未通过: %s %s %s", ck.Kind, ck.Target, ck.Detail)
				}
			}
		}
		uptime, _ := host.Uptime()
		rep := Report{
			ID:       srvID,
			Name:     dispName,
			Hostname: hostname,
			OS:       runtime.GOOS + "/" + runtime.GOARCH,
			Cores:    runtime.NumCPU(),
			Uptime:   uptime,
			Checks:   checks,
			Metrics:  m,
		}
		body, err := json.Marshal(rep)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(*token))
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("Dashboard 返回 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
		}
		return nil
	}

	if *once {
		if err := push(); err != nil {
			return err
		}
		log.Printf("上报成功: %s -> %s", srvID, endpoint)
		return nil
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Printf("Minimon Agent 启动: id=%s name=%s 间隔=%s 磁盘=%s 检查项=%d（端口 %d / 进程 %d）目标=%s",
		srvID, dispName, interval, diskRoot, len(ports)+len(procs), len(ports), len(procs), endpoint)
	if len(ports) > 0 {
		log.Printf("端口检查: %s", strings.Join(ports, ", "))
	}
	if len(procs) > 0 {
		log.Printf("进程检查: %s", strings.Join(procs, ", "))
	}
	failing, reported := false, false
	tick := func() {
		if err := push(); err != nil {
			if !failing {
				log.Printf("上报失败: %v（将持续重试）", err)
			}
			failing = true
			return
		}
		if failing || !reported {
			log.Printf("上报正常: %s", srvID)
			failing, reported = false, true
		} else if *verbose {
			log.Printf("上报成功: %s", srvID)
		}
	}

	tick()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Printf("已停止")
			return nil
		case <-ticker.C:
			tick()
		}
	}
}
