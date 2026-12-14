package main

// 流量统计的单元测试与接口级测试。
//
// 覆盖点（与 docs/07-traffic-stats.md 的验收清单一一对应）：
//   · 累加：多次上报增量会累加；同一天的第二次上报不会覆盖第一次
//   · 保留：超过 7 天的明细文件在启动/定时清理时被删除，内存里也不留
//   · 不清洗：累计总量（totals）跨天、跨清理都保留，删账号也不动
//   · 越界：日期超出窗口 400 stale_date；非法 date 格式 400
//   · 权限：普通账号只能写自己的统计；非管理员访问 /admin/traffic 403
//   · 访问目标：域名归一化 + 常见域名可读名 + IP 保留原样

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testDay(offset int) string {
	return time.Now().AddDate(0, 0, offset).Format(trafficDateLayout)
}

func TestTrafficReportAccumulates(t *testing.T) {
	e := newTestEnv(t)
	ids := e.seedNodes(2)
	e.mustUser("alice", "secret1", "user")
	tok := e.login("alice", "secret1")

	body := map[string]any{
		"date":  testDay(0),
		"items": []map[string]any{{"node": ids[0], "up": 100, "down": 1000}},
		"hosts": []map[string]any{{"host": "www.baidu.com", "count": 2}},
	}
	if code, res := e.call(http.MethodPost, "/api/v1/traffic/report", tok, body); code != http.StatusOK {
		t.Fatalf("首次上报 = %d %v", code, res)
	}
	// 第二次只报增量，且只带 node id、不带名字（服务端应从节点池补名）
	body = map[string]any{
		"date":  testDay(0),
		"items": []map[string]any{{"node": ids[0], "up": 50, "down": 500}, {"node": ids[1], "up": 7, "down": 8}},
		"hosts": []map[string]any{{"host": "www.baidu.com", "count": 3}, {"host": "api.github.com:443", "count": 1}},
	}
	if code, res := e.call(http.MethodPost, "/api/v1/traffic/report", tok, body); code != http.StatusOK {
		t.Fatalf("二次上报 = %d %v", code, res)
	}

	e.mustUser("root", "secret1", "admin")
	admin := e.login("root", "secret1")

	code, view := e.call(http.MethodGet, "/api/v1/admin/traffic?date="+testDay(0), admin, nil)
	if code != http.StatusOK {
		t.Fatalf("查询流量 = %d %v", code, view)
	}
	if up := view["day_up"].(float64); up != 157 {
		t.Fatalf("当天上行应为 157，实际 %v", up)
	}
	if down := view["day_down"].(float64); down != 1508 {
		t.Fatalf("当天下行应为 1508，实际 %v", down)
	}
	rows, _ := view["rows"].([]any)
	if len(rows) != 2 {
		t.Fatalf("应有 2 行（账号×节点），实际 %d：%v", len(rows), rows)
	}
	first := rows[0].(map[string]any) // 按 user 升序、down 降序 → 第一个是下行 1500 的节点
	if first["down"].(float64) != 1500 || first["up"].(float64) != 150 {
		t.Fatalf("第一行应是 150↑/1500↓，实际 %v", first)
	}
	if name, _ := first["node_name"].(string); name != "节点1" {
		t.Fatalf("客户端没报名字时应从节点池补名，实际 %q", name)
	}
	if first["total_down"].(float64) != 1500 {
		t.Fatalf("累计下行应等于当天累计 1500，实际 %v", first["total_down"])
	}

	// 访问目标：baidu 两次上报累加 5 次；github 去掉端口后记录
	hosts, _ := view["hosts"].([]any)
	if len(hosts) != 1 {
		t.Fatalf("应只有 1 个账号的目标汇总：%v", hosts)
	}
	hv := hosts[0].(map[string]any)
	labels, _ := hv["hosts"].([]any)
	if len(labels) != 2 {
		t.Fatalf("应有 2 个目标，实际 %v", labels)
	}
	top := labels[0].(map[string]any)
	if top["host"] != "www.baidu.com" || top["label"] != "百度" || top["count"].(float64) != 5 {
		t.Fatalf("百度应排第一且可读名为「百度」：%v", top)
	}
	second := labels[1].(map[string]any)
	if second["host"] != "api.github.com" || second["label"] != "GitHub" || second["kind"] != "domain" {
		t.Fatalf("github 目标不对：%v", second)
	}
}

