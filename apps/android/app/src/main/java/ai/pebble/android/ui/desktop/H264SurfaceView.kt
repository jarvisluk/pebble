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
    )

    private val mainHandler = Handler(Looper.getMainLooper())
    private val leases = HashMap<DesktopStreamOwner, Lease>()
    private var sidebarView: H264NativeSurfaceView? = null
    private var stageView: H264NativeSurfaceView? = null

    private var ws: WebSocket? = null
    private var activeKey: String = ""
    private var activeToken: String = ""
    private var activePreset: String = "auto"
    private var activeTrackFps: Boolean = true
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
            if (ws != null && activeTrackFps) {
                activeView()?.deliverStatus(connected, fps)
                mainHandler.postDelayed(this, 1000)
            }
        }
    }

    private fun activeView(): H264NativeSurfaceView? = stageView ?: sidebarView

    fun isConnectedFor(streamKey: String): Boolean =
        ws != null && connected && activeKey == streamKey

    fun currentMetaFor(streamKey: String): DesktopStreamMeta? =
        if (activeKey == streamKey) lastMeta else null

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
        val prev = activeView()
        when (owner) {
            DesktopStreamOwner.STAGE -> stageView = view
            DesktopStreamOwner.SIDEBAR -> sidebarView = view
        }
        val next = activeView()
        if (next != null && next === view && (next !== prev || connected)) {
            replayStateTo(next)
        }
    }

    internal fun detachView(owner: DesktopStreamOwner, view: H264NativeSurfaceView) {
        val prev = activeView()
        when (owner) {
            DesktopStreamOwner.STAGE -> if (stageView === view) stageView = null
            DesktopStreamOwner.SIDEBAR -> if (sidebarView === view) sidebarView = null
        }
        val next = activeView()
        if (next != null && next !== prev && connected) {
            replayStateTo(next)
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
        val cur = ws ?: return
        val payload = JSONObject().put("type", "input").put("event", JSONObject(eventJson)).toString()
        cur.send(payload)
    }

    fun requestKeyframe() {
        activeView()?.markNeedKeyframe()
        ws?.send("""{"type":"keyframe"}""")
    }

    fun stopNow() {
        mainHandler.removeCallbacks(stopGraceRunnable)
        mainHandler.removeCallbacks(fpsRunnable)
        leases.clear()
        ws?.cancel()
        ws = null
        activeKey = ""
        activeToken = ""
        activePreset = "auto"
        connected = false
        hadFirstFrame = false
        reportedPreFrameError = false
        lastMeta = null
        lastKeyPayload = null
        lastVps = null
        lastSps = null
        lastPps = null
        frameCounter.set(0)
        stageView?.resetDecoder()
        sidebarView?.resetDecoder()
    }

    private fun replayStateTo(view: H264NativeSurfaceView) {
        lastMeta?.let { meta ->
            mainHandler.post { view.deliverMeta(meta) }
        }
        val keyData = lastKeyPayload
        if (connected && keyData != null) {
            view.seedParameterSets(lastVps, lastSps, lastPps)
            view.decodePacket(keyData, isKey = true, isHevc = lastKeyIsHevc, trackFrame = false)
            mainHandler.post { view.deliverStatus(true, 0) }
            ws?.send("""{"type":"keyframe"}""")
        }
    }

    private fun reconcile() {
        val win = leases[DesktopStreamOwner.STAGE] ?: leases[DesktopStreamOwner.SIDEBAR]
        if (win == null) {
            stopNow()
            return
        }
        val canReuse = ws != null && activeKey == win.streamKey && activeToken == win.token
        if (canReuse) {
            if (activeTrackFps != win.trackFps) {
                activeTrackFps = win.trackFps
                mainHandler.removeCallbacks(fpsRunnable)
                if (activeTrackFps) {
                    frameCounter.set(0)
                    mainHandler.postDelayed(fpsRunnable, 1000)
                }
            }
            if (activePreset != win.preset) {
                activePreset = win.preset
                ws?.send(JSONObject().put("type", "profile").put("preset", win.preset).toString())
            }
            activeView()?.let { view ->
                if (connected) {
                    replayStateTo(view)
                }
            }
            return
        }

        connectFresh(win)
    }

    private fun connectFresh(lease: Lease) {
        mainHandler.removeCallbacks(fpsRunnable)
        ws?.cancel()
        ws = null
        stageView?.resetDecoder()
        sidebarView?.resetDecoder()

        activeKey = lease.streamKey
        activeToken = lease.token
        activePreset = lease.preset
        activeTrackFps = lease.trackFps
        connected = false
        hadFirstFrame = false
        reportedPreFrameError = false
        lastMeta = null
        lastKeyPayload = null
        lastVps = null
        lastSps = null
        lastPps = null
        frameCounter.set(0)

        val reqBuilder = ApiClient.attachClientHeaders(Request.Builder().url(lease.url))
        if (lease.token.isNotBlank()) {
            reqBuilder.addHeader("Authorization", "Bearer ${lease.token}")
        }
        if (activeTrackFps) {
            mainHandler.postDelayed(fpsRunnable, 1000)
        }

        ws = SharedHttp.wsClient.newWebSocket(reqBuilder.build(), object : WebSocketListener() {
            override fun onOpen(webSocket: WebSocket, response: Response) {
                if (ws === webSocket && activePreset != "auto") {
                    webSocket.send(JSONObject().put("type", "profile").put("preset", activePreset).toString())
                }
            }

            override fun onMessage(webSocket: WebSocket, text: String) {
                if (ws !== webSocket) return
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
                            lastMeta = meta
                            mainHandler.post {
                                activeView()?.applyMeta(meta, fps)
                            }
                        }
                        "error" -> {
                            val code = obj.optString("code", "")
                            val msg = obj.optString("error", "stream error")
                            emitError(code, msg)
                        }
                    }
                }
            }

            override fun onMessage(webSocket: WebSocket, bytes: ByteString) {
                if (ws !== webSocket) return
                val arr = bytes.toByteArray()
                if (arr.size < 2) return
                val kind = arr[0].toInt() and 0xFF
                if (kind != 0x02 && kind != 0x03 && kind != 0x04 && kind != 0x05) return
                val isKey = kind == 0x02 || kind == 0x04
                val isHevc = kind == 0x04 || kind == 0x05
                val payload = arr.copyOfRange(1, arr.size)
                if (isKey) {
                    cacheKeyPacket(payload, isHevc)
                }
                val view = activeView() ?: return
                val decoded = view.decodePacket(payload, isKey = isKey, isHevc = isHevc, trackFrame = true)
                if (decoded) {
                    if (activeTrackFps) frameCounter.incrementAndGet()
                    if (!connected) {
                        connected = true
                        hadFirstFrame = true
                        val curFps = if (activeTrackFps) frameCounter.get() else 0
                        mainHandler.post { activeView()?.deliverStatus(true, curFps) }
                    }
                }
            }

            override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
                if (ws !== webSocket) return
                ws = null
                emitError("", t.message ?: "connection failed")
            }

            override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                if (ws !== webSocket) return
                ws = null
                if (!hadFirstFrame) {
                    emitError("", reason.ifBlank { "closed" })
                } else {
                    connected = false
                    mainHandler.post { activeView()?.deliverStatus(false, 0) }
                }
            }
        })
    }

    private fun emitError(code: String, msg: String) {
        connected = false
        mainHandler.post {
            val view = activeView()
            view?.deliverStatus(false, 0)
            if (!hadFirstFrame) {
                if (!reportedPreFrameError) {
                    reportedPreFrameError = true
                    view?.deliverStreamError(code, msg)
                }
            } else {
                view?.deliverStreamError(code, msg)
            }
        }
    }

    private fun cacheKeyPacket(payload: ByteArray, isHevc: Boolean) {
        lastKeyPayload = payload
        lastKeyIsHevc = isHevc
        val nalus = splitAnnexBNalus(payload)
        for (n in nalus) {
            if (isHevc) {
                when ((n[0].toInt() ushr 1) and 0x3F) {
                    32 -> lastVps = n
                    33 -> lastSps = n
                    34 -> lastPps = n
                }
            } else {
                when (n[0].toInt() and 0x1F) {
                    7 -> lastSps = n
                    8 -> lastPps = n
                }
            }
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
                view.updateConfig(streamKey, url, token, preset, active, trackFps)
            }
        },
        update = { view ->
            view.onMeta = onMeta
            view.onStatus = onStatus
            view.onStreamError = onStreamError
            view.updateConfig(streamKey, url, token, preset, active, trackFps)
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
    @Volatile
    private var needKeyframe = true
    private var videoW = 0
    private var videoH = 0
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
    ) {
        streamKey = nextKey
        url = nextUrl
        token = nextToken
        preset = nextPreset.ifBlank { "auto" }
        active = nextActive
        trackFps = nextTrackFps
        if (surface != null) {
            hub.updateLease(owner, streamKey, url, token, preset, active, trackFps)
        }
    }

    fun resetDecoder() {
        synchronized(codecLock) {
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
            needKeyframe = true
        }
    }

    override fun onSurfaceTextureAvailable(st: SurfaceTexture, width: Int, height: Int) {
        surface = Surface(st)
        updateTextureTransform(width, height)
        hub.attachView(owner, this)
        hub.updateLease(owner, streamKey, url, token, preset, active, trackFps)
    }

    override fun onSurfaceTextureSizeChanged(st: SurfaceTexture, width: Int, height: Int) {
        updateTextureTransform(width, height)
    }

    override fun onSurfaceTextureDestroyed(st: SurfaceTexture): Boolean {
        hub.detachView(owner, this)
        resetDecoder()
        surface?.release()
        surface = null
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
        for (n in nalus) {
            if (isHevc) {
                when ((n[0].toInt() ushr 1) and 0x3F) {
                    32 -> vps = n
                    33 -> sps = n
                    34 -> pps = n
                }
            } else {
                when (n[0].toInt() and 0x1F) {
                    7 -> sps = n
                    8 -> pps = n
                }
            }
        }

        val targetCodec = if (isHevc) "hevc" else "h264"
        synchronized(codecLock) {
            val surf = surface ?: return false
            val w = if (videoW > 0) videoW else 1280
            val h = if (videoH > 0) videoH else 720
            val curVps = vps
            val curSps = sps
            val curPps = pps
            val paramsChanged = isKey && curSps != null && curPps != null && (!isHevc || curVps != null) && (
                configuredCodec != targetCodec ||
                    configuredW != w ||
                    configuredH != h ||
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
                val initSps = curSps ?: return false
                val initPps = curPps ?: return false
                val initVps = if (isHevc) (curVps ?: return false) else null
                try {
                    val mime = if (isHevc) MediaFormat.MIMETYPE_VIDEO_HEVC else MediaFormat.MIMETYPE_VIDEO_AVC
                    val format = MediaFormat.createVideoFormat(mime, w, h)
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
                    mc.configure(format, surf, null, 0)
                    mc.start()
                    codec = mc
                    configuredCodec = targetCodec
                    configuredVps = initVps?.copyOf()
                    configuredSps = initSps.copyOf()
                    configuredPps = initPps.copyOf()
                    configuredW = w
                    configuredH = h
                } catch (e: Exception) {
                    mainHandler.post { onStreamError?.invoke("", e.message ?: "codec error") }
                    return false
                }
            }

            val mc = codec ?: return false
            var produced = false
            try {
                val inIdx = mc.dequeueInputBuffer(10_000)
                if (inIdx >= 0) {
                    val buf = mc.getInputBuffer(inIdx)
                    buf?.clear()
                    buf?.put(data)
                    ptsUs += 1_000_000L / maxOf(1, streamFps)
                    val flags = if (isKey) MediaCodec.BUFFER_FLAG_KEY_FRAME else 0
                    mc.queueInputBuffer(inIdx, 0, data.size, ptsUs, flags)
                }

                val info = MediaCodec.BufferInfo()
                var outIdx = mc.dequeueOutputBuffer(info, 0)
                while (outIdx >= 0) {
                    mc.releaseOutputBuffer(outIdx, true)
                    produced = true
                    if (trackFrame && needKeyframe) {
                        needKeyframe = false
                    }
                    outIdx = mc.dequeueOutputBuffer(info, 0)
                }
            } catch (_: Exception) {
                hub.requestKeyframe()
            }
            return produced
        }
    }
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
