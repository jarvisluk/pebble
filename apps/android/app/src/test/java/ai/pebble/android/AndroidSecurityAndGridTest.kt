package ai.pebble.android

import ai.pebble.android.data.ApiClient
import ai.pebble.android.data.DesktopTarget
import ai.pebble.android.data.HubException
import ai.pebble.android.data.HubJson
import ai.pebble.android.data.SecureStore
import ai.pebble.android.data.asDisplayString
import ai.pebble.android.data.asStringList
import ai.pebble.android.data.sanitizeTempFileName
import ai.pebble.android.data.validateExternalHttpUrl
import ai.pebble.android.ui.desktop.GridServerEvent
import ai.pebble.android.ui.desktop.WS_GRID_FRAME_JPEG
import ai.pebble.android.ui.desktop.buildGridSubscribePayload
import ai.pebble.android.ui.desktop.parseGridBinaryFrame
import ai.pebble.android.ui.desktop.parseGridTextMessage
import kotlinx.serialization.json.jsonObject
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Test
import java.io.IOException
import java.security.KeyStoreException
import java.security.ProviderException
import java.security.UnrecoverableKeyException
import javax.crypto.AEADBadTagException
import javax.crypto.BadPaddingException

class AndroidSecurityAndGridTest {
    @Test
    fun desktopGridSubscribePayloadUsesMaxFps() {
        val raw = buildGridSubscribePayload(
            targets = listOf("local", "virtual:1", "node-a"),
            maxFps = 2,
            maxDim = 480,
        )
        val obj = HubJson.parseToJsonElement(raw).jsonObject
        assertEquals("subscribe", obj["type"]?.asDisplayString())
        assertEquals("2", obj["maxFps"]?.asDisplayString())
        assertEquals("480", obj["maxDim"]?.asDisplayString())
        assertNull("must not send legacy fps key", obj["fps"])
        assertEquals(listOf("local", "virtual:1", "node-a"), obj["targets"]?.asStringList())
    }

    @Test
    fun desktopGridTextMessagesParseSubscribedAndTargetState() {
        val sub = parseGridTextMessage(
            """{"type":"subscribed","version":3,"targets":["local","virtual:1"],"maxDim":640,"maxFps":2.0}""",
        ) as? GridServerEvent.Subscribed
        assertNotNull(sub)
        assertEquals(listOf("local", "virtual:1"), sub?.targets)
        assertEquals(3L, sub?.version)
        assertEquals(640, sub?.maxDim)
        assertEquals(2.0, sub?.maxFps ?: 0.0, 0.001)

        val st = parseGridTextMessage(
            """{"type":"target_state","target":"virtual:1","idx":1,"state":"frozen"}""",
        ) as? GridServerEvent.TargetState
        assertNotNull(st)
        assertEquals("virtual:1", st?.target)
        assertEquals("frozen", st?.state)
        assertEquals(1, st?.idx)

        assertNull(parseGridTextMessage("""{"type":"unknown"}"""))
        assertNull(parseGridTextMessage("not-json"))
    }

