package io.rekobox.android.sync

import io.rekobox.android.database.DataStore
import io.rekobox.android.database.GroupManager
import io.rekobox.android.database.ProfileManager
import io.rekobox.android.database.ProxyGroup
import io.rekobox.android.database.SagerDatabase
import io.rekobox.android.ktx.Logs
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import org.json.JSONArray
import org.json.JSONObject
import java.security.MessageDigest

/**
 * 订阅引擎：登录后从服务端**只读**拉取节点池，落到本地分组。
 *
 * 与 Windows 端共用同一份协议与服务器：
 *   GET /api/v1/nodes[?version=N] → {version, count, read_only, nodes:[{id,link,name,group,...}]}
 *
 * 服务端由管理员维护节点池，客户端没有任何上传接口，所以本地增删改只影响本机。
 * 一次拉取：服务端新增 → 本地新建；链接变了 → 覆盖本地那一条；服务端删除/禁用 → 本地删除
 * （正在使用的节点跳过，等用户切走后再删）。
 */
object SyncEngine {

    enum class State { LOGGED_OUT, IDLE, PULLING, OFFLINE, ERROR }

    @Volatile
    var state: State = State.LOGGED_OUT
        private set

    @Volatile
    var lastMessage: String = ""
        private set

    /** UI 刷新回调（主线程由调用方切） */
    @Volatile
    var onChange: (() -> Unit)? = null

    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)
    private val mutex = Mutex()
    private var retryJob: Job? = null
    private var timerJob: Job? = null
    private var retryDelayMs = 5_000L
    private var inited = false
    private val sessionMutex = Mutex()
    @Volatile private var deferredRemoval = false

    fun onProxyStopped() {
        if (deferredRemoval && loggedIn()) syncNow("stopped", force = true)
    }

    /** 排队中的拉取：正在拉的时候又有人点了「立即拉取」 */
    private val pendingLock = Any()
    private var pendingPull = false
    private var pendingForce = false

    /**
     * 上次「因本地缺节点而强制重拉」的时间，用作 30s 节流。
     * 没有它，一条解析不了的节点会让 unchanged → 强制重拉 → unchanged 无限循环。
     */
    private var lastRepairAt = 0L

    private const val DEFAULT_GROUP = "云端节点"
    private const val MIN_PULL_INTERVAL_MS = 60_000L
    private const val REPAIR_THROTTLE_MS = 30_000L

    /** 一次拉取的结果 */
    data class Stats(
        val created: Int = 0,
        val updated: Int = 0,
        val removed: Int = 0,
        val skipped: Int = 0,
    ) {
        val changed: Boolean get() = created + updated + removed > 0
    }

    fun loggedIn(): Boolean = SyncStore.loggedIn()

    fun statusText(): String {
        if (!loggedIn()) return "未登录（仅本地使用）"
        return when (state) {
            State.PULLING -> "正在拉取节点…"
            State.OFFLINE ->
                "离线，稍后重试${if (SyncStore.lastError.isNotEmpty()) "：${SyncStore.lastError}" else ""}"

            State.ERROR -> "拉取失败：${SyncStore.lastError}"
            else -> {
                val at = SyncStore.lastSyncAt
                when {
                    // 刚拉完：优先显示这次的结果，点「立即拉取」才看得见反馈
                    lastMessage.isNotEmpty() && at > 0 -> "$lastMessage · ${formatTime(at)}"
                    lastMessage.isNotEmpty() -> lastMessage
                    at > 0 -> "上次拉取：${formatTime(at)} · ${SyncStore.lastCount} 个节点（只读）"
                    else -> "已登录，尚未拉取"
                }
            }
        }
    }

    @Synchronized
    fun init() {
        if (inited) return
        inited = true
        SyncStore.load()
        state = if (loggedIn()) State.IDLE else State.LOGGED_OUT
        restartTimer()
        TrafficReporter.requestReport()

        // 启动 3 秒后拉一次：等界面与数据库就绪，避免刷新时机太早
        scope.launch {
            delay(3000)
            if (loggedIn()) syncNow("startup")
        }
    }

    /** 按当前开关与间隔重排定时拉取 */
    fun restartTimer() {
        timerJob?.cancel()
        timerJob = null
        if (!loggedIn() || !SyncStore.autoPull) return
        val interval = SyncStore.pullIntervalMin * 60_000L
        timerJob = scope.launch {
            while (true) {
                delay(interval.coerceAtLeast(MIN_PULL_INTERVAL_MS))
                if (loggedIn() && SyncStore.autoPull) syncNow("timer")
            }
        }
    }

    // ---------- 登录 / 注销 ----------

    fun login(serverRaw: String, username: String, password: String, callback: (Boolean, String) -> Unit) {
        val server = normalizeServer(serverRaw)
        if (server.isEmpty()) {
            callback(false, "服务器地址无效，示例：http://1.2.3.4:8080")
            return
        }
        if (username.isBlank() || password.isEmpty()) {
            callback(false, "请填写用户名与口令")
            return
        }
        scope.launch {
            val payload = JSONObject()
                .put("username", username.trim())
                .put("password", password)
                .put("device", SyncStore.deviceName)
            val r = SyncApi.post(server, "/api/v1/auth/login", "", payload)
            if (!r.ok) {
                callback(false, r.error.ifEmpty { "登录失败" })
                return@launch
            }
            val body = try {
                JSONObject(r.body ?: "")
            } catch (_: Exception) {
                JSONObject()
            }
            val token = body.optString("token")
            if (token.isEmpty()) {
                callback(false, "服务端没有返回令牌")
                return@launch
            }
            sessionMutex.withLock {
                if (SyncStore.server != server || SyncStore.username != username.trim()) {
                    SyncStore.nodes.entries.forEach { (id, ref) ->
                        SyncStore.nodes[id] = ref.copy(hash = "")
                    }
                    SyncStore.lastVersion = 0
                    SyncStore.lastSyncAt = 0
                    SyncStore.lastCount = 0
                    SyncStore.saveNodes()
                }
                SyncStore.setSession(
                    SyncStore.Session(server, username.trim(), token),
                    body.optJSONObject("user")?.optString("role") ?: "",
                )
                SyncStore.lastError = ""
                state = State.IDLE
                restartTimer()
                TrafficReporter.requestReport()
            }
            notifyChanged()
            callback(true, "登录成功")
            syncNow("login", force = true)
        }
    }

    fun logout(callback: (() -> Unit)? = null) {
        scope.launch {
            val session = sessionMutex.withLock {
                SyncStore.session().also { clearSession() }
            }
            if (session != null) SyncApi.post(session.server, "/api/v1/auth/logout", session.token)
            callback?.invoke()
        }
    }

    internal suspend fun expireSession(session: SyncStore.Session, error: String) {
        sessionMutex.withLock {
            if (SyncStore.session() == session) {
                clearSession(error.ifEmpty { "登录已失效，请重新登录" })
            }
        }
    }

    internal suspend fun trafficSnapshot(): Pair<SyncStore.Session?, Map<Long, String>> =
        sessionMutex.withLock {
            val session = SyncStore.session()
            val nodes = if (session == null) emptyMap() else {
                SyncStore.nodes.entries.filter { it.value.hash.isNotEmpty() }.associate { (id, ref) -> ref.localId to id }
            }
            session to nodes
        }

    // Caller holds sessionMutex.
    private fun clearSession(error: String = "") {
        SyncStore.clearSession()
        timerJob?.cancel()
        retryJob?.cancel()
        state = State.LOGGED_OUT
        SyncStore.lastError = error
        TrafficReporter.requestReport()
        notifyChanged()
    }

    // ---------- 拉取 ----------

    /**
     * 立即触发一次拉取，reason 只用于日志。
     *
     * [force] = true 时忽略本地缓存的版本号，强制全量拉一次（用户手动点「立即拉取」）。
     * 不能只靠服务端版本号判断：版本没变时服务端会回 `unchanged`，客户端就什么都拿不到，
     * 表现为「点了没反应」。自动/定时拉取仍走增量，流量可控。
     */
    fun syncNow(reason: String, force: Boolean = false) {
        if (!loggedIn()) {
            state = State.LOGGED_OUT
            notifyChanged()
            return
        }
        // 同步置位：协程调度可能晚于界面刷新，先让「正在拉取」立刻可见。
        // 这里只通知 UI，不落盘（notifyChanged 会写 nodes.json，不能跑在主线程的点击回调里）。
        if (state != State.PULLING) {
            state = State.PULLING
            onChange?.invoke()
        }
        scope.launch { pullLoop(reason, force) }
    }

    /** 跑一轮拉取；结束后若期间有人排队，再由**持锁的这一个**补一轮（避免排队把 force 吞掉）。 */
    private suspend fun pullLoop(reason: String, force: Boolean) {
        var nextReason = reason
        var nextForce = force
        while (true) {
            // 没拿到锁说明已有人在拉：排队位已记下，交给持锁的那个协程去补，这里直接退出。
            if (!doPull(nextReason, nextForce)) return
            val (hasQueued, queuedForce) = synchronized(pendingLock) {
                val h = pendingPull
                val f = pendingForce
                pendingPull = false
                pendingForce = false
                h to f
            }
            if (!hasQueued) return
            delay(300)
            nextReason = "queued"
            nextForce = queuedForce
        }
    }

    /** @return 是否真的拿到了锁并执行了拉取 */
    private suspend fun doPull(reason: String, force: Boolean): Boolean {
        if (!mutex.tryLock()) {
            // 已有拉取在跑：记下来，这一轮结束后再补一次。
            // 必须保留 force 位，否则用户点了「立即拉取」却只等到一个 unchanged。
            synchronized(pendingLock) {
                pendingPull = true
                if (force) pendingForce = true
            }
            return false
        }
        try {
            state = State.PULLING
            notifyChanged()
            retryJob?.cancel()
            pullOnce(reason, force)
            return true
        } catch (e: Exception) {
            Logs.w(e)
            SyncStore.lastError = e.message ?: "拉取异常"
            state = State.ERROR
            notifyChanged()
            return true
        } finally {
            mutex.unlock()
            SyncStore.saveNodes()
        }
    }

    /** 一次拉取（含 unchanged 时的本地缺口修复）。调用方必须已持有 mutex。 */
    private suspend fun pullOnce(reason: String, force: Boolean) {
        val session = SyncStore.session() ?: return
        var full = force
        var repaired = false
        while (true) {
            var path = "/api/v1/nodes"
            // force/full：不带 version，服务端必定走全量分支
            if (!full && SyncStore.lastVersion > 0) path += "?version=${SyncStore.lastVersion}"
            Logs.d("sync pull: $reason${if (full) " (force)" else ""} $path")

            val r = SyncApi.get(session.server, path, session.token)
            val repair = sessionMutex.withLock {
                if (SyncStore.session() != session) return
                if (!r.ok) {
                    fail(r)
                    return
                }
                val obj = try {
                    JSONObject(r.body ?: "{}")
                } catch (e: Exception) {
                    JSONObject()
                }
                val version = when (val raw = obj.opt("version")) {
                    is Int -> raw.toLong()
                    is Long -> raw
                    else -> -1L
                }
                val invalid = "节点列表不完整，已保留本地配置"
                require(version >= 0) { invalid }
                if (obj.opt("unchanged") == true) {
                    require(!full && version > 0 && version == SyncStore.lastVersion) { invalid }
                    // 服务端说版本没变。这只能说明它那边没改动，不能说明本机还是完好的：
                    // 用户可能删过节点，App 数据也可能被清过。发现本地缺东西就立刻强制拉一次，
                    // 否则本地会永远停在这个缺口上。
                    val throttled = System.currentTimeMillis() - lastRepairAt < REPAIR_THROTTLE_MS
                    if (!repaired && hasMissingLocalNodes() && !throttled) {
                        lastRepairAt = System.currentTimeMillis()
                        repaired = true
                        full = true
                        Logs.d("sync unchanged 但本地缺节点，强制全量重拉")
                        return@withLock true
                    }
                    // 注意：unchanged 也要刷新确认时间，见 finish()
                    finish(Stats(), unchanged = true)
                    return
                }
                val arr = requireNotNull(obj.optJSONArray("nodes")) { invalid }
                require(obj.opt("count") == arr.length()) { invalid }
                val ids = HashSet<String>()
                for (i in 0 until arr.length()) {
                    val entry = requireNotNull(arr.optJSONObject(i)) { invalid }
                    val id = (entry.opt("id") as? String).orEmpty().trim()
                    require(id.isNotEmpty() && ids.add(id) && !(entry.opt("link") as? String).isNullOrBlank()) { invalid }
                }
                val stats = applyNodes(version, arr)
                finish(stats, unchanged = false)
                TrafficReporter.requestReport()
                false
            }
            if (repair) continue
            return
        }
    }

    /**
     * 本地落地记录里有节点，但对应的实体已经不在了（用户手动删了、App 数据被清过）。
     * 这是唯一需要绕过服务端 `unchanged` 判断的信号。
     */
    private fun hasMissingLocalNodes(): Boolean {
        if (SyncStore.nodes.isEmpty()) return false
        for (ref in SyncStore.nodes.values.toList()) {
            if (ProfileManager.getProfile(ref.localId) == null) return true
        }
        return false
    }

    private suspend fun applyNodes(version: Long, arr: JSONArray): Stats {
        var created = 0
        var updated = 0
        var removed = 0
        var skipped = 0

        val alive = HashSet<String>()
        val groupIds = HashMap<String, Long>()
        SagerDatabase.groupDao.allGroups().forEach { groupIds[it.name ?: ""] = it.id }

        for (i in 0 until arr.length()) {
            val o = arr.optJSONObject(i) ?: continue
            val id = o.optString("id").trim()
            val link = o.optString("link").trim()
            if (id.isEmpty() || link.isEmpty()) {
                skipped++
                continue
            }
            alive.add(id)

            val hash = sha1(link)
            val ref = SyncStore.nodes[id]
            val existing = ref?.let { SagerDatabase.proxyDao.getById(it.localId) }
            if (existing != null && ref.hash == hash) {
                val gid = ensureGroup(groupIds, o.optString("group"))
                if (existing.groupId != gid) {
                    existing.groupId = gid
                    ProfileManager.updateProfile(existing)
                    updated++
                }
                continue
            }

            val bean = LinkParser.parse(link)
            if (bean == null) {
                skipped++
                // 解析不了且本地没有对应实体：这条记录永远无法落地，留着会让
                // hasMissingLocalNodes() 恒为真 → 触发无休止的强制重拉。
                // 直接丢掉引用；管理员修好链接后服务端版本会变，届时自然会重新建。
                if (existing == null) SyncStore.nodes.remove(id)
                Logs.w("skip unparsable node: $id")
                continue
            }

            // 单条节点失败不能拖垮整轮拉取：记日志后继续
            val result = runCatching {
                val gid = ensureGroup(groupIds, o.optString("group"))
                if (existing != null) {
                    existing.putBean(bean)
                    existing.groupId = gid
                    ProfileManager.updateProfile(existing)
                    SyncStore.nodes[id] = SyncStore.NodeRef(existing.id, hash)
                    updated++
                } else {
                    val profile = ProfileManager.createProfile(gid, bean)
                    SyncStore.nodes[id] = SyncStore.NodeRef(profile.id, hash)
                    created++
                }
            }
            if (result.isFailure) {
                skipped++
                Logs.w("apply node failed: $id")
            }
        }

        // 服务端已删除或已禁用（禁用不下发）
        deferredRemoval = false
        val gone = SyncStore.nodes.keys.filter { it !in alive }
        for (id in gone) {
            val ref = SyncStore.nodes[id] ?: continue
            val profile = SagerDatabase.proxyDao.getById(ref.localId)
            if (profile == null) {
                SyncStore.nodes.remove(id)
                continue
            }
            if (DataStore.serviceState.started && (DataStore.selectedProxy == profile.id || DataStore.currentProfile == profile.id)) {
                deferredRemoval = true
                SyncStore.nodes[id] = ref.copy(hash = "")
                // 正在用这条节点：等用户切走后再删，避免连接被打断
                Logs.w("keep selected profile for later removal: ${profile.displayName()}")
                continue
            }
            ProfileManager.deleteProfile(profile.groupId, profile.id)
            SyncStore.nodes.remove(id)
            removed++
        }

        SyncStore.lastVersion = if (deferredRemoval) 0L else version
        SyncStore.lastCount = arr.length()
        SyncStore.lastSyncAt = System.currentTimeMillis()
        SyncStore.lastError = ""
        return Stats(created, updated, removed, skipped)
    }

    private suspend fun ensureGroup(cache: HashMap<String, Long>, rawName: String): Long {
        val name = rawName.trim().ifEmpty { DEFAULT_GROUP }
        cache[name]?.let { return it }

        val existing = SagerDatabase.groupDao.allGroups().firstOrNull { it.name == name }
        if (existing != null) {
            cache[name] = existing.id
            return existing.id
        }
        val group = GroupManager.createGroup(ProxyGroup(name = name))
        cache[name] = group.id
        return group.id
    }

    private fun finish(stats: Stats, unchanged: Boolean) {
        retryDelayMs = 5_000
        state = State.IDLE
        SyncStore.lastError = ""
        if (unchanged) {
            // 服务端确认版本没变，等于本次拉取有效：刷新确认时间。
            // 否则用户点「立即拉取」后「上次拉取」的时间戳纹丝不动，看起来像没生效。
            SyncStore.lastSyncAt = System.currentTimeMillis()
        }
        lastMessage = when {
            unchanged -> "已是最新（${SyncStore.lastCount} 个节点）"
            stats.changed -> buildString {
                append("已更新：新增 ${stats.created} · 更新 ${stats.updated} · 删除 ${stats.removed}")
                if (stats.skipped > 0) append("，${stats.skipped} 条无法解析")
            }

            else -> "已是最新（${SyncStore.lastCount} 个节点）"
        }
        notifyChanged()
    }

    private fun fail(r: SyncApi.Result) {
        if (r.status == 401) {
            clearSession(r.error.ifEmpty { "登录已失效，请重新登录" })
            return
        }
        SyncStore.lastError = r.error
        state = if (r.networkError) State.OFFLINE else State.ERROR
        notifyChanged()
        // 网络错误与 5xx 都退避重试
        if (r.networkError || r.status >= 500) {
            retryJob?.cancel()
            retryJob = scope.launch {
                delay(retryDelayMs)
                retryDelayMs = (retryDelayMs * 2).coerceAtMost(300_000)
                if (loggedIn()) syncNow("retry")
            }
        }
    }

    // ---------- 工具 ----------

    private fun sha1(text: String): String {
        val bytes = MessageDigest.getInstance("SHA-1").digest(text.toByteArray())
        return bytes.joinToString("") { "%02x".format(it) }
    }

    private fun normalizeServer(input: String): String {
        var s = input.trim()
        if (s.isEmpty()) return ""
        if (!s.startsWith("http://", true) && !s.startsWith("https://", true)) s = "http://$s"
        while (s.endsWith("/")) s = s.dropLast(1)
        if (s.endsWith("/api/v1", true)) s = s.dropLast(7)
        if (!s.startsWith("http")) return ""
        return s
    }

    private fun formatTime(ms: Long): String {
        val fmt = java.text.SimpleDateFormat("MM-dd HH:mm:ss", java.util.Locale.getDefault())
        return fmt.format(java.util.Date(ms))
    }

    private fun notifyChanged() {
        SyncStore.saveNodes()
        onChange?.invoke()
    }
}
