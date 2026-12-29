package dev.zhishi.nas

import android.Manifest
import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.net.Uri
import android.os.Handler
import android.os.Looper
import android.os.SystemClock
import android.webkit.CookieManager
import android.widget.Toast
import androidx.documentfile.provider.DocumentFile
import java.io.IOException
import java.io.InputStream
import java.util.UUID
import java.util.concurrent.Executors

internal const val PREFS = "nas"
internal const val FOLDER = "folder"
internal const val STATUS = "phoneStatus"
private const val CHANNEL = "books"
private const val ACTIVE = 1
private const val DONE = 2

internal fun accessCookie(origin: String): String? =
    CookieManager.getInstance().getCookie("$origin/")?.split(';')
        ?.map { it.trim() }?.firstOrNull { it.startsWith("zhishi_access=") && it.length > 14 }

internal class PhoneDownloads : Service() {
    private val worker = Executors.newSingleThreadExecutor()
    private val main = Handler(Looper.getMainLooper())
    private val notifications by lazy { getSystemService(NotificationManager::class.java)!! }
    private val prefs by lazy { getSharedPreferences(PREFS, MODE_PRIVATE) }

    override fun onBind(intent: Intent?) = null

    override fun onCreate() {
        super.onCreate()
        notifications.createNotificationChannel(
            NotificationChannel(CHANNEL, "手机下载", NotificationManager.IMPORTANCE_LOW)
        )
    }

    override fun onStartCommand(intent: Intent, flags: Int, startId: Int): Int {
        val origin = requireNotNull(intent.getStringExtra("origin"))
        val host = requireNotNull(intent.getStringExtra("host"))
        val tree = requireNotNull(intent.data)
        val refs = requireNotNull(intent.getStringArrayListExtra("books"))
        val access = accessCookie(origin)
        startForeground(ACTIVE, notification("准备下载"))
        worker.execute {
            val result = downloadBatch(origin, host, access, tree, refs)
            main.post {
                prefs.edit().putString(STATUS, result).apply()
                if (stopSelfResult(startId)) stopForeground(STOP_FOREGROUND_REMOVE)
                if (notifications.areNotificationsEnabled()) {
                    notify(DONE, notification(result, complete = true))
                } else {
                    Toast.makeText(this, result, Toast.LENGTH_LONG).show()
                }
            }
        }
        return START_NOT_STICKY
    }

    private fun downloadBatch(origin: String, host: String, cookie: String?, tree: Uri, refs: List<String>): String {
        if (cookie == null) return "请重新解锁芝士读书"
        val directory = DocumentFile.fromTreeUri(this, tree) ?: return "请重新选择手机目录"
        var saved = 0
        var failure: String? = null
        for (ref in refs) {
            if (Thread.currentThread().isInterrupted) break
            try {
                if (cookie != accessCookie(origin)) throw DownloadError("请重新解锁芝士读书")
                if (!directory.canWrite()) throw DownloadError("请重新选择手机目录")
                val position = "第 " + (saved + 1) + " / " + refs.size + " 本"
                update(position)
                Transfer.download(origin, host, cookie, ref) { name, input, total ->
                    var last = 0L
                    saveDocument(this, directory, name, input, total) { bytes ->
                        val now = SystemClock.elapsedRealtime()
                        if (now - last >= 1000) {
                            val percent = if (total > 0) (bytes * 100 / total).toInt() else null
                            update(position + (percent?.let { " · $it%" } ?: ""), percent)
                            last = now
                        }
                    }
                }
                saved++
            } catch (e: DownloadError) {
                failure = e.message
            } catch (_: IOException) {
                failure = "传输中断，请检查网络和手机空间"
            } catch (_: SecurityException) {
                failure = "请重新选择手机目录"
            }
            // Don't request further books after a quota, access or storage failure.
            if (failure != null) break
        }
        return if (failure == null && saved == refs.size) "已保存 $saved 本到手机"
        else "已保存 $saved / " + refs.size + " 本 · " + (failure ?: "下载中止")
    }

    private fun update(label: String, progress: Int? = null) {
        prefs.edit().putString(STATUS, label).apply()
        notify(ACTIVE, notification(label, progress))
    }

    private fun notify(id: Int, value: Notification) {
        if (checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) == PackageManager.PERMISSION_GRANTED)
            notifications.notify(id, value)
    }

    private fun notification(text: String, percent: Int? = null, complete: Boolean = false): Notification {
        val open = PendingIntent.getActivity(
            this, 0, Intent(this, MainActivity::class.java).addFlags(Intent.FLAG_ACTIVITY_SINGLE_TOP),
            PendingIntent.FLAG_IMMUTABLE
        )
        return Notification.Builder(this, CHANNEL)
            .setSmallIcon(if (complete) android.R.drawable.stat_sys_download_done else android.R.drawable.stat_sys_download)
            .setContentTitle("手机下载")
            .setContentText(text)
            .setContentIntent(open)
            .setAutoCancel(complete)
            .setOnlyAlertOnce(true)
            .setOngoing(!complete)
            .apply { if (!complete) setProgress(100, percent ?: 0, percent == null) }
            .build()
    }

    override fun onDestroy() {
        worker.shutdownNow()
        super.onDestroy()
    }

    override fun onTimeout(startId: Int, fgsType: Int) {
        prefs.edit().putString(STATUS, "已达到系统后台下载时限").apply()
        stopSelf()
    }
}

internal fun saveDocument(context: Context, directory: DocumentFile, filename: String,
                          input: InputStream, size: Long, progress: (Long) -> Unit) {
    val file = directory.createFile("application/octet-stream", "zhishi-" + UUID.randomUUID() + ".part")
        ?: throw DownloadError("无法创建临时文件")
    var finished = false
    try {
        val out = context.contentResolver.openOutputStream(file.uri, "w")
            ?: throw DownloadError("手机目录不可写")
        out.use { Transfer.copy(input, it, size, progress) }
        val unique = FileNames.uniqueFinalName(filename) { directory.findFile(it) != null }
        if (!file.renameTo(unique)) throw DownloadError("保存失败，请换用手机本地文件夹")
        finished = true
    } finally {
        if (!finished && !file.delete()) throw DownloadError("请清理手机目录中的 .part 文件")
    }
}
