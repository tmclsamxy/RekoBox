package main

// 流量统计：按「账号 × 节点 × 天」记录上行 / 下行，另按「账号 × 天」记录访问目标。
//
// 存储（-data 目录下）：
//   traffic/day-2026-12-13.json   某一天的明细（只保留最近 7 天，过期自动删文件）
//   traffic/totals.json           永久累计总和（**不清洗**，删账号/删节点也不动）
//
// 为什么是客户端上报增量：
//   服务端不承载转发流量（客户端直连节点），只有客户端知道每个节点用了多少。
//   所以上报接口只接受**增量**，服务端负责累加；重复上报会重复计数，
//   客户端必须拿到 2xx 之后才清待发缓冲（见客户端 sync/TrafficReporter）。
//
// 保留策略：
//   · 明细按天分文件，写入前顺带清理过期文件（启动时一次 + 每 30 分钟一次）。
//   · 「最近 7 天」= 今天 + 前 6 天。允许 +1 天，兼容客户端时区比服务器早的情况。
//   · 累计总和单独一个文件，永不清理，用来回答「这个账号一共用了多少」。
//
// 写盘策略：
//   内存先落，打脏标记，后台每 5 秒刷一次盘，退出时再刷一次。
//   单文件仍是「临时文件 + rename」（writeJSONAtomic），断电最多丢最后几秒的增量。

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	trafficDateLayout = "2006-01-02"

	// trafficDefaultRetention 是明细的默认保留天数（含今天）。
	trafficDefaultRetention = 7

	// 单次上报的上限：足够覆盖 300 个节点 / 400 个域名，同时挡住恶意大包。
	trafficMaxItemsPerReport = 300
	trafficMaxHostsPerReport = 400
	// 单个账号每天最多记多少个不同的域名/IP，超出后只累加已有的。
	trafficMaxHostsPerUserDay = 800
	// 单条计数的上限，避免溢出（1 PB 级别的单次上报没有意义）。
	trafficMaxValue = int64(1) << 50

	trafficFlushInterval = 5 * time.Second
	trafficCleanInterval = 30 * time.Minute
)

// ErrTrafficDate 表示上报的日期不在保留窗口内（客户端离线太久或时钟错乱）。
var ErrTrafficDate = errors.New("流量上报的日期超出保留窗口")

// TrafficItem 是某账号在某个节点上的一次增量。
type TrafficItem struct {
	Node string `json:"node"`
	Name string `json:"name,omitempty"`
	Up   int64  `json:"up"`
	Down int64  `json:"down"`
}

// HostItem 是某账号访问某个域名/IP 的次数增量。
type HostItem struct {
	Host  string `json:"host"`
	Count int64  `json:"count"`
}

// trafficRow 是明细里的一行：账号 + 节点 + 当天的上行/下行。
type trafficRow struct {
	User string `json:"user"`
	Node string `json:"node"`
	Name string `json:"name,omitempty"`
	Up   int64  `json:"up"`
	Down int64  `json:"down"`
}

// trafficHostRow 是某账号某天访问过的目标汇总。
type trafficHostRow struct {
	User  string           `json:"user"`
	Hosts map[string]int64 `json:"hosts"`
}

// trafficTotal 是永久累计：从不清洗。
type trafficTotal struct {
	User    string `json:"user"`
	Node    string `json:"node"`
	Name    string `json:"name,omitempty"`
	Up      int64  `json:"up"`
	Down    int64  `json:"down"`
	FirstAt int64  `json:"first_at"`
	LastAt  int64  `json:"last_at"`
}

// trafficDay 是内存里的「一天」。
type trafficDay struct {
	reports   map[string]int
	date      string
	updatedAt int64
	rows      map[string]*trafficRow     // key: user + "\x1f" + node
	hosts     map[string]*trafficHostRow // key: user
}

func newTrafficDay(date string) *trafficDay {
	return &trafficDay{
		reports: map[string]int{},
		date:    date,
		rows:    map[string]*trafficRow{},
		hosts:   map[string]*trafficHostRow{},
	}
}

// trafficRowKey 拼出明细行的键。用 \x1f 而不是 ":"，账号名里允许出现符号。
func trafficRowKey(user, node string) string { return user + "\x1f" + node }

