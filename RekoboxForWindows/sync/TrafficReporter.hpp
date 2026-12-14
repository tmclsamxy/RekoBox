#pragma once
#include <QJsonObject>
#include <QQueue>

#include <QHash>
#include <QJsonArray>
#include <QJsonObject>
#include <QMutex>
#include <QObject>
#include <QPair>
#include <QSet>
#include <QString>
#include <QTimer>

#include <atomic>

// 流量与访问目标上报：把「本机在**云端节点**上用了多少」报给 rekosync 服务端。
//
// 数据来源（全在本地，不需要服务端参与转发）：
//   · 节点实体的累计流量 ProxyEntity::traffic_data（TrafficLooper 每秒从内核拿增量累加）
//   · 核心的连接记录（go/singbox-neko/connections.go 的 tracker），带每条连接的目标域名/IP
//
// 三条硬规则：
//   1. 只报**增量**。记住上次上报时的累计值，取差；计数器被重置（比上次小）时只重记基线，
//      绝不把 0→当前 当成增量，否则一次重置就会凭空多出几百 GB。
//   2. 只报**云端节点**（sync_id 形如 "srv:<服务端节点 id>"）。本地自建节点服务端没有 id，
//      报上去也归不了档。
//   3. 上报成功（2xx）才清缓冲。失败就把这批放回缓冲等下一轮，宁可重复一次也不丢。
//
// 节奏：每 60 秒汇总一次；停止代理时补报一次。未登录时不上报，也不攒历史（登录前的流量不追溯）。
//
// 线程：本对象活在 UI 线程（SyncEngine::init 里创建），定时器也在那儿跑；
// noteConnections() 由采集线程（TrafficLooper::Loop）调用，所以它只碰互斥量保护的数据，
// 不发信号、不碰 QObject 成员状态。

namespace NekoGui_sync {

    class TrafficReporter : public QObject {
    public:
        static TrafficReporter *instance();

        // 主窗口初始化后调用一次（SyncEngine::init 里），晚到也无副作用
        void init();

        // 采集线程每轮把连接列表递进来（可为空数组）。线程安全。
        static void noteConnections(const QJsonArray &connList);

        // 采集线程用：现在要不要连接列表（只有登录后需要，免得白跑 gRPC）
        static bool wantsDestinations();

        // 立即汇总并上报一次（停止代理 / 退出时用）。可以从任意线程调用。
        static void requestFlush();

    private:
        explicit TrafficReporter(QObject *parent = nullptr);

        // 从节点实体取累计值、算增量，并把连接记录里的目标并进缓冲
        void collect();

        // 拼包并 POST；没有待发数据时直接返回
        void send();
        void sendHead();

        void collectAndSend();

        mutable QMutex mu;
        // 待发缓冲
        QHash<QString, QPair<qint64, qint64>> pending; // 服务端节点 id -> (上行, 下行) 字节
        QHash<QString, QString> pendingNames;          // 服务端节点 id -> 节点名（展示用）
        QHash<QString, int> pendingDests;              // 域名/IP -> 次数
        // 基线：本地实体 id -> 上次看到的累计值
        QHash<int, QPair<qint64, qint64>> baseline;
        // 连接去重：连接记录里的 ID 在一个内核进程内单调递增
        QSet<quint64> seenConns;
        QString sessionToken;
        QQueue<QJsonObject> batches;
        bool sending = false;

        QTimer timer;
        std::atomic<bool> active{false}; // 采集线程读：要不要连接列表
        QString lastErr;                 // 只在失败原因变化时打一条日志，不刷屏
    };

} // namespace NekoGui_sync
