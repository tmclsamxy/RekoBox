# 08 · Android 端接入「用户流量统计」（交接文档）

> 目标：让 Android 客户端和 Windows 客户端一样，把「账号 × 节点」的上行/下行增量上报给 rekosync，
> 使管理控制台的「流量统计」页能看到 Android 用户的数据。
>
> **服务端与 Windows 端已经做完并上线**（服务端 2.2.0 / Windows 1.0.20），本任务只改 Android。
> 本文档是自包含的：协议、语义、代码位置、坑、验收标准都在这里，不需要另一个窗口的历史上下文。

---

## 0. 现状矩阵

| 环节 | 状态 | 位置 |
|---|---|---|
| 服务端接收/存储/展示 | ✅ 已完成并上线（`server-v2.2.0`） | `RekoboxForWindows/server/traffic.go`、`api.go`、`web/admin.html` |
| Windows 客户端上报 | ✅ 已完成（`win-v1.0.20`） | `RekoboxForWindows/sync/TrafficReporter.cpp` |
| 控制台页面 | ✅ 按账号×节点 / 7 天明细 / 永久累计 / 访问目标 | `server/web/admin.html` |
| **Android 客户端上报** | ❌ **本任务** | 本文档 |
| Android 访问目标（域名/IP） | ⚠️ 暂不可得（见 §6） | 需要改 libcore 才有连接级信息 |

---

## 1. 协议契约（照做即可，不要改服务端）

### 1.1 上报接口

```
POST {server}/api/v1/traffic/report
Authorization: Bearer <token>        ← 账号由令牌决定，请求体不允许出现 user 字段
Content-Type: application/json
```

请求体：

```json
{
  "date": "2026-12-13",
  "items": [ {"node": "a1b2c3d4e5f6", "name": "示例节点-香港", "up": 40961, "down": 1048576} ],
  "hosts": [ {"host": "www.baidu.com", "count": 3} ]
}
```

- `date`：**客户端本地日期** `YYYY-MM-DD`。服务端只接受 `[今天-6, 明天]` 窗口（留 1 天给时区更早的客户端），
  越界返回 `400 {"error":{"code":"stale_date"}}`。
- `items[].node`：**服务端的节点 id**（就是 `GET /api/v1/nodes` 里那条的 `id`），不是本地 profile id。
- `items[].name`：可选但**建议带上**。服务端会存进明细与累计（截断 64 字符），控制台的节点列用它展示；
  不带就只能显示节点 id。取值用本地 `ProxyEntity.displayName()` 即可。
- `up` / `down`：**增量**（本次新增的字节数），不是累计值。单条上限 `2^50`。
- `items ≤ 300`、`hosts ≤ 400`，超了返回 `400`（`too_many_items` / `too_many_hosts`），不会静默截断。
- 成功返回 `{"ok":true,"accepted":N,"date":"..."}`。

**语义红线（服务端代码注释里也写了）**：

1. 服务端**只累加，不做幂等**。同一条数据上报两次就记两次。
   → 客户端**必须拿到 2xx 才清待发缓冲**，失败要保留重试（宁可重复一次，不可丢失）。
2. `items` 与 `hosts` 都必须是你**本地算出的增量**。不要传 Room 里的 `rx/tx` 累计值。
3. 账号来自令牌，客户端无权也不能写别人的统计。

### 1.2 查询接口（自测用，普通账号 403）

```
GET {server}/api/v1/admin/traffic?date=2026-12-13      Authorization: Bearer <admin token>
→ { date, day_up, day_down, total_up, total_down, rows[], days[], hosts[] }
```

### 1.3 归一化与可读名：**服务端做，客户端不要做**

客户端只发**原始**域名或 IP（小写即可）。服务端 `hostnames.go` 负责去协议/端口/path、最长后缀匹配
（`pan.baidu.com → 百度网盘`）、IP 单独标 `kind=ip`。Android 端不要自己维护域名词表。

---