// file 把内存里的一天转成落盘结构。
func (d *trafficDay) file() *trafficDayFile {
	out := &trafficDayFile{
		Reports:   d.reports,
		Date:      d.date,
		UpdatedAt: d.updatedAt,
		Rows:      make([]*trafficRow, 0, len(d.rows)),
		Hosts:     make([]*trafficHostRow, 0, len(d.hosts)),
	}
	for _, r := range d.rows {
		cp := *r
		out.Rows = append(out.Rows, &cp)
	}
	sort.Slice(out.Rows, func(i, j int) bool {
		if out.Rows[i].User != out.Rows[j].User {
			return out.Rows[i].User < out.Rows[j].User
		}
		return out.Rows[i].Node < out.Rows[j].Node
	})
	for _, h := range d.hosts {
		cp := &trafficHostRow{User: h.User, Hosts: make(map[string]int64, len(h.Hosts))}
		for k, v := range h.Hosts {
			cp.Hosts[k] = v
		}
		out.Hosts = append(out.Hosts, cp)
	}
	sort.Slice(out.Hosts, func(i, j int) bool { return out.Hosts[i].User < out.Hosts[j].User })
	return out
}

// trafficDayFile 是一天的落盘结构。
type trafficDayFile struct {
	Reports   map[string]int    `json:"reports,omitempty"`
	Date      string            `json:"date"`
	UpdatedAt int64             `json:"updated_at"`
	Rows      []*trafficRow     `json:"rows"`
	Hosts     []*trafficHostRow `json:"hosts"`
}

// TrafficStore 是流量统计的唯一入口。
type TrafficStore struct {
	mu          sync.Mutex
	dir         string
	retention   int
	days        map[string]*trafficDay // "2026-12-13" -> 当天明细
	totals      map[string]*trafficTotal
	dirtyDays   map[string]bool
	totalsDirty bool
}

// OpenTrafficStore 打开（必要时创建）流量目录，并立即做一次过期清理。
func OpenTrafficStore(dir string, retention int) (*TrafficStore, error) {
	if retention <= 0 {
		retention = trafficDefaultRetention
	}
	s := &TrafficStore{
		dir:       filepath.Join(dir, "traffic"),
		retention: retention,
		days:      map[string]*trafficDay{},
		totals:    map[string]*trafficTotal{},
		dirtyDays: map[string]bool{},
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	if err := s.loadTotals(); err != nil {
		return nil, err
	}
	if err := s.loadDays(); err != nil {
		return nil, err
	}
	s.Cleanup(time.Now())
	return s, nil
}

func (s *TrafficStore) dayPath(date string) string {
	return filepath.Join(s.dir, "day-"+date+".json")
}

func (s *TrafficStore) totalsPath() string { return filepath.Join(s.dir, "totals.json") }

func (s *TrafficStore) loadTotals() error {
	var wrap struct {
		Totals []*trafficTotal `json:"totals"`
	}
	if err := readJSON(s.totalsPath(), &wrap); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("读取流量累计失败：%w", err)
	}
	for _, t := range wrap.Totals {
		if t == nil || t.User == "" || t.Node == "" {
			continue
		}
		s.totals[trafficRowKey(t.User, t.Node)] = t
	}
	return nil
}

func (s *TrafficStore) loadDays() error {
	matches, err := filepath.Glob(filepath.Join(s.dir, "day-*.json"))
	if err != nil {
		return err
	}
	for _, path := range matches {
		base := filepath.Base(path)
		date := strings.TrimSuffix(strings.TrimPrefix(base, "day-"), ".json")
		if _, err := time.ParseInLocation(trafficDateLayout, date, time.Local); err != nil {
			// 不像我们的文件，跳过（不删，留给管理员判断）
			continue
		}
		var f trafficDayFile
		if err := readJSON(path, &f); err != nil {
			// 单个坏文件不该让整个服务起不来：跳过并留日志，下次上报会重建。
			log.Printf("警告：流量明细 %s 读取失败，已跳过：%v", base, err)
			continue
		}
		day := newTrafficDay(date)
		if f.Reports != nil {
			day.reports = f.Reports
		}
		day.updatedAt = f.UpdatedAt
		for _, r := range f.Rows {
			if r == nil || r.User == "" || r.Node == "" {
				continue
			}
			cp := *r
			day.rows[trafficRowKey(cp.User, cp.Node)] = &cp
		}
		for _, h := range f.Hosts {
			if h == nil || h.User == "" || len(h.Hosts) == 0 {
				continue
			}
			cp := &trafficHostRow{User: h.User, Hosts: make(map[string]int64, len(h.Hosts))}
			for k, v := range h.Hosts {
				cp.Hosts[k] = v
			}
			day.hosts[h.User] = cp
		}
		s.days[date] = day
	}
	return nil
}

