package dev.zhishi.nas

import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import org.junit.Assert.*
import org.junit.Test
import java.io.ByteArrayOutputStream
import java.io.IOException

class TransferTest {
    @Test fun addressAndRef() {
        assertEquals("https://nas.example", serverOrigin(" https://NAS.example/ "))
        assertEquals("http://nas.local:8787", serverOrigin("http://nas.local:8787"))
        listOf("file:///data", "http://u@nas", "https://nas/path", "https://nas?token=x").forEach {
            assertNull(serverOrigin(it))
        }
        assertFalse(Transfer.valid("../books/1"))
        assertFalse(Transfer.valid("1/hash?x"))
    }

    @Test fun exactlyOneRequestAndReadableFileName() {
        MockWebServer().use { server ->
            server.enqueue(MockResponse().setHeader("Content-Type", "application/octet-stream")
                .setHeader("Content-Disposition", "attachment; filename*=utf-8''%E4%B9%A6+%20A.epub")
                .setChunkedBody("fixture", 3))
            val output = ByteArrayOutputStream()
            Transfer.download(server.url("/").toString().dropLast(1), "book.example", "example=fixture", "17/abc") { name, input, total ->
                assertEquals("书+ A.epub", name)
                Transfer.copy(input, output, total) {}
            }
            assertEquals("fixture", output.toString())
            val r = server.takeRequest()
            assertEquals("POST", r.method)
            assertEquals("/api/books/17/abc/file", r.path)
            assertEquals("book.example", r.getHeader("X-Book-Host"))
            assertEquals("example=fixture", r.getHeader("Cookie"))
            assertEquals(1, server.requestCount)
        }
    }

    @Test fun noRedirectOrErrorDocument() {
        MockWebServer().use { server ->
            val url = server.url("/").toString().dropLast(1)
            val bad = listOf(
                MockResponse().setResponseCode(307).setHeader("Location", "$url/elsewhere"),
                MockResponse().setResponseCode(401),
                MockResponse().setHeader("Content-Type", "text/html").setBody("no"),
                MockResponse().setHeader("Content-Type", "application/octet-stream")
                    .setHeader("Content-Disposition", "attachment; filename*=utf-8''..%2Fbad")
            )
            bad.forEach { response ->
                server.enqueue(response)
                assertThrows(IOException::class.java) {
                    Transfer.download(url, "book.example", "example=fixture", "1/abc") { _, _, _ -> fail() }
                }
            }
            assertEquals(bad.size, server.requestCount)
        }
    }

    @Test fun rejectIncomplete() {
        for (value in listOf("", "truncated"))
            assertThrows(IOException::class.java) {
                Transfer.copy(value.byteInputStream(), ByteArrayOutputStream(), 10) {}
            }
    }
}