## 2. Android 现状（代码锚点，全部已核对过）

```
RekoboxForAndroid/app/src/main/java/io/rekobox/android/
├── sync/
│   ├── SyncApi.kt      ← 现成的 HTTP 封装（post/get/put，Bearer，20s 超时，Result{status,body,code,error}）
│   ├── SyncStore.kt    ← server/username/token/role + loggedIn()；nodes: HashMap<服务端id, NodeRef(localId, hash)>
│   ├── SyncEngine.kt   ← 登录、定时拉取、applyNodes()（节点落地/去重/删除）
│   └── LinkParser.kt   ← 分享链接 → bean
├── bg/proto/
│   ├── TrafficLooper.kt   ← 唯一在跑的流量采集协程（274 行）
│   └── TrafficUpdater.kt  ← 读内核：box.queryStats(tag, "uplink"/"downlink") 得**累计**字节
└── database/
    ├── ProxyEntity.kt  ← Room 实体，`var tx: Long`（上行）/ `var rx: Long`（下行），每节点累计值，持久化
    │                       DAO：getAll() / getEntities(ids) / getById(id) / updateTraffic() / resetTraffic()
    └── ProfileManager.kt ← updateTraffic(profileId, rx, tx) / resetTraffic()
```

关键事实：

1. **谁在记流量**：`TrafficLooper` 在服务进程里跑（`VpnService`/`ProxyService` → `BaseService`），
   每个 tick 从内核取 delta 后累加到内存，并 `ProfileManager.updateTraffic(ent.id, ent.rx, ent.tx)`
   写回 Room —— 所以 **`ProxyEntity.rx/tx` 就是「该节点累计上下行」，且跨进程重启保留**。
   这是最省事的取数来源：**直接读 Room，不必碰 `TrafficLooper` 的内部结构**。
2. **哪些节点算「云端节点」**：`SyncStore.nodes` 存的是 `服务端节点id → NodeRef(localId)`。
   做一张反表 `localId → 服务端id`，就能判断某个 profile 是不是 `srv:` 节点。
   **Android 的 ProxyEntity 上没有 `syncId` 字段，也不需要加**（Windows 那边是加字段，两端实现不同，别照搬）。
3. **账号态**：`SyncStore.loggedIn()` = token/server/username 都非空；`SyncEngine.login()/logout()` 管生命周期。
4. **统计开关**：`DataStore.profileTrafficStatistics`（默认 true）。它控制的是本地统计采集，
   上报器**也应当**受它约束（关掉本地统计就没的数报）。
5. **没有连接列表 API**：Android 的内核只暴露 `queryStats(tag, uplink/downlink)`，
   拿不到「每条连接的目标域名」。→ 见 §6。

---

## 3. 推荐实现：新增 `sync/TrafficReporter.kt`

形状与 Windows 版对齐（`RekoboxForWindows/sync/TrafficReporter.cpp` 可当逐段对照的参考实现）。

### 3.1 数据结构

```kotlin
object TrafficReporter {
    private const val INTERVAL_MS = 60_000L          // 上报周期
    private const val MAX_ITEMS = 300                // 与服务端 trafficMaxItemsPerReport 对齐
    private const val MAX_HOSTS = 400                // 与服务端 trafficMaxHostsPerReport 对齐
    private const val MAX_PENDING_DESTS = 800        // 阶段二才会用到
    private const val RETRY_MIN = 5_000L             // 失败退避：5s→10s→…→5min
    private const val RETRY_MAX = 300_000L

    // 基线：本地 profile id → (up, down) 上次看到的累计值
    private val baseline = HashMap<Long, Pair<Long, Long>>()
    // 待发：服务端节点 id → 增量
    private val pending = HashMap<String, PendingItem>()   // PendingItem(up, down, name)
    private val pendingHosts = HashMap<String, Int>()      // 阶段二
}
```

### 3.2 每轮 collect：按节点算增量

