package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

type capturedRequest struct {
	Path string
	Body map[string]any
}

func TestBuildAndSendNotifiers(t *testing.T) {
	var mu sync.Mutex
	var got []capturedRequest
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		got = append(got, capturedRequest{Path: r.URL.Path, Body: body})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errcode":0}`))
	}))
	defer ts.Close()

	notifiers, errs := BuildNotifiers([]NotifierConfig{
		{Type: "wecom", URL: ts.URL + "/wecom"},
		{Type: "dingtalk", URL: ts.URL + "/dingtalk"},
		{Type: "feishu", URL: ts.URL + "/feishu"},
		{Type: "webhook", URL: ts.URL + "/webhook"},
		{Type: "bark", URL: ts.URL + "/bark"},
		{Type: "unknown", URL: "http://example.invalid"},
		{Type: "telegram", Token: "only-token"},
		{Type: "wecom"},
	}, ts.Client())

	if len(notifiers) != 5 {
		t.Fatalf("应有 5 个有效渠道，实际 %d", len(notifiers))
	}
	if len(errs) != 3 {
		t.Fatalf("应有 3 条配置错误，实际 %d: %v", len(errs), errs)
	}

	alert := Alert{
		Event: Event{Time: 1000, Server: "hk-1", Kind: KindOffline, Level: LevelAlert, Message: "hk-1 已离线"},
		Title: "[Minimon] hk-1 已离线",
	}
	for _, n := range notifiers {
		if err := n.Send(context.Background(), alert); err != nil {
			t.Fatalf("%s 发送失败: %v", n.Name(), err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 5 {
		t.Fatalf("应收到 5 个请求，实际 %d", len(got))
	}
	byPath := map[string]map[string]any{}
	for _, g := range got {
		byPath[g.Path] = g.Body
	}

	// 企业微信 & 钉钉: msgtype=text
	wecom := byPath["/wecom"]
	if wecom == nil || wecom["msgtype"] != "text" {
		t.Fatalf("企业微信报文不正确: %v", wecom)
	}
	if c := wecom["text"].(map[string]any)["content"].(string); !strings.Contains(c, alert.Title) || !strings.Contains(c, alert.Message) {
		t.Fatalf("企业微信内容缺少标题或正文: %q", c)
	}
	if d := byPath["/dingtalk"]; d == nil || d["msgtype"] != "text" || d["text"].(map[string]any)["content"] == "" {
		t.Fatalf("钉钉报文不正确: %v", d)
	}
	// 飞书: msg_type=text, content.text
	feishu := byPath["/feishu"]
	if feishu == nil || feishu["msg_type"] != "text" || !strings.Contains(feishu["content"].(map[string]any)["text"].(string), alert.Message) {
		t.Fatalf("飞书报文不正确: %v", feishu)
	}
	// 通用 Webhook: 结构化 Alert
	wh := byPath["/webhook"]
	if wh == nil || wh["title"] != alert.Title || wh["kind"] != KindOffline || wh["level"] != LevelAlert || wh["server"] != "hk-1" {
		t.Fatalf("Webhook 报文不正确: %v", wh)
	}
	// Bark
	bark := byPath["/bark"]
	if bark == nil || bark["title"] != alert.Title || bark["body"] != alert.Message || bark["group"] != "minimon" {
		t.Fatalf("Bark 报文不正确: %v", bark)
	}
}

func TestNotifierReturnsErrorOnNon2xx(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer ts.Close()

	notifiers, errs := BuildNotifiers([]NotifierConfig{{Type: "wecom", URL: ts.URL}}, ts.Client())
	if len(errs) != 0 || len(notifiers) != 1 {
		t.Fatalf("构建失败: %v", errs)
	}
	alert := Alert{Event: Event{Kind: KindOffline, Level: LevelAlert, Message: "x"}, Title: "t"}
	if err := notifiers[0].Send(context.Background(), alert); err == nil {
		t.Fatalf("HTTP 500 应返回错误")
	}
}

func TestMeowNotifier(t *testing.T) {
	var mu sync.Mutex
	var gotPath string
	var gotBody map[string]any
	bizFail := false
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		gotPath = r.URL.EscapedPath()
		gotBody = body
		fail := bizFail
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if fail {
			// 文档示例：HTTP 200 但业务码 413
			_, _ = w.Write([]byte(`{"status":413,"data":false,"msg":"通知内容过长，请缩短标题、正文或选项文案后重试"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":200,"data":true,"msg":"发送成功"}`))
	}))
	defer ts.Close()

	// 域名带结尾斜杠、中文带空格的昵称
	notifiers, errs := BuildNotifiers([]NotifierConfig{
		{Type: "meow", Domain: ts.URL + "/", UserID: "喵呜 用户"},
	}, ts.Client())
	if len(errs) != 0 || len(notifiers) != 1 {
		t.Fatalf("构建 MeoW 渠道失败: notifiers=%d errs=%v", len(notifiers), errs)
	}
	alert := Alert{
		Event: Event{Time: 1000, Server: "hk-1", Kind: KindOffline, Level: LevelAlert, Message: "hk-1 已离线，最后上报于 2026-12-19 16:25:33。"},
		Title: "[Minimon] hk-1 已离线",
	}
	if err := notifiers[0].Send(context.Background(), alert); err != nil {
		t.Fatalf("MeoW 发送失败: %v", err)
	}

	mu.Lock()
	if gotPath != "/"+url.PathEscape("喵呜 用户") {
		mu.Unlock()
		t.Fatalf("MeoW 请求路径不正确: %q", gotPath)
	}
	if gotBody["title"] != alert.Title || gotBody["msg"] != alert.Message || gotBody["category"] != "服务器告警" {
		mu.Unlock()
		t.Fatalf("MeoW 请求体不正确: %v", gotBody)
	}
	mu.Unlock()

	// 业务错误（HTTP 200 但 status!=200 / data=false）应视为发送失败
	mu.Lock()
	bizFail = true
	mu.Unlock()
	err := notifiers[0].Send(context.Background(), alert)
	if err == nil || !strings.Contains(err.Error(), "413") || !strings.Contains(err.Error(), "通知内容过长") {
		t.Fatalf("MeoW 业务错误应返回错误，实际: %v", err)
	}

	// 自定义分类与域名规范化（不带协议时自动补 https://）
	notifiers2, errs2 := BuildNotifiers([]NotifierConfig{
		{Type: "meow", Domain: "api.example.com", UserID: "bob", Category: "告警通知"},
		{Type: "meow", URL: "https://mirror.example.com/", UserID: "alice"}, // domain 为空时兼容 url 字段
	}, ts.Client())
	if len(errs2) != 0 || len(notifiers2) != 2 {
		t.Fatalf("构建自定义 MeoW 渠道失败: notifiers=%d errs=%v", len(notifiers2), errs2)
	}
	mn := notifiers2[0].(*meowNotifier)
	if mn.endpoint != "https://api.example.com/bob" || mn.category != "告警通知" {
		t.Fatalf("域名规范化/分类不正确: endpoint=%q category=%q", mn.endpoint, mn.category)
	}
	mn2 := notifiers2[1].(*meowNotifier)
	if mn2.endpoint != "https://mirror.example.com/alice" || mn2.category != "服务器告警" {
		t.Fatalf("url 别名/默认分类不正确: endpoint=%q category=%q", mn2.endpoint, mn2.category)
	}
}

func TestMeowConfigValidation(t *testing.T) {
	_, errs := BuildNotifiers([]NotifierConfig{
		{Type: "meow", UserID: "bob"},                                      // 缺 domain
		{Type: "meow", Domain: "https://api.chuckfang.com"},                // 缺 user_id
		{Type: "meow", Domain: "https://api.chuckfang.com", UserID: "a/b"}, // 昵称含斜杠
		{Type: "meow", Domain: "https://api.chuckfang.com", UserID: "bob", Category: "这是一个超过十个字的分类名称"}, // 分类超长
		{Type: "meow", Domain: "https://api.chuckfang.com", UserID: "bob"},                             // 合法
	}, nil)
	if len(errs) != 4 {
		t.Fatalf("应有 4 条配置错误，实际 %d: %v", len(errs), errs)
	}
}
