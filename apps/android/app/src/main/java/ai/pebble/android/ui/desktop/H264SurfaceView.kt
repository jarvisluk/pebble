package ai.pebble.android.ui.desktop

import android.content.Context
import android.graphics.Matrix
import android.graphics.SurfaceTexture
import android.media.MediaCodec
import android.media.MediaFormat
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.view.Surface
import android.view.TextureView
import android.widget.FrameLayout
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.remember
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.ImageBitmap
import androidx.compose.ui.viewinterop.AndroidView
import ai.pebble.android.data.ApiClient
import ai.pebble.android.data.SharedHttp
import ai.pebble.android.data.mapToJsonObject
import okhttp3.Request
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import okio.ByteString
import org.json.JSONObject
import java.nio.ByteBuffer
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicInteger

enum class DesktopStreamOwner {
    SIDEBAR,
    STAGE,
}

data class DesktopStreamMeta(
    val imageWidth: Double = 1280.0,
    val imageHeight: Double = 720.0,
    val logicalX: Double = 0.0,
    val logicalY: Double = 0.0,
    val logicalWidth: Double = 1440.0,
    val logicalHeight: Double = 900.0,
    val preset: String = "",
    val bitrateKbps: Int = 0,
)

class DesktopStreamHub {
    private data class Lease(
        val streamKey: String,
        val url: String,
        val token: String,
        val preset: String,
        val trackFps: Boolean,
        val reconnectGen: Int = 0,
    )

    private val mainHandler = Handler(Looper.getMainLooper())
    private val stateLock = Any()
    private val leases = HashMap<DesktopStreamOwner, Lease>()
    private var sidebarView: H264NativeSurfaceView? = null
    private var stageView: H264NativeSurfaceView? = null

    private var ws: WebSocket? = null
    @Volatile
    private var connGen: Long = 0L
    private var activeKey: String = ""
    private var activeToken: String = ""
    private var activePreset: String = "auto"
    private var activeTrackFps: Boolean = true
    private var activeReconnectGen: Int = 0
    private var connected: Boolean = false
    private var hadFirstFrame: Boolean = false
    private var reportedPreFrameError: Boolean = false
    private var lastMeta: DesktopStreamMeta? = null
    private var lastKeyPayload: ByteArray? = null
    private var lastKeyIsHevc: Boolean = false
    private var lastVps: ByteArray? = null
    private var lastSps: ByteArray? = null
    private var lastPps: ByteArray? = null
    private val frameCounter = AtomicInteger(0)

    var cachedFallbackTarget: String = ""
        private set
    var cachedFallbackBitmap: ImageBitmap? = null
        private set
    var cachedFallbackMeta: DesktopStreamMeta? = null
        private set

    private val stopGraceRunnable = Runnable {
        if (leases.isEmpty()) {
            stopNow()
        }
    }

    private val fpsRunnable = object : Runnable {
        override fun run() {
            val fps = frameCounter.getAndSet(0)
            val snap = synchronized(stateLock) {
                if (ws != null && activeTrackFps) {
                    Triple(activeViewLocked(), connected, true)
                } else {
                    Triple(null, false, false)
                }
            }
            if (snap.third) {
                snap.first?.deliverStatus(snap.second, fps)
                mainHandler.postDelayed(this, 1000)
            }
        }
    }

    private fun activeViewLocked(): H264NativeSurfaceView? = stageView ?: sidebarView
    private fun activeView(): H264NativeSurfaceView? = synchronized(stateLock) { activeViewLocked() }

    fun isConnectedFor(streamKey: String): Boolean = synchronized(stateLock) {
        ws != null && connected && activeKey == streamKey
    }

    fun currentMetaFor(streamKey: String): DesktopStreamMeta? = synchronized(stateLock) {
        if (activeKey == streamKey) lastMeta else null
    }

    fun cacheFallbackFrame(target: String, bitmap: ImageBitmap, meta: DesktopStreamMeta?) {
        cachedFallbackTarget = target
        cachedFallbackBitmap = bitmap
        if (meta != null) cachedFallbackMeta = meta
    }

