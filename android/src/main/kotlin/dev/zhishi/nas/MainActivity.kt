package dev.zhishi.nas

import android.Manifest
import android.app.Activity
import android.app.AlertDialog
import android.content.Intent
import android.content.SharedPreferences
import android.content.pm.PackageManager
import android.graphics.Bitmap
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.provider.DocumentsContract
import android.text.InputType
import android.view.WindowInsets
import android.webkit.CookieManager
import android.webkit.WebChromeClient
import android.webkit.WebMessage
import android.webkit.WebMessagePort
import android.webkit.WebResourceError
import android.webkit.WebResourceRequest
import android.webkit.WebView
import android.webkit.WebViewClient
import android.widget.EditText
import android.widget.FrameLayout
import android.widget.Toast
import android.window.OnBackInvokedDispatcher
import org.json.JSONException
import org.json.JSONObject

private const val DIRECTORY = 1
private const val NOTIFICATIONS = 2
private const val NETWORK = 3
private const val GRANTS = Intent.FLAG_GRANT_READ_URI_PERMISSION or Intent.FLAG_GRANT_WRITE_URI_PERMISSION

class MainActivity : Activity() {
    private val prefs by lazy { getSharedPreferences(PREFS, MODE_PRIVATE) }
    private lateinit var page: WebView
    private var origin = ""
    private var port: WebMessagePort? = null
    private var pending: Intent? = null
    private var connected = false
    private var prompt: AlertDialog? = null
    private val statusChanged = SharedPreferences.OnSharedPreferenceChangeListener { _, key ->
        if (key == STATUS && connected) sendState()
    }

    override fun onCreate(state: Bundle?) {
        super.onCreate(state)
        page = WebView(this)
        val frame = FrameLayout(this)
        frame.addView(page)
        setContentView(frame)
        frame.setOnApplyWindowInsetsListener { view, insets ->
            val edge = insets.getInsets(WindowInsets.Type.systemBars() or
                WindowInsets.Type.displayCutout() or WindowInsets.Type.ime())
            view.setPadding(edge.left, edge.top, edge.right, edge.bottom)
            WindowInsets.CONSUMED
        }
        configurePage()
        prefs.registerOnSharedPreferenceChangeListener(statusChanged)
        onBackInvokedDispatcher.registerOnBackInvokedCallback(OnBackInvokedDispatcher.PRIORITY_DEFAULT) {
            if (connected) send(JSONObject().put("type", "back")) else editServer()
        }
        origin = prefs.getString("origin", null).orEmpty()
        if (origin.isEmpty()) editServer() else connect()
    }

    private fun connect() {
        if (Build.VERSION.SDK_INT >= 37 && checkSelfPermission(Manifest.permission.ACCESS_LOCAL_NETWORK) != PackageManager.PERMISSION_GRANTED) {
            requestPermissions(arrayOf(Manifest.permission.ACCESS_LOCAL_NETWORK), NETWORK)
        } else page.loadUrl("$origin/")
    }

    private fun editServer(message: String? = null) {
        if (isFinishing || isDestroyed || prompt?.isShowing == true) return
        val input = EditText(this).apply {
            id = android.R.id.edit
            hint = "https://nas.example.com"
            inputType = InputType.TYPE_CLASS_TEXT or InputType.TYPE_TEXT_VARIATION_URI
            setSingleLine()
            setText(origin)
            selectAll()
        }
        val margin = (24 * resources.displayMetrics.density).toInt()
        val dialog = AlertDialog.Builder(this)
            .setTitle("NAS 地址")
            .setMessage(message)
            .setPositiveButton("连接", null)
            .setNegativeButton("取消") { _, _ -> if (!connected) finish() }
            .setOnCancelListener { if (!connected) finish() }
            .create()
        prompt = dialog
        dialog.setView(input, margin, margin / 2, margin, 0)
        dialog.show()
        dialog.getButton(AlertDialog.BUTTON_POSITIVE).setOnClickListener {
            val value = serverOrigin(input.text.toString())
            if (value == null) {
                input.error = "请输入完整的 HTTP 或 HTTPS 服务地址"
                return@setOnClickListener
            }
            dialog.dismiss()
            if (origin != value) {
                detachPort()
                origin = value
                prefs.edit().putString("origin", value).apply()
                // Cookies are shared across ports on the same host. Start the new server locked.
                CookieManager.getInstance().removeAllCookies { connect() }
            } else connect()
        }
    }

    private fun configurePage() {
        page.settings.apply {
            javaScriptEnabled = true
            allowFileAccess = false
            allowContentAccess = false
            cacheMode = android.webkit.WebSettings.LOAD_NO_CACHE
        }
        CookieManager.getInstance().setAcceptThirdPartyCookies(page, false)
        // Let the NAS page display its account sign-out confirmation.
        page.webChromeClient = WebChromeClient()
        page.webViewClient = object : WebViewClient() {
            override fun shouldOverrideUrlLoading(view: WebView, request: WebResourceRequest): Boolean =
                !request.isForMainFrame || !isHome(request.url.toString())

            override fun onPageStarted(view: WebView, url: String, icon: Bitmap?) {
                detachPort()
            }

            override fun onReceivedError(view: WebView, request: WebResourceRequest, error: WebResourceError) {
                if (request.isForMainFrame && isHome(request.url.toString())) editServer("无法连接 NAS，请检查地址和网络")
            }

            override fun onPageFinished(view: WebView, url: String) {
                if (!isHome(url) || port != null || prompt?.isShowing == true) return
                val channels = page.createWebMessageChannel()
                port = channels[0]
                channels[0].setWebMessageCallback(object : WebMessagePort.WebMessageCallback() {
                    override fun onMessage(channel: WebMessagePort, message: WebMessage) {
                        if (port !== channels[0]) return
                        try {
                            handle(JSONObject(message.data.orEmpty()))
                        } catch (_: JSONException) {
                            reply(error = "无效的下载请求")
                        }
                    }
                })
                page.postWebMessage(WebMessage("zhishi-client", arrayOf(channels[1])), Uri.parse(origin))
                page.postDelayed({
                    if (port === channels[0] && !connected && !isFinishing) editServer("请使用支持手机下载的芝士读书服务")
                }, 5000)
            }
        }
    }

