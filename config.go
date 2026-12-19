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

// NotifierConfig 一个通知渠道。url 用于 wecom/dingtalk/feishu/bark/generic，
// token+chat_id 用于 telegram。
type NotifierConfig struct {
	Type   string `json:"type"`
	URL    string `json:"url,omitempty"`
	Token  string `json:"token,omitempty"`
	ChatID string `json:"chat_id,omitempty"`
}

type Config struct {
	Listen       string           `json:"listen"`
	Token        string           `json:"token"`
	OfflineAfter int              `json:"offline_after"` // 超过多少秒未上报判定为离线
	AlertAfter   int              `json:"alert_after"`   // 连续多少次超过阈值才告警
	Cooldown     int              `json:"cooldown"`      // 持续超阈值时，重复提醒的最小间隔（秒）
	Hysteresis   float64          `json:"hysteresis"`    // 回落多少个百分点才算恢复
	HistoryLimit int              `json:"history_limit"` // 每台服务器保留的历史采样点数量
	StateFile    string           `json:"state_file"`
	Thresholds   Thresholds       `json:"thresholds"`
	Notifiers    []NotifierConfig `json:"notifiers"`
}

func DefaultConfig() *Config {
	return &Config{
		Listen:       ":8080",
		Token:        randomToken(),
		OfflineAfter: 30,
		AlertAfter:   3,
		Cooldown:     600,
		Hysteresis:   5,
		HistoryLimit: 60,
		StateFile:    "minimon-state.json",
		Thresholds:   Thresholds{CPU: 90, Mem: 90, Disk: 90},
		Notifiers:    []NotifierConfig{},
	}
}

func randomToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// 极端情况下 crypto/rand 不可用；仍然返回一个非空值
		return fmt.Sprintf("minimon-%d", os.Getpid())
	}
	return hex.EncodeToString(b)
}

func (c *Config) applyDefaults() {
	d := DefaultConfig()
	if strings.TrimSpace(c.Listen) == "" {
		c.Listen = d.Listen
	}
	if strings.TrimSpace(c.Token) == "" {
		c.Token = d.Token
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
	if strings.TrimSpace(c.StateFile) == "" {
		c.StateFile = d.StateFile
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

// LoadOrCreateConfig 读取配置；文件不存在时生成一份默认配置（含随机 Token）。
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
	needRewrite := strings.TrimSpace(cfg.Token) == ""
	cfg.applyDefaults()
	if needRewrite {
		if err := saveConfig(path, cfg); err != nil {
			return nil, false, err
		}
	}
	return cfg, false, nil
}
