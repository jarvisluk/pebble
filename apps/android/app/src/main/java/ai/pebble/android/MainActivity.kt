package ai.pebble.android

import android.app.Application
import android.content.Intent
import android.graphics.Color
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
import ai.pebble.android.data.SharedHttp
import ai.pebble.android.data.openExternalHttpUrl
import ai.pebble.android.i18n.L
import ai.pebble.android.ui.nav.DeepLinkAction
import ai.pebble.android.ui.nav.DeepLinkRoute
import ai.pebble.android.ui.nav.PebbleRouter
import ai.pebble.android.ui.nav.RootScaffold
import ai.pebble.android.ui.nav.dispatchConnectedDeepLink
import ai.pebble.android.ui.theme.PebbleTheme
import coil3.ImageLoader
import coil3.PlatformContext
import coil3.SingletonImageLoader
import coil3.network.okhttp.OkHttpNetworkFetcherFactory
import java.lang.ref.WeakReference

class PebbleApplication : Application(), SingletonImageLoader.Factory {
    val store: PebbleStore by lazy { PebbleStore(this) }

    override fun newImageLoader(context: PlatformContext): ImageLoader =
        ImageLoader.Builder(context)
            .components {
                add(OkHttpNetworkFetcherFactory(callFactory = { SharedHttp.apiClient }))
            }
            .build()
}

class MainActivity : ComponentActivity() {
    private val appStore: PebbleStore
        get() = (application as PebbleApplication).store

    private val router = PebbleRouter()
    private var externalUrlHandler: ((String) -> Unit)? = null

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        WindowCompat.setDecorFitsSystemWindows(window, false)
        router.translate = appStore::t
        router.isCompact = resources.configuration.screenWidthDp < 600

        val activityRef = WeakReference(this)
        val appCtx = applicationContext
        val urlHandler: (String) -> Unit = { rawUrl ->
            val ctx = activityRef.get()?.takeIf { !it.isFinishing && !it.isDestroyed } ?: appCtx
            openExternalHttpUrl(ctx, rawUrl)
        }
        externalUrlHandler = urlHandler
        appStore.onOpenExternalUrl = urlHandler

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

    override fun onDestroy() {
        if (appStore.onOpenExternalUrl === externalUrlHandler) {
            appStore.onOpenExternalUrl = null
        }
        externalUrlHandler = null
        super.onDestroy()
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        intent.dataString?.let { handleDeepLink(it) }
    }

    private fun handleDeepLink(rawUrl: String) {
        val route = DeepLinkRoute.parse(rawUrl) ?: return
        route.theme?.let { theme ->
            if (appStore.themePref != theme) {
                appStore.updateThemePref(theme)
            }
        }
        route.lang?.let { lang ->
            if (appStore.langPref != lang || L.lang != appStore.resolvedLang) {
                appStore.updateLangPref(lang)
            }
        }
        when (val action = route.action) {
            DeepLinkAction.Appearance -> Unit
            is DeepLinkAction.Connect -> {
                router.requestConnectConfirmation(action)
            }
            is DeepLinkAction.Interrupt -> {
                if (appStore.isConnected && appStore.activeServer != null) {
                    router.requestInterruptConfirmation(action)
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
