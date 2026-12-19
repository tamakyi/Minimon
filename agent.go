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
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/shirou/gopsutil/v3/cpu"
	"github.com/shirou/gopsutil/v3/disk"
	"github.com/shirou/gopsutil/v3/host"
	"github.com/shirou/gopsutil/v3/load"
	"github.com/shirou/gopsutil/v3/mem"
	gnet "github.com/shirou/gopsutil/v3/net"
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

func runAgent(args []string) error {
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	server := fs.String("server", os.Getenv("MINIMON_SERVER"), "Dashboard 地址，例如 http://1.2.3.4:8080")
	token := fs.String("token", os.Getenv("MINIMON_TOKEN"), "接入 Token（与 server.json 中一致）")
	id := fs.String("id", os.Getenv("MINIMON_ID"), "服务器唯一 ID（默认主机名，注册后请保持稳定）")
	name := fs.String("name", os.Getenv("MINIMON_NAME"), "页面显示名称（默认等于 ID）")
	intervalStr := fs.String("interval", envOr("MINIMON_INTERVAL", "10s"), "上报间隔，如 10s、30s")
	root := fs.String("root", os.Getenv("MINIMON_ROOT"), "磁盘监控挂载点（Linux 默认 /，Windows 默认系统盘）")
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
		uptime, _ := host.Uptime()
		rep := Report{
			ID:       srvID,
			Name:     dispName,
			Hostname: hostname,
			OS:       runtime.GOOS + "/" + runtime.GOARCH,
			Cores:    runtime.NumCPU(),
			Uptime:   uptime,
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

	log.Printf("Minimon Agent 启动: id=%s name=%s 间隔=%s 磁盘=%s 目标=%s", srvID, dispName, interval, diskRoot, endpoint)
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
