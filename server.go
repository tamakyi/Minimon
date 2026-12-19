package main

import (
	"context"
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
	}

	statePath := cfg.StateFile
	if !filepath.IsAbs(statePath) {
		statePath = filepath.Join(filepath.Dir(*cfgPath), statePath)
	}
	store, err := NewStore(cfg, statePath)
	if err != nil {
		return err
	}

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

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(page)
	})
	mux.HandleFunc("/favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/api/servers", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		writeJSON(w, http.StatusOK, store.Snapshot(time.Now().Unix()))
	})
	mux.HandleFunc("/api/report", func(w http.ResponseWriter, r *http.Request) {
		handleReport(cfg, store, disp, w, r)
	})

	// 后台离线检测：每秒扫一遍，超过 offline_after 未上报即判定离线
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for range ticker.C {
			alerts := store.SweepOffline(time.Now().Unix())
			for _, a := range alerts {
				logAlert(a)
			}
			disp.Enqueue(alerts...)
		}
	}()

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("Minimon Dashboard 已启动: http://%s", displayAddr(cfg.Listen))
		log.Printf("参数: 离线判定 %ds | 连续 %d 次超阈值告警 | 冷却 %ds | 回落 %.0f 个百分点恢复 | 通知渠道 %d 个",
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

func handleReport(cfg *Config, store *Store, disp *Dispatcher, w http.ResponseWriter, r *http.Request) {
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
	if subtle.ConstantTimeCompare([]byte(token), []byte(cfg.Token)) != 1 {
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
	alerts, err := store.ApplyReport(now, rep)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	for _, a := range alerts {
		logAlert(a)
	}
	disp.Enqueue(alerts...)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "server_time": now})
}
