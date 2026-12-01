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
import ai.pebble.android.data.HubJson
import ai.pebble.android.data.SharedHttp
import ai.pebble.android.data.asDisplayString
import ai.pebble.android.data.asStringList
import ai.pebble.android.data.mapToJsonObject
import kotlinx.serialization.json.jsonObject
import okhttp3.Request
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import okio.ByteString
import java.util.concurrent.ExecutorService
import java.util.concurrent.Executors
import java.util.concurrent.atomic.AtomicBoolean

internal const val WS_GRID_FRAME_JPEG: Byte = 0x10

internal data class GridBinaryFrame(
    val targetIdx: Int,
    val target: String,
    val seq: Long,
    val flags: Int,
    val jpegOffset: Int,
    val jpegLength: Int,
)

internal sealed interface GridServerEvent {
    data class Subscribed(
        val targets: List<String>,
        val version: Long = 0L,
        val maxDim: Int = 0,
        val maxFps: Double = 0.0,
    ) : GridServerEvent

    data class TargetState(
        val target: String,
        val state: String,
        val idx: Int? = null,
    ) : GridServerEvent
}

internal fun buildGridSubscribePayload(targets: List<String>, maxFps: Int, maxDim: Int): String =
    mapToJsonObject(
        mapOf(
            "type" to "subscribe",
            "targets" to targets,
            "maxFps" to maxFps,
            "maxDim" to maxDim,
        ),
    ).toString()

internal fun parseGridTextMessage(text: String): GridServerEvent? = runCatching {
    val obj = HubJson.parseToJsonElement(text).jsonObject
    when (obj["type"]?.asDisplayString()?.lowercase()) {
        "subscribed" -> {
            val targets = obj["targets"]?.asStringList() ?: return null
            val version = obj["version"]?.asDisplayString()?.toLongOrNull() ?: 0L
            val maxDim = obj["maxDim"]?.asDisplayString()?.toIntOrNull() ?: 0
            val maxFps = obj["maxFps"]?.asDisplayString()?.toDoubleOrNull() ?: 0.0
            GridServerEvent.Subscribed(
                targets = targets,
                version = version,
                maxDim = maxDim,
                maxFps = maxFps,
            )
        }
        "target_state" -> {
            val target = obj["target"]?.asDisplayString()?.takeIf { it.isNotEmpty() } ?: return null
            val state = obj["state"]?.asDisplayString()?.takeIf { it.isNotEmpty() } ?: return null
            val idx = obj["idx"]?.asDisplayString()?.toIntOrNull()
            GridServerEvent.TargetState(target = target, state = state, idx = idx)
        }
        else -> null
    }
}.getOrNull()

/**
 * Parses a `/api/desktop/grid/ws` binary frame:
 * `[0x10][targetIdx:u8][seq:u32be][flags:u8][jpegBytes@7]`
 */
internal fun parseGridBinaryFrame(raw: ByteArray, subscribedTargets: List<String>): GridBinaryFrame? {
    if (raw.size <= 7 || raw[0] != WS_GRID_FRAME_JPEG) return null
    val idx = raw[1].toInt() and 0xFF
    val target = subscribedTargets.getOrNull(idx) ?: return null
    val seq = ((raw[2].toLong() and 0xFFL) shl 24) or
        ((raw[3].toLong() and 0xFFL) shl 16) or
        ((raw[4].toLong() and 0xFFL) shl 8) or
        (raw[5].toLong() and 0xFFL)
    val flags = raw[6].toInt() and 0xFF
    return GridBinaryFrame(
        targetIdx = idx,
        target = target,
        seq = seq,
        flags = flags,
        jpegOffset = 7,
        jpegLength = raw.size - 7,
    )
}

/**
 * Lightweight multiplexed thumbnail stream client for `/api/desktop/grid/ws`.
 * Uses zero MediaCodec instances — decodes JPEG tiles off the main thread.
 */
class DesktopGridClient {
    var connected by mutableStateOf(false)
        private set
    var thumbs by mutableStateOf<Map<String, ImageBitmap>>(emptyMap())
        private set
    var targetStates by mutableStateOf<Map<String, String>>(emptyMap())
        private set

    private val mainHandler = Handler(Looper.getMainLooper())
    private val stateLock = Any()
    private var decodeExec: ExecutorService? = null