// 明细只保留最近 7 天：过期的文件要被删掉，累计总量要留着。
func TestTrafficRetentionKeepsTotals(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenTrafficStore(dir, trafficDefaultRetention)
	if err != nil {
		t.Fatalf("OpenTrafficStore: %v", err)
	}

	now := time.Now()
	// 直接造 9 天的数据（含今天往前 8 天），并强行写进内存 + 刷盘
	for i := 0; i < 9; i++ {
		date := now.AddDate(0, 0, -i).Format(trafficDateLayout)
		day := newTrafficDay(date)
		day.rows[trafficRowKey("alice", "n1")] = &trafficRow{User: "alice", Node: "n1", Name: "节点1", Up: 1, Down: int64(i + 1)}
		store.mu.Lock()
		store.days[date] = day
		store.dirtyDays[date] = true
		store.totalsDirty = true
		store.totals[trafficRowKey("alice", "n1")] = &trafficTotal{
			User: "alice", Node: "n1", Name: "节点1", Up: 9, Down: 45,
			FirstAt: now.UnixMilli(), LastAt: now.UnixMilli(),
		}
		store.mu.Unlock()
	}
	store.Flush()

	// 9 个文件都在
	files, _ := filepath.Glob(filepath.Join(dir, "traffic", "day-*.json"))
	if len(files) != 9 {
		t.Fatalf("写入后应有 9 个明细文件，实际 %d", len(files))
	}

	removed := store.Cleanup(now)
	if removed != 2 {
		t.Fatalf("超出 7 天的应有 2 天被清理，实际 %d", removed)
	}
	files, _ = filepath.Glob(filepath.Join(dir, "traffic", "day-*.json"))
	if len(files) != 7 {
		t.Fatalf("清理后应剩 7 个明细文件，实际 %d", len(files))
	}
	for _, f := range files {
		base := filepath.Base(f)
		date := base[len("day-") : len(base)-len(".json")]
		off, _ := dayOffset(date, now)
		if off < -(trafficDefaultRetention - 1) {
			t.Fatalf("不该留下过期文件 %s（偏移 %d）", base, off)
		}
	}

	// 累计总和不清洗：重新打开后依然在
	reopened, err := OpenTrafficStore(dir, trafficDefaultRetention)
	if err != nil {
		t.Fatalf("重新打开：%v", err)
	}
	if _, ok := reopened.totals[trafficRowKey("alice", "n1")]; !ok {
		t.Fatal("累计总量被清掉了：它应该永久保留")
	}
	view := reopened.Snapshot("", now)
	if view.TotalDown != 45 {
		t.Fatalf("累计下行应为 45（9 天总和），实际 %v", view.TotalDown)
	}
	if len(view.Dates) != trafficDefaultRetention {
		t.Fatalf("可选日期应有 %d 个，实际 %d", trafficDefaultRetention, len(view.Dates))
	}
	// 今天的明细还在（i=0 那天没被清）
	if view.DayDown != 1 {
		t.Fatalf("今天的下行应为 1，实际 %v", view.DayDown)
	}
}

// 数据要能在重启后读回来（明细 + 累计）。
func TestBatchRetryAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	date := testDay(-1)
	open := func() *TrafficStore {
		s, err := OpenTrafficStore(dir, trafficDefaultRetention)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	send := func(user, key string) {
		n, err := s.reportBatch(user, date, []TrafficItem{{Node: "n", Up: 10}}, []HostItem{{Host: "example.org", Count: 1}}, key)
		if err != nil || n != 1 {
			t.Fatalf("report: %d %v", n, err)
		}
	}
	send("a", "first")
	send("a", "first")
	s.Flush()
	s = open()
	send("a", "first")
	send("b", "first")
	send("a", "second")
	v := s.Snapshot(date, time.Now())
	if v.DayUp != 30 || v.TotalUp != 30 || s.days[date].hosts["a"].Hosts["example.org"] != 2 {
		t.Fatalf("bad totals: %+v", v)
	}
}

func TestTrafficPersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenTrafficStore(dir, trafficDefaultRetention)
	if err != nil {
		t.Fatalf("OpenTrafficStore: %v", err)
	}
	date := testDay(0)
	if _, err := store.Report("alice", date, []TrafficItem{{Node: "n1", Name: "香港", Up: 10, Down: 20}}, []HostItem{{Host: "bilibili.com", Count: 4}}); err != nil {
		t.Fatalf("Report: %v", err)
	}
	store.Flush()

	again, err := OpenTrafficStore(dir, trafficDefaultRetention)
	if err != nil {
		t.Fatalf("重新打开：%v", err)
	}
	view := again.Snapshot(date, time.Now())
	if view.DayUp != 10 || view.DayDown != 20 {
		t.Fatalf("重启后明细不对：up=%d down=%d", view.DayUp, view.DayDown)
	}
	if len(view.Hosts) != 1 || len(view.Hosts[0].Hosts) != 1 {
		t.Fatalf("重启后访问目标不对：%+v", view.Hosts)
	}
	if view.Hosts[0].Hosts[0].Label != "哔哩哔哩" {
		t.Fatalf("域名可读名丢了：%+v", view.Hosts[0].Hosts[0])
	}
}

// 越界日期要拒绝，而且不能偷偷写进别的日子。
func TestTrafficRejectsStaleDate(t *testing.T) {
	e := newTestEnv(t)
	e.mustUser("alice", "secret1", "user")
	tok := e.login("alice", "secret1")

	body := map[string]any{"date": testDay(-30), "items": []map[string]any{{"node": "n1", "up": 1, "down": 1}}}
	code, res := e.call(http.MethodPost, "/api/v1/traffic/report", tok, body)
	if code != http.StatusBadRequest {
		t.Fatalf("过期日期应 400，实际 %d %v", code, res)
	}
	if id := res["error"].(map[string]any)["code"]; id != "stale_date" {
		t.Fatalf("错误码应为 stale_date，实际 %v", id)
	}

	// 明天可以（客户端时区比服务器早）
	body = map[string]any{"date": testDay(1), "items": []map[string]any{{"node": "n1", "up": 1, "down": 1}}}
	if code, res := e.call(http.MethodPost, "/api/v1/traffic/report", tok, body); code != http.StatusOK {
		t.Fatalf("明天的上报应接受，实际 %d %v", code, res)
	}

	// 非法格式
	body = map[string]any{"date": "2026/12/13", "items": []map[string]any{{"node": "n1", "up": 1, "down": 1}}}
	if code, _ := e.call(http.MethodPost, "/api/v1/traffic/report", tok, body); code != http.StatusBadRequest {
		t.Fatalf("非法 date 应 400，实际 %d", code)
	}
}

// 普通账号只能写自己的统计；管理端查询只有管理员能开。
func TestReportHeaderAndLegacyClients(t *testing.T) {
	e := newTestEnv(t)
	e.mustUser("alice", "secret1", "user")
	token := e.login("alice", "secret1")
	date := testDay(0)
	body := fmt.Sprintf(`{"date":%q,"items":[{"node":"n","up":7}]}`, date)
	for _, key := range []string{"batch", "batch", "", ""} {
		req, err := http.NewRequest(http.MethodPost, e.ts.URL+"/api/v1/traffic/report", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		res, err := e.ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatal(res.Status)
		}
	}
	if got := e.traffic.Snapshot(date, time.Now()).TotalUp; got != 21 {
		t.Fatalf("got %d, want 21", got)
	}
}

