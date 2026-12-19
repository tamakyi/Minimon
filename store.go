package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	KindOffline = "offline"
	KindOnline  = "online"
	LevelAlert  = "alert"
	LevelOK     = "ok"

	KindCPU  = "cpu"
	KindMem  = "mem"
	KindDisk = "disk"

	maxEvents = 50
)

var ruleNames = []string{KindCPU, KindMem, KindDisk}

// Metrics 是 Agent 每次上报的实时指标。百分比为 0-100，网速单位为 字节/秒。
type Metrics struct {
	CPU    float64 `json:"cpu"`
	Mem    float64 `json:"mem"`
	Disk   float64 `json:"disk"`
	Load1  float64 `json:"load1"`
	NetIn  float64 `json:"net_in"`
	NetOut float64 `json:"net_out"`
}

// Report 是 Agent -> Dashboard 的上报报文。
type Report struct {
	ID       string `json:"id"`
	Name     string `json:"name,omitempty"`
	Hostname string `json:"hostname,omitempty"`
	OS       string `json:"os,omitempty"`
	Cores    int    `json:"cores,omitempty"`
	Uptime   uint64 `json:"uptime,omitempty"`
	Metrics
}

type Point struct {
	T    int64   `json:"t"`
	CPU  float64 `json:"cpu"`
	Mem  float64 `json:"mem"`
	Disk float64 `json:"disk"`
}

type RuleState struct {
	Breaches     int   `json:"breaches"`
	Firing       bool  `json:"firing"`
	Since        int64 `json:"since,omitempty"`
	LastNotified int64 `json:"last_notified,omitempty"`
}

type Server struct {
	ID           string                `json:"id"`
	Name         string                `json:"name"`
	Hostname     string                `json:"hostname,omitempty"`
	OS           string                `json:"os,omitempty"`
	Cores        int                   `json:"cores,omitempty"`
	Uptime       uint64                `json:"uptime"`
	FirstSeen    int64                 `json:"first_seen"`
	LastSeen     int64                 `json:"last_seen"`
	Online       bool                  `json:"online"`
	OfflineSince int64                 `json:"offline_since,omitempty"`
	Latest       Metrics               `json:"latest"`
	History      []Point               `json:"history"`
	Rules        map[string]*RuleState `json:"rules"`
}

type Event struct {
	Time    int64  `json:"time"`
	Server  string `json:"server"`
	Kind    string `json:"kind"`
	Level   string `json:"level"`
	Message string `json:"message"`
}

type Alert struct {
	Event
	Title string `json:"title"`
}

type Snapshot struct {
	Now        int64      `json:"now"`
	Total      int        `json:"total"`
	Online     int        `json:"online"`
	Firing     int        `json:"firing"`
	Servers    []*Server  `json:"servers"`
	Events     []Event    `json:"events"`
	Thresholds Thresholds `json:"thresholds"`
}

// Store 保存全部服务器状态，内部自带锁，可被多个 goroutine 并发调用。
type Store struct {
	mu      sync.Mutex
	cfg     *Config
	path    string
	servers map[string]*Server
	events  []Event
}

type persistedState struct {
	Servers map[string]*Server `json:"servers"`
	Events  []Event            `json:"events"`
}

