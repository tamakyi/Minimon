package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func testConfig() *Config {
	return &Config{
		Listen:       ":0",
		Token:        "test-token",
		OfflineAfter: 30,
		AlertAfter:   2,
		Cooldown:     60,
		Hysteresis:   5,
		HistoryLimit: 10,
		StateFile:    "state.json",
		Thresholds:   Thresholds{CPU: 90, Mem: 80, Disk: 85},
	}
}

func newTestStore(t *testing.T, cfg *Config, path string) *Store {
	t.Helper()
	st, err := NewStore(cfg, path)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	return st
}

func testReport(id string, cpu, mem, disk float64) Report {
	return Report{
		ID: id, Name: id, Hostname: id + ".local", OS: "linux/amd64", Cores: 2, Uptime: 100,
		Metrics: Metrics{CPU: cpu, Mem: mem, Disk: disk, Load1: 0.5, NetIn: 100, NetOut: 200},
	}
}

func TestOfflineAndRecoveryAlerts(t *testing.T) {
	cfg := testConfig()
	path := filepath.Join(t.TempDir(), "state.json")
	st := newTestStore(t, cfg, path)

	// 首次上报：正常上线，不产生通知
	if alerts, err := st.ApplyReport(1000, testReport("hk-1", 10, 20, 30)); err != nil || len(alerts) != 0 {
		t.Fatalf("首次上报不应产生告警: alerts=%v err=%v", alerts, err)
	}
	if alerts := st.SweepOffline(1030); len(alerts) != 0 {
		t.Fatalf("恰好 30s 不应判定离线: %v", alerts)
	}

	// 超过 30s 未上报：离线，只告警一次
	alerts := st.SweepOffline(1031)
	if len(alerts) != 1 || alerts[0].Kind != KindOffline || alerts[0].Level != LevelAlert {
		t.Fatalf("应产生一条离线告警: %+v", alerts)
	}
	if !strings.Contains(alerts[0].Message, "已离线") || !strings.Contains(alerts[0].Title, "hk-1") {
		t.Fatalf("离线文案不正确: %+v", alerts[0])
	}
	if again := st.SweepOffline(1100); len(again) != 0 {
		t.Fatalf("离线状态不应重复告警: %+v", again)
	}
	snap := st.Snapshot(1100)
	if snap.Online != 0 || snap.Total != 1 || snap.Servers[0].Online {
		t.Fatalf("快照状态应显示离线: %+v", snap)
	}

	// 恢复上报：上线通知
	alerts, err := st.ApplyReport(1120, testReport("hk-1", 5, 6, 7))
	if err != nil || len(alerts) != 1 || alerts[0].Kind != KindOnline || alerts[0].Level != LevelOK {
		t.Fatalf("应产生一条恢复上线通知: alerts=%+v err=%v", alerts, err)
	}
	if !strings.Contains(alerts[0].Message, "已恢复上线") || !strings.Contains(alerts[0].Message, "离线约 2 分") {
		t.Fatalf("恢复文案不正确: %s", alerts[0].Message)
	}
	if snap := st.Snapshot(1121); snap.Online != 1 || !snap.Servers[0].Online {
		t.Fatalf("快照应显示在线: %+v", snap)
	}
}

