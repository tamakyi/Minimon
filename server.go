package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

//go:embed web/index.html
var webFS embed.FS

type app struct {
	cfg   *Config
	store *Store
	disp  *Dispatcher
	page  []byte
}

func logAlert(a Alert) {
	tag := "告警"
	if a.Level == LevelOK {
		tag = "恢复"
	}
	log.Printf("[%s] %s | %s", tag, a.Title, a.Message)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func displayAddr(addr string) string {
	if strings.HasPrefix(addr, ":") {
		return "localhost" + addr
	}
	return addr
}

// secureEqual 以固定长度摘要做常数时间比较，避免凭据比较泄露长度信息。
func secureEqual(a, b string) bool {
	ha := sha256.Sum256([]byte(a))
	hb := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

// requireAuth 保护看板页面与数据接口：必须通过 HTTP Basic 认证。
func (a *app) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || !secureEqual(user, a.cfg.AuthUser) || !secureEqual(pass, a.cfg.AuthPassword) {
			w.Header().Set("WWW-Authenticate", `Basic realm="Minimon", charset="UTF-8"`)
			if strings.HasPrefix(r.URL.Path, "/api/") {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			} else {
				http.Error(w, "401 unauthorized", http.StatusUnauthorized)
			}
			return
		}
		next(w, r)
	}
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	// 看板页面：需要登录
	mux.HandleFunc("/", a.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(a.page)
	}))
	mux.HandleFunc("/favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	// 健康检查不返回任何业务数据，留给外部心跳服务探活
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok\n"))
	})
	// 看板数据：需要登录
	mux.HandleFunc("/api/servers", a.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		writeJSON(w, http.StatusOK, a.store.Snapshot(time.Now().Unix()))
	}))
	// Agent 上报：使用独立的接入 Token
	mux.HandleFunc("/api/report", a.handleReport)
	return mux
}

func (a *app) handleReport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	token := strings.TrimSpace(r.Header.Get("X-Token"))
	if token == "" {
		if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
			token = strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
		}
	}
	if !secureEqual(token, a.cfg.Token) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var rep Report
	if err := json.NewDecoder(r.Body).Decode(&rep); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request: " + err.Error()})
		return
	}

	now := time.Now().Unix()
	alerts, err := a.store.ApplyReport(now, rep)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	for _, al := range alerts {
		logAlert(al)
	}
	a.disp.Enqueue(alerts...)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "server_time": now})
}

func runServer(args []string) error {
	fs := flag.NewFlagSet("server", flag.ContinueOnError)
	cfgPath := fs.String("config", "server.json", "配置文件路径（不存在时自动生成默认配置）")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, created, err := LoadOrCreateConfig(*cfgPath)
	if err != nil {
		return err
	}
	if created {
		log.Printf("已生成默认配置: %s", *cfgPath)
		log.Printf("Agent 接入 Token: %s", cfg.Token)
		log.Printf("看板登录账号: %s  密码: %s（HTTP Basic 认证；可在配置中修改 auth_user / auth_password 后重启）", cfg.AuthUser, cfg.AuthPassword)
	}

	dbPath := cfg.DBFile
	if !filepath.IsAbs(dbPath) {
		dbPath = filepath.Join(filepath.Dir(*cfgPath), dbPath)
	}
	store, err := NewStore(cfg, dbPath)
	if err != nil {
		return err
	}
	defer store.Close()

	client := &http.Client{Timeout: 10 * time.Second}
	notifiers, nerrs := BuildNotifiers(cfg.Notifiers, client)
	for _, e := range nerrs {
		log.Printf("[配置] 通知渠道无效: %v", e)
	}
	disp := NewDispatcher(notifiers)
	if len(notifiers) == 0 {
		log.Printf("提示: 尚未配置通知渠道（notifiers 为空），告警只记录在页面与日志中")
	}

	page, err := webFS.ReadFile("web/index.html")
	if err != nil {
		return fmt.Errorf("读取内嵌页面失败: %w", err)
	}
	a := &app{cfg: cfg, store: store, disp: disp, page: page}

	// 后台离线检测：每秒扫一遍，超过 offline_after 未上报即判定离线
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for range ticker.C {
			alerts := store.SweepOffline(time.Now().Unix())
			for _, al := range alerts {
				logAlert(al)
			}
			disp.Enqueue(alerts...)
		}
	}()

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           a.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("Minimon Dashboard 已启动: http://%s （SQLite: %s）", displayAddr(cfg.Listen), dbPath)
		log.Printf("访问控制: 看板与 /api/servers 需要 HTTP Basic 认证（用户 %s）| /api/report 使用接入 Token | /healthz 开放", cfg.AuthUser)
		log.Printf("参数: 离线判定 %ds | 连续 %d 次超阈值/检查失败告警 | 冷却 %ds | 回落 %.0f 个百分点恢复 | 通知渠道 %d 个",
			cfg.OfflineAfter, cfg.AlertAfter, cfg.Cooldown, cfg.Hysteresis, len(notifiers))
		err := srv.ListenAndServe()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	select {
	case err := <-errCh:
		return err
	case <-sigCh:
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		log.Printf("已停止")
		return nil
	}
}