```kotlin
suspend fun collect() {
    if (!SyncStore.loggedIn()) return                    // 未登录：不上报、也不攒历史
    if (!DataStore.profileTrafficStatistics) return
    val reverse = SyncStore.nodes.entries.associate { (sid, ref) -> ref.localId to sid }
    if (reverse.isEmpty()) return

    // 只取云端节点对应的那几行，别全表扫（DAO 有 getEntities(ids: List<Long>)）
    val ids = reverse.keys.toList()
    val rows = if (ids.isEmpty()) emptyList() else SagerDatabase.proxyDao.getEntities(ids)
    for (p in rows) {
        val sid = reverse[p.id] ?: continue              // 非云端节点：跳过
        val up = p.tx; val down = p.rx                   // 注意：tx=上行, rx=下行（内核口径）
        val base = baseline[p.id]
        if (base == null) { baseline[p.id] = up to down; continue }  // 首次见到：只记基线，不报历史
        if (up < base.first || down < base.second) {     // 计数器变小 = 重置（换节点/清零/内核重启）
            baseline[p.id] = up to down
            continue                                      // 只重设基线，绝不把 0→当前 当增量
        }
        val dUp = up - base.first; val dDown = down - base.second
        if (dUp == 0L && dDown == 0L) continue
        baseline[p.id] = up to down
        pending.merge(sid, PendingItem(dUp, dDown)) { a, b -> a.copy(up = a.up + b.up, down = a.down + b.down) }
    }
    // 本地已删除/不再属于云端的节点，清掉基线，避免 map 无限增长
    baseline.keys.retainAll(reverse.keys)
}
```

### 3.3 发送：2xx 才清，失败退避

```kotlin
suspend fun send() {
    if (pending.isEmpty()) return
    if (System.currentTimeMillis() < nextRetryAt) return
    val pk = if (pending.size > MAX_ITEMS) pending.entries.take(MAX_ITEMS) else pending.entries
    val payload = JSONObject()
        .put("date", localDate())                        // 客户端本地日期
        .put("items", JSONArray().apply { pk.forEach { (sid, v) ->
            put(JSONObject().put("node", sid).put("up", v.up).put("down", v.down)
                .apply { if (v.name.isNotEmpty()) put("name", v.name) })
        }})
    val r = SyncApi.post(SyncStore.server, "/api/v1/traffic/report", SyncStore.token, payload)
    if (r.ok) {
        pk.forEach { pending.remove(it.key) }            // 只清已发出的那部分
        nextRetryAt = 0; backoff = RETRY_MIN
    } else {
        nextRetryAt = now + backoff
        backoff = (backoff * 2).coerceAtMost(RETRY_MAX)
        if (r.status == 401) { SyncEngine.logout() }      // 令牌失效：退回本地模式，别硬刷
        Logs.w("traffic report failed: ${r.status} ${r.error}")
    }
}
```

### 3.4 调度与生命周期（改哪里）

| 位置 | 改动 |
|---|---|
| `SyncEngine.init()`（`object SyncEngine`，内部已有 `scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)`） | 登录态存在时在该 scope 里起上报协程（`while (isActive) { delay(60s); collect(); send() }`） |
| `SyncEngine.login()` 成功后 | 立刻 `collect()` 一次并清空基线再开始（避免把登录前流量当增量） |
| `SyncEngine.logout()` | 清 `pending` / `baseline` / `pendingHosts`，停协程 |
| `BaseService.stopRunner()` / `VpnService.onDestroy()` | **停止前 `runBlocking { collect(); send() }` 补报一次**（对齐 Windows 的 `requestFlush()`） |
| 服务启动（`BaseService` 起来后） | 清空基线与 pending 的**计时器**即可，不要清基线（重启后要重新对齐） |
| （可选）账号对话框 | 加「立即上报」按钮与「上次上报时间/失败原因」两行文案 |

> 单例放在 `sync` 包、由 `SyncEngine` 持有即可；不要起 `Service`，也不必 `WorkManager`——
> 只有代理/VPN 在跑时才有新流量，服务进程不活就没有东西可报。

