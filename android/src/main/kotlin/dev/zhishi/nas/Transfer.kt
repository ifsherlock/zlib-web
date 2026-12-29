package dev.zhishi.nas

import okhttp3.HttpUrl.Companion.toHttpUrlOrNull
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import java.io.IOException
import java.io.InputStream
import java.io.OutputStream
import java.util.concurrent.TimeUnit

internal fun serverOrigin(text: String): String? {
    val url = text.trim().toHttpUrlOrNull() ?: return null
    if (url.username.isNotEmpty() || url.password.isNotEmpty() ||
        url.encodedPath != "/" || url.query != null || url.fragment != null) return null
    return url.toString().removeSuffix("/")
}

internal class DownloadError(message: String) : IOException(message)

internal object Transfer {
    private const val MAX_SIZE = 2L shl 30
    private val ref = Regex("[A-Za-z0-9]{1,32}/[A-Za-z0-9]{1,64}")
    private val client = OkHttpClient.Builder()
        .followRedirects(false)
        .retryOnConnectionFailure(false)
        .readTimeout(90, TimeUnit.SECONDS)
        .build()

    fun valid(book: String) = ref.matches(book)

    private fun filename(header: String?): String {
        // A literal '+' is not a space in an RFC 5987 attachment name.
        val encoded = header?.contains("filename*=", ignoreCase = true) == true
        val value = FileNames.fromContentDisposition(if (encoded) header.replace("+", "%2B") else header)
            ?: throw DownloadError("文件名无效")
        if ('/' in value || '\\' in value || value == "." || value == "..") throw DownloadError("文件名无效")
        return FileNames.sanitize(value)
    }

    fun download(origin: String, host: String, cookie: String, book: String,
                 save: (String, InputStream, Long) -> Unit) {
        require(valid(book))
        val request = Request.Builder()
            .url("$origin/api/books/$book/file")
            .header("Cookie", cookie)
            .header("X-Book-Host", host)
            .post(ByteArray(0).toRequestBody())
            .build()
        client.newCall(request).execute().use { response ->
            if (response.code != 200) throw DownloadError(when (response.code) {
                401 -> "请重新解锁芝士读书"
                403 -> "请先登录图书账号"
                409 -> "书源或账号已更改，请刷新"
                422 -> "图书不可用，请检查登录和下载额度"
                413 -> "文件超过 2 GB"
                404, 405 -> "请更新 NAS 服务"
                else -> "服务异常（" + response.code + "）"
            })
            val body = response.body
            if (body.contentType()?.toString() != "application/octet-stream")
                throw DownloadError("服务没有返回图书文件")
            save(filename(response.header("Content-Disposition")), body.byteStream(), body.contentLength())
        }
    }

    fun copy(input: InputStream, output: OutputStream, expected: Long, progress: (Long) -> Unit) {
        val buffer = ByteArray(65536)
        var bytes = 0L
        while (true) {
            val n = input.read(buffer)
            if (n == -1) break
            bytes += n
            if (bytes > MAX_SIZE) throw DownloadError("文件超过 2 GB")
            output.write(buffer, 0, n)
            progress(bytes)
        }
        if (bytes == 0L || (expected >= 0 && bytes != expected)) throw DownloadError("文件不完整")
    }
}
