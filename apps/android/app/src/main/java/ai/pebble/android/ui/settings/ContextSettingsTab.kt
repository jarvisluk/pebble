package ai.pebble.android.ui.settings

import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.text.TextStyle
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.unit.dp
import ai.pebble.android.data.PebbleStore
import ai.pebble.android.data.errText
import ai.pebble.android.ui.nav.PebbleRouter
import ai.pebble.android.ui.theme.CardDivider
import ai.pebble.android.ui.theme.ConfirmItem
import ai.pebble.android.ui.theme.LocalPalette
import ai.pebble.android.ui.theme.MonoFont
import ai.pebble.android.ui.theme.PebbleDimens
import ai.pebble.android.ui.theme.PebbleFont
import ai.pebble.android.ui.theme.SectionCard
import ai.pebble.android.ui.theme.SectionHeader
import ai.pebble.android.ui.theme.pebbleFieldColors
import kotlinx.coroutines.launch

@Composable
fun ContextSettingsTab(
    store: PebbleStore,
    router: PebbleRouter,
    saving: Boolean,
    onSavingChange: (Boolean) -> Unit,
    onError: (String) -> Unit,
    onSaved: (String) -> Unit,
    onConfirm: (ConfirmItem) -> Unit,
) {
    val p = LocalPalette.current
    val scope = rememberCoroutineScope()

    val harnesses = settingsHarnessList(store)
    val installedHarnesses = installedHarnessList(store)
    val primaryHarness = installedHarnesses.firstOrNull()?.id.orEmpty()
    val defaultHarness = store.settings?.defaultHarness?.takeIf { it.isNotEmpty() } ?: primaryHarness

    fun currentBaseAutoRotate(): Boolean = store.settings?.sessionContext?.autoRotate ?: false
    fun currentBaseShowContextStats(): Boolean = store.settings?.sessionContext?.showContextStats == true
    fun currentBaseRecentMessages(): Int = (store.settings?.sessionContext?.recentMessages ?: 16).coerceIn(0, 100)
    fun currentBaseMinRotateTokens(): Int = (store.settings?.sessionContext?.minRotateTokens ?: 24000).coerceAtLeast(0)
    fun currentBaseSeedMaxChars(): Int = (store.settings?.sessionContext?.seedMaxChars ?: 28000).coerceAtLeast(0)
    fun currentBaseFallbackTtlSec(): Int = (store.settings?.sessionContext?.fallbackTtlSec ?: 300).coerceAtLeast(0)

    var autoRotate by remember { mutableStateOf(currentBaseAutoRotate()) }
    var showContextStats by remember { mutableStateOf(currentBaseShowContextStats()) }
    var recentMessagesText by remember { mutableStateOf(currentBaseRecentMessages().toString()) }
    var minRotateTokensText by remember { mutableStateOf(currentBaseMinRotateTokens().toString()) }
    var seedMaxCharsText by remember { mutableStateOf(currentBaseSeedMaxChars().toString()) }
    var fallbackTtlSecText by remember { mutableStateOf(currentBaseFallbackTtlSec().toString()) }
    var sessionCtxTouched by remember { mutableStateOf(false) }
    var loadingModelsFor by remember { mutableStateOf(setOf<String>()) }

    fun sync() {
        if (store.settings == null) return
        if (!sessionCtxTouched) {
            autoRotate = currentBaseAutoRotate()
            showContextStats = currentBaseShowContextStats()
            recentMessagesText = currentBaseRecentMessages().toString()
            minRotateTokensText = currentBaseMinRotateTokens().toString()
            seedMaxCharsText = currentBaseSeedMaxChars().toString()
            fallbackTtlSecText = currentBaseFallbackTtlSec().toString()
        }
    }

    val dirty = run {
        if (store.settings == null || !sessionCtxTouched) return@run false
        autoRotate != currentBaseAutoRotate() ||
            showContextStats != currentBaseShowContextStats() ||
            recentMessagesText.trim() != currentBaseRecentMessages().toString() ||
            minRotateTokensText.trim() != currentBaseMinRotateTokens().toString() ||
            seedMaxCharsText.trim() != currentBaseSeedMaxChars().toString() ||
            fallbackTtlSecText.trim() != currentBaseFallbackTtlSec().toString()
    }

    fun loadCands(harnessId: String, force: Boolean = false) {
        if (harnessId.isEmpty()) return
        if (!force && !store.models[harnessId].isNullOrEmpty()) return
        if (!force && harnessId in loadingModelsFor) return
        loadingModelsFor = loadingModelsFor + harnessId
        scope.launch {
            try {
                store.loadModels(harnessId, force = force)
            } catch (e: Throwable) {
                if (force) onError(errText(e, store.t("loadModelsFailed")))
            } finally {
                loadingModelsFor = loadingModelsFor - harnessId
            }
        }
    }

    fun preloadAllModels(force: Boolean = false) {
        installedHarnesses.forEach { h -> loadCands(h.id, force = force) }
    }

    suspend fun saveAll(): Boolean {
        onError("")
        onSaved("")
        val parsedRecent = recentMessagesText.trim().ifEmpty { currentBaseRecentMessages().toString() }.toIntOrNull()
        val parsedMinTok = minRotateTokensText.trim().ifEmpty { currentBaseMinRotateTokens().toString() }.toIntOrNull()
        val parsedSeedMax = seedMaxCharsText.trim().ifEmpty { currentBaseSeedMaxChars().toString() }.toIntOrNull()
        val parsedFallbackTtl = fallbackTtlSecText.trim().ifEmpty { currentBaseFallbackTtlSec().toString() }.toIntOrNull()
        if (parsedRecent == null || parsedMinTok == null || parsedSeedMax == null || parsedFallbackTtl == null ||
            parsedRecent < 0 || parsedMinTok < 0 || parsedSeedMax < 0 || parsedFallbackTtl < 0
        ) {
            onError(store.t("sessionCtxInvalidNumber"))
            return false
        }
        onSavingChange(true)
        return try {
            store.saveSessionContext(
                autoRotate = autoRotate,
                recentMessages = parsedRecent.coerceIn(0, 100),
                minRotateTokens = parsedMinTok,
                seedMaxChars = parsedSeedMax,
                fallbackTtlSec = parsedFallbackTtl,
                showContextStats = showContextStats,
            )
            sessionCtxTouched = false
            sync()
            router.settingsDirty = false
            onSaved(store.t("settingsSaved"))
            true
        } catch (e: Throwable) {
            onError(errText(e, store.t("saveFailed")))
            false
        } finally {
            onSavingChange(false)
        }
    }

    LaunchedEffect(dirty) {
        router.settingsDirty = dirty
    }

    LaunchedEffect(store.settings) {
        sync()
    }

    LaunchedEffect(store.isConnected) {
        if (store.isConnected) {
            runCatching { store.loadSettings() }
            sync()
            preloadAllModels()
        }
    }

    LaunchedEffect(store.modelsGeneration, installedHarnesses.map { it.id }) {
        if (store.isConnected) {
            preloadAllModels()
        }
    }

    DisposableEffect(Unit) {
        router.settingsSaveAction = { saveAll() }
        router.settingsDiscardAction = {
            sessionCtxTouched = false
            sync()
        }
        onDispose {
            router.settingsDirty = false
            router.settingsSaveAction = null
            router.settingsDiscardAction = null
        }
    }

    // Context Statistics (always-on in Settings)
    ContextStatsCard(
        store = store,
        onError = onError,
    )

    // Session Context Rotation
    SectionHeader(store.t("sessionCtxTitle"))
    SectionCard {
        Column(
            modifier = Modifier.padding(14.dp),
            verticalArrangement = Arrangement.spacedBy(10.dp),
        ) {
            Column(verticalArrangement = Arrangement.spacedBy(2.dp)) {
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    Text(
                        text = store.t("sessionCtxAutoRotate"),
                        color = p.text,
                        fontSize = PebbleFont.body,
                        modifier = Modifier.weight(1f),
                    )
                    PebbleSwitch(
                        checked = autoRotate,
                        enabled = !saving,
                        onCheckedChange = { next ->
                            autoRotate = next
                            sessionCtxTouched = true
                            onSaved("")
                        },
                    )
                }
                Text(
                    text = store.t("sessionCtxAutoRotateDesc"),
                    color = p.mute,
                    fontSize = PebbleFont.caption,
                )
            }

            CardDivider()

            Column(verticalArrangement = Arrangement.spacedBy(2.dp)) {
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    Text(
                        text = store.t("sessionCtxShowStats"),
                        color = p.text,
                        fontSize = PebbleFont.body,
                        modifier = Modifier.weight(1f),
                    )
                    PebbleSwitch(
                        checked = showContextStats,
                        enabled = !saving,
                        onCheckedChange = { next ->
                            showContextStats = next
                            sessionCtxTouched = true
                            onSaved("")
                        },
                    )
                }
                Text(
                    text = store.t("sessionCtxShowStatsDesc"),
                    color = p.mute,
                    fontSize = PebbleFont.caption,
                )
            }

            CardDivider()

            Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
                Text(
                    text = store.t("sessionCtxRecentMessages"),
                    color = p.text2,
                    fontSize = PebbleFont.secondary,
                    fontWeight = FontWeight.Medium,
                )
                OutlinedTextField(
                    value = recentMessagesText,
                    onValueChange = { next ->
                        val filtered = next.filter { it.isDigit() }.take(3)
                        if (filtered != recentMessagesText) {
                            recentMessagesText = filtered
                            sessionCtxTouched = true
                            onSaved("")
                        }
                    },
                    enabled = !saving,
                    placeholder = { Text("16", fontFamily = MonoFont, fontSize = PebbleFont.secondary) },
                    singleLine = true,
                    keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Number),
                    textStyle = TextStyle(fontFamily = MonoFont, fontSize = PebbleFont.secondary),
                    shape = PebbleDimens.rowShape,
                    colors = pebbleFieldColors(),
                    modifier = Modifier.fillMaxWidth(),
                )
                Text(
                    text = store.t("sessionCtxRecentMessagesHint"),
                    color = p.mute,
                    fontSize = PebbleFont.caption,
                )
            }

            Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
                Text(
                    text = store.t("sessionCtxMinRotateTokens"),
                    color = p.text2,
                    fontSize = PebbleFont.secondary,
                    fontWeight = FontWeight.Medium,
                )
                OutlinedTextField(
                    value = minRotateTokensText,
                    onValueChange = { next ->
                        val filtered = next.filter { it.isDigit() }.take(7)
                        if (filtered != minRotateTokensText) {
                            minRotateTokensText = filtered
                            sessionCtxTouched = true
                            onSaved("")
                        }
                    },
                    enabled = !saving,
                    placeholder = { Text("24000", fontFamily = MonoFont, fontSize = PebbleFont.secondary) },
                    singleLine = true,
                    keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Number),
                    textStyle = TextStyle(fontFamily = MonoFont, fontSize = PebbleFont.secondary),
                    shape = PebbleDimens.rowShape,
                    colors = pebbleFieldColors(),
                    modifier = Modifier.fillMaxWidth(),
                )
                Text(
                    text = store.t("sessionCtxMinRotateTokensHint"),
                    color = p.mute,
                    fontSize = PebbleFont.caption,
                )
            }

            Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
                Text(
                    text = store.t("sessionSeedMaxChars"),
                    color = p.text2,
                    fontSize = PebbleFont.secondary,
                    fontWeight = FontWeight.Medium,
                )
                OutlinedTextField(
                    value = seedMaxCharsText,
                    onValueChange = { next ->
                        val filtered = next.filter { it.isDigit() }.take(7)
                        if (filtered != seedMaxCharsText) {
                            seedMaxCharsText = filtered
                            sessionCtxTouched = true
                            onSaved("")
                        }
                    },
                    enabled = !saving,
                    placeholder = { Text("28000", fontFamily = MonoFont, fontSize = PebbleFont.secondary) },
                    singleLine = true,
                    keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Number),
                    textStyle = TextStyle(fontFamily = MonoFont, fontSize = PebbleFont.secondary),
                    shape = PebbleDimens.rowShape,
                    colors = pebbleFieldColors(),
                    modifier = Modifier.fillMaxWidth(),
                )
            }

            Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
                Text(
                    text = store.t("sessionCtxFallbackTtl"),
                    color = p.text2,
                    fontSize = PebbleFont.secondary,
                    fontWeight = FontWeight.Medium,
                )
                OutlinedTextField(
                    value = fallbackTtlSecText,
                    onValueChange = { next ->
                        val filtered = next.filter { it.isDigit() }.take(6)
                        if (filtered != fallbackTtlSecText) {
                            fallbackTtlSecText = filtered
                            sessionCtxTouched = true
                            onSaved("")
                        }
                    },
                    enabled = !saving,
                    placeholder = { Text("300", fontFamily = MonoFont, fontSize = PebbleFont.secondary) },
                    singleLine = true,
                    keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Number),
                    textStyle = TextStyle(fontFamily = MonoFont, fontSize = PebbleFont.secondary),
                    shape = PebbleDimens.rowShape,
                    colors = pebbleFieldColors(),
                    modifier = Modifier.fillMaxWidth(),
                )
                Text(
                    text = store.t("sessionCtxFallbackTtlHint"),
                    color = p.mute,
                    fontSize = PebbleFont.caption,
                )
            }
        }
    }

    // Prompt Cache Windows
    CacheWindowsCard(
        store = store,
        harnesses = harnesses,
        installedHarnesses = installedHarnesses,
        defaultHarness = defaultHarness,
        loadingModelsFor = loadingModelsFor,
        onLoadCandidates = { h, force -> loadCands(h, force = force) },
        onError = onError,
        onSaved = onSaved,
        onConfirm = onConfirm,
    )
}