func TestThresholdAlertLifecycle(t *testing.T) {
	cfg := testConfig() // CPU 阈值 90，连续 2 次，滞回 5，冷却 60
	path := filepath.Join(t.TempDir(), "state.json")
	st := newTestStore(t, cfg, path)

	// 第 1 次超阈值：仅累计，不告警
	if a, _ := st.ApplyReport(2000, testReport("a", 95, 10, 10)); len(a) != 0 {
		t.Fatalf("单次超阈值不应告警: %+v", a)
	}
	// 第 2 次超阈值：触发
	a, _ := st.ApplyReport(2010, testReport("a", 95, 10, 10))
	if len(a) != 1 || a[0].Kind != KindCPU || a[0].Level != LevelAlert || !strings.Contains(a[0].Title, "CPU过高") {
		t.Fatalf("应触发 CPU 告警: %+v", a)
	}
	// 冷却期内继续超阈值：不重复
	if a, _ := st.ApplyReport(2020, testReport("a", 96, 10, 10)); len(a) != 0 {
		t.Fatalf("冷却期内不应重复告警: %+v", a)
	}
	// 落在滞回区间 [85,90)：不回退计数为 0，但也不恢复
	if a, _ := st.ApplyReport(2030, testReport("a", 88, 10, 10)); len(a) != 0 {
		t.Fatalf("滞回区间内不应恢复: %+v", a)
	}
	if !st.Snapshot(2030).Servers[0].Rules[KindCPU].Firing {
		t.Fatalf("滞回区间内仍应处于 firing")
	}
	// 低于 90-5=85：恢复
	a, _ = st.ApplyReport(2040, testReport("a", 80, 10, 10))
	if len(a) != 1 || a[0].Kind != KindCPU || a[0].Level != LevelOK {
		t.Fatalf("应产生 CPU 恢复通知: %+v", a)
	}
	if st.Snapshot(2040).Servers[0].Rules[KindCPU].Firing {
		t.Fatalf("恢复后 firing 应为 false")
	}
	if st.Snapshot(2040).Firing != 0 {
		t.Fatalf("快照活跃告警数应为 0")
	}
}

func TestCooldownRenotify(t *testing.T) {
	cfg := testConfig()
	st := newTestStore(t, cfg, filepath.Join(t.TempDir(), "state.json"))

	st.ApplyReport(2000, testReport("a", 95, 10, 10))
	if a, _ := st.ApplyReport(2010, testReport("a", 95, 10, 10)); len(a) != 1 {
		t.Fatalf("第 2 次应触发告警: %+v", a)
	}
	if a, _ := st.ApplyReport(2060, testReport("a", 95, 10, 10)); len(a) != 0 {
		t.Fatalf("冷却 50s 内不应重复提醒: %+v", a)
	}
	a, _ := st.ApplyReport(2075, testReport("a", 97, 10, 10))
	if len(a) != 1 || a[0].Kind != KindCPU || a[0].Level != LevelAlert || !strings.Contains(a[0].Title, "仍过高") {
		t.Fatalf("超过冷却期应再次提醒: %+v", a)
	}
}

func TestBreachesResetAfterNormalSample(t *testing.T) {
	cfg := testConfig()
	st := newTestStore(t, cfg, filepath.Join(t.TempDir(), "state.json"))

	st.ApplyReport(3000, testReport("a", 95, 10, 10)) // breach 1
	st.ApplyReport(3010, testReport("a", 50, 10, 10)) // 正常 → 计数清零
	if a, _ := st.ApplyReport(3020, testReport("a", 95, 10, 10)); len(a) != 0 {
		t.Fatalf("计数清零后单次超阈值不应告警: %+v", a)
	}
	if a, _ := st.ApplyReport(3030, testReport("a", 95, 10, 10)); len(a) != 1 {
		t.Fatalf("连续第 2 次超阈值应告警: %+v", a)
	}
}

func TestOfflineResetsFiringRules(t *testing.T) {
	cfg := testConfig()
	st := newTestStore(t, cfg, filepath.Join(t.TempDir(), "state.json"))

	st.ApplyReport(4000, testReport("a", 95, 10, 10))
	if a, _ := st.ApplyReport(4010, testReport("a", 95, 10, 10)); len(a) != 1 {
		t.Fatalf("应触发 CPU 告警: %+v", a)
	}
	alerts := st.SweepOffline(4041)
	if len(alerts) != 1 || alerts[0].Kind != KindOffline {
		t.Fatalf("应只产生离线告警（阈值告警被静默重置）: %+v", alerts)
	}
	srv := st.Snapshot(4041).Servers[0]
	if srv.Rules[KindCPU].Firing {
		t.Fatalf("离线后阈值规则应复位")
	}
	// 恢复后不产生额外的阈值恢复通知，只有上线通知
	alerts, _ = st.ApplyReport(4100, testReport("a", 10, 10, 10))
	if len(alerts) != 1 || alerts[0].Kind != KindOnline {
		t.Fatalf("恢复后应只有上线通知: %+v", alerts)
	}
}

