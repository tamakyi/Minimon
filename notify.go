package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Notifier 是一个通知渠道。Send 返回 nil 表示渠道已接收。
type Notifier interface {
	Name() string
	Send(ctx context.Context, a Alert) error
}

func alertText(a Alert) string {
	return a.Title + "\n" + a.Message
}

func postJSON(ctx context.Context, client *http.Client, url string, payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("User-Agent", "minimon/"+version)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// textNotifier 适用于“把一段文本 POST 到 webhook URL”的渠道：企业微信、钉钉、飞书。
type textNotifier struct {
	name    string
	url     string
	client  *http.Client
	payload func(a Alert) any
}

func (n *textNotifier) Name() string { return n.name }

func (n *textNotifier) Send(ctx context.Context, a Alert) error {
	return postJSON(ctx, n.client, n.url, n.payload(a))
}

// webhookNotifier 发送结构化 JSON，方便对接自建服务或自动化流程。
type webhookNotifier struct {
	url    string
	client *http.Client
}

func (n *webhookNotifier) Name() string { return "webhook" }

func (n *webhookNotifier) Send(ctx context.Context, a Alert) error {
	return postJSON(ctx, n.client, n.url, a)
}

type barkNotifier struct {
	url    string
	client *http.Client
}

func (n *barkNotifier) Name() string { return "bark" }

func (n *barkNotifier) Send(ctx context.Context, a Alert) error {
	return postJSON(ctx, n.client, n.url, map[string]any{
		"title": a.Title,
		"body":  a.Message,
		"group": "minimon",
	})
}

type telegramNotifier struct {
	token  string
	chatID string
	client *http.Client
}

func (n *telegramNotifier) Name() string { return "telegram" }

func (n *telegramNotifier) Send(ctx context.Context, a Alert) error {
	url := fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", n.token)
	return postJSON(ctx, n.client, url, map[string]any{
		"chat_id":                  n.chatID,
		"text":                     alertText(a),
		"disable_web_page_preview": true,
	})
}

// meowNotifier 对接 MeoW 消息推送 API（https://www.chuckfang.com/MeoW/api_doc.html）：
// POST {domain}/{昵称}，JSON 正文 {title, msg, category}，响应 {status, data, msg}。
// 域名与用户昵称（user_id）均来自配置，因此可指向官方服务或自建/镜像地址。
type meowNotifier struct {
	endpoint string
	category string
	client   *http.Client
}

func (n *meowNotifier) Name() string { return "meow" }

func (n *meowNotifier) Send(ctx context.Context, a Alert) error {
	payload := map[string]any{"title": a.Title, "msg": a.Message}
	if n.category != "" {
		payload["category"] = n.category
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.endpoint, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("User-Agent", "minimon/"+version)
	resp, err := n.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	// MeoW 的业务结果在 JSON 里：HTTP 200 也可能是业务错误（如 413/429）
	var result struct {
		Status int    `json:"status"`
		Data   bool   `json:"data"`
		Msg    string `json:"msg"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return fmt.Errorf("解析 MeoW 响应失败: %w（原始响应: %s）", err, strings.TrimSpace(string(body)))
	}
	if result.Status != 200 || !result.Data {
		return fmt.Errorf("MeoW 业务错误 status=%d: %s", result.Status, result.Msg)
	}
	return nil
}

func newMeowNotifier(domain, userID, category string, client *http.Client) (*meowNotifier, error) {
	domain = strings.TrimSpace(domain)
	userID = strings.TrimSpace(userID)
	category = strings.TrimSpace(category)
	if domain == "" || userID == "" {
		return nil, errors.New("meow 需要配置 domain 与 user_id")
	}
	if strings.Contains(userID, "/") {
		return nil, errors.New("meow 的 user_id（昵称）不能包含 /")
	}
	lower := strings.ToLower(domain)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		domain = "https://" + domain
	}
	if category == "" {
		category = "服务器告警"
	}
	if len([]rune(category)) > 10 {
		return nil, errors.New("meow 的 category 最多 10 个字")
	}
	return &meowNotifier{
		endpoint: strings.TrimRight(domain, "/") + "/" + url.PathEscape(userID),
		category: category,
		client:   client,
	}, nil
}

// BuildNotifiers 根据配置构建通知渠道；单条配置有误时记录错误并跳过，不影响其余渠道。
func BuildNotifiers(cfgs []NotifierConfig, client *http.Client) ([]Notifier, []error) {
	var out []Notifier
	var errs []error
	for i, c := range cfgs {
		t := strings.ToLower(strings.TrimSpace(c.Type))
		u := strings.TrimSpace(c.URL)
		switch t {
		case "wecom":
			if u == "" {
				errs = append(errs, fmt.Errorf("notifiers[%d] wecom 缺少 url", i))
				continue
			}
			out = append(out, &textNotifier{name: "wecom", url: u, client: client, payload: func(a Alert) any {
				return map[string]any{"msgtype": "text", "text": map[string]string{"content": alertText(a)}}
			}})
		case "dingtalk":
			if u == "" {
				errs = append(errs, fmt.Errorf("notifiers[%d] dingtalk 缺少 url", i))
				continue
			}
			out = append(out, &textNotifier{name: "dingtalk", url: u, client: client, payload: func(a Alert) any {
				return map[string]any{"msgtype": "text", "text": map[string]string{"content": alertText(a)}}
			}})
		case "feishu":
			if u == "" {
				errs = append(errs, fmt.Errorf("notifiers[%d] feishu 缺少 url", i))
				continue
			}
			out = append(out, &textNotifier{name: "feishu", url: u, client: client, payload: func(a Alert) any {
				return map[string]any{"msg_type": "text", "content": map[string]string{"text": alertText(a)}}
			}})
		case "meow":
			domain := strings.TrimSpace(c.Domain)
			if domain == "" {
				domain = strings.TrimSpace(c.URL)
			}
			n, err := newMeowNotifier(domain, c.UserID, c.Category, client)
			if err != nil {
				errs = append(errs, fmt.Errorf("notifiers[%d] %v", i, err))
				continue
			}
			out = append(out, n)
		case "webhook", "generic":
			if u == "" {
				errs = append(errs, fmt.Errorf("notifiers[%d] webhook 缺少 url", i))
				continue
			}
			out = append(out, &webhookNotifier{url: u, client: client})
		case "bark":
			if u == "" {
				errs = append(errs, fmt.Errorf("notifiers[%d] bark 缺少 url", i))
				continue
			}
			out = append(out, &barkNotifier{url: u, client: client})
		case "telegram":
			if strings.TrimSpace(c.Token) == "" || strings.TrimSpace(c.ChatID) == "" {
				errs = append(errs, fmt.Errorf("notifiers[%d] telegram 缺少 token 或 chat_id", i))
				continue
			}
			out = append(out, &telegramNotifier{token: strings.TrimSpace(c.Token), chatID: strings.TrimSpace(c.ChatID), client: client})
		case "":
			errs = append(errs, fmt.Errorf("notifiers[%d] 缺少 type", i))
		default:
			errs = append(errs, fmt.Errorf("notifiers[%d] 不支持的 type %q", i, c.Type))
		}
	}
	return out, errs
}

// Dispatcher 用单个 worker 顺序发送通知，保证“离线/恢复”等消息不乱序。
type Dispatcher struct {
	queue     chan Alert
	notifiers []Notifier
}

func NewDispatcher(notifiers []Notifier) *Dispatcher {
	d := &Dispatcher{queue: make(chan Alert, 256), notifiers: notifiers}
	go d.loop()
	return d
}

func (d *Dispatcher) loop() {
	for a := range d.queue {
		for _, n := range d.notifiers {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err := n.Send(ctx, a)
			cancel()
			if err != nil {
				log.Printf("[通知] %s 发送失败: %v（%s）", n.Name(), err, a.Title)
			} else {
				log.Printf("[通知] %s 已发送: %s", n.Name(), a.Title)
			}
		}
	}
}

func (d *Dispatcher) Enqueue(alerts ...Alert) {
	for _, a := range alerts {
		select {
		case d.queue <- a:
		default:
			log.Printf("[通知] 队列已满，丢弃: %s", a.Title)
		}
	}
}