    private fun isHome(url: String) = url.substringBefore('#') == "$origin/"

    private fun handle(input: JSONObject) {
        when (input.getString("type")) {
            "ready" -> { connected = true; sendState() }
            "server" -> editServer()
            "folder" -> pickFolder()
            "exit" -> moveTaskToBack(true)
            "download" -> {
                val host = input.getString("host")
                val books = input.getJSONArray("books")
                if (books.length() !in 1..120 || !host.matches(Regex("[a-zA-Z0-9.-]{1,253}")))
                    return reply(error = "下载参数无效")
                val refs = ArrayList<String>()
                for (index in 0 until books.length()) {
                    val book = books.getJSONObject(index)
                    val ref = book.getString("id") + "/" + book.getString("hash")
                    if (!Transfer.valid(ref)) return reply(error = "无效的图书编号")
                    if (ref !in refs) refs.add(ref)
                }
                if (accessCookie(origin) == null) return reply(error = "请重新解锁芝士读书")
                pending = Intent(this, PhoneDownloads::class.java)
                    .putExtra("origin", origin).putExtra("host", host)
                    .putStringArrayListExtra("books", refs)
                if (folder() == null) pickFolder() else prepareDownload()
            }
        }
    }

    private fun folder(): Uri? {
        val saved = prefs.getString(FOLDER, null) ?: return null
        return contentResolver.persistedUriPermissions.firstOrNull {
            it.uri.toString() == saved && it.isReadPermission && it.isWritePermission
        }?.uri
    }

    private fun pickFolder() {
        val choice = Intent(Intent.ACTION_OPEN_DOCUMENT_TREE)
            .addFlags(GRANTS or Intent.FLAG_GRANT_PERSISTABLE_URI_PERMISSION)
        folder()?.let { choice.putExtra(DocumentsContract.EXTRA_INITIAL_URI, it) }
        startActivityForResult(choice, DIRECTORY)
    }

    override fun onActivityResult(code: Int, result: Int, data: Intent?) {
        super.onActivityResult(code, result, data)
        if (code != DIRECTORY) return
        val uri = data?.data
        if (result != RESULT_OK || uri == null) {
            if (pending != null) reply()
            return
        }
        try {
            contentResolver.takePersistableUriPermission(uri, GRANTS)
        } catch (_: SecurityException) {
            val message = "请选一个可写的手机文件夹"
            if (pending != null) reply(error = message) else Toast.makeText(this, message, Toast.LENGTH_LONG).show()
            return
        }
        prefs.edit().putString(FOLDER, uri.toString()).apply()
        sendState()
        if (pending != null) prepareDownload()
    }

    private fun prepareDownload() {
        if (!prefs.getBoolean("asked", false) &&
            checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED) {
            prefs.edit().putBoolean("asked", true).apply()
            requestPermissions(arrayOf(Manifest.permission.POST_NOTIFICATIONS), NOTIFICATIONS)
        } else startDownload()
    }

    override fun onRequestPermissionsResult(code: Int, permissions: Array<out String>, grantResults: IntArray) {
        super.onRequestPermissionsResult(code, permissions, grantResults)
        when (code) {
            NETWORK -> page.loadUrl("$origin/")
            NOTIFICATIONS -> startDownload()
        }
    }

    private fun startDownload() {
        val work = pending ?: return
        val tree = folder() ?: return reply(error = "请重新选择手机下载目录")
        work.data = tree
        try {
            startForegroundService(work)
            reply(work.getStringArrayListExtra("books")!!.size)
        } catch (_: android.app.ForegroundServiceStartNotAllowedException) {
            reply(error = "请回到前台重试")
        }
    }

    private fun reply(count: Int = 0, error: String? = null) {
        pending = null
        send(JSONObject().put("type", "download").put("accepted", count).put("error", error))
    }

    private fun sendState() {
        val name = folder()?.let { DocumentsContract.getTreeDocumentId(it).substringAfter(':') }
        send(JSONObject().put("type", "state").put("folder", name)
            .put("status", prefs.getString(STATUS, "")))
    }

    private fun send(value: JSONObject) {
        port?.postMessage(WebMessage(value.toString()))
    }

    private fun detachPort() {
        port?.close()
        port = null
        pending = null
        connected = false
    }

    override fun onDestroy() {
        prefs.unregisterOnSharedPreferenceChangeListener(statusChanged)
        prompt?.dismiss()
        detachPort()
        (page.parent as? FrameLayout)?.removeView(page)
        page.destroy()
        super.onDestroy()
    }
}
