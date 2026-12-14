package io.rekobox.android.sync

import android.os.SystemClock
import io.rekobox.android.database.DataStore
import io.rekobox.android.database.SagerDatabase
import io.rekobox.android.ktx.Logs
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.launch
import kotlinx.coroutines.withTimeoutOrNull
import org.json.JSONArray
import org.json.JSONObject
import java.time.LocalDate
import java.util.UUID

/** Reports incremental traffic from Room in the process that owns the sync session. */
internal object TrafficReporter {
    private const val MAX_ITEMS = 300
    private const val MAX_BYTES_PER_ITEM = 1L shl 50
    private const val RETRY_MIN_MS = 5_000L
    private const val RETRY_MAX_MS = 300_000L

    private data class Counter(val node: String, val up: Long, val down: Long)
    private data class Pending(val up: Long, val down: Long, val name: String)

    private val requests = Channel<CompletableDeferred<Unit>?>(
        Channel.CONFLATED,
        onUndeliveredElement = { it?.complete(Unit) },
    )
    private val baseline = HashMap<Long, Counter>()
    private val byDate = linkedMapOf<LocalDate, LinkedHashMap<String, Pending>>()
    private data class Batch(val id: String, val items: Map<String, Pending>)
    private var retryBatch: Batch? = null
    private var session: SyncStore.Session? = null
    private var retryAt = 0L
    private var retryDelay = RETRY_MIN_MS

    fun requestReport(completion: CompletableDeferred<Unit>? = null) {
        requests.trySend(completion)
    }

    init {
        CoroutineScope(Dispatchers.IO).launch {
            SyncEngine.init()
            while (true) {
                val completion = if (retryAt != 0L) {
                    val delayMs = (retryAt - SystemClock.elapsedRealtime()).coerceAtLeast(1)
                    withTimeoutOrNull(delayMs) { requests.receive() }
                } else {
                    requests.receive()
                }
                try {
                    collectAndSend()
                } catch (e: CancellationException) {
                    throw e
                } catch (e: Exception) {
                    Logs.w(e)
                    scheduleRetry()
                } finally {
                    completion?.complete(Unit)
                }
            }
        }
    }

    private suspend fun collectAndSend() {
        val (currentSession, nodes) = SyncEngine.trafficSnapshot()
        val enabled = DataStore.profileTrafficStatistics
        if (session != currentSession || !enabled) {
            session = currentSession
            baseline.clear()
            byDate.clear()
            retryBatch = null
            resetRetry()
        }
        if (currentSession == null || !enabled) return

        collect(nodes)
        if (SystemClock.elapsedRealtime() < retryAt) return
        retryAt = 0L
        send(currentSession)
    }

    private fun collect(nodes: Map<Long, String>) {
        val date = LocalDate.now()
        val seen = HashSet<Long>()
        for (ids in nodes.keys.chunked(MAX_ITEMS)) {
            for (profile in SagerDatabase.proxyDao.getEntities(ids)) {
                val node = nodes.getValue(profile.id)
                val current = Counter(node, profile.tx.coerceAtLeast(0), profile.rx.coerceAtLeast(0))
                val previous = baseline.put(profile.id, current)
                seen.add(profile.id)
                if (previous?.node != node) continue

                val up = (current.up - previous.up).coerceAtLeast(0)
                val down = (current.down - previous.down).coerceAtLeast(0)
                if (up == 0L && down == 0L) continue

                val pending = byDate.getOrPut(date) { linkedMapOf() }
                val old = pending[node]
                val name = runCatching { profile.displayName() }.getOrNull().orEmpty()
                pending[node] = Pending(
                    up + (old?.up ?: 0),
                    down + (old?.down ?: 0),
                    name.ifBlank { old?.name.orEmpty() },
                )
            }
        }
        baseline.keys.retainAll(seen)
    }

    private suspend fun send(currentSession: SyncStore.Session) {
        while (byDate.isNotEmpty() && SyncStore.session() == currentSession &&
            DataStore.profileTrafficStatistics
        ) {
            val (date, pending) = byDate.entries.first()
            val batch = retryBatch ?: Batch(UUID.randomUUID().toString(), pending.entries.take(MAX_ITEMS).associate { (node, item) ->
                node to item.copy(
                    up = item.up.coerceAtMost(MAX_BYTES_PER_ITEM),
                    down = item.down.coerceAtMost(MAX_BYTES_PER_ITEM),
                )
            }).also { retryBatch = it }
            val items = JSONArray()
            for ((node, item) in batch.items) {
                items.put(JSONObject().put("node", node).put("name", item.name)
                    .put("up", item.up).put("down", item.down))
            }
            val payload = JSONObject().put("date", date.toString()).put("items", items)
            val result = SyncApi.post(
                currentSession.server, "/api/v1/traffic/report", currentSession.token, payload, batch.id,
            )
            if (result.code == "stale_date") {
                byDate.remove(date)
                retryBatch = null
                resetRetry()
                continue
            }
            if (!result.ok || runCatching { JSONObject(result.body.orEmpty()).opt("ok") }.getOrNull() != true) {
                if (result.status == 401) {
                    SyncEngine.expireSession(currentSession, result.error)
                } else {
                    Logs.w("traffic report failed: ${result.status} ${result.error}")
                    scheduleRetry()
                }
                return
            }

            retryBatch = null
            for ((node, sent) in batch.items) {
                val original = pending.getValue(node)
                val up = original.up - sent.up
                val down = original.down - sent.down
                pending.remove(node)
                if (up != 0L || down != 0L) pending[node] = original.copy(up = up, down = down)
            }
            if (pending.isEmpty()) byDate.remove(date)
            resetRetry()
        }
    }

    private fun resetRetry() {
        retryAt = 0L
        retryDelay = RETRY_MIN_MS
    }

    private fun scheduleRetry() {
        retryAt = SystemClock.elapsedRealtime() + retryDelay
        retryDelay = (retryDelay * 2).coerceAtMost(RETRY_MAX_MS)
    }
}