// Retention 返回明细保留天数。
func (s *TrafficStore) Retention() int { return s.retention }

// ---- 日期窗口 ----

func trafficToday(now time.Time) time.Time {
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
}

// dayOffset 返回 date 相对今天的偏移（今天 = 0，昨天 = -1）。
func dayOffset(date string, now time.Time) (int, bool) {
	d, err := time.ParseInLocation(trafficDateLayout, date, now.Location())
	if err != nil {
		return 0, false
	}
	// 用日期相减而不是 Duration/24h：夏令时下 24h 不等于一天
	days := 0
	cur := trafficToday(now)
	for d.Before(cur) {
		cur = cur.AddDate(0, 0, -1)
		days--
	}
	for d.After(cur) {
		cur = cur.AddDate(0, 0, 1)
		days++
	}
	return days, true
}

// dateAllowed 判断上报日期是否落在接受窗口：最近 retention 天，外加「明天」。
// 明天是给时区比服务器早的客户端留的余量。
func (s *TrafficStore) dateAllowed(date string, now time.Time) bool {
	off, ok := dayOffset(date, now)
	if !ok {
		return false
	}
	return off >= -(s.retention-1) && off <= 1
}

// ---- 上报 ----

// Report 把一次增量累加进当天明细与永久累计。accepted 是实际采纳的节点条数。
func (s *TrafficStore) Report(user, date string, items []TrafficItem, hosts []HostItem) (int, error) {
	return s.reportBatch(user, date, items, hosts, "")
}

