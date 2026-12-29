package dev.zhishi.nas

import android.app.Application
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.os.Looper
import android.widget.EditText
import android.webkit.CookieManager
import android.webkit.WebMessage
import android.webkit.WebView
import android.widget.FrameLayout
import androidx.documentfile.provider.DocumentFile
import org.json.JSONObject
import org.junit.Assert.*
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.Robolectric
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.Shadows.shadowOf
import org.robolectric.annotation.Config
import org.robolectric.shadows.ShadowAlertDialog
import java.io.IOException

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [34])
class MobileTest {
    private val app: Application get() = RuntimeEnvironment.getApplication()

    @Test fun firstLaunchAsksForAnAddressAndRemembersIt() {
        val activity = Robolectric.buildActivity(MainActivity::class.java).setup()
        val prompt = ShadowAlertDialog.getLatestAlertDialog()
        val input = prompt.requireViewById<EditText>(android.R.id.edit)
        assertEquals("", input.text.toString())
        input.setText("https://nas.example/")
        prompt.getButton(android.app.AlertDialog.BUTTON_POSITIVE).performClick()
        shadowOf(Looper.getMainLooper()).idle()
        assertEquals("https://nas.example", app.getSharedPreferences(PREFS, Context.MODE_PRIVATE)
            .getString("origin", null))
        activity.pause().stop().destroy()
        val reopened = Robolectric.buildActivity(MainActivity::class.java).setup()
        val frame = reopened.get().findViewById<FrameLayout>(android.R.id.content).getChildAt(0) as FrameLayout
        assertEquals("https://nas.example/", shadowOf(frame.getChildAt(0) as WebView).lastLoadedUrl)
        reopened.pause().stop().destroy()
    }

    @Test fun phoneQueueRequiresUnlockAndIncludesCurrentServerAndFolder() {
        val origin = "http://nas.example:8787"
        val tree = Uri.parse("content://books/tree/primary%3ADownload%2FBooks")
        app.contentResolver.takePersistableUriPermission(tree,
            Intent.FLAG_GRANT_READ_URI_PERMISSION or Intent.FLAG_GRANT_WRITE_URI_PERMISSION)
        app.getSharedPreferences(PREFS, Context.MODE_PRIVATE).edit().putString("origin", origin)
            .putString(FOLDER, tree.toString()).putBoolean("asked", true).commit()
        val activity = Robolectric.buildActivity(MainActivity::class.java).setup()
        val a = activity.get()
        val frame = a.findViewById<FrameLayout>(android.R.id.content).getChildAt(0) as FrameLayout
        val page = frame.getChildAt(0) as WebView
        assertNotNull(page.webChromeClient)
        val shadow = shadowOf(page)
        assertEquals("$origin/", shadow.lastLoadedUrl)
        page.webViewClient.onPageFinished(page, "https://elsewhere.example/")
        assertTrue(shadow.createdPorts.isEmpty())
        page.webViewClient.onPageFinished(page, "$origin/")
        val port = shadow.createdPorts.single()[1]
        fun submit(data: String) {
            port.postMessage(WebMessage(data))
            shadowOf(Looper.getMainLooper()).idle()
        }
        submit("""{"type":"ready"}""")
        assertEquals("Download/Books", JSONObject(port.receivedMessages.last()).getString("folder"))
        val batch = """{"type":"download","host":"book.example","books":[{"id":"1","hash":"AA"},{"id":"2","hash":"BB"}]}"""
        submit(batch)
        assertTrue(JSONObject(port.receivedMessages.last()).has("error"))
        assertNull(shadowOf(app).nextStartedService)
        CookieManager.getInstance().setCookie("$origin/", "zhishi_access=fixture; Path=/; HttpOnly")
        submit(batch)
        val queued = shadowOf(app).nextStartedService
        assertEquals(PhoneDownloads::class.java.name, queued.component!!.className)
        assertEquals(tree, queued.data)
        assertEquals(origin, queued.getStringExtra("origin"))
        assertEquals("book.example", queued.getStringExtra("host"))
        assertEquals(listOf("1/AA", "2/BB"), queued.getStringArrayListExtra("books"))
        assertEquals(2, JSONObject(port.receivedMessages.last()).getInt("accepted"))
        activity.pause().stop().destroy()
    }

    @Test fun completeOnlyAfterWholeFileArrives() {
        val dir = app.cacheDir.resolve("books").apply { mkdirs() }
        val tree = DocumentFile.fromFile(dir)
        saveDocument(app, tree, "山海.epub", "fixture".byteInputStream(), 7) {}
        assertEquals("fixture", dir.resolve("山海.epub").readText())
        assertThrows(IOException::class.java) {
            saveDocument(app, tree, "断流.epub", "x".byteInputStream(), 9) {}
        }
        assertEquals(listOf("山海.epub"), dir.list()!!.toList())
        saveDocument(app, tree, "山海.epub", "new".byteInputStream(), 3) {}
        assertEquals("fixture", dir.resolve("山海.epub").readText())
        assertEquals("new", dir.resolve("山海 (2).epub").readText())
    }
}
