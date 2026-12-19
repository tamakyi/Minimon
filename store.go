package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const (
	KindOffline = "offline"
	KindOnline  = "online"
	KindPort    = "port"
	KindProc    = "proc"
	LevelAlert  = "alert"
	LevelOK     = "ok"

	KindCPU  = "cpu"
	KindMem  = "mem"
	KindDisk = "disk"

	maxEvents = 50
	maxChecks = 128
)

var ruleNames = []string{KindCPU, KindMem, KindDisk}

var schemaStmts = []string{
	`CREATE TABLE IF NOT EXISTS servers (
		id            TEXT PRIMARY KEY,
		name          TEXT NOT NULL,
		hostname      TEXT NOT NULL DEFAULT '',
		os            TEXT NOT NULL DEFAULT '',
		cores         INTEGER NOT NULL DEFAULT 0,
		uptime        INTEGER NOT NULL DEFAULT 0,
		first_seen    INTEGER NOT NULL,
		last_seen     INTEGER NOT NULL,
		online        INTEGER NOT NULL DEFAULT 0,
		offline_since INTEGER NOT NULL DEFAULT 0,
		latest_json   TEXT NOT NULL DEFAULT '{}'
	)`,
	`CREATE TABLE IF NOT EXISTS history (
		server_id TEXT NOT NULL,
		ts        INTEGER NOT NULL,
		cpu       REAL NOT NULL,
		mem       REAL NOT NULL,
		disk      REAL NOT NULL,
		PRIMARY KEY (server_id, ts)
	)`,
	`CREATE TABLE IF NOT EXISTS rule_states (
		server_id     TEXT NOT NULL,
		rule          TEXT NOT NULL,
		breaches      INTEGER NOT NULL DEFAULT 0,
		firing        INTEGER NOT NULL DEFAULT 0,
		since         INTEGER NOT NULL DEFAULT 0,
		last_notified INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (server_id, rule)
	)`,
	`CREATE TABLE IF NOT EXISTS checks (
		server_id     TEXT NOT NULL,
		kind          TEXT NOT NULL,
		target        TEXT NOT NULL,
		ok            INTEGER NOT NULL DEFAULT 1,
		detail        TEXT NOT NULL DEFAULT '',
		failures      INTEGER NOT NULL DEFAULT 0,
		alerted       INTEGER NOT NULL DEFAULT 0,
		since         INTEGER NOT NULL DEFAULT 0,
		last_notified INTEGER NOT NULL DEFAULT 0,
		last_check    INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (server_id, kind, target)
	)`,
	`CREATE TABLE IF NOT EXISTS events (
		id      INTEGER PRIMARY KEY AUTOINCREMENT,
		time    INTEGER NOT NULL,
		server  TEXT NOT NULL,
		kind    TEXT NOT NULL,
		level   TEXT NOT NULL,
		message TEXT NOT NULL
	)`,
}

// Metrics 是 Agent 每次上报的实时指标。百分比为 0-100，网速单位为 字节/秒。
type Metrics struct {
	CPU    float64 `json:"cpu"`
	Mem    float64 `json:"mem"`
	Disk   float64 `json:"disk"`
	Load1  float64 `json:"load1"`
	NetIn  float64 `json:"net_in"`
	NetOut float64 `json:"net_out"`
}

