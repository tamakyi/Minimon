package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadOrCreateConfig(t *testing.T) {
	dir := t.TempDir()

	// 首次运行：生成默认配置
	path := filepath.Join(dir, "server.json")
	cfg, created, err := LoadOrCreateConfig(path)
	if err != nil || !created {
		t.Fatalf("应新建配置: created=%v err=%v", created, err)
	}
	if len(cfg.Token) != 32 {
		t.Fatalf("随机 Token 应为 32 位十六进制，实际 %q", cfg.Token)
	}
	if cfg.Listen != ":8080" || cfg.OfflineAfter != 30 || cfg.AlertAfter != 3 || cfg.Cooldown != 600 || cfg.Hysteresis != 5 || cfg.HistoryLimit != 60 {
		t.Fatalf("默认值不正确: %+v", cfg)
	}
	if cfg.Thresholds.CPU != 90 || cfg.Thresholds.Mem != 90 || cfg.Thresholds.Disk != 90 {
		t.Fatalf("默认阈值不正确: %+v", cfg.Thresholds)
	}
	if cfg.AuthUser != "admin" || len(cfg.AuthPassword) != 16 || cfg.DBFile != "minimon.db" {
		t.Fatalf("默认认证/数据库配置不正确: user=%q pass=%q db=%q", cfg.AuthUser, cfg.AuthPassword, cfg.DBFile)
	}
	if cfg.Token == cfg.AuthPassword {
		t.Fatalf("接入 Token 与看板密码不应相同")
	}
	if _, err := os.Stat(path + ".tmp"); err == nil {
		t.Fatalf("不应残留临时文件")
	}

	// 再次加载：不是新建，Token 保持不变
	cfg2, created2, err := LoadOrCreateConfig(path)
	if err != nil || created2 {
		t.Fatalf("二次加载不应新建: created=%v err=%v", created2, err)
	}
	if cfg2.Token != cfg.Token {
		t.Fatalf("Token 不应变化: %q -> %q", cfg.Token, cfg2.Token)
	}

	// 手写的部分配置：显式值保留，缺省字段补默认值
	partial := filepath.Join(dir, "partial.json")
	if err := os.WriteFile(partial, []byte(`{"listen":":9000","offline_after":10,"thresholds":{"cpu":80}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg3, created3, err := LoadOrCreateConfig(partial)
	if err != nil || created3 {
		t.Fatalf("加载部分配置失败: created=%v err=%v", created3, err)
	}
	if cfg3.Listen != ":9000" || cfg3.OfflineAfter != 10 || cfg3.Thresholds.CPU != 80 {
		t.Fatalf("显式配置被覆盖: %+v", cfg3)
	}
	if cfg3.Token == "" || cfg3.AuthUser != "admin" || cfg3.AuthPassword == "" || cfg3.AlertAfter != 3 || cfg3.Cooldown != 600 || cfg3.Hysteresis != 5 || cfg3.HistoryLimit != 60 || cfg3.DBFile != "minimon.db" || cfg3.Thresholds.Disk != 0 {
		t.Fatalf("缺省字段未按预期补全: %+v", cfg3)
	}

	// 0.1.x 的旧配置（只有 state_file，没有 auth_* / db_file）：补全后写回文件
	legacy := filepath.Join(dir, "legacy.json")
	if err := os.WriteFile(legacy, []byte(`{"listen":":8081","token":"abc","state_file":"minimon-state.json"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg5, created5, err := LoadOrCreateConfig(legacy)
	if err != nil || created5 {
		t.Fatalf("加载旧配置失败: created=%v err=%v", created5, err)
	}
	if cfg5.Token != "abc" || cfg5.AuthUser != "admin" || cfg5.AuthPassword == "" || cfg5.DBFile != "minimon.db" {
		t.Fatalf("旧配置补全不正确: %+v", cfg5)
	}
	cfg5b, _, _ := LoadOrCreateConfig(legacy)
	if cfg5b.AuthPassword != cfg5.AuthPassword {
		t.Fatalf("补全的看板密码应写回文件并保持稳定")
	}
	ents, _ := os.ReadFile(legacy)
	if !strings.Contains(string(ents), `"auth_password"`) {
		t.Fatalf("旧配置应被重写并包含 auth_password 字段: %s", ents)
	}

	// 空 token 会被补全并写回文件
	noToken := filepath.Join(dir, "notoken.json")
	if err := os.WriteFile(noToken, []byte(`{"token":""}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg4, _, err := LoadOrCreateConfig(noToken)
	if err != nil || len(cfg4.Token) != 32 {
		t.Fatalf("空 Token 应被自动补全: %+v err=%v", cfg4, err)
	}
	reloaded, _, _ := LoadOrCreateConfig(noToken)
	if reloaded.Token != cfg4.Token {
		t.Fatalf("补全后的 Token 应写回文件")
	}
}

func TestParseInterval(t *testing.T) {
	cases := []struct {
		in   string
		want int64 // 秒
		bad  bool
	}{
		{"", 10, false},
		{"15s", 15, false},
		{"2m", 120, false},
		{"30", 30, false},
		{"abc", 0, true},
	}
	for _, c := range cases {
		d, err := parseInterval(c.in)
		if c.bad {
			if err == nil {
				t.Errorf("parseInterval(%q) 应报错", c.in)
			}
			continue
		}
		if err != nil || int64(d.Seconds()) != c.want {
			t.Errorf("parseInterval(%q) = %v, %v; want %ds", c.in, d, err, c.want)
		}
	}
}
