#include "TrafficReporter.hpp"

#include <QDate>
#include <QDebug>
#include <QMetaObject>

#include <algorithm>

#include "db/Database.hpp"
#include "db/ProxyEntity.hpp"
#include "main/NekoGui.hpp"
#include "sync/SyncEngine.hpp"

namespace NekoGui_sync {

    namespace {
        // 由 init() 在 UI 线程创建；采集线程只读这个指针，不负责创建
        TrafficReporter *g_instance = nullptr;

        constexpr int kIntervalMs = 60 * 1000;      // 上报周期
        constexpr int kMaxItemsPerReport = 300;     // 与服务端 trafficMaxItemsPerReport 对齐
        constexpr int kMaxHostsPerReport = 400;     // 与服务端 trafficMaxHostsPerReport 对齐
        constexpr int kMaxPendingDests = 800;       // 本地最多攒多少个不同目标
        constexpr int kMaxSeenConns = 4000;         // 连接去重表的上限

        // 目标域名归一化：小写、去协议、去端口、去 path、去结尾点。
        // 与服务端 normalizeHost 保持一致，两边都做一遍是为了展示口径统一。
        QString NormalizeHost(const QString &raw) {
            auto h = raw.trimmed().toLower();
            if (h.isEmpty()) return {};
            const auto scheme = h.indexOf(QStringLiteral("://"));
            if (scheme >= 0) h = h.mid(scheme + 3);
            for (const auto &sep: {QChar('/'), QChar('?'), QChar('#')}) {
                const auto i = h.indexOf(sep);
                if (i >= 0) h = h.left(i);
            }
            const auto at = h.lastIndexOf('@');
            if (at >= 0) h = h.mid(at + 1);
            if (h.startsWith('[')) {
                const auto close = h.indexOf(']');
                if (close > 0) h = h.mid(1, close - 1);
            } else if (h.count(':') == 1) {
                const auto i = h.lastIndexOf(':');
                const auto port = h.mid(i + 1);
                bool digits = !port.isEmpty();
                for (const auto &c: port) {
                    if (c < '0' || c > '9') {
                        digits = false;
                        break;
                    }
                }
                if (digits) h = h.left(i);
            }
            while (h.endsWith('.')) h.chop(1);
            if (h.size() > 253) h = h.left(253);
            return h;
        }
    } // namespace

    TrafficReporter *TrafficReporter::instance() {
        if (g_instance == nullptr) g_instance = new TrafficReporter;
        return g_instance;
    }

    TrafficReporter::TrafficReporter(QObject *parent) : QObject(parent) {
        timer.setInterval(kIntervalMs);
        // 单次上报很短，没必要固定节拍：跑完再从新计时，避免堆积
        timer.setSingleShot(false);
        connect(&timer, &QTimer::timeout, this, &TrafficReporter::collectAndSend);
    }

    void TrafficReporter::init() {
        // 先跑一轮：把当前累计值记成基线，免得把「启动前用掉的流量」当成增量报上去
        collect();
        timer.start();
    }

    // ---- 采集线程入口 ----
    void TrafficReporter::noteConnections(const QJsonArray &connList) {
        if (g_instance == nullptr || connList.isEmpty()) return;
        if (!g_instance->active.load(std::memory_order_relaxed)) return;

        quint64 snapMax = 0;
        for (const auto &v: connList) {
            const auto id = static_cast<quint64>(v.toObject().value(QStringLiteral("ID")).toDouble());
            if (id > snapMax) snapMax = id;
        }

        QMutexLocker lk(&g_instance->mu);
        // 内核重启后连接 ID 从头开始，这时清掉去重表，否则新连接全被当成旧的
        if (snapMax < g_instance->maxConnId) g_instance->seenConns.clear();
        if (snapMax > g_instance->maxConnId) g_instance->maxConnId = snapMax;

        for (const auto &v: connList) {
            const auto o = v.toObject();
            const auto id = static_cast<quint64>(o.value(QStringLiteral("ID")).toDouble());
            if (id == 0 || g_instance->seenConns.contains(id)) continue;
            g_instance->seenConns.insert(id);

            const auto host = NormalizeHost(o.value(QStringLiteral("Dest")).toString());
            if (host.isEmpty() || host == QStringLiteral("localhost")) continue;
            if (g_instance->pendingDests.size() >= kMaxPendingDests &&
                !g_instance->pendingDests.contains(host)) {
                continue; // 到上限后只累加已有的目标
            }
            g_instance->pendingDests[host] += 1;
        }

        if (g_instance->seenConns.size() > kMaxSeenConns) {
            // 只保留最近的一批，够去重就行
            QSet<quint64> kept;
            for (const auto &id: g_instance->seenConns) {
                if (id > g_instance->maxConnId - kMaxSeenConns) kept.insert(id);
            }
            g_instance->seenConns = kept;
        }
    }

    bool TrafficReporter::wantsDestinations() {
        return g_instance != nullptr && g_instance->active.load(std::memory_order_relaxed);
    }

    void TrafficReporter::requestFlush() {
        if (g_instance == nullptr) return;
        auto *self = g_instance;
        // 调用方可能是采集线程（neko_stop），真正的活要回 UI 线程干
        QMetaObject::invokeMethod(self, [self] { self->collectAndSend(); }, Qt::QueuedConnection);
    }

    // ---- 汇总 ----