// CheckResult 是 Agent 执行一次端口/进程检查的结果。
type CheckResult struct {
	Kind   string `json:"kind"` // port | proc
	Target string `json:"target"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// Report 是 Agent -> Dashboard 的上报报文。
type Report struct {
	ID       string        `json:"id"`
	Name     string        `json:"name,omitempty"`
	Hostname string        `json:"hostname,omitempty"`
	OS       string        `json:"os,omitempty"`
	Cores    int           `json:"cores,omitempty"`
	Uptime   uint64        `json:"uptime,omitempty"`
	Checks   []CheckResult `json:"checks,omitempty"`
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

// CheckState 是某个端口/进程检查项最近一次的状态与告警状态。
type CheckState struct {
	Kind         string `json:"kind"`
	Target       string `json:"target"`
	OK           bool   `json:"ok"`
	Detail       string `json:"detail,omitempty"`
	Failures     int    `json:"failures"`
	Alerted      bool   `json:"alerted"`
	Since        int64  `json:"since,omitempty"`
	LastNotified int64  `json:"last_notified,omitempty"`
	LastCheck    int64  `json:"last_check"`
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
	Checks       []CheckState          `json:"checks"`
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

// Store 用单文件 SQLite 保存全部状态（servers / history / rule_states / checks / events），
// 内部自带锁，可被多个 goroutine 并发调用。
type Store struct {
	mu  sync.Mutex
	cfg *Config
	db  *sql.DB
}

type querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// NewStore 打开（或创建）SQLite 数据库并初始化表结构。
func NewStore(cfg *Config, dbPath string) (*Store, error) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("打开数据库失败: %w", err)
	}
	// 所有操作都在 Store 的互斥锁内串行执行，单连接即可避免 SQLITE_BUSY 并降低开销
	db.SetMaxOpenConns(1)
	for _, stmt := range schemaStmts {
		if _, err := db.Exec(stmt); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("初始化数据库失败: %w", err)
		}
	}
	return &Store{cfg: cfg, db: db}, nil
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	return s.db.Close()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func truncateRunes(str string, n int) string {
	r := []rune(str)
	if len(r) <= n {
		return str
	}
	return string(r[:n])
}

func checkKey(kind, target string) string { return kind + "\x00" + target }

func checkLabel(kind, target string) string {
	if kind == KindProc {
		return "进程 " + target
	}
	return "端口 " + target
}

// normalizeChecks 校验并规范化 Agent 上报的检查项（去重、截断、压缩空白）。
func normalizeChecks(in []CheckResult) ([]CheckResult, error) {
	if len(in) > maxChecks {
		return nil, fmt.Errorf("checks 数量过多（最多 %d 个）", maxChecks)
	}
	out := make([]CheckResult, 0, len(in))
	idx := make(map[string]int, len(in))
	for _, c := range in {
		kind := strings.ToLower(strings.TrimSpace(c.Kind))
		if kind != KindPort && kind != KindProc {
			return nil, fmt.Errorf("不支持的检查类型 %q", c.Kind)
		}
		target := truncateRunes(strings.TrimSpace(c.Target), 128)
		if target == "" {
			return nil, errors.New("检查项 target 不能为空")
		}
		detail := truncateRunes(strings.Join(strings.Fields(c.Detail), " "), 200)
		cc := CheckResult{Kind: kind, Target: target, OK: c.OK, Detail: detail}
		key := checkKey(kind, target)
		if i, ok := idx[key]; ok {
			out[i] = cc
			continue
		}
		idx[key] = len(out)
		out = append(out, cc)
	}
	return out, nil
}

func mtime(ts int64) string {
	return time.Unix(ts, 0).Format("2006-01-02 15:04:05")
}

func (s *Store) record(tx *sql.Tx, now int64, server, kind, level, msg, title string) (Alert, error) {
	ev := Event{Time: now, Server: server, Kind: kind, Level: level, Message: msg}
	if _, err := tx.Exec(`INSERT INTO events(time, server, kind, level, message) VALUES(?,?,?,?,?)`,
		ev.Time, ev.Server, ev.Kind, ev.Level, ev.Message); err != nil {
		return Alert{}, err
	}
	return Alert{Event: ev, Title: "[Minimon] " + title}, nil
}

func pruneEvents(tx *sql.Tx) error {
	_, err := tx.Exec(`DELETE FROM events WHERE id NOT IN (SELECT id FROM events ORDER BY id DESC LIMIT ?)`, maxEvents)
	return err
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
	checksIn, err := normalizeChecks(rep.Checks)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	srv, existed, err := loadServer(tx, rep.ID)
	if err != nil {
		return nil, err
	}
	if !existed {
		srv = &Server{ID: rep.ID, FirstSeen: now, Rules: map[string]*RuleState{}}
	}

	wasOffline := existed && !srv.Online && srv.LastSeen > 0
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

	var alerts []Alert

	if wasOffline {
		msg := fmt.Sprintf("%s 已恢复上线，当前 CPU %.1f%%，内存 %.1f%%。", srv.Name, rep.CPU, rep.Mem)
		if downFor > 0 {
			msg = fmt.Sprintf("%s 已恢复上线（离线约 %s），当前 CPU %.1f%%，内存 %.1f%%。", srv.Name, humanDuration(downFor), rep.CPU, rep.Mem)
		}
		a, err := s.record(tx, now, srv.Name, KindOnline, LevelOK, msg, srv.Name+" 已恢复上线")
		if err != nil {
			return nil, err
		}
		alerts = append(alerts, a)
	}

	// 历史采样：写入当前点并裁剪为最近 HistoryLimit 个
	if _, err := tx.Exec(`INSERT OR REPLACE INTO history(server_id, ts, cpu, mem, disk) VALUES(?,?,?,?,?)`,
		srv.ID, now, rep.CPU, rep.Mem, rep.Disk); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`DELETE FROM history WHERE server_id=? AND ts NOT IN (SELECT ts FROM history WHERE server_id=? ORDER BY ts DESC LIMIT ?)`,
		srv.ID, srv.ID, s.cfg.HistoryLimit); err != nil {
		return nil, err
	}

	// 资源阈值规则
	rules, err := loadRules(tx, srv.ID)
	if err != nil {
		return nil, err
	}
	values := map[string]float64{KindCPU: rep.CPU, KindMem: rep.Mem, KindDisk: rep.Disk}
	limits := map[string]float64{KindCPU: s.cfg.Thresholds.CPU, KindMem: s.cfg.Thresholds.Mem, KindDisk: s.cfg.Thresholds.Disk}
	shorts := map[string]string{KindCPU: "CPU", KindMem: "内存", KindDisk: "磁盘"}

	for _, rule := range ruleNames {
		rs := rules[rule]
		limit := limits[rule]
		if limit <= 0 {
			rs.Breaches, rs.Firing, rs.Since, rs.LastNotified = 0, false, 0, 0
			continue
		}
		v := values[rule]
		switch {
		case v >= limit:
			rs.Breaches++
			if !rs.Firing && rs.Breaches >= s.cfg.AlertAfter {
				rs.Firing = true
				rs.Since = now
				rs.LastNotified = now
				msg := fmt.Sprintf("使用率 %.1f%%，已连续 %d 次超过阈值 %.0f%%。", v, rs.Breaches, limit)
				title := fmt.Sprintf("%s %s过高（%.1f%%）", srv.Name, shorts[rule], v)
				a, err := s.record(tx, now, srv.Name, rule, LevelAlert, msg, title)
				if err != nil {
					return nil, err
				}
				alerts = append(alerts, a)
			} else if rs.Firing && now-rs.LastNotified >= int64(s.cfg.Cooldown) {
				rs.LastNotified = now
				msg := fmt.Sprintf("使用率 %.1f%%，仍高于阈值 %.0f%%（已持续 %s）。", v, limit, humanDuration(now-rs.Since))
				title := fmt.Sprintf("%s %s仍过高（%.1f%%）", srv.Name, shorts[rule], v)
				a, err := s.record(tx, now, srv.Name, rule, LevelAlert, msg, title)
				if err != nil {
					return nil, err
				}
				alerts = append(alerts, a)
			}
		default:
			rs.Breaches = 0
			if rs.Firing && v < limit-s.cfg.Hysteresis {
				rs.Firing = false
				rs.Since = 0
				rs.LastNotified = 0
				msg := fmt.Sprintf("使用率已恢复至 %.1f%%（阈值 %.0f%%）。", v, limit)
				title := fmt.Sprintf("%s %s已恢复（%.1f%%）", srv.Name, shorts[rule], v)
				a, err := s.record(tx, now, srv.Name, rule, LevelOK, msg, title)
				if err != nil {
					return nil, err
				}
				alerts = append(alerts, a)
			}
		}
	}
	for _, rule := range ruleNames {
		rs := rules[rule]
		if _, err := tx.Exec(`INSERT INTO rule_states(server_id, rule, breaches, firing, since, last_notified) VALUES(?,?,?,?,?,?)
			ON CONFLICT(server_id, rule) DO UPDATE SET breaches=excluded.breaches, firing=excluded.firing, since=excluded.since, last_notified=excluded.last_notified`,
			srv.ID, rule, rs.Breaches, boolInt(rs.Firing), rs.Since, rs.LastNotified); err != nil {
			return nil, err
		}
	}

	// 端口 / 进程检查
	existing, err := loadChecks(tx, srv.ID)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(checksIn))
	for _, c := range checksIn {
		key := checkKey(c.Kind, c.Target)
		seen[key] = true
		st, ok := existing[key]
		if !ok {
			st = &CheckState{Kind: c.Kind, Target: c.Target, OK: true}
		}
		st.OK = c.OK
		st.Detail = c.Detail
		st.LastCheck = now
		label := checkLabel(st.Kind, st.Target)

		if !c.OK {
			st.Failures++
			detail := ""
			if c.Detail != "" {
				detail = "（" + c.Detail + "）"
			}
			switch {
			case !st.Alerted && st.Failures >= s.cfg.AlertAfter:
				st.Alerted = true
				st.Since = now
				st.LastNotified = now
				msg := fmt.Sprintf("%s 连续 %d 次检查未通过%s。", label, st.Failures, detail)
				title := fmt.Sprintf("%s %s %s", srv.Name, label, checkFailWord(st.Kind, false))
				a, err := s.record(tx, now, srv.Name, st.Kind, LevelAlert, msg, title)
				if err != nil {
					return nil, err
				}
				alerts = append(alerts, a)
			case st.Alerted && now-st.LastNotified >= int64(s.cfg.Cooldown):
				st.LastNotified = now
				msg := fmt.Sprintf("%s 仍检查未通过%s（已持续 %s）。", label, detail, humanDuration(now-st.Since))
				title := fmt.Sprintf("%s %s %s", srv.Name, label, checkFailWord(st.Kind, true))
				a, err := s.record(tx, now, srv.Name, st.Kind, LevelAlert, msg, title)
				if err != nil {
					return nil, err
				}
				alerts = append(alerts, a)
			}
		} else {
			st.Failures = 0
			if st.Alerted {
				st.Alerted = false
				st.Since = 0
				st.LastNotified = 0
				msg := checkOKMessage(st.Kind, st.Target)
				title := fmt.Sprintf("%s %s 已恢复", srv.Name, label)
				a, err := s.record(tx, now, srv.Name, st.Kind, LevelOK, msg, title)
				if err != nil {
					return nil, err
				}
				alerts = append(alerts, a)
			}
		}

		if _, err := tx.Exec(`INSERT INTO checks(server_id, kind, target, ok, detail, failures, alerted, since, last_notified, last_check) VALUES(?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(server_id, kind, target) DO UPDATE SET ok=excluded.ok, detail=excluded.detail, failures=excluded.failures, alerted=excluded.alerted, since=excluded.since, last_notified=excluded.last_notified, last_check=excluded.last_check`,
			srv.ID, st.Kind, st.Target, boolInt(st.OK), st.Detail, st.Failures, boolInt(st.Alerted), st.Since, st.LastNotified, st.LastCheck); err != nil {
			return nil, err
		}
	}
	// Agent 不再上报的检查项（例如改了 -ports / -procs 配置）直接移除
	for key, st := range existing {
		if !seen[key] {
			if _, err := tx.Exec(`DELETE FROM checks WHERE server_id=? AND kind=? AND target=?`, srv.ID, st.Kind, st.Target); err != nil {
				return nil, err
			}
		}
	}

	if _, err := tx.Exec(`INSERT INTO servers(id, name, hostname, os, cores, uptime, first_seen, last_seen, online, offline_since, latest_json) VALUES(?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name, hostname=excluded.hostname, os=excluded.os, cores=excluded.cores, uptime=excluded.uptime, last_seen=excluded.last_seen, online=excluded.online, offline_since=excluded.offline_since, latest_json=excluded.latest_json`,
		srv.ID, srv.Name, srv.Hostname, srv.OS, srv.Cores, srv.Uptime, srv.FirstSeen, srv.LastSeen, boolInt(srv.Online), srv.OfflineSince, mustJSON(srv.Latest)); err != nil {
		return nil, err
	}

	if err := pruneEvents(tx); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return alerts, nil
}

func checkFailWord(kind string, repeat bool) string {
	if kind == KindProc {
		if repeat {
			return "仍未运行"
		}
		return "未运行"
	}
	if repeat {
		return "仍不可达"
	}
	return "不可达"
}

func checkOKMessage(kind, target string) string {
	if kind == KindProc {
		return fmt.Sprintf("进程 %s 已恢复运行。", target)
	}
	return fmt.Sprintf("端口 %s 已恢复可连接。", target)
}

// SweepOffline 检查所有在线服务器是否已超时未上报；离线时立即产生告警，
// 并复位该机的阈值连续计数与检查项告警状态（避免离线期间残留误报）。
func (s *Store) SweepOffline(now int64) []Alert {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		log.Printf("[状态] 开启事务失败: %v", err)
		return nil
	}
	defer func() { _ = tx.Rollback() }()

	type candidate struct {
		id       string
		name     string
		lastSeen int64
	}
	var list []candidate
	rows, err := tx.Query(`SELECT id, name, last_seen FROM servers WHERE online=1`)
	if err != nil {
		log.Printf("[状态] 查询在线服务器失败: %v", err)
		return nil
	}
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.name, &c.lastSeen); err != nil {
			rows.Close()
			log.Printf("[状态] 读取服务器失败: %v", err)
			return nil
		}
		list = append(list, c)
	}
	rows.Close()

	var alerts []Alert
	for _, c := range list {
		if now-c.lastSeen <= int64(s.cfg.OfflineAfter) {
			continue
		}
		if _, err := tx.Exec(`UPDATE servers SET online=0, offline_since=? WHERE id=?`, c.lastSeen, c.id); err != nil {
			log.Printf("[状态] 更新离线状态失败: %v", err)
			return nil
		}
		if _, err := tx.Exec(`UPDATE rule_states SET breaches=0, firing=0, since=0, last_notified=0 WHERE server_id=?`, c.id); err != nil {
			log.Printf("[状态] 复位阈值规则失败: %v", err)
			return nil
		}
		if _, err := tx.Exec(`UPDATE checks SET failures=0, alerted=0, since=0, last_notified=0 WHERE server_id=?`, c.id); err != nil {
			log.Printf("[状态] 复位检查项失败: %v", err)
			return nil
		}
		msg := fmt.Sprintf("%s 已离线，最后上报于 %s，已超过 %d 秒未上报。", c.name, mtime(c.lastSeen), s.cfg.OfflineAfter)
		a, err := s.record(tx, now, c.name, KindOffline, LevelAlert, msg, c.name+" 已离线")
		if err != nil {
			log.Printf("[状态] 写入离线事件失败: %v", err)
			return nil
		}
		alerts = append(alerts, a)
	}
	if len(alerts) == 0 {
		return nil
	}
	if err := pruneEvents(tx); err != nil {
		log.Printf("[状态] 清理事件失败: %v", err)
		return nil
	}
	if err := tx.Commit(); err != nil {
		log.Printf("[状态] 提交失败: %v", err)
		return nil
	}
	return alerts
}

func loadServer(q querier, id string) (*Server, bool, error) {
	srv := &Server{ID: id, Rules: map[string]*RuleState{}, Checks: []CheckState{}}
	var latest string
	var online int
	err := q.QueryRow(`SELECT name, hostname, os, cores, uptime, first_seen, last_seen, online, offline_since, latest_json FROM servers WHERE id=?`, id).
		Scan(&srv.Name, &srv.Hostname, &srv.OS, &srv.Cores, &srv.Uptime, &srv.FirstSeen, &srv.LastSeen, &online, &srv.OfflineSince, &latest)
	if errors.Is(err, sql.ErrNoRows) {
		return srv, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	srv.Online = online != 0
	if latest != "" {
		_ = json.Unmarshal([]byte(latest), &srv.Latest)
	}
	return srv, true, nil
}

func loadRules(q querier, serverID string) (map[string]*RuleState, error) {
	out := make(map[string]*RuleState, len(ruleNames))
	for _, r := range ruleNames {
		out[r] = &RuleState{}
	}
	rows, err := q.Query(`SELECT rule, breaches, firing, since, last_notified FROM rule_states WHERE server_id=?`, serverID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var rule string
		var rs RuleState
		var firing int
		if err := rows.Scan(&rule, &rs.Breaches, &firing, &rs.Since, &rs.LastNotified); err != nil {
			return nil, err
		}
		rs.Firing = firing != 0
		out[rule] = &rs
	}
	return out, rows.Err()
}

func loadChecks(q querier, serverID string) (map[string]*CheckState, error) {
	out := map[string]*CheckState{}
	rows, err := q.Query(`SELECT kind, target, ok, detail, failures, alerted, since, last_notified, last_check FROM checks WHERE server_id=? ORDER BY kind, target`, serverID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		st := &CheckState{}
		var ok, alerted int
		if err := rows.Scan(&st.Kind, &st.Target, &ok, &st.Detail, &st.Failures, &alerted, &st.Since, &st.LastNotified, &st.LastCheck); err != nil {
			return nil, err
		}
		st.OK = ok != 0
		st.Alerted = alerted != 0
		out[checkKey(st.Kind, st.Target)] = st
	}
	return out, rows.Err()
}

func loadHistory(q querier, serverID string, limit int) ([]Point, error) {
	rows, err := q.Query(`SELECT ts, cpu, mem, disk FROM (
		SELECT ts, cpu, mem, disk FROM history WHERE server_id=? ORDER BY ts DESC LIMIT ?
	) ORDER BY ts ASC`, serverID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Point{}
	for rows.Next() {
		var p Point
		if err := rows.Scan(&p.T, &p.CPU, &p.Mem, &p.Disk); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func serverFiring(srv *Server) bool {
	for _, rs := range srv.Rules {
		if rs.Firing {
			return true
		}
	}
	for _, c := range srv.Checks {
		if c.Alerted {
			return true
		}
	}
	return false
}

// Snapshot 返回给前端展示的只读快照。
func (s *Store) Snapshot(now int64) Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := Snapshot{Now: now, Thresholds: s.cfg.Thresholds, Servers: []*Server{}, Events: []Event{}}

	rows, err := s.db.Query(`SELECT id, name, hostname, os, cores, uptime, first_seen, last_seen, online, offline_since, latest_json FROM servers`)
	if err != nil {
		log.Printf("[状态] 查询服务器列表失败: %v", err)
		return out
	}
	for rows.Next() {
		srv := &Server{Rules: map[string]*RuleState{}, Checks: []CheckState{}}
		var latest string
		var online int
		if err := rows.Scan(&srv.ID, &srv.Name, &srv.Hostname, &srv.OS, &srv.Cores, &srv.Uptime, &srv.FirstSeen, &srv.LastSeen, &online, &srv.OfflineSince, &latest); err != nil {
			rows.Close()
			log.Printf("[状态] 读取服务器失败: %v", err)
			return Snapshot{Now: now, Thresholds: s.cfg.Thresholds, Servers: []*Server{}, Events: []Event{}}
		}
		srv.Online = online != 0
		if latest != "" {
			_ = json.Unmarshal([]byte(latest), &srv.Latest)
		}
		out.Servers = append(out.Servers, srv)
	}
	rows.Close()

	for _, srv := range out.Servers {
		if rules, err := loadRules(s.db, srv.ID); err == nil {
			srv.Rules = rules
		}
		if checks, err := loadChecks(s.db, srv.ID); err == nil {
			srv.Checks = make([]CheckState, 0, len(checks))
			for _, c := range checks {
				srv.Checks = append(srv.Checks, *c)
			}
			// map 遍历顺序随机，这里固定按 kind、target 排序，保证接口输出稳定
			sort.Slice(srv.Checks, func(i, j int) bool {
				if srv.Checks[i].Kind != srv.Checks[j].Kind {
					return srv.Checks[i].Kind < srv.Checks[j].Kind
				}
				return srv.Checks[i].Target < srv.Checks[j].Target
			})
		}
		if hist, err := loadHistory(s.db, srv.ID, s.cfg.HistoryLimit); err == nil {
			srv.History = hist
		} else {
			srv.History = []Point{}
		}
		if srv.Online {
			out.Online++
		}
		for _, rs := range srv.Rules {
			if rs.Firing {
				out.Firing++
			}
		}
		for _, c := range srv.Checks {
			if c.Alerted {
				out.Firing++
			}
		}
	}
	out.Total = len(out.Servers)

	// 有告警的排前面，其次是离线，再按名称排序，方便第一眼看到异常
	sort.Slice(out.Servers, func(i, j int) bool {
		a, b := out.Servers[i], out.Servers[j]
		if fa, fb := serverFiring(a), serverFiring(b); fa != fb {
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

	if evRows, err := s.db.Query(`SELECT time, server, kind, level, message FROM events ORDER BY id DESC LIMIT ?`, maxEvents); err == nil {
		for evRows.Next() {
			var ev Event
			if err := evRows.Scan(&ev.Time, &ev.Server, &ev.Kind, &ev.Level, &ev.Message); err == nil {
				out.Events = append(out.Events, ev)
			}
		}
		evRows.Close()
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