    fun cachedFallback(target: String): Pair<ImageBitmap, DesktopStreamMeta?>? {
        val bmp = cachedFallbackBitmap ?: return null
        if (cachedFallbackTarget != target) return null
        return bmp to cachedFallbackMeta
    }

    fun clearFallbackCache() {
        cachedFallbackTarget = ""
        cachedFallbackBitmap = null
        cachedFallbackMeta = null
    }

    internal fun attachView(owner: DesktopStreamOwner, view: H264NativeSurfaceView) {
        val shouldReplay = synchronized(stateLock) {
            val prev = activeViewLocked()
            when (owner) {
                DesktopStreamOwner.STAGE -> stageView = view
                DesktopStreamOwner.SIDEBAR -> sidebarView = view
            }
            val next = activeViewLocked()
            next != null && next === view && (next !== prev || connected)
        }
        if (shouldReplay) {
            replayStateTo(view)
        }
    }

    internal fun detachView(owner: DesktopStreamOwner, view: H264NativeSurfaceView) {
        val nextToReplay = synchronized(stateLock) {
            val prev = activeViewLocked()
            when (owner) {
                DesktopStreamOwner.STAGE -> if (stageView === view) stageView = null
                DesktopStreamOwner.SIDEBAR -> if (sidebarView === view) sidebarView = null
            }
            val next = activeViewLocked()
            if (next != null && next !== prev && connected) next else null
        }
        if (nextToReplay != null) {
            replayStateTo(nextToReplay)
        }
    }

    internal fun updateLease(
        owner: DesktopStreamOwner,
        streamKey: String,
        url: String,
        token: String,
        preset: String,
        active: Boolean,
        trackFps: Boolean,
        reconnectGen: Int = 0,
    ) {
        if (!active || url.isBlank() || streamKey.isBlank()) {
            releaseLease(owner, immediate = !active)
            return
        }
        mainHandler.removeCallbacks(stopGraceRunnable)
        leases[owner] = Lease(
            streamKey = streamKey,
            url = url,
            token = token,
            preset = preset.ifBlank { "auto" },
            trackFps = trackFps,
            reconnectGen = reconnectGen,
        )
        reconcile()
    }

    internal fun releaseLease(owner: DesktopStreamOwner, immediate: Boolean = false) {
        leases.remove(owner)
        if (leases.isNotEmpty()) {
            reconcile()
            return
        }
        if (immediate) {
            stopNow()
            return
        }
        mainHandler.removeCallbacks(stopGraceRunnable)
        mainHandler.postDelayed(stopGraceRunnable, 500L)
    }

    fun sendInput(eventJson: String) {
        val cur = synchronized(stateLock) { ws } ?: return
        val payload = JSONObject().put("type", "input").put("event", JSONObject(eventJson)).toString()
        cur.send(payload)
    }

    fun requestKeyframe() {
        activeView()?.markNeedKeyframe()
        synchronized(stateLock) { ws }?.send("""{"type":"keyframe"}""")
    }

    fun stopNow() {
        mainHandler.removeCallbacks(stopGraceRunnable)
        mainHandler.removeCallbacks(fpsRunnable)
        leases.clear()
        val prevWs: WebSocket?
        val sView: H264NativeSurfaceView?
        val bView: H264NativeSurfaceView?
        synchronized(stateLock) {
            connGen += 1
            prevWs = ws
            ws = null
            activeKey = ""
            activeToken = ""
            activePreset = "auto"
            activeReconnectGen = 0
            connected = false
            hadFirstFrame = false
            reportedPreFrameError = false
            lastMeta = null
            lastKeyPayload = null
            lastKeyIsHevc = false
            lastVps = null
            lastSps = null
            lastPps = null
            sView = stageView
            bView = sidebarView
        }
        frameCounter.set(0)
        prevWs?.cancel()
        sView?.resetDecoder()
        bView?.resetDecoder()
    }

    private data class ReplaySnapshot(
        val meta: DesktopStreamMeta?,
        val connected: Boolean,
        val keyData: ByteArray?,
        val isHevc: Boolean,
        val vps: ByteArray?,
        val sps: ByteArray?,
        val pps: ByteArray?,
        val socket: WebSocket?,
    )