func NewStore(cfg *Config, path string) (*Store, error) {
	st := &Store{cfg: cfg, path: path, servers: map[string]*Server{}, events: []Event{}}
	b, err := os.ReadFile(path)
	if err == nil {
		var p persistedState
		if err := json.Unmarshal(b, &p); err != nil {
			return nil, fmt.Errorf("解析状态文件 %s 失败: %w", path, err)
		}
		if p.Servers != nil {
			st.servers = p.Servers
		}
		if p.Events != nil {
			st.events = p.Events
		}
		for _, srv := range st.servers {
			if srv.Rules == nil {
				srv.Rules = map[string]*RuleState{}
			}
			for _, r := range ruleNames {
				if srv.Rules[r] == nil {
					srv.Rules[r] = &RuleState{}
				}
			}
			if n := cfg.HistoryLimit; n > 0 && len(srv.History) > n {
				srv.History = append([]Point(nil), srv.History[len(srv.History)-n:]...)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return st, nil
}

func (s *Store) saveLocked() {
	if s.path == "" {
		return
	}
	b, err := json.Marshal(persistedState{Servers: s.servers, Events: s.events})
	if err != nil {
		log.Printf("[状态] 序列化失败: %v", err)
		return
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		log.Printf("[状态] 写入失败: %v", err)
		return
	}
	if err := os.Rename(tmp, s.path); err != nil {
		log.Printf("[状态] 替换文件失败: %v", err)
	}
}

func (s *Store) recordLocked(now int64, srv *Server, kind, level, msg, title string) Alert {
	ev := Event{Time: now, Server: srv.Name, Kind: kind, Level: level, Message: msg}
	s.events = append(s.events, ev)
	if len(s.events) > maxEvents {
		s.events = append([]Event(nil), s.events[len(s.events)-maxEvents:]...)
	}
	return Alert{Event: ev, Title: "[Minimon] " + title}
}

func truncateRunes(str string, n int) string {
	r := []rune(str)
	if len(r) <= n {
		return str
	}
	return string(r[:n])
}

// ApplyReport 处理一次 Agent 上报，返回本次新产生的告警/恢复通知。
func (s *Store) ApplyReport(now int64, rep Report) ([]Alert, error) {
	rep.ID = strings.TrimSpace(rep.ID)
	if rep.ID == "" {
		return nil, errors.New("id 不能为空")
	}
	if len([]rune(rep.ID)) > 64 {
		return nil, errors.New("id 最长为 64 个字符")
	}
	rep.Name = strings.TrimSpace(rep.Name)
	if rep.Name == "" {
		rep.Name = rep.ID
	}
	rep.Name = truncateRunes(rep.Name, 64)
	rep.Hostname = truncateRunes(strings.TrimSpace(rep.Hostname), 128)
	rep.OS = truncateRunes(strings.TrimSpace(rep.OS), 64)

	s.mu.Lock()
	defer s.mu.Unlock()

	var alerts []Alert
	srv, exists := s.servers[rep.ID]
	if !exists {
		srv = &Server{ID: rep.ID, FirstSeen: now, Rules: map[string]*RuleState{}}
		for _, r := range ruleNames {
			srv.Rules[r] = &RuleState{}
		}
		s.servers[rep.ID] = srv
	}

	wasOffline := exists && !srv.Online && srv.LastSeen > 0
	downFor := int64(0)
	if srv.OfflineSince > 0 {
		downFor = now - srv.OfflineSince
	}

	// 先刷新身份与状态，确保告警文案里用的是最新的名称
	srv.Name = rep.Name
	srv.Hostname = rep.Hostname
	srv.OS = rep.OS
	srv.Cores = rep.Cores
	srv.Uptime = rep.Uptime
	srv.LastSeen = now
	srv.Latest = rep.Metrics
	srv.Online = true
	srv.OfflineSince = 0

	if wasOffline {
		msg := fmt.Sprintf("%s 已恢复上线，当前 CPU %.1f%%，内存 %.1f%%。", srv.Name, rep.CPU, rep.Mem)
		if downFor > 0 {
			msg = fmt.Sprintf("%s 已恢复上线（离线约 %s），当前 CPU %.1f%%，内存 %.1f%%。", srv.Name, humanDuration(downFor), rep.CPU, rep.Mem)
		}
		alerts = append(alerts, s.recordLocked(now, srv, KindOnline, LevelOK, msg, srv.Name+" 已恢复上线"))
	}

	srv.History = append(srv.History, Point{T: now, CPU: rep.CPU, Mem: rep.Mem, Disk: rep.Disk})
	if n := s.cfg.HistoryLimit; n > 0 && len(srv.History) > n {
		srv.History = append([]Point(nil), srv.History[len(srv.History)-n:]...)
	}

	values := map[string]float64{KindCPU: rep.CPU, KindMem: rep.Mem, KindDisk: rep.Disk}
	limits := map[string]float64{KindCPU: s.cfg.Thresholds.CPU, KindMem: s.cfg.Thresholds.Mem, KindDisk: s.cfg.Thresholds.Disk}
	shorts := map[string]string{KindCPU: "CPU", KindMem: "内存", KindDisk: "磁盘"}

	for _, rule := range ruleNames {
		limit := limits[rule]
		if limit <= 0 {
			continue
		}
		v := values[rule]
		rs := srv.Rules[rule]
		switch {
		case v >= limit:
			rs.Breaches++
			if !rs.Firing && rs.Breaches >= s.cfg.AlertAfter {
				rs.Firing = true
				rs.Since = now
				rs.LastNotified = now
				msg := fmt.Sprintf("使用率 %.1f%%，已连续 %d 次超过阈值 %.0f%%。", v, rs.Breaches, limit)
				title := fmt.Sprintf("%s %s过高（%.1f%%）", srv.Name, shorts[rule], v)
				alerts = append(alerts, s.recordLocked(now, srv, rule, LevelAlert, msg, title))
			} else if rs.Firing && now-rs.LastNotified >= int64(s.cfg.Cooldown) {
				rs.LastNotified = now
				msg := fmt.Sprintf("使用率 %.1f%%，仍高于阈值 %.0f%%（已持续 %s）。", v, limit, humanDuration(now-rs.Since))
				title := fmt.Sprintf("%s %s仍过高（%.1f%%）", srv.Name, shorts[rule], v)
				alerts = append(alerts, s.recordLocked(now, srv, rule, LevelAlert, msg, title))
			}
		default:
			rs.Breaches = 0
			if rs.Firing && v < limit-s.cfg.Hysteresis {
				rs.Firing = false
				rs.Since = 0
				rs.LastNotified = 0
				msg := fmt.Sprintf("使用率已恢复至 %.1f%%（阈值 %.0f%%）。", v, limit)
				title := fmt.Sprintf("%s %s已恢复（%.1f%%）", srv.Name, shorts[rule], v)
				alerts = append(alerts, s.recordLocked(now, srv, rule, LevelOK, msg, title))
			}
		}
	}

	s.saveLocked()
	return alerts, nil
}

// SweepOffline 检查所有在线服务器是否已超时未上报；离线时立即产生告警并清空阈值规则的连续计数。
func (s *Store) SweepOffline(now int64) []Alert {
	s.mu.Lock()
	defer s.mu.Unlock()

	var alerts []Alert
	changed := false
	for _, srv := range s.servers {
		if !srv.Online {
			continue
		}
		if now-srv.LastSeen <= int64(s.cfg.OfflineAfter) {
			continue
		}
		srv.Online = false
		srv.OfflineSince = srv.LastSeen
		for _, r := range ruleNames {
			rs := srv.Rules[r]
			rs.Breaches = 0
			rs.Firing = false
			rs.Since = 0
			rs.LastNotified = 0
		}
		msg := fmt.Sprintf("%s 已离线，最后上报于 %s，已超过 %d 秒未上报。",
			srv.Name, time.Unix(srv.LastSeen, 0).Format("2006-01-02 15:04:05"), s.cfg.OfflineAfter)
		alerts = append(alerts, s.recordLocked(now, srv, KindOffline, LevelAlert, msg, srv.Name+" 已离线"))
		changed = true
	}
	if changed {
		s.saveLocked()
	}
	return alerts
}

func cloneServer(src *Server) *Server {
	dst := *src
	dst.History = append([]Point(nil), src.History...)
	dst.Rules = make(map[string]*RuleState, len(src.Rules))
	for k, v := range src.Rules {
		rs := *v
		dst.Rules[k] = &rs
	}
	return &dst
}

// Snapshot 返回给前端展示的只读快照（深拷贝，不持有锁）。
func (s *Store) Snapshot(now int64) Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := Snapshot{Now: now, Total: len(s.servers), Thresholds: s.cfg.Thresholds, Servers: []*Server{}}
	for _, srv := range s.servers {
		c := cloneServer(srv)
		out.Servers = append(out.Servers, c)
		if c.Online {
			out.Online++
		}
		for _, rs := range c.Rules {
			if rs.Firing {
				out.Firing++
			}
		}
	}
	// 离线、有告警的排前面，方便第一眼看到异常
	firing := func(srv *Server) bool {
		for _, rs := range srv.Rules {
			if rs.Firing {
				return true
			}
		}
		return false
	}
	sort.Slice(out.Servers, func(i, j int) bool {
		a, b := out.Servers[i], out.Servers[j]
		if fa, fb := firing(a), firing(b); fa != fb {
			return fa
		}
		if a.Online != b.Online {
			return !a.Online
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.ID < b.ID
	})

	out.Events = make([]Event, 0, len(s.events))
	for i := len(s.events) - 1; i >= 0; i-- {
		out.Events = append(out.Events, s.events[i])
	}
	return out
}

func humanDuration(sec int64) string {
	if sec < 0 {
		sec = 0
	}
	d := sec / 86400
	h := (sec % 86400) / 3600
	m := (sec % 3600) / 60
	sec = sec % 60
	switch {
	case d > 0:
		return fmt.Sprintf("%d 天 %d 小时", d, h)
	case h > 0:
		return fmt.Sprintf("%d 小时 %d 分", h, m)
	case m > 0:
		return fmt.Sprintf("%d 分 %d 秒", m, sec)
	default:
		return fmt.Sprintf("%d 秒", sec)
	}
}
