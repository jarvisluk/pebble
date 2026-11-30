package ai.pebble.android.ui.desktop

import android.graphics.BitmapFactory
import android.os.Handler
import android.os.Looper
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import androidx.compose.ui.graphics.ImageBitmap
import androidx.compose.ui.graphics.asImageBitmap
import ai.pebble.android.data.ApiClient
import ai.pebble.android.data.SharedHttp
import okhttp3.Request
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import okio.ByteString
import org.json.JSONArray
import org.json.JSONObject
import java.nio.charset.StandardCharsets
import java.util.concurrent.Executors

/**
 * Lightweight multiplexed thumbnail stream client for `/api/desktop/grid/ws`.
 * Uses zero MediaCodec instances — decodes JPEG tiles off the main thread.
 */
class DesktopGridClient {
    var connected by mutableStateOf(false)
        private set
    var thumbs by mutableStateOf<Map<String, ImageBitmap>>(emptyMap())
        private set

    private val mainHandler = Handler(Looper.getMainLooper())
    private val decodeExec = Executors.newSingleThreadExecutor()

    private var ws: WebSocket? = null
    private var activeUrl: String = ""
    private var activeToken: String = ""
    private var wantedTargets: List<String> = emptyList()
    private var wantedFps: Int = 2
    private var wantedMaxDim: Int = 480
    private var isPaused: Boolean = false
    private var reconnectRunnable: Runnable? = null

    fun sync(
        url: String?,
        token: String,
        targets: List<String>,
        active: Boolean,
        fps: Int = 2,
        maxDim: Int = 480,
    ) {
        wantedTargets = targets
        wantedFps = fps
        wantedMaxDim = maxDim

        if (!active || url.isNullOrBlank() || targets.isEmpty()) {
            pause()
            if (url.isNullOrBlank()) disconnect()
            return
        }

        isPaused = false
        if (ws != null && activeUrl == url && activeToken == token) {
            if (connected) {
                sendResume()
                sendSubscribe()
            }
            return
        }

        connect(url, token)
    }

    fun pause() {
        if (isPaused) return
        isPaused = true
        if (connected) {
            ws?.send("""{"type":"pause"}""")
        }
    }

    fun disconnect() {
        reconnectRunnable?.let { mainHandler.removeCallbacks(it) }
        reconnectRunnable = null
        ws?.cancel()
        ws = null
        activeUrl = ""
        activeToken = ""
        connected = false
    }

    private fun connect(url: String, token: String) {
        reconnectRunnable?.let { mainHandler.removeCallbacks(it) }
        reconnectRunnable = null
        ws?.cancel()
        ws = null
        activeUrl = url
        activeToken = token
        connected = false

        val reqBuilder = ApiClient.attachClientHeaders(Request.Builder().url(url))
        if (token.isNotBlank()) {
            reqBuilder.addHeader("Authorization", "Bearer $token")
        }

        val socket = SharedHttp.wsClient.newWebSocket(reqBuilder.build(), object : WebSocketListener() {
            override fun onOpen(webSocket: WebSocket, response: Response) {
                if (ws !== webSocket) return
                mainHandler.post {
                    if (ws !== webSocket) return@post
                    connected = true
                    if (!isPaused) {
                        sendSubscribe()
                    } else {
                        webSocket.send("""{"type":"pause"}""")
                    }
                }
            }

            override fun onMessage(webSocket: WebSocket, bytes: ByteString) {
                if (ws !== webSocket) return
                val raw = bytes.toByteArray()
                decodeExec.execute {
                    val decoded = decodeGridPacket(raw) ?: return@execute
                    val (target, bmp) = decoded
                    mainHandler.post {
                        if (ws !== webSocket) return@post
                        val next = HashMap(thumbs)
                        next[target] = bmp
                        thumbs = next
                    }
                }
            }

            override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
                handleDrop(webSocket)
            }

            override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                handleDrop(webSocket)
            }
        })
        ws = socket
    }

    private fun handleDrop(webSocket: WebSocket) {
        mainHandler.post {
            if (ws !== webSocket) return@post
            ws = null
            connected = false
            if (!isPaused && activeUrl.isNotBlank() && wantedTargets.isNotEmpty()) {
                val urlCopy = activeUrl
                val tokCopy = activeToken
                val retry = Runnable {
                    if (!isPaused && activeUrl == urlCopy && ws == null && wantedTargets.isNotEmpty()) {
                        connect(urlCopy, tokCopy)
                    }
                }
                reconnectRunnable = retry
                mainHandler.postDelayed(retry, 2000L)
            }
        }
    }

    private fun sendResume() {
        ws?.send("""{"type":"resume"}""")
    }

    private fun sendSubscribe() {
        val obj = JSONObject()
        obj.put("type", "subscribe")
        val arr = JSONArray()
        wantedTargets.forEach { arr.put(it) }
        obj.put("targets", arr)
        obj.put("fps", wantedFps)
        obj.put("maxDim", wantedMaxDim)
        ws?.send(obj.toString())
    }

    private fun decodeGridPacket(raw: ByteArray): Pair<String, ImageBitmap>? {
        if (raw.size < 16 || raw[0] != 0x10.toByte()) return null
        val targetLen = ((raw[2].toInt() and 0xFF) shl 8) or (raw[3].toInt() and 0xFF)
        if (targetLen <= 0 || 4 + targetLen + 8 >= raw.size) return null
        val target = String(raw, 4, targetLen, StandardCharsets.UTF_8)
        val jpegOffset = 4 + targetLen + 8
        val bmp = BitmapFactory.decodeByteArray(raw, jpegOffset, raw.size - jpegOffset) ?: return null
        return target to bmp.asImageBitmap()
    }
}