    private fun replayStateTo(view: H264NativeSurfaceView) {
        val snap = synchronized(stateLock) {
            ReplaySnapshot(
                meta = lastMeta,
                connected = connected,
                keyData = lastKeyPayload,
                isHevc = lastKeyIsHevc,
                vps = lastVps,
                sps = lastSps,
                pps = lastPps,
                socket = ws,
            )
        }
        snap.meta?.let { meta ->
            mainHandler.post { view.deliverMeta(meta) }
        }
        val keyData = snap.keyData
        if (snap.connected && keyData != null) {
            view.seedParameterSets(snap.vps, snap.sps, snap.pps)
            view.decodePacket(keyData, isKey = true, isHevc = snap.isHevc, trackFrame = false)
            mainHandler.post { view.deliverStatus(true, 0) }
            snap.socket?.send("""{"type":"keyframe"}""")
        }
    }

    private fun reconcile() {
        val win = leases[DesktopStreamOwner.STAGE] ?: leases[DesktopStreamOwner.SIDEBAR]
        if (win == null) {
            stopNow()
            return
        }
        var restartFps = false
        var stopFps = false
        var sendPresetSocket: WebSocket? = null
        var replayView: H264NativeSurfaceView? = null
        val canReuse = synchronized(stateLock) {
            val reusable = ws != null &&
                activeKey == win.streamKey &&
                activeToken == win.token &&
                activeReconnectGen == win.reconnectGen
            if (reusable) {
                if (activeTrackFps != win.trackFps) {
                    activeTrackFps = win.trackFps
                    if (activeTrackFps) restartFps = true else stopFps = true
                }
                if (activePreset != win.preset) {
                    activePreset = win.preset
                    sendPresetSocket = ws
                }
                if (connected) {
                    replayView = activeViewLocked()
                }
            }
            reusable
        }
        if (canReuse) {
            if (stopFps) {
                mainHandler.removeCallbacks(fpsRunnable)
            } else if (restartFps) {
                mainHandler.removeCallbacks(fpsRunnable)
                frameCounter.set(0)
                mainHandler.postDelayed(fpsRunnable, 1000)
            }
            sendPresetSocket?.send(JSONObject().put("type", "profile").put("preset", win.preset).toString())
            replayView?.let { replayStateTo(it) }
            return
        }

        connectFresh(win)
    }