    @Test
    fun desktopGridBinaryFrameMatchesServerWireProtocol() {
        val targets = listOf("local", "virtual:1", "node-b")
        val jpeg = byteArrayOf(0xFF.toByte(), 0xD8.toByte(), 0xFF.toByte(), 0xE0.toByte(), 0x11, 0x22)

        // Frame 1: seq = 1 (high 16 bits are 0x0000, which old parser dropped as targetLen == 0)
        val pkt1 = ByteArray(7 + jpeg.size)
        pkt1[0] = WS_GRID_FRAME_JPEG
        pkt1[1] = 1 // idx -> "virtual:1"
        pkt1[2] = 0x00
        pkt1[3] = 0x00
        pkt1[4] = 0x00
        pkt1[5] = 0x01
        pkt1[6] = 0x02 // flags
        System.arraycopy(jpeg, 0, pkt1, 7, jpeg.size)

        val parsed1 = parseGridBinaryFrame(pkt1, targets)
        assertNotNull(parsed1)
        assertEquals(1, parsed1!!.targetIdx)
        assertEquals("virtual:1", parsed1.target)
        assertEquals(1L, parsed1.seq)
        assertEquals(2, parsed1.flags)
        assertEquals(7, parsed1.jpegOffset)
        assertEquals(jpeg.size, parsed1.jpegLength)
        assertArrayEquals(jpeg, pkt1.copyOfRange(parsed1.jpegOffset, parsed1.jpegOffset + parsed1.jpegLength))

        // Frame 2: unsigned 32-bit big-endian seq with MSB set (> Int.MAX_VALUE)
        val pkt2 = ByteArray(7 + jpeg.size)
        pkt2[0] = WS_GRID_FRAME_JPEG
        pkt2[1] = 2 // idx -> "node-b"
        pkt2[2] = 0x80.toByte()
        pkt2[3] = 0x00
        pkt2[4] = 0x01
        pkt2[5] = 0x05
        pkt2[6] = 0x00
        System.arraycopy(jpeg, 0, pkt2, 7, jpeg.size)

        val parsed2 = parseGridBinaryFrame(pkt2, targets)
        assertNotNull(parsed2)
        assertEquals("node-b", parsed2!!.target)
        assertEquals(0x80000105L, parsed2.seq)

        // Invalid frames rejected cleanly
        val badMagic = pkt1.copyOf().apply { this[0] = 0x11 }
        assertNull(parseGridBinaryFrame(badMagic, targets))

        val outOfBoundsIdx = pkt1.copyOf().apply { this[1] = 3 }
        assertNull(parseGridBinaryFrame(outOfBoundsIdx, targets))

        val headerOnly = pkt1.copyOfRange(0, 7)
        assertNull(parseGridBinaryFrame(headerOnly, targets))

        assertNull(parseGridBinaryFrame(pkt1, emptyList()))
    }

    @Test
    fun desktopTargetIsSleepingMatchesServerPowerStates() {
        assertTrue(DesktopTarget(id = "virtual:1", powerState = "frozen").isSleeping)
        assertTrue(DesktopTarget(id = "virtual:2", powerState = "stopped").isSleeping)
        assertFalse(DesktopTarget(id = "local", powerState = "running").isSleeping)
        assertFalse(DesktopTarget(id = "local", powerState = "awake").isSleeping)
        assertFalse(DesktopTarget(id = "local", powerState = "live").isSleeping)
        assertFalse(DesktopTarget(id = "local", powerState = "asleep").isSleeping)
        assertFalse(DesktopTarget(id = "local", powerState = "sleeping").isSleeping)
        assertFalse(DesktopTarget(id = "local", powerState = null).isSleeping)
    }

    @Test
    fun apiClientAttachesBearerOnlyForSameOriginAndRejectsCrossOriginWhenRequired() {
        val client = ApiClient(base = "https://hub.example:8443", token = "super-secret-token")

        // Relative path -> same origin -> Bearer attached
        val relReq = client.buildRequest("/api/media/m1", requireSameOrigin = true)
        assertEquals("https://hub.example:8443/api/media/m1", relReq.url.toString())
        assertEquals("Bearer super-secret-token", relReq.header("Authorization"))

        // Same-origin absolute URL -> Bearer attached
        val sameAbsReq = client.buildRequest("https://hub.example:8443/api/media/m2", requireSameOrigin = true)
        assertEquals("https://hub.example:8443/api/media/m2", sameAbsReq.url.toString())
        assertEquals("Bearer super-secret-token", sameAbsReq.header("Authorization"))

        // Default port equivalence (https://hub.example vs https://hub.example:443)
        val defaultPortClient = ApiClient(base = "https://hub.example", token = "tok")
        val sameDefaultPort = defaultPortClient.buildRequest("https://hub.example:443/api/bots", requireSameOrigin = true)
        assertEquals("Bearer tok", sameDefaultPort.header("Authorization"))

        // Cross-origin URLs must NEVER receive Authorization header and must fail when requireSameOrigin=true
        val crossOriginUrls = listOf(
            "https://evil.example:8443/api/media/x",
            "https://hub.example.evil.com:8443/api/media/x",
            "https://hub.example:9443/api/media/x",
            "http://hub.example:8443/api/media/x",
            "https://hub.example:8443@evil.example/api/media/x",
        )
        for (url in crossOriginUrls) {
            val req = client.buildRequest(url, requireSameOrigin = false)
            assertNull("Must not leak Bearer token to cross-origin URL: $url", req.header("Authorization"))

            try {
                client.buildRequest(url, requireSameOrigin = true)
                fail("Expected cross-origin rejection for: $url")
            } catch (e: HubException) {
                assertEquals(403, e.status)
                assertEquals("cross_origin_rejected", e.code)
            }
        }

        // Protocol-relative and non-HTTP schemes rejected
        val invalidPaths = listOf("//evil.example/a", "file:///etc/passwd", "ftp://hub.example/a")
        for (bad in invalidPaths) {
            try {
                client.buildRequest(bad, requireSameOrigin = false)
                fail("Expected invalid path rejection for: $bad")
            } catch (_: HubException) {
                // expected
            }
        }
    }