func TestPersistenceAcrossRestart(t *testing.T) {
	cfg := testConfig()
	path := filepath.Join(t.TempDir(), "state.json")
	st := newTestStore(t, cfg, path)

	st.ApplyReport(1000, testReport("a", 50, 20, 30))
	st.ApplyReport(1010, testReport("a", 60, 20, 30))

	// 模拟服务重启：重新从文件加载
	st2 := newTestStore(t, cfg, path)
	snap := st2.Snapshot(1011)
	if snap.Total != 1 || snap.Online != 1 {
		t.Fatalf("重启后应恢复服务器状态: %+v", snap)
	}
	srv := snap.Servers[0]
	if srv.LastSeen != 1010 || len(srv.History) != 2 || srv.Latest.CPU != 60 || srv.Hostname != "a.local" {
		t.Fatalf("重启后字段不完整: %+v", srv)
	}

	// 重启后离线检测依然生效
	alerts := st2.SweepOffline(1041)
	if len(alerts) != 1 || alerts[0].Kind != KindOffline {
		t.Fatalf("重启后应能检测离线: %+v", alerts)
	}

	// 离线状态也被持久化：再次重启不会重复告警
	st3 := newTestStore(t, cfg, path)
	if a := st3.SweepOffline(1100); len(a) != 0 {
		t.Fatalf("不应重复离线告警: %+v", a)
	}
	if snap := st3.Snapshot(1100); snap.Online != 0 {
		t.Fatalf("重启后应保持离线状态: %+v", snap)
	}
}

func TestHistoryLimitAndEventsLimit(t *testing.T) {
	cfg := testConfig() // HistoryLimit 10
	st := newTestStore(t, cfg, filepath.Join(t.TempDir(), "state.json"))

	for i := 1; i <= 12; i++ {
		st.ApplyReport(int64(5000+i*10), testReport("a", float64(i), 10, 10))
	}
	srv := st.Snapshot(6000).Servers[0]
	if len(srv.History) != 10 {
		t.Fatalf("历史应裁剪到 10 条，实际 %d", len(srv.History))
	}
	if srv.History[len(srv.History)-1].CPU != 12 || srv.History[0].CPU != 3 {
		t.Fatalf("历史应保留最新的 10 条: %+v", srv.History)
	}
	if snap := st.Snapshot(6000); len(snap.Events) != 0 {
		t.Fatalf("无异常时不应有事件: %+v", snap.Events)
	}
}

func TestInvalidReportRejected(t *testing.T) {
	st := newTestStore(t, testConfig(), filepath.Join(t.TempDir(), "state.json"))
	if _, err := st.ApplyReport(1, testReport("   ", 1, 1, 1)); err == nil {
		t.Fatalf("空 id 应被拒绝")
	}
	if _, err := st.ApplyReport(1, testReport(strings.Repeat("x", 65), 1, 1, 1)); err == nil {
		t.Fatalf("超长 id 应被拒绝")
	}
}

func TestThresholdDisabledWhenZero(t *testing.T) {
	cfg := testConfig()
	cfg.Thresholds.CPU = 0
	st := newTestStore(t, cfg, filepath.Join(t.TempDir(), "state.json"))
	for i := 0; i < 5; i++ {
		if a, _ := st.ApplyReport(int64(7000+i*10), testReport("a", 100, 10, 10)); len(a) != 0 {
			t.Fatalf("阈值 <=0 时应关闭该项告警: %+v", a)
		}
	}
}

func TestHumanDuration(t *testing.T) {
	cases := map[int64]string{
		0:     "0 秒",
		59:    "59 秒",
		80:    "1 分 20 秒",
		3600:  "1 小时 0 分",
		90061: "1 天 1 小时",
		-5:    "0 秒",
	}
	for in, want := range cases {
		if got := humanDuration(in); got != want {
			t.Errorf("humanDuration(%d) = %q, want %q", in, got, want)
		}
	}
}