    private fun connectFresh(lease: Lease) {
        mainHandler.removeCallbacks(fpsRunnable)
        val myGen: Long
        val prevWs: WebSocket?
        val sView: H264NativeSurfaceView?
        val bView: H264NativeSurfaceView?
        synchronized(stateLock) {
            myGen = ++connGen
            prevWs = ws
            ws = null
            activeKey = lease.streamKey
            activeToken = lease.token
            activePreset = lease.preset
            activeTrackFps = lease.trackFps
            activeReconnectGen = lease.reconnectGen
            connected = false
            hadFirstFrame = false
            reportedPreFrameError = false
            lastMeta = null
            lastKeyPayload = null
            lastKeyIsHevc = false
            lastVps = null
            lastSps = null
            lastPps = null
            sView = stageView
            bView = sidebarView
        }
        frameCounter.set(0)
        prevWs?.cancel()
        sView?.resetDecoder()
        bView?.resetDecoder()

        val reqBuilder = ApiClient.attachClientHeaders(Request.Builder().url(lease.url))
        if (lease.token.isNotBlank()) {
            reqBuilder.addHeader("Authorization", "Bearer ${lease.token}")
        }
        if (lease.trackFps) {
            mainHandler.postDelayed(fpsRunnable, 1000)
        }

        val attemptEnded = AtomicBoolean(false)
        val socket = SharedHttp.wsClient.newWebSocket(reqBuilder.build(), object : WebSocketListener() {
            override fun onOpen(webSocket: WebSocket, response: Response) {
                val presetToSend = synchronized(stateLock) {
                    if (connGen == myGen) activePreset else null
                } ?: return
                if (presetToSend != "auto") {
                    webSocket.send(JSONObject().put("type", "profile").put("preset", presetToSend).toString())
                }
            }

            override fun onMessage(webSocket: WebSocket, text: String) {
                if (connGen != myGen) return
                runCatching {
                    val obj = JSONObject(text)
                    when (obj.optString("type")) {
                        "meta" -> {
                            val w = obj.optInt("imageWidth", 1280)
                            val h = obj.optInt("imageHeight", 720)
                            val fps = obj.optInt("fps", 60).let { if (it > 0) it else 60 }
                            val meta = DesktopStreamMeta(
                                imageWidth = w.toDouble(),
                                imageHeight = h.toDouble(),
                                logicalX = obj.optDouble("logicalX", 0.0),
                                logicalY = obj.optDouble("logicalY", 0.0),
                                logicalWidth = obj.optDouble("logicalWidth", 1440.0),
                                logicalHeight = obj.optDouble("logicalHeight", 900.0),
                                preset = obj.optString("preset", ""),
                                bitrateKbps = obj.optInt("bitrateKbps", 0),
                            )
                            synchronized(stateLock) {
                                if (connGen != myGen) return@runCatching
                                lastMeta = meta
                            }
                            mainHandler.post {
                                if (connGen != myGen) return@post
                                activeView()?.applyMeta(meta, fps)
                            }
                        }
                        "error" -> {
                            val code = obj.optString("code", "")
                            val msg = obj.optString("error", "stream error")
                            emitError(myGen, code, msg)
                        }
                    }
                }
            }

            override fun onMessage(webSocket: WebSocket, bytes: ByteString) {
                if (connGen != myGen) return
                val arr = bytes.toByteArray()
                if (arr.size < 2) return
                val kind = arr[0].toInt() and 0xFF
                if (kind != 0x02 && kind != 0x03 && kind != 0x04 && kind != 0x05) return
                val isKey = kind == 0x02 || kind == 0x04
                val isHevc = kind == 0x04 || kind == 0x05
                val payload = arr.copyOfRange(1, arr.size)
                if (isKey) {
                    cacheKeyPacket(myGen, payload, isHevc)
                }
                val (view, trackFps) = synchronized(stateLock) {
                    if (connGen != myGen) return
                    activeViewLocked() to activeTrackFps
                }
                if (view == null) return
                val decoded = view.decodePacket(payload, isKey = isKey, isHevc = isHevc, trackFrame = true)
                if (decoded) {
                    if (trackFps) frameCounter.incrementAndGet()
                    val becameConnected = synchronized(stateLock) {
                        if (connGen == myGen && !connected) {
                            connected = true
                            hadFirstFrame = true
                            true
                        } else {
                            false
                        }
                    }
                    if (becameConnected) {
                        val curFps = if (trackFps) frameCounter.get() else 0
                        mainHandler.post {
                            if (connGen != myGen) return@post
                            activeView()?.deliverStatus(true, curFps)
                        }
                    }
                }
            }

            override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
                synchronized(stateLock) {
                    if (connGen != myGen) return
                    attemptEnded.set(true)
                    if (ws === webSocket) ws = null
                }
                emitError(myGen, "", t.message ?: "connection failed")
            }

            override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                val hadFirst = synchronized(stateLock) {
                    if (connGen != myGen) return
                    attemptEnded.set(true)
                    if (ws === webSocket) ws = null
                    val first = hadFirstFrame
                    if (first) connected = false
                    first
                }
                if (!hadFirst) {
                    emitError(myGen, "", reason.ifBlank { "closed" })
                } else {
                    mainHandler.post {
                        if (connGen != myGen) return@post
                        activeView()?.deliverStatus(false, 0)
                    }
                }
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

    private fun emitError(myGen: Long, code: String, msg: String) {
        val shouldNotify = synchronized(stateLock) {
            if (connGen != myGen) return
            connected = false
            if (!hadFirstFrame) {
                if (!reportedPreFrameError) {
                    reportedPreFrameError = true
                    true
                } else {
                    false
                }
            } else {
                true
            }
        }
        mainHandler.post {
            if (connGen != myGen) return@post
            val view = activeView()
            view?.deliverStatus(false, 0)
            if (shouldNotify) {
                view?.deliverStreamError(code, msg)
            }
        }
    }

    private fun cacheKeyPacket(myGen: Long, payload: ByteArray, isHevc: Boolean) {
        val nalus = splitAnnexBNalus(payload)
        var nextVps: ByteArray? = null
        var nextSps: ByteArray? = null
        var nextPps: ByteArray? = null
        for (n in nalus) {
            if (isHevc) {
                when ((n[0].toInt() ushr 1) and 0x3F) {
                    32 -> nextVps = n
                    33 -> nextSps = n
                    34 -> nextPps = n
                }
            } else {
                when (n[0].toInt() and 0x1F) {
                    7 -> nextSps = n
                    8 -> nextPps = n
                }
            }
        }
        synchronized(stateLock) {
            if (connGen != myGen) return
            lastKeyPayload = payload
            lastKeyIsHevc = isHevc
            if (nextVps != null) lastVps = nextVps
            if (nextSps != null) lastSps = nextSps
            if (nextPps != null) lastPps = nextPps
        }
    }
}

class H264StreamController {
    internal var streamHub: DesktopStreamHub? = null

    fun sendInput(event: Map<String, Any?>) {
        streamHub?.sendInput(mapToJsonObject(event).toString())
    }

    fun requestKeyframe() {
        streamHub?.requestKeyframe()
    }
}

@Composable
fun H264SurfaceView(
    url: String,
    token: String,
    streamKey: String = url,
    preset: String = "auto",
    active: Boolean = true,
    trackFps: Boolean = true,
    reconnectGen: Int = 0,
    owner: DesktopStreamOwner = DesktopStreamOwner.STAGE,
    streamHub: DesktopStreamHub? = null,
    controller: H264StreamController? = null,
    onMeta: (DesktopStreamMeta) -> Unit = {},
    onStatus: (connected: Boolean, fps: Int) -> Unit = { _, _ -> },
    onStreamError: (code: String, error: String) -> Unit = { _, _ -> },
    modifier: Modifier = Modifier,
) {
    val internalCtrl = remember { controller ?: H264StreamController() }
    val resolvedHub = remember(streamHub) { streamHub ?: DesktopStreamHub() }
    val ownHub = streamHub == null
    internalCtrl.streamHub = resolvedHub

    DisposableEffect(resolvedHub, owner) {
        onDispose {
            resolvedHub.releaseLease(owner, immediate = ownHub)
            if (ownHub) {
                resolvedHub.stopNow()
            }
        }
    }

    AndroidView(
        modifier = modifier,
        factory = { ctx ->
            H264NativeSurfaceView(ctx, resolvedHub, owner).also { view ->
                view.onMeta = onMeta
                view.onStatus = onStatus
                view.onStreamError = onStreamError
                view.updateConfig(streamKey, url, token, preset, active, trackFps, reconnectGen)
            }
        },
        update = { view ->
            view.onMeta = onMeta
            view.onStatus = onStatus
            view.onStreamError = onStreamError
            view.updateConfig(streamKey, url, token, preset, active, trackFps, reconnectGen)
        },
    )
}

internal class H264NativeSurfaceView(
    context: Context,
    private val hub: DesktopStreamHub,
    private val owner: DesktopStreamOwner,
) : FrameLayout(context), TextureView.SurfaceTextureListener {
    var onMeta: ((DesktopStreamMeta) -> Unit)? = null
    var onStatus: ((Boolean, Int) -> Unit)? = null
    var onStreamError: ((String, String) -> Unit)? = null

    private val textureView = TextureView(context)
    private val mainHandler = Handler(Looper.getMainLooper())
    private val codecLock = Any()

    private var surface: Surface? = null
    private var codec: MediaCodec? = null

    private var streamKey: String = ""
    private var url: String = ""
    private var token: String = ""
    private var preset: String = "auto"
    private var active: Boolean = false
    private var trackFps: Boolean = true
    private var reconnectGen: Int = 0
    private var lastReportedConnected: Boolean? = null
    private var lastReportedFps: Int = -1

    private var vps: ByteArray? = null
    private var sps: ByteArray? = null
    private var pps: ByteArray? = null
    private var configuredCodec: String = ""
    private var configuredVps: ByteArray? = null
    private var configuredSps: ByteArray? = null
    private var configuredPps: ByteArray? = null
    private var configuredW = 0
    private var configuredH = 0
    private var configuredMaxInputSize = 0
    @Volatile
    private var needKeyframe = true
    @Volatile
    private var videoW = 0
    @Volatile
    private var videoH = 0
    @Volatile
    private var streamFps = 60
    private var ptsUs = 0L

    init {
        textureView.surfaceTextureListener = this
        addView(textureView, LayoutParams(LayoutParams.MATCH_PARENT, LayoutParams.MATCH_PARENT))
    }

    fun deliverStatus(connected: Boolean, fps: Int) {
        if (lastReportedConnected == connected && lastReportedFps == fps) return
        lastReportedConnected = connected
        lastReportedFps = fps
        onStatus?.invoke(connected, fps)
    }

    fun deliverMeta(meta: DesktopStreamMeta) {
        videoW = meta.imageWidth.toInt()
        videoH = meta.imageHeight.toInt()
        updateTextureTransform()
        onMeta?.invoke(meta)
    }

    fun applyMeta(meta: DesktopStreamMeta, fps: Int) {
        streamFps = if (fps > 0) fps else 60
        needKeyframe = true
        deliverMeta(meta)
    }

    fun deliverStreamError(code: String, msg: String) {
        onStreamError?.invoke(code, msg)
    }

    fun markNeedKeyframe() {
        needKeyframe = true
    }

    fun seedParameterSets(initVps: ByteArray?, initSps: ByteArray?, initPps: ByteArray?) {
        synchronized(codecLock) {
            if (initVps != null) vps = initVps
            if (initSps != null) sps = initSps
            if (initPps != null) pps = initPps
        }
    }

    fun updateConfig(
        nextKey: String,
        nextUrl: String,
        nextToken: String,
        nextPreset: String,
        nextActive: Boolean,
        nextTrackFps: Boolean = true,
        nextReconnectGen: Int = 0,
    ) {
        streamKey = nextKey
        url = nextUrl
        token = nextToken
        preset = nextPreset.ifBlank { "auto" }
        active = nextActive
        trackFps = nextTrackFps
        reconnectGen = nextReconnectGen
        if (surface != null) {
            hub.updateLease(owner, streamKey, url, token, preset, active, trackFps, reconnectGen)
        }
    }

    private fun resetDecoderLocked() {
        runCatching { codec?.stop() }
        runCatching { codec?.release() }
        codec = null
        vps = null
        sps = null
        pps = null
        configuredVps = null
        configuredSps = null
        configuredPps = null
        configuredCodec = ""
        configuredW = 0
        configuredH = 0
        configuredMaxInputSize = 0
        needKeyframe = true
    }

    fun resetDecoder() {
        synchronized(codecLock) {
            resetDecoderLocked()
        }
    }

    override fun onSurfaceTextureAvailable(st: SurfaceTexture, width: Int, height: Int) {
        synchronized(codecLock) {
            surface = Surface(st)
        }
        updateTextureTransform(width, height)
        hub.attachView(owner, this)
        hub.updateLease(owner, streamKey, url, token, preset, active, trackFps, reconnectGen)
    }

    override fun onSurfaceTextureSizeChanged(st: SurfaceTexture, width: Int, height: Int) {
        updateTextureTransform(width, height)
    }

    override fun onSurfaceTextureDestroyed(st: SurfaceTexture): Boolean {
        hub.detachView(owner, this)
        synchronized(codecLock) {
            resetDecoderLocked()
            surface?.release()
            surface = null
        }
        return true
    }

    override fun onSurfaceTextureUpdated(st: SurfaceTexture) = Unit

    override fun onDetachedFromWindow() {
        hub.detachView(owner, this)
        resetDecoder()
        super.onDetachedFromWindow()
    }

    private fun updateTextureTransform(viewW: Int = textureView.width, viewH: Int = textureView.height) {
        if (viewW <= 0 || viewH <= 0 || videoW <= 0 || videoH <= 0) return
        val scale = minOf(viewW.toFloat() / videoW.toFloat(), viewH.toFloat() / videoH.toFloat())
        val sx = (videoW * scale) / viewW.toFloat()
        val sy = (videoH * scale) / viewH.toFloat()
        val m = Matrix()
        m.setScale(sx, sy, viewW / 2f, viewH / 2f)
        textureView.setTransform(m)
    }

    fun decodePacket(data: ByteArray, isKey: Boolean, isHevc: Boolean, trackFrame: Boolean): Boolean {
        if (trackFrame && needKeyframe && !isKey) return false
        val nalus = splitAnnexBNalus(data)
        if (nalus.isEmpty()) return false
        var pktVps: ByteArray? = null
        var pktSps: ByteArray? = null
        var pktPps: ByteArray? = null
        for (n in nalus) {
            if (isHevc) {
                when ((n[0].toInt() ushr 1) and 0x3F) {
                    32 -> pktVps = n
                    33 -> pktSps = n
                    34 -> pktPps = n
                }
            } else {
                when (n[0].toInt() and 0x1F) {
                    7 -> pktSps = n
                    8 -> pktPps = n
                }
            }
        }

        val targetCodec = if (isHevc) "hevc" else "h264"
        var shouldRequestKeyframe = false
        val produced = synchronized(codecLock) {
            if (trackFrame && needKeyframe && !isKey) return@synchronized false
            if (pktVps != null) vps = pktVps
            if (pktSps != null) sps = pktSps
            if (pktPps != null) pps = pktPps
            val surf = surface ?: return@synchronized false
            val w = if (videoW > 0) videoW else 1280
            val h = if (videoH > 0) videoH else 720
            val curVps = vps
            val curSps = sps
            val curPps = pps
            val paramsChanged = isKey && curSps != null && curPps != null && (!isHevc || curVps != null) && (
                configuredCodec != targetCodec ||
                    configuredW != w ||
                    configuredH != h ||
                    data.size > configuredMaxInputSize ||
                    !curSps.contentEquals(configuredSps) ||
                    !curPps.contentEquals(configuredPps) ||
                    (isHevc && !curVps.contentEquals(configuredVps))
                )
            if (codec != null && paramsChanged) {
                runCatching { codec?.stop() }
                runCatching { codec?.release() }
                codec = null
            }
            if (codec == null) {
                val initSps = curSps ?: return@synchronized false
                val initPps = curPps ?: return@synchronized false
                val initVps = if (isHevc) (curVps ?: return@synchronized false) else null
                var createdCodec: MediaCodec? = null
                try {
                    val mime = if (isHevc) MediaFormat.MIMETYPE_VIDEO_HEVC else MediaFormat.MIMETYPE_VIDEO_AVC
                    val format = MediaFormat.createVideoFormat(mime, w, h)
                    val maxInputSize = computeH264MaxInputSize(w, h, data.size)
                    format.setInteger(MediaFormat.KEY_MAX_INPUT_SIZE, maxInputSize)
                    if (isHevc && initVps != null) {
                        val sc = byteArrayOf(0, 0, 0, 1)
                        format.setByteBuffer("csd-0", ByteBuffer.wrap(sc + initVps + sc + initSps + sc + initPps))
                    } else {
                        format.setByteBuffer("csd-0", ByteBuffer.wrap(byteArrayOf(0, 0, 0, 1) + initSps))
                        format.setByteBuffer("csd-1", ByteBuffer.wrap(byteArrayOf(0, 0, 0, 1) + initPps))
                    }
                    if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
                        format.setInteger(MediaFormat.KEY_LOW_LATENCY, 1)
                    }
                    val mc = MediaCodec.createDecoderByType(mime)
                    createdCodec = mc
                    mc.configure(format, surf, null, 0)
                    mc.start()
                    codec = mc
                    createdCodec = null
                    configuredCodec = targetCodec
                    configuredVps = initVps?.copyOf()
                    configuredSps = initSps.copyOf()
                    configuredPps = initPps.copyOf()
                    configuredW = w
                    configuredH = h
                    configuredMaxInputSize = maxInputSize
                } catch (e: Exception) {
                    runCatching { createdCodec?.release() }
                    mainHandler.post { onStreamError?.invoke("", e.message ?: "codec error") }
                    return@synchronized false
                }
            }

            val mc = codec ?: return@synchronized false
            var decodedAny = false
            try {
                val inIdx = mc.dequeueInputBuffer(10_000)
                if (inIdx >= 0) {
                    val buf = mc.getInputBuffer(inIdx)
                    if (buf == null || data.size > buf.capacity()) {
                        resetDecoderLocked()
                        shouldRequestKeyframe = true
                        return@synchronized false
                    }
                    buf.clear()
                    buf.put(data)
                    ptsUs += 1_000_000L / maxOf(1, streamFps)
                    val flags = if (isKey) MediaCodec.BUFFER_FLAG_KEY_FRAME else 0
                    mc.queueInputBuffer(inIdx, 0, data.size, ptsUs, flags)
                    if (isKey) {
                        needKeyframe = false
                    }
                }

                val info = MediaCodec.BufferInfo()
                var timeoutUs = if (isKey || !trackFrame) 10_000L else 0L
                var drainSteps = 0
                while (drainSteps < 16) {
                    drainSteps += 1
                    val outIdx = mc.dequeueOutputBuffer(info, timeoutUs)
                    @Suppress("DEPRECATION")
                    when {
                        outIdx >= 0 -> {
                            mc.releaseOutputBuffer(outIdx, true)
                            decodedAny = true
                            timeoutUs = 0L
                        }
                        outIdx == MediaCodec.INFO_OUTPUT_FORMAT_CHANGED ||
                            outIdx == MediaCodec.INFO_OUTPUT_BUFFERS_CHANGED -> {
                            // First keyframe commonly reports INFO_OUTPUT_FORMAT_CHANGED before
                            // producing a frame; loop past it to drain the rendered buffer.
                            continue
                        }
                        else -> break
                    }
                }
            } catch (_: Exception) {
                resetDecoderLocked()
                shouldRequestKeyframe = true
                return@synchronized false
            }
            decodedAny
        }
        if (shouldRequestKeyframe) {
            hub.requestKeyframe()
        }
        return produced
    }
}

internal fun computeH264MaxInputSize(width: Int, height: Int, packetSize: Int): Int {
    val safeW = maxOf(width, 1).toLong()
    val safeH = maxOf(height, 1).toLong()
    val pixelEstimate = safeW * safeH
    val packetEstimate = maxOf(packetSize, 0).toLong() * 2L
    val floorBytes = 1024L * 1024L
    val capBytes = 16L * 1024L * 1024L
    val requested = maxOf(pixelEstimate, packetEstimate, floorBytes)
    return minOf(maxOf(requested, packetSize.toLong()), capBytes).toInt()
}

private fun splitAnnexBNalus(data: ByteArray): List<ByteArray> {
    val out = ArrayList<ByteArray>()
    var i = 0
    var start = -1
    while (i < data.size) {
        val scLen = when {
            i + 3 < data.size && data[i] == 0.toByte() && data[i + 1] == 0.toByte() &&
                data[i + 2] == 0.toByte() && data[i + 3] == 1.toByte() -> 4
            i + 2 < data.size && data[i] == 0.toByte() && data[i + 1] == 0.toByte() &&
                data[i + 2] == 1.toByte() -> 3
            else -> 0
        }
        if (scLen > 0) {
            if (start in 0 until i) out.add(data.copyOfRange(start, i))
            i += scLen
            start = i
        } else {
            i++
        }
    }
    if (start in 0 until data.size) out.add(data.copyOfRange(start, data.size))
    return out
}
