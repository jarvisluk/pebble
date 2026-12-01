package ai.pebble.android

import android.app.Application
import android.content.Intent
import android.graphics.Color
import android.net.Uri
import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.SystemBarStyle
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.compose.foundation.isSystemInDarkTheme
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.key
import androidx.core.view.WindowCompat
import ai.pebble.android.data.PebbleStore
import ai.pebble.android.i18n.L
import ai.pebble.android.ui.nav.DeepLinkAction
import ai.pebble.android.ui.nav.DeepLinkRoute
import ai.pebble.android.ui.nav.PebbleRouter
import ai.pebble.android.ui.nav.RootScaffold
import ai.pebble.android.ui.nav.dispatchConnectedDeepLink
import ai.pebble.android.ui.nav.shouldPersistDeepLinkAppearance
import ai.pebble.android.ui.theme.PebbleTheme
import kotlinx.coroutines.launch

class PebbleApplication : Application() {
    val store: PebbleStore by lazy { PebbleStore(this) }
}

class MainActivity : ComponentActivity() {
    private val appStore: PebbleStore
        get() = (application as PebbleApplication).store

    private val router = PebbleRouter()

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        WindowCompat.setDecorFitsSystemWindows(window, false)
        router.translate = appStore::t
        router.isCompact = resources.configuration.screenWidthDp < 600

        appStore.onOpenExternalUrl = { rawUrl ->
            runCatching {
                startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(rawUrl)))
            }
        }

        if (savedInstanceState == null) {
            intent?.dataString?.let { handleDeepLink(it) }
        }

        setContent {
            val sysDark = isSystemInDarkTheme()
            val dark = when (appStore.themePref) {
                "dark" -> true
                "light" -> false
                else -> sysDark
            }

            DisposableEffect(dark) {
                enableEdgeToEdge(
                    statusBarStyle = if (dark) {
                        SystemBarStyle.dark(Color.TRANSPARENT)
                    } else {
                        SystemBarStyle.light(Color.TRANSPARENT, Color.TRANSPARENT)
                    },
                    navigationBarStyle = if (dark) {
                        SystemBarStyle.dark(Color.TRANSPARENT)
                    } else {
                        SystemBarStyle.light(Color.TRANSPARENT, Color.TRANSPARENT)
                    },
                )
                onDispose {}
            }

            PebbleTheme(dark = dark) {
                key(appStore.langRevision) {
                    RootScaffold(store = appStore, router = router)
                }
            }
        }
    }

    override fun onStart() {
        super.onStart()
        appStore.onForegroundChanged(true)
    }

    override fun onStop() {
        super.onStop()
        appStore.onForegroundChanged(false)
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        intent.dataString?.let { handleDeepLink(it) }
    }

    private fun handleDeepLink(rawUrl: String) {
        val route = DeepLinkRoute.parse(rawUrl) ?: return
        val persistAppearance = shouldPersistDeepLinkAppearance(
            action = route.action,
            isEphemeralSession = appStore.isEphemeralSession,
        )
        route.theme?.let { theme ->
            if (appStore.themePref != theme) {
                appStore.updateThemePref(theme, persist = persistAppearance)
            }
        }
        route.lang?.let { lang ->
            if (appStore.langPref != lang || L.lang != appStore.resolvedLang) {
                appStore.updateLangPref(lang, persist = persistAppearance)
            }
        }
        when (val action = route.action) {
            DeepLinkAction.Appearance -> Unit
            is DeepLinkAction.Connect -> {
                router.pendingDeepLink = null
                action.botId?.let { router.queueOpenBot(it) }
                appStore.scope.launch {
                    runCatching {
                        appStore.addAndConnectServer(
                            label = "",
                            address = action.link,
                            token = action.token,
                            ephemeral = action.ephemeral,
                        )
                    }
                }
            }
            else -> {
                if (appStore.isConnected && appStore.activeServer != null) {
                    router.pendingDeepLink = null
                    dispatchConnectedDeepLink(action, appStore, router)
                } else {
                    router.pendingDeepLink = action
                }
            }
        }
    }
}
