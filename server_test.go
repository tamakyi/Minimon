package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func newTestApp(t *testing.T) (*app, *Store) {
	t.Helper()
	cfg := testConfig()
	cfg.AuthUser = "admin"
	cfg.AuthPassword = "s3cret-pass"
	cfg.Token = "agent-token"
	st := newTestStore(t, cfg, filepath.Join(t.TempDir(), "state.db"))
	a := &app{cfg: cfg, store: st, disp: NewDispatcher(nil), page: []byte("<html>dashboard</html>")}
	return a, st
}

func doReq(h http.Handler, method, path, body string, setup func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if setup != nil {
		setup(req)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestDashboardRequiresBasicAuth(t *testing.T) {
	a, _ := newTestApp(t)
	h := a.routes()

	// 页面：无凭据 → 401 + Basic 挑战，且不泄露页面内容
	rec := doReq(h, http.MethodGet, "/", "", nil)
	if rec.Code != http.StatusUnauthorized || !strings.HasPrefix(rec.Header().Get("WWW-Authenticate"), "Basic ") {
		t.Fatalf("看板页面未认证应返回 401 + Basic 挑战: code=%d header=%q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}
	if strings.Contains(rec.Body.String(), "dashboard") {
		t.Fatalf("未认证响应不应泄露页面内容")
	}
	// 错误密码 → 401
	rec = doReq(h, http.MethodGet, "/", "", func(r *http.Request) { r.SetBasicAuth("admin", "wrong") })
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("错误密码应 401，实际 %d", rec.Code)
	}
	// 正确凭据 → 200 页面
	rec = doReq(h, http.MethodGet, "/", "", func(r *http.Request) { r.SetBasicAuth("admin", "s3cret-pass") })
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "dashboard") {
		t.Fatalf("正确凭据应返回页面: code=%d body=%q", rec.Code, rec.Body.String())
	}

	// /api/servers：无凭据 401 JSON；正确凭据 200
	rec = doReq(h, http.MethodGet, "/api/servers", "", nil)
	if rec.Code != http.StatusUnauthorized || !strings.HasPrefix(rec.Header().Get("WWW-Authenticate"), "Basic ") {
		t.Fatalf("未认证访问 /api/servers 应 401: code=%d", rec.Code)
	}
	if !strings.Contains(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("API 401 应返回 JSON，实际 Content-Type=%q", rec.Header().Get("Content-Type"))
	}
	if strings.Contains(rec.Body.String(), `"servers"`) {
		t.Fatalf("未认证的 API 响应不应包含数据")
	}
	rec = doReq(h, http.MethodGet, "/api/servers", "", func(r *http.Request) { r.SetBasicAuth("admin", "s3cret-pass") })
	if rec.Code != http.StatusOK {
		t.Fatalf("认证后访问 /api/servers 应 200，实际 %d", rec.Code)
	}
	var snap Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil || snap.Total != 0 || snap.Servers == nil {
		t.Fatalf("快照 JSON 不正确: err=%v body=%s", err, rec.Body.String())
	}

	// 未知路径也需要先认证
	rec = doReq(h, http.MethodGet, "/nope", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("未认证访问未知路径应 401，实际 %d", rec.Code)
	}

	// /healthz 无需认证
	rec = doReq(h, http.MethodGet, "/healthz", "", nil)
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "ok" {
		t.Fatalf("/healthz 应开放: code=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestReportUsesTokenNotBasicAuth(t *testing.T) {
	a, st := newTestApp(t)
	h := a.routes()
	body := `{"id":"agent-1","name":"agent-1","os":"linux/amd64","checks":[{"kind":"port","target":"127.0.0.1:6379","ok":true}],"cpu":10,"mem":20,"disk":30}`

	// 无 Token → 401
	rec := doReq(h, http.MethodPost, "/api/report", body, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 Token 上报应 401，实际 %d", rec.Code)
	}
	// 只有看板 Basic 凭据、没有 Token → 仍 401
	rec = doReq(h, http.MethodPost, "/api/report", body, func(r *http.Request) { r.SetBasicAuth("admin", "s3cret-pass") })
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("仅 Basic 凭据不应能上报，实际 %d", rec.Code)
	}
	// 正确 Token（Bearer）→ 200
	rec = doReq(h, http.MethodPost, "/api/report", body, func(r *http.Request) { r.Header.Set("Authorization", "Bearer agent-token") })
	if rec.Code != http.StatusOK {
		t.Fatalf("正确 Token 上报应 200，实际 %d: %s", rec.Code, rec.Body.String())
	}
	// 正确 Token（X-Token）→ 200
	rec = doReq(h, http.MethodPost, "/api/report", body, func(r *http.Request) { r.Header.Set("X-Token", "agent-token") })
	if rec.Code != http.StatusOK {
		t.Fatalf("X-Token 上报应 200，实际 %d", rec.Code)
	}
	snap := st.Snapshot(9999999999)
	if snap.Total != 1 || snap.Servers[0].ID != "agent-1" || len(snap.Servers[0].Checks) != 1 {
		t.Fatalf("上报后状态不正确: %+v", snap)
	}
	// 非法检查类型 → 400 且不写入
	bad := `{"id":"agent-2","checks":[{"kind":"http","target":"x","ok":true}]}`
	rec = doReq(h, http.MethodPost, "/api/report", bad, func(r *http.Request) { r.Header.Set("X-Token", "agent-token") })
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法检查类型应 400，实际 %d", rec.Code)
	}
	if got := st.Snapshot(9999999999).Total; got != 1 {
		t.Fatalf("非法上报不应新增服务器，当前 total=%d", got)
	}
}