### 3.5 跨零点与多天

- 每次 `send()` 用**当时的本地日期**作为 `date`。跨零点后自然落到新的一天，
  服务端按 `date` 分文件，累计另存，所以不需要客户端自己切分。
- 若上报失败积压跨了零点：**仍然用发送时刻的日期**（服务端窗口允许 7 天 + 明天，不会拒）。
  Windows 侧就是这么做的（不按采集时刻记日期），保持一致即可。

---

## 4. 千万不要做的事

1. **不要给 ProxyEntity 加 `syncId` 字段**（Windows 那套）。Android 已有 `SyncStore.nodes` 映射，
   加字段要改 Room 版本 + 迁移，纯属自找麻烦。
2. **不要传累计值** `rx/tx` 当 `up/down`。服务端只累加，传累计值会指数级膨胀。
3. **不要在未登录时攒历史**。登录前的流量不追溯（服务端也无从校验），直接不要。
4. **不要自己维护域名→中文名映射**，服务端已做（`hostnames.go`）。
5. **不要改 `data/traffic` 的语义或保留策略**（7 天明细 + 永久累计），那是服务端职责。
6. **不要动 `/api/v1/vault`**：客户端仍然没有任何上传节点/配置的通道，这个接口固定 403。

---

## 5. 参考实现坐标（对着抄语义）

Windows（Qt/C++）：`RekoboxForWindows/sync/TrafficReporter.cpp`

- 常量：`kIntervalMs=60000`、`kMaxItemsPerReport=300`、`kMaxHostsPerReport=400`、`kMaxPendingDests=800`
- `collect()`：遍历云端节点，`cur - base` 得增量；`cur < base` 只重设基线；首见只记基线
- `send()`：分批发送，`2xx` 才 `pending.remove()`；失败保留并打印（同错误只打一次，防刷屏）
- `requestFlush()`：`neko_stop` 时立即 `collectAndSend()`

服务端（Go）：`RekoboxForWindows/server/traffic.go` / `api.go`

- `traffic.go:299 Report(user, date, items, hosts)` — 累加、写文件
- `traffic.go:288 dateAllowed` — 日期窗口
- `api.go:327 handleTrafficReport` — 鉴权、上限、错误码
- `traffic.go:463 Cleanup` — 7 天清理（每 30 分钟 + 启动各一次）

---

## 6. 访问目标（域名）——Android 独有的坑

`TrafficUpdater` 只调用 `box.queryStats(tag, "uplink"/"downlink")`，**拿不到连接级信息**，
所以 Android 目前无法产出 `hosts`。两种选择：

**A. 阶段一先不做（推荐）**：`hosts` 传空数组或干脆不传，服务端照常接收。
代价：Android 用户在控制台的「访问目标」里没有条数，但「按账号×节点」的流量是准的。

**B. 阶段二在 libcore 里补连接信息**（工作量中等，风险自担）：
- Android 的内核是 Go 侧 `libcore`（`RekoboxForAndroid/libcore/`，`box.go` / `box_include.go`），
  桌面版是靠 sing-box 的 Clash API `GET /connections` 拿 `chains/host`；
- Android 若要同等能力，需要在 `libcore` 里加一个导出方法（比如 `box.queryConnections()`，
  内部走 `clashapi` service 或 sing-box 的 `route.ConnManager`），再经 AIDL/JNI 回传；
- **务必限制频率与内存**：Windows 侧是每 5 个 tick（5 分钟）取一次，去重表上限 4000，
  本地待发目标上限 800。Android 上还与 Doze/后台有关，别让它在省电模式下死循环。

真要动 B，请先单独评估，不要阻塞 A 的合并。

---

## 7. 测试清单（照抄执行）

前置：本机跑服务端 `./rekosync -data ./data -addr :18085`，建管理员 `root` 与普通用户 `alice`，
用管理控制台录一个节点（`srv:` id 会在 `GET /api/v1/nodes` 里返回）。

