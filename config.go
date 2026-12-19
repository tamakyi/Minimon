package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Thresholds 按百分比设置告警阈值，<=0 表示关闭该项告警。
type Thresholds struct {
	CPU  float64 `json:"cpu"`
	Mem  float64 `json:"mem"`
	Disk float64 `json:"disk"`
}

// NotifierConfig 一个通知渠道。
//   - url：wecom / dingtalk / feishu / bark / webhook
//   - token + chat_id：telegram
//   - domain + user_id（+ category）：meow（MeoW 推送，域名与用户昵称均可自行配置）
type NotifierConfig struct {
	Type     string `json:"type"`
	URL      string `json:"url,omitempty"`
	Token    string `json:"token,omitempty"`
	ChatID   string `json:"chat_id,omitempty"`
	Domain   string `json:"domain,omitempty"`   // meow: 推送域名，默认 https://api.chuckfang.com
	UserID   string `json:"user_id,omitempty"`  // meow: 用户昵称（即推送 URL 路径中的 {昵称}）
	Category string `json:"category,omitempty"` // meow: 通知分类，默认“服务器告警”，最长 10 个字
}

type Config struct {
	Listen       string           `json:"listen"`
	Token        string           `json:"token"`         // Agent 上报凭据
	AuthUser     string           `json:"auth_user"`     // 看板与 /api/servers 的登录用户名
	AuthPassword string           `json:"auth_password"` // 看板与 /api/servers 的登录密码
	OfflineAfter int              `json:"offline_after"` // 超过多少秒未上报判定为离线
	AlertAfter   int              `json:"alert_after"`   // 连续多少次超过阈值/检查失败才告警
	Cooldown     int              `json:"cooldown"`      // 持续异常时，重复提醒的最小间隔（秒）
	Hysteresis   float64          `json:"hysteresis"`    // 回落多少个百分点才算恢复
	HistoryLimit int              `json:"history_limit"` // 每台服务器保留的历史采样点数量
	DBFile       string           `json:"db_file"`       // SQLite 数据库文件
	Thresholds   Thresholds       `json:"thresholds"`
	Notifiers    []NotifierConfig `json:"notifiers"`
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		// 极端情况下 crypto/rand 不可用；仍然返回一个非空值
		return fmt.Sprintf("minimon-%d", os.Getpid())
	}
	return hex.EncodeToString(b)
}

func randomToken() string    { return randomHex(16) }
func randomPassword() string { return randomHex(8) }

func DefaultConfig() *Config {
	return &Config{
		Listen:       ":8080",
		Token:        randomToken(),
		AuthUser:     "admin",
		AuthPassword: randomPassword(),
		OfflineAfter: 30,
		AlertAfter:   3,
		Cooldown:     600,
		Hysteresis:   5,
		HistoryLimit: 60,
		DBFile:       "minimon.db",
		Thresholds:   Thresholds{CPU: 90, Mem: 90, Disk: 90},
		Notifiers:    []NotifierConfig{},
	}
}

func (c *Config) applyDefaults() {
	d := DefaultConfig()
	if strings.TrimSpace(c.Listen) == "" {
		c.Listen = d.Listen
	}
	if strings.TrimSpace(c.Token) == "" {
		c.Token = d.Token
	}
	if strings.TrimSpace(c.AuthUser) == "" {
		c.AuthUser = d.AuthUser
	}
	if strings.TrimSpace(c.AuthPassword) == "" {
		c.AuthPassword = d.AuthPassword
	}
	if c.OfflineAfter <= 0 {
		c.OfflineAfter = d.OfflineAfter
	}
	if c.AlertAfter <= 0 {
		c.AlertAfter = d.AlertAfter
	}
	if c.Cooldown <= 0 {
		c.Cooldown = d.Cooldown
	}
	if c.Hysteresis <= 0 {
		c.Hysteresis = d.Hysteresis
	}
	if c.HistoryLimit <= 0 {
		c.HistoryLimit = d.HistoryLimit
	}
	if strings.TrimSpace(c.DBFile) == "" {
		c.DBFile = d.DBFile
	}
}

func saveConfig(path string, cfg *Config) error {
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return os.WriteFile(path, b, 0o600)
}

// LoadOrCreateConfig 读取配置；文件不存在时生成一份默认配置（含随机 Token 与随机看板密码）。
// 旧配置缺少看板账号/密码/数据库路径时，会把补全后的字段写回文件。
// created 为 true 表示本次新生成了配置文件。
func LoadOrCreateConfig(path string) (cfg *Config, created bool, err error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		cfg = DefaultConfig()
		if err := saveConfig(path, cfg); err != nil {
			return nil, false, fmt.Errorf("写入默认配置失败: %w", err)
		}
		return cfg, true, nil
	}
	if err != nil {
		return nil, false, err
	}

	cfg = &Config{}
	if err := json.Unmarshal(b, cfg); err != nil {
		return nil, false, fmt.Errorf("解析配置文件 %s 失败: %w", path, err)
	}
	needRewrite := strings.TrimSpace(cfg.Token) == "" ||
		strings.TrimSpace(cfg.AuthUser) == "" ||
		strings.TrimSpace(cfg.AuthPassword) == ""
	cfg.applyDefaults()
	if needRewrite {
		if err := saveConfig(path, cfg); err != nil {
			return nil, false, err
		}
	}
	return cfg, false, nil
}