func (s *TrafficStore) reportBatch(user, date string, items []TrafficItem, hosts []HostItem, id string) (int, error) {
	user = strings.TrimSpace(user)
	if user == "" {
		return 0, errors.New("缺少账号")
	}
	now := time.Now()
	if date == "" {
		date = trafficToday(now).Format(trafficDateLayout)
	}
	if !s.dateAllowed(date, now) {
		return 0, ErrTrafficDate
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	day := s.days[date]
	if day == nil {
		day = newTrafficDay(date)
		s.days[date] = day
	}
	key := trafficRowKey(user, id)
	if id != "" {
		if accepted, ok := day.reports[key]; ok {
			return accepted, nil
		}
	}

	ms := now.UnixMilli()
	accepted := 0
	for _, it := range items {
		if accepted >= trafficMaxItemsPerReport {
			break
		}
		node := strings.TrimSpace(it.Node)
		if node == "" {
			continue
		}
		name := truncateRunes(strings.TrimSpace(it.Name), 64)
		up, down := clampTraffic(it.Up), clampTraffic(it.Down)
		if up == 0 && down == 0 && name == "" {
			continue
		}

		key := trafficRowKey(user, node)
		row := day.rows[key]
		if row == nil {
			row = &trafficRow{User: user, Node: node}
			day.rows[key] = row
		}
		row.Up += up
		row.Down += down
		if name != "" {
			row.Name = name
		}

		tk := trafficRowKey(user, node)
		tot := s.totals[tk]
		if tot == nil {
			tot = &trafficTotal{User: user, Node: node, FirstAt: ms}
			s.totals[tk] = tot
		}
		tot.Up += up
		tot.Down += down
		tot.LastAt = ms
		if name != "" {
			tot.Name = name
		}
		s.totalsDirty = true
		accepted++
	}

	if len(hosts) > 0 {
		if s.mergeHostsLocked(day, user, hosts) {
			s.dirtyDays[date] = true
		}
	}
	if accepted > 0 {
		day.updatedAt = ms
		s.dirtyDays[date] = true
	}
	if id != "" && (accepted > 0 || len(hosts) > 0) {
		day.reports[key] = accepted
		s.dirtyDays[date] = true
	}
	return accepted, nil
}

// mergeHostsLocked 把访问目标并进某账号当天的汇总，返回是否真的改动了。
func (s *TrafficStore) mergeHostsLocked(day *trafficDay, user string, hosts []HostItem) bool {
	row := day.hosts[user]
	if row == nil {
		row = &trafficHostRow{User: user, Hosts: map[string]int64{}}
		day.hosts[user] = row
	}
	changed := false
	seen := 0
	for _, h := range hosts {
		if seen >= trafficMaxHostsPerReport {
			break
		}
		seen++
		host := normalizeHost(h.Host)
		if host == "" || host == "localhost" {
			continue
		}
		n := h.Count
		if n <= 0 {
			n = 1
		}
		if n > trafficMaxValue {
			n = trafficMaxValue
		}
		if _, exists := row.Hosts[host]; !exists && len(row.Hosts) >= trafficMaxHostsPerUserDay {
			// 到上限后只累加已有的键，避免文件被无限撑大
			continue
		}
		row.Hosts[host] += n
		changed = true
	}
	if len(row.Hosts) == 0 {
		delete(day.hosts, user)
	}
	return changed
}

func clampTraffic(v int64) int64 {
	if v < 0 {
		return 0
	}
	if v > trafficMaxValue {
		return trafficMaxValue
	}
	return v
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// ---- 清理与刷盘 ----

// Cleanup 删掉超出保留窗口的明细文件，返回删掉的文件数。
// 累计总和（totals.json）不在清理范围内，这是「总量不清洗」的落点。
func (s *TrafficStore) Cleanup(now time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	removed := 0
	for date := range s.days {
		off, ok := dayOffset(date, now)
		if !ok || off < -(s.retention-1) || off > 1 {
			delete(s.days, date)
			delete(s.dirtyDays, date)
			if err := os.Remove(s.dayPath(date)); err == nil || os.IsNotExist(err) {
				removed++
				log.Printf("流量统计：已清理过期明细 %s（保留最近 %d 天）", date, s.retention)
			} else {
				log.Printf("流量统计：删除过期明细 %s 失败：%v", date, err)
			}
			continue
		}
	}
	// 磁盘上可能还有内存里没有的过期文件（例如中途改过保留天数）
	matches, _ := filepath.Glob(filepath.Join(s.dir, "day-*.json"))
	for _, path := range matches {
		base := filepath.Base(path)
		date := strings.TrimSuffix(strings.TrimPrefix(base, "day-"), ".json")
		off, ok := dayOffset(date, now)
		if !ok {
			continue
		}
		if off < -(s.retention-1) || off > 1 {
			if _, inMem := s.days[date]; inMem {
				continue // 上面已处理
			}
			if err := os.Remove(path); err == nil {
				removed++
			}
		}
	}
	return removed
}

// Flush 把所有脏数据写盘。
func (s *TrafficStore) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flushLocked()
}

func (s *TrafficStore) flushLocked() {
	for date := range s.dirtyDays {
		day, ok := s.days[date]
		if !ok {
			delete(s.dirtyDays, date)
			continue
		}
		if err := writeJSONAtomic(s.dayPath(date), day.file()); err != nil {
			log.Printf("流量统计：写入 %s 失败（下次再试）：%v", date, err)
			continue
		}
		delete(s.dirtyDays, date)
	}
	if s.totalsDirty {
		list := make([]*trafficTotal, 0, len(s.totals))
		for _, t := range s.totals {
			cp := *t
			list = append(list, &cp)
		}
		sort.Slice(list, func(i, j int) bool {
			if list[i].User != list[j].User {
				return list[i].User < list[j].User
			}
			return list[i].Node < list[j].Node
		})
		if err := writeJSONAtomic(s.totalsPath(), map[string]any{"totals": list}); err != nil {
			log.Printf("流量统计：写入累计失败（下次再试）：%v", err)
		} else {
			s.totalsDirty = false
		}
	}
}

// Run 是后台协程：定时刷盘 + 定时清理，收到 ctx.Done 时收尾刷一次。
func (s *TrafficStore) Run(ctx context.Context) {
	flush := time.NewTicker(trafficFlushInterval)
	defer flush.Stop()
	clean := time.NewTicker(trafficCleanInterval)
	defer clean.Stop()
	for {
		select {
		case <-ctx.Done():
			s.Flush()
			return
		case <-flush.C:
			s.Flush()
		case <-clean.C:
			s.Cleanup(time.Now())
		}
	}
}

// ---- 查询视图 ----

// TrafficDaySum 是某一天的全站合计。
type TrafficDaySum struct {
	Date string `json:"date"`
	Up   int64  `json:"up"`
	Down int64  `json:"down"`
}

// TrafficRowView 是明细行 + 该账号该节点的永久累计。
type TrafficRowView struct {
	User      string `json:"user"`
	Node      string `json:"node"`
	NodeName  string `json:"node_name"`
	Up        int64  `json:"up"`
	Down      int64  `json:"down"`
	TotalUp   int64  `json:"total_up"`
	TotalDown int64  `json:"total_down"`
}

// TrafficUserSum 是按账号的当天 / 七天汇总。
type TrafficUserSum struct {
	User      string `json:"user"`
	Nodes     int    `json:"nodes"`
	Up        int64  `json:"up"`
	Down      int64  `json:"down"`
	WeekUp    int64  `json:"week_up"`
	WeekDown  int64  `json:"week_down"`
	TotalUp   int64  `json:"total_up"`
	TotalDown int64  `json:"total_down"`
}

// TrafficHostLabel 是一个访问目标：原始域名/IP + 可读名 + 次数。
type TrafficHostLabel struct {
	Host  string `json:"host"`
	Label string `json:"label,omitempty"`
	Kind  string `json:"kind"` // domain | ip
	Count int64  `json:"count"`
}

// TrafficHostView 是某账号某天访问过的目标（已按次数排序）。
type TrafficHostView struct {
	User  string             `json:"user"`
	Total int64              `json:"total"`
	Hosts []TrafficHostLabel `json:"hosts"`
}

// TrafficView 是控制台「流量统计」页一次请求要的全部数据。
type TrafficView struct {
	RetentionDays int               `json:"retention_days"`
	Date          string            `json:"date"`
	Dates         []string          `json:"dates"`
	Days          []TrafficDaySum   `json:"days"`
	Users         []TrafficUserSum  `json:"users"`
	Rows          []TrafficRowView  `json:"rows"`
	Totals        []trafficTotal    `json:"totals"`
	Hosts         []TrafficHostView `json:"hosts"`
	DayUp         int64             `json:"day_up"`
	DayDown       int64             `json:"day_down"`
	WeekUp        int64             `json:"week_up"`
	WeekDown      int64             `json:"week_down"`
	TotalUp       int64             `json:"total_up"`
	TotalDown     int64             `json:"total_down"`
	UpdatedAt     int64             `json:"updated_at"`
}

const trafficHostsPerUserView = 60

// Snapshot 组装某一天的视图；date 为空时取今天。
// 传进来的 now 便于测试固定时间。
func (s *TrafficStore) Snapshot(date string, now time.Time) *TrafficView {
	if date == "" {
		date = trafficToday(now).Format(trafficDateLayout)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	view := &TrafficView{
		RetentionDays: s.retention,
		Date:          date,
		Dates:         make([]string, 0, s.retention),
		Days:          make([]TrafficDaySum, 0, s.retention),
		Users:         make([]TrafficUserSum, 0),
		Rows:          make([]TrafficRowView, 0),
		Totals:        make([]trafficTotal, 0, len(s.totals)),
		Hosts:         make([]TrafficHostView, 0),
	}

	// 日期列表：最近 retention 天，升序（最后一个是今天）
	for i := s.retention - 1; i >= 0; i-- {
		d := trafficToday(now).AddDate(0, 0, -i).Format(trafficDateLayout)
		view.Dates = append(view.Dates, d)
	}

	// 每天合计 + 七天的合计
	weekByUser := map[string][2]int64{}
	for _, d := range view.Dates {
		day := s.days[d]
		sum := TrafficDaySum{Date: d}
		if day != nil {
			for _, r := range day.rows {
				sum.Up += r.Up
				sum.Down += r.Down
				acc := weekByUser[r.User]
				acc[0] += r.Up
				acc[1] += r.Down
				weekByUser[r.User] = acc
			}
		}
		view.Days = append(view.Days, sum)
		view.WeekUp += sum.Up
		view.WeekDown += sum.Down
	}

	// 累计（不清洗的总量）
	totalByUser := map[string][2]int64{}
	totalByKey := map[string][2]int64{}
	for _, t := range s.totals {
		list := *t
		view.Totals = append(view.Totals, list)
		view.TotalUp += t.Up
		view.TotalDown += t.Down
		acc := totalByUser[t.User]
		acc[0] += t.Up
		acc[1] += t.Down
		totalByUser[t.User] = acc
		totalByKey[trafficRowKey(t.User, t.Node)] = [2]int64{t.Up, t.Down}
	}
	sort.Slice(view.Totals, func(i, j int) bool {
		if view.Totals[i].User != view.Totals[j].User {
			return view.Totals[i].User < view.Totals[j].User
		}
		return view.Totals[i].Down > view.Totals[j].Down
	})

	// 当天明细
	day := s.days[date]
	perUser := map[string]*TrafficUserSum{}
	if day != nil {
		view.UpdatedAt = day.updatedAt
		for _, r := range day.rows {
			tk := trafficRowKey(r.User, r.Node)
			tot := totalByKey[tk]
			view.Rows = append(view.Rows, TrafficRowView{
				User: r.User, Node: r.Node, NodeName: r.Name,
				Up: r.Up, Down: r.Down,
				TotalUp: tot[0], TotalDown: tot[1],
			})
			view.DayUp += r.Up
			view.DayDown += r.Down

			us := perUser[r.User]
			if us == nil {
				us = &TrafficUserSum{User: r.User}
				perUser[r.User] = us
			}
			us.Nodes++
			us.Up += r.Up
			us.Down += r.Down
		}
	}
	sort.Slice(view.Rows, func(i, j int) bool {
		if view.Rows[i].User != view.Rows[j].User {
			return view.Rows[i].User < view.Rows[j].User
		}
		return view.Rows[i].Down > view.Rows[j].Down
	})

	for _, us := range perUser {
		w := weekByUser[us.User]
		t := totalByUser[us.User]
		us.WeekUp, us.WeekDown = w[0], w[1]
		us.TotalUp, us.TotalDown = t[0], t[1]
		view.Users = append(view.Users, *us)
	}
	sort.Slice(view.Users, func(i, j int) bool {
		if view.Users[i].Down != view.Users[j].Down {
			return view.Users[i].Down > view.Users[j].Down
		}
		return view.Users[i].User < view.Users[j].User
	})

	// 访问目标
	if day != nil {
		users := make([]string, 0, len(day.hosts))
		for u := range day.hosts {
			users = append(users, u)
		}
		sort.Strings(users)
		for _, u := range users {
			h := day.hosts[u]
			hv := TrafficHostView{User: u, Hosts: make([]TrafficHostLabel, 0, len(h.Hosts))}
			for host, count := range h.Hosts {
				hv.Total += count
				hv.Hosts = append(hv.Hosts, TrafficHostLabel{
					Host:  host,
					Label: hostLabel(host),
					Kind:  hostKind(host),
					Count: count,
				})
			}
			sort.Slice(hv.Hosts, func(i, j int) bool {
				if hv.Hosts[i].Count != hv.Hosts[j].Count {
					return hv.Hosts[i].Count > hv.Hosts[j].Count
				}
				return hv.Hosts[i].Host < hv.Hosts[j].Host
			})
			if len(hv.Hosts) > trafficHostsPerUserView {
				hv.Hosts = hv.Hosts[:trafficHostsPerUserView]
			}
			view.Hosts = append(view.Hosts, hv)
		}
	}
	return view
}

// Summary 只回首页概览要的几个数：今天的量 + 累计量。
func (s *TrafficStore) Summary(now time.Time) (todayUp, todayDown, totalUp, totalDown int64, days int) {
	view := s.Snapshot("", now)
	return view.DayUp, view.DayDown, view.TotalUp, view.TotalDown, len(view.Days)
}

// hostKind 把目标分成 domain / ip 两类，前端据此决定标签样式。
func hostKind(host string) string {
	if net.ParseIP(host) != nil {
		return "ip"
	}
	return "domain"
}
