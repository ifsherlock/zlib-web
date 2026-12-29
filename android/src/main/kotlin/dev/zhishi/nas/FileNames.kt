package dev.zhishi.nas

import java.net.URLDecoder

// Adapted from FileNames and DownloadFileNames in qgming/zlib-app (MIT).
internal object FileNames {

    private const val MAX_BASE_LENGTH = 120
    private const val MAX_BASE_UTF8_BYTES = 180
    private const val MAX_EXT_LENGTH = 16
    private const val FALLBACK = "download"

    private val illegalChars = Regex("[<>:\"/\\\\|?*\\u0000-\\u001f\\u007f]")
    private val whitespace = Regex("\\s+")

    /**
     * Produces a safe name: strips any directory component, control/illegal characters,
     * leading/trailing dots and spaces, and caps the base name (both chars and UTF-8 bytes)
     * while keeping a bounded extension.
     */
    fun sanitize(raw: String?, fallback: String = FALLBACK): String {
        if (raw.isNullOrBlank()) return fallback
        val lastSegment = raw.substringAfterLast('/').substringAfterLast('\\')
        var name = lastSegment
            .replace(illegalChars, "_")
            .replace(whitespace, " ")
            .trim()
            .trimStart('.', ' ')
            .trimEnd('.', ' ')
        if (name.isBlank() || name == "." || name == "..") return fallback

        val dot = name.lastIndexOf('.')
        if (dot > 0) {
            val base = truncateUtf8(name.substring(0, dot), MAX_BASE_LENGTH, MAX_BASE_UTF8_BYTES).trimEnd('.', ' ')
            val ext = truncateUtf8(name.substring(dot + 1), MAX_EXT_LENGTH, MAX_EXT_LENGTH * 2).trimEnd('.', ' ')
            name = when {
                base.isBlank() -> fallback
                ext.isBlank() -> base
                else -> "$base.$ext"
            }
        } else {
            name = truncateUtf8(name, MAX_BASE_LENGTH, MAX_BASE_UTF8_BYTES).trimEnd('.', ' ')
        }
        return name.ifBlank { fallback }
    }

    private fun truncateUtf8(value: String, maxChars: Int, maxBytes: Int): String {
        if (value.length <= maxChars && value.toByteArray(Charsets.UTF_8).size <= maxBytes) return value
        val out = StringBuilder(minOf(value.length, maxChars))
        var bytes = 0
        var i = 0
        while (i < value.length && out.length < maxChars) {
            val cp = value.codePointAt(i)
            val charCount = Character.charCount(cp)
            val utf8Bytes = when {
                cp <= 0x7F -> 1
                cp <= 0x7FF -> 2
                cp <= 0xFFFF -> 3
                else -> 4
            }
            if (out.length + charCount > maxChars || bytes + utf8Bytes > maxBytes) break
            out.appendCodePoint(cp)
            bytes += utf8Bytes
            i += charCount
        }
        return out.toString()
    }

    /**
     * Parses `Content-Disposition`, preferring RFC 5987 `filename*=` then `filename=`.
     * Returns null when no usable name is present.
     */
    fun fromContentDisposition(header: String?): String? {
        if (header.isNullOrBlank()) return null
        val encoded = Regex("""filename\*\s*=\s*([^;]+)""", RegexOption.IGNORE_CASE)
            .find(header)?.groupValues?.get(1)?.trim()?.trim('"')
        if (!encoded.isNullOrBlank()) {
            val value = encoded.substringAfter("''", encoded)
            val decoded = runCatching { URLDecoder.decode(value, "UTF-8") }.getOrNull()
            if (!decoded.isNullOrBlank()) return decoded
        }
        val plain = Regex("""filename\s*=\s*(?:"([^"]*)"|([^;]+))""", RegexOption.IGNORE_CASE)
            .find(header)
        val value = plain?.let { it.groupValues[1].ifBlank { it.groupValues[2] } }?.trim()
        return value?.takeIf { it.isNotBlank() }
    }

    /**
     * Keeps the readable title-based name and walks `" (2)"`, `" (3)"`, ... until no document
     * with that name exists. Callers must re-check [exists] right before rename/create; SAF gives
     * no atomic "create if absent", so this is the strongest guarantee available.
     */
    fun uniqueFinalName(
        base: String,
        fallbackSuffix: String = "download",
        exists: (String) -> Boolean,
    ): String {
        val cleaned = base.ifBlank { fallbackSuffix.ifBlank { "download" } }
        if (!exists(cleaned)) return cleaned
        val dot = cleaned.lastIndexOf('.')
        val hasExtension = dot > 0 && dot < cleaned.length - 1
        val stem = if (hasExtension) cleaned.substring(0, dot) else cleaned
        val extension = if (hasExtension) cleaned.substring(dot) else ""
        var index = 2L
        while (true) {
            val candidate = "$stem ($index)$extension"
            if (!exists(candidate)) return candidate
            index++
        }
    }
}