1. **登录后首轮不报历史**：手机上先跑出一些流量，再登录 → `GET /api/v1/admin/traffic` 里
   不应出现「登录前」的量。
2. **增量正确**：连节点刷 5MB 视频 → 等 60s → 控制台下行增加 ≈ 5MB（±10%）。
3. **停止即补报**：断开/停止代理（或杀服务）后立刻查控制台，最后一小段流量应在。
4. **计数器重置**：清空该节点流量（`ProfileManager.resetTraffic`）或换节点再换回 → 不应出现
   「上报了一个巨大的负增量/正值」。
5. **断网重试**：飞行模式 → 刷流量 → 关飞行模式 → 应在退避后自动补上，且**只计一次**。
6. **令牌失效**：管理员把 alice 禁用/改口令 → 上报应收到 401 并退回本地模式，不刷屏、不影响代理。
7. **跨零点**：23:59 前后各刷一点流量 → 两天的 `day-*.json` 各有一条（服务端按 `date` 分）。
8. **日期窗口**：把手机时间调到 8 天前再上报 → 服务端应回 `400 stale_date`，客户端保留待发。
9. **非云端节点不上报**：本地自建节点刷流量 → 控制台不应出现该节点。
10. **与 Windows 同账号并存**：两端同时上报 → 同一节点下行 = 两端之和（服务端按账号相加，不区分设备）。
11. **上限**：造 301 个节点（或用流量很大的测试数据替身）→ 服务端 `400 too_many_items`，
    客户端应分批而不是整包失败。

服务端侧已有 9 组 `go test`（`traffic_test.go`）覆盖累加/保留/权限，**不需要再改服务端**。

---

## 8. 验收标准

- [ ] 控制台「流量统计」页在**只跑 Android** 的账号下能看到：按账号汇总、按账号×节点明细、7 天趋势
- [ ] 明细数值与手机侧实际刷流量误差 < 10%，且**不随重复上报奇怪增长**（幂等红线见 §1.1）
- [ ] 停止代理后 ≤ 5 秒内，最后一段流量出现在控制台
- [ ] 离线/失败时不丢数据、不刷屏、不影响代理功能
- [ ] 未登录、非云端节点、统计开关关闭 三种情况都不产生上报
- [ ] `SyncStore.loggedIn()==false` 时 `TrafficReporter` 不持有任何历史（内存/磁盘都无积压）

---

## 9. 版本与发布

- Android 当前版本线：`v1.0.7`（只读节点订阅），版本号在 **`RekoboxForAndroid/nb4a.properties`**
  （`VERSION_NAME=1.0.7` / `PRE_VERSION_NAME=pre-1.0.7-1`），改这里即可，`app/build.gradle.kts`
  是从它读的。本功能做在 `1.0.8`，按 `docs/03-release.md` 的口径打 tag `v1.0.8`。
- 服务端**不需要升级**（2.2.0 已支持）。
- 发布说明里请写：Android 只上报流量，**暂不含访问目标**（见 §6），避免与 Windows 功能描述不一致。

---

## 10. 术语对齐（避免和 Windows 端说岔）

| 概念 | Windows | Android |
|---|---|---|
| 云端节点标识 | profile 上存 `sync_id = "srv:<id>"` | `SyncStore.nodes[<server id>] = NodeRef(localId, hash)` |
| 上行 | `traffic_data.upload` | `ProxyEntity.tx` |
| 下行 | `traffic_data.download` | `ProxyEntity.rx` |
| 上报器 | `sync/TrafficReporter`（单例，60s） | 建议 `sync/TrafficReporter`（object，60s） |
| 停止补报 | `neko_stop → requestFlush()` | `BaseService.stopRunner()` / `VpnService.onDestroy()` |
| 账号来源 | `SyncStore`（json） | `SyncStore`（SharedPreferences + `files/sync/nodes.json`） |