    void TrafficReporter::collect() {
        const bool online = SyncEngine::instance()->store()->loggedIn();
        active.store(online, std::memory_order_relaxed);

        QMutexLocker lk(&mu);
        if (!online) {
            // 未登录：不攒历史。登录后从登录那一刻开始算，不追溯登录前的流量。
            baseline.clear();
            pending.clear();
            pendingNames.clear();
            pendingDests.clear();
            return;
        }

        auto *pm = NekoGui::profileManager;
        if (pm == nullptr) return;

        QSet<int> alive;
        for (const auto &pair: pm->profiles) {
            const auto &ent = pair.second;
            if (!ent || !ent->traffic_data) continue;
            if (!ent->sync_id.startsWith(QStringLiteral("srv:"))) continue; // 只报云端节点
            const auto nodeId = ent->sync_id.mid(4);
            if (nodeId.isEmpty()) continue;

            alive.insert(pair.first);
            const qint64 up = ent->traffic_data->uplink;
            const qint64 down = ent->traffic_data->downlink;

            const auto it = baseline.find(pair.first);
            if (it == baseline.end()) {
                // 第一次见到：只记基线，不产生增量
                baseline.insert(pair.first, {up, down});
                continue;
            }
            qint64 du = up - it->first;
            qint64 dd = down - it->second;
            it->first = up;
            it->second = down;
            if (du <= 0 && dd <= 0) continue;
            // 计数器被重置（比基线小）：只重记基线，绝不把 0→当前 当成增量
            if (du < 0) du = 0;
            if (dd < 0) dd = 0;

            auto &acc = pending[nodeId];
            acc.first += du;
            acc.second += dd;
            if (ent->bean && !ent->bean->name.isEmpty() && !pendingNames.contains(nodeId)) {
                pendingNames.insert(nodeId, ent->bean->name);
            }
        }

        // 节点被删/换库后把陈旧基线清掉，避免 map 无限长
        for (auto it = baseline.begin(); it != baseline.end();) {
            if (!alive.contains(it.key())) {
                it = baseline.erase(it);
            } else {
                ++it;
            }
        }
    }

    void TrafficReporter::collectAndSend() {
        collect();
        send();
    }

    // ---- 上报 ----

    void TrafficReporter::send() {
        QJsonArray items;
        QJsonArray hosts;
        {
            QMutexLocker lk(&mu);
            if (pending.isEmpty() && pendingDests.isEmpty()) return;

            int n = 0;
            for (auto it = pending.constBegin(); it != pending.constEnd(); ++it) {
                if (n++ >= kMaxItemsPerReport) break;
                QJsonObject o;
                o.insert(QStringLiteral("node"), it.key());
                const auto name = pendingNames.value(it.key());
                if (!name.isEmpty()) o.insert(QStringLiteral("name"), name);
                o.insert(QStringLiteral("up"), static_cast<double>(it.value().first));
                o.insert(QStringLiteral("down"), static_cast<double>(it.value().second));
                items.append(o);
            }

            // 目标按次数降序，只发前 N 个（服务端也会再截一次）
            QList<QPair<QString, int>> dests;
            dests.reserve(pendingDests.size());
            for (auto it = pendingDests.constBegin(); it != pendingDests.constEnd(); ++it) {
                dests.append({it.key(), it.value()});
            }
            std::sort(dests.begin(), dests.end(), [](const auto &a, const auto &b) {
                if (a.second != b.second) return a.second > b.second;
                return a.first < b.first;
            });
            for (qsizetype i = 0; i < dests.size() && i < kMaxHostsPerReport; i++) {
                QJsonObject o;
                o.insert(QStringLiteral("host"), dests[i].first);
                o.insert(QStringLiteral("count"), dests[i].second);
                hosts.append(o);
            }

            // 取走：失败时由回调放回去
            pending.clear();
            pendingNames.clear();
            pendingDests.clear();
        }

        QJsonObject body;
        body.insert(QStringLiteral("date"), QDate::currentDate().toString(Qt::ISODate));
        body.insert(QStringLiteral("items"), items);
        body.insert(QStringLiteral("hosts"), hosts);

        SyncEngine::instance()->postTraffic(body, [this, items, hosts](bool ok, const QString &err) {
            QMutexLocker lk(&mu);
            if (ok) {
                lastErr.clear();
                return;
            }
            const auto reason = err.isEmpty() ? QStringLiteral("上报失败") : err;
            if (reason != lastErr) {
                // 服务器离线时会每轮都失败，只在原因变化时记一条，避免刷日志
                lastErr = reason;
                qWarning().noquote() << "[traffic] 上报失败：" << reason << "（数据已放回缓冲，下次重试）";
            }
            // 放回缓冲，下一轮重试。只按上限合并，宁可少记一点也不让内存无限涨。
            for (const auto &v: items) {
                const auto o = v.toObject();
                const auto node = o.value(QStringLiteral("node")).toString();
                if (node.isEmpty() || pending.size() >= kMaxItemsPerReport) continue;
                auto &acc = pending[node];
                acc.first += static_cast<qint64>(o.value(QStringLiteral("up")).toDouble());
                acc.second += static_cast<qint64>(o.value(QStringLiteral("down")).toDouble());
                const auto name = o.value(QStringLiteral("name")).toString();
                if (!name.isEmpty()) pendingNames.insert(node, name);
            }
            for (const auto &v: hosts) {
                const auto o = v.toObject();
                const auto host = o.value(QStringLiteral("host")).toString();
                if (host.isEmpty()) continue;
                if (pendingDests.size() >= kMaxPendingDests && !pendingDests.contains(host)) continue;
                pendingDests[host] += o.value(QStringLiteral("count")).toInt(1);
            }
        });
    }

} // namespace NekoGui_sync