    private var ws: WebSocket? = null
    @Volatile
    private var connGen: Long = 0L
    @Volatile
    private var subscribedTargets: List<String> = emptyList()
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
        val currentWs = synchronized(stateLock) { ws }
        if (currentWs != null && activeUrl == url && activeToken == token) {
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
            synchronized(stateLock) { ws }?.send("""{"type":"pause"}""")
        }
    }

    fun disconnect() {
        reconnectRunnable?.let { mainHandler.removeCallbacks(it) }
        reconnectRunnable = null
        val prevWs: WebSocket?
        val prevExec: ExecutorService?
        synchronized(stateLock) {
            connGen += 1
            prevWs = ws
            ws = null
            prevExec = decodeExec
            decodeExec = null
            subscribedTargets = emptyList()
        }
        prevWs?.cancel()
        prevExec?.shutdownNow()
        activeUrl = ""
        activeToken = ""
        connected = false
        targetStates = emptyMap()
    }

    fun dispose() {
        disconnect()
    }

    private fun ensureDecodeExecLocked(): ExecutorService {
        val cur = decodeExec
        if (cur != null && !cur.isShutdown) return cur
        return Executors.newSingleThreadExecutor().also { decodeExec = it }
    }

    private fun connect(url: String, token: String) {
        reconnectRunnable?.let { mainHandler.removeCallbacks(it) }
        reconnectRunnable = null
        val myGen: Long
        val prevWs: WebSocket?
        val exec: ExecutorService
        synchronized(stateLock) {
            myGen = ++connGen
            prevWs = ws
            ws = null
            subscribedTargets = wantedTargets.toList()
            exec = ensureDecodeExecLocked()
        }
        prevWs?.cancel()
        activeUrl = url
        activeToken = token
        connected = false

        val reqBuilder = ApiClient.attachClientHeaders(Request.Builder().url(url))
        if (token.isNotBlank()) {
            reqBuilder.addHeader("Authorization", "Bearer $token")
        }

        val attemptEnded = AtomicBoolean(false)
        val socket = SharedHttp.wsClient.newWebSocket(reqBuilder.build(), object : WebSocketListener() {
            override fun onOpen(webSocket: WebSocket, response: Response) {
                if (connGen != myGen) return
                mainHandler.post {
                    if (connGen != myGen) return@post
                    connected = true
                    if (!isPaused) {
                        sendSubscribe(webSocket)
                    } else {
                        webSocket.send("""{"type":"pause"}""")
                    }
                }
            }

            override fun onMessage(webSocket: WebSocket, text: String) {
                if (connGen != myGen) return
                when (val ev = parseGridTextMessage(text)) {
                    is GridServerEvent.Subscribed -> {
                        synchronized(stateLock) {
                            if (connGen == myGen) {
                                subscribedTargets = ev.targets
                            }
                        }
                    }
                    is GridServerEvent.TargetState -> {
                        mainHandler.post {
                            if (connGen != myGen) return@post
                            val next = HashMap(targetStates)
                            next[ev.target] = ev.state
                            targetStates = next
                        }
                    }
                    null -> Unit
                }
            }

            override fun onMessage(webSocket: WebSocket, bytes: ByteString) {
                if (connGen != myGen) return
                val raw = bytes.toByteArray()
                val targetsSnapshot = synchronized(stateLock) { subscribedTargets }
                val frame = parseGridBinaryFrame(raw, targetsSnapshot) ?: return
                runCatching {
                    exec.execute {
                        if (connGen != myGen) return@execute
                        val bmp = BitmapFactory.decodeByteArray(raw, frame.jpegOffset, frame.jpegLength)
                            ?.asImageBitmap() ?: return@execute
                        mainHandler.post {
                            if (connGen != myGen) return@post
                            val nextThumbs = HashMap(thumbs)
                            nextThumbs[frame.target] = bmp
                            thumbs = nextThumbs
                            if (targetStates[frame.target] != "live") {
                                val nextStates = HashMap(targetStates)
                                nextStates[frame.target] = "live"
                                targetStates = nextStates
                            }
                        }
                    }
                }
            }

            override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
                handleDrop(webSocket, myGen, attemptEnded)
            }

            override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                handleDrop(webSocket, myGen, attemptEnded)
            }
        })

        val stillCurrent = synchronized(stateLock) {
            if (connGen == myGen && !attemptEnded.get()) {
                ws = socket
                true
            } else {
                connGen == myGen
            }
        }
        if (!stillCurrent) {
            socket.cancel()
        }
    }

    private fun handleDrop(webSocket: WebSocket, myGen: Long, attemptEnded: AtomicBoolean) {
        synchronized(stateLock) {
            if (connGen != myGen) return
            attemptEnded.set(true)
            if (ws === webSocket) ws = null
        }
        mainHandler.post {
            if (connGen != myGen) return@post
            connected = false
            if (!isPaused && activeUrl.isNotBlank() && wantedTargets.isNotEmpty()) {
                val urlCopy = activeUrl
                val tokCopy = activeToken
                val retry = Runnable {
                    val curWs = synchronized(stateLock) { ws }
                    if (!isPaused && activeUrl == urlCopy && curWs == null && wantedTargets.isNotEmpty()) {
                        connect(urlCopy, tokCopy)
                    }
                }
                reconnectRunnable = retry
                mainHandler.postDelayed(retry, 2000L)
            }
        }
    }

    private fun sendResume() {
        synchronized(stateLock) { ws }?.send("""{"type":"resume"}""")
    }

    private fun sendSubscribe(socketOverride: WebSocket? = null) {
        val targetsCopy = wantedTargets.toList()
        synchronized(stateLock) {
            subscribedTargets = targetsCopy
        }
        val payload = buildGridSubscribePayload(targetsCopy, wantedFps, wantedMaxDim)
        (socketOverride ?: synchronized(stateLock) { ws })?.send(payload)
    }
}
