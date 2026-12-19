package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