func TestTrafficPermission(t *testing.T) {
	e := newTestEnv(t)
	e.mustUser("alice", "secret1", "user")
	e.mustUser("bob", "secret1", "user")
	e.mustUser("root", "secret1", "admin")
	alice := e.login("alice", "secret1")

	body := map[string]any{"date": testDay(0), "items": []map[string]any{{"node": "n1", "up": 1, "down": 2}}}
	if code, _ := e.call(http.MethodPost, "/api/v1/traffic/report", alice, body); code != http.StatusOK {
		t.Fatalf("上报 = %d", code)
	}

	// 未登录
	if code, _ := e.call(http.MethodPost, "/api/v1/traffic/report", "", body); code != http.StatusUnauthorized {
		t.Fatalf("未登录应 401，实际 %d", code)
	}
	// 普通账号不能看全站统计
	if code, _ := e.call(http.MethodGet, "/api/v1/admin/traffic", alice, nil); code != http.StatusForbidden {
		t.Fatalf("普通账号访问管理端应 403，实际 %d", code)
	}

	root := e.login("root", "secret1")
	code, view := e.call(http.MethodGet, "/api/v1/admin/traffic", root, nil)
	if code != http.StatusOK {
		t.Fatalf("管理员查询 = %d %v", code, view)
	}
	rows, _ := view["rows"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["user"] != "alice" {
		t.Fatalf("统计只能有 alice 一行（账号取自令牌）：%v", rows)
	}

	// 概览里的流量摘要也要有
	_, ov := e.call(http.MethodGet, "/api/v1/admin/overview", root, nil)
	tr, ok := ov["traffic"].(map[string]any)
	if !ok || tr["today_up"].(float64) != 1 || tr["retention_days"].(float64) != 7 {
		t.Fatalf("概览里的流量摘要不对：%v", ov["traffic"])
	}
}

// 域名归一化与可读名映射。
func TestHostNormalizeAndLabel(t *testing.T) {
	cases := []struct{ in, host, label string }{
		{"www.baidu.com", "www.baidu.com", "百度"},
		{"HTTPS://Pan.Baidu.COM/s/xyz?x=1", "pan.baidu.com", "百度网盘"},
		{"api.github.com:443", "api.github.com", "GitHub"},
		{"user:pass@example.org", "example.org", ""},
		{"1.2.3.4", "1.2.3.4", ""},
		{"[2001:db8::1]:8443", "2001:db8::1", ""},
		{"2001:db8::1", "2001:db8::1", ""},
		{"example.com.", "example.com", ""},
		{"  ", "", ""},
		{"bilibili.com", "bilibili.com", "哔哩哔哩"},
		{"unknown-brand.cn", "unknown-brand.cn", ""},
	}
	for _, c := range cases {
		got := normalizeHost(c.in)
		if got != c.host {
			t.Fatalf("normalizeHost(%q) = %q，期望 %q", c.in, got, c.host)
		}
		if lbl := hostLabel(got); lbl != c.label {
			t.Fatalf("hostLabel(%q) = %q，期望 %q", got, lbl, c.label)
		}
	}

	if kind := hostKind("1.2.3.4"); kind != "ip" {
		t.Fatalf("IP 应识别为 ip，实际 %q", kind)
	}
	if kind := hostKind("www.qq.com"); kind != "domain" {
		t.Fatalf("域名应识别为 domain，实际 %q", kind)
	}
}

// 单次上报有条数上限，超了回 400（而不是悄悄截断，免得客户端以为全收下了）。
func TestTrafficRejectsOversizedReport(t *testing.T) {
	e := newTestEnv(t)
	e.mustUser("alice", "secret1", "user")
	tok := e.login("alice", "secret1")

	items := make([]map[string]any, 0, trafficMaxItemsPerReport+1)
	for i := 0; i <= trafficMaxItemsPerReport; i++ {
		items = append(items, map[string]any{"node": fmt.Sprintf("n%d", i), "up": 1, "down": 1})
	}
	code, _ := e.call(http.MethodPost, "/api/v1/traffic/report", tok,
		map[string]any{"date": testDay(0), "items": items})
	if code != http.StatusBadRequest {
		t.Fatalf("超量上报应 400，实际 %d", code)
	}
}

// 累计总和不清洗：删账号、删节点都不会动它（运营对账需要）。
func TestTrafficTotalsSurviveUserDeletion(t *testing.T) {
	e := newTestEnv(t)
	ids := e.seedNodes(1)
	e.mustUser("alice", "secret1", "user")
	tok := e.login("alice", "secret1")

	if code, _ := e.call(http.MethodPost, "/api/v1/traffic/report", tok, map[string]any{
		"date": testDay(0), "items": []map[string]any{{"node": ids[0], "up": 5, "down": 6}},
	}); code != http.StatusOK {
		t.Fatalf("上报失败")
	}
	if err := e.store.DeleteUser("alice"); err != nil {
		t.Fatalf("删除账号：%v", err)
	}
	// 节点也删掉
	if _, err := e.nodes.Delete(ids); err != nil {
		t.Fatalf("删除节点：%v", err)
	}

	view := e.traffic.Snapshot(testDay(0), time.Now())
	if view.TotalUp != 5 || view.TotalDown != 6 {
		t.Fatalf("累计总量应保留 5↑/6↓，实际 %v/%v", view.TotalUp, view.TotalDown)
	}
	// 明细还在（同一天），只是账号已删
	if view.DayDown != 6 {
		t.Fatalf("当天明细应保留，实际 %v", view.DayDown)
	}
	// 落盘确认：累计单独一个文件（正常由后台 5 秒一次的刷盘写，这里手动触发）
	e.traffic.Flush()
	if _, err := os.Stat(filepath.Join(e.dir, "traffic", "totals.json")); err != nil {
		t.Fatalf("totals.json 不存在：%v", err)
	}
}
