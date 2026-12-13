package io.rekobox.android.sync

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import io.rekobox.android.SagerNet
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
import kotlinx.coroutines.withTimeoutOrNull

/** Sends committed traffic snapshots from the proxy process to the account process. */
class TrafficReportReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        val broadcast = goAsync()
        val completion = CompletableDeferred<Unit>()
        TrafficReporter.requestReport(completion)
        CoroutineScope(Dispatchers.Default).launch {
            try {
                withTimeoutOrNull(8_000L) { completion.await() }
            } finally {
                broadcast.finish()
            }
        }
    }

    companion object {
        fun requestReport() {
            val app = SagerNet.application
            app.sendBroadcast(Intent(app, TrafficReportReceiver::class.java))
        }
    }
}