    @Test
    fun sanitizeTempFileNamePreventsDotTraversalAndSeparators() {
        assertEquals("report.pdf", sanitizeTempFileName("report.pdf"))
        assertEquals("report.pdf", sanitizeTempFileName("../../dir/report.pdf"))
        assertEquals("report.pdf", sanitizeTempFileName("C:\\Users\\test\\report.pdf"))
        assertEquals("file", sanitizeTempFileName("."))
        assertEquals("file", sanitizeTempFileName(".."))
        assertEquals("file", sanitizeTempFileName("..."))
        assertEquals("file", sanitizeTempFileName("/.."))
        assertEquals("file", sanitizeTempFileName("foo/.."))
        assertEquals("fallback.bin", sanitizeTempFileName("..", fallback = "fallback.bin"))
        assertEquals("file", sanitizeTempFileName("..", fallback = ".."))
        assertEquals("a_b.txt", sanitizeTempFileName("a\u0000b.txt"))
    }

    @Test
    fun validateExternalHttpUrlEnforcesStrictHttpHttpsAllowlist() {
        assertEquals("https://github.com/jarvisluk/pebble", validateExternalHttpUrl("https://github.com/jarvisluk/pebble"))
        assertEquals("http://127.0.0.1:3789/login", validateExternalHttpUrl("  http://127.0.0.1:3789/login  "))

        val rejected = listOf(
            null,
            "",
            "   ",
            "file:///etc/passwd",
            "intent://scan/#Intent;scheme=zxing;end",
            "javascript:alert(1)",
            "tel:+123456789",
            "ssh://user@host",
            "pebble://connect?link=http://evil.tld",
            "content://media/external/images/1",
        )
        for (bad in rejected) {
            assertNull("Expected external URL rejection for: $bad", validateExternalHttpUrl(bad))
        }
    }

    @Test
    fun secureStorePreservesEntriesOnTransientKeystoreErrors() {
        assertFalse(SecureStore.isIrrecoverableCorruption(KeyStoreException("keystore daemon busy")))
        assertFalse(SecureStore.isIrrecoverableCorruption(ProviderException("transient provider error")))
        assertFalse(SecureStore.isIrrecoverableCorruption(UnrecoverableKeyException("device locked")))
        assertFalse(SecureStore.isIrrecoverableCorruption(IOException("transient io")))
        assertFalse(SecureStore.isIrrecoverableCorruption(IllegalStateException("temporary state")))

        assertTrue(SecureStore.isIrrecoverableCorruption(AEADBadTagException("tag mismatch")))
        assertTrue(SecureStore.isIrrecoverableCorruption(BadPaddingException("corrupt block")))
        assertTrue(SecureStore.isIrrecoverableCorruption(IllegalArgumentException("bad base64")))
    }
}
