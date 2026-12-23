package app.rolltop.mobile

import android.Manifest
import android.content.ActivityNotFoundException
import android.content.Intent
import android.content.pm.PackageManager
import android.graphics.Bitmap
import android.graphics.Color
import android.net.Uri
import android.net.http.SslError
import android.os.Build
import android.os.Bundle
import android.view.Gravity
import android.view.View
import android.view.ViewGroup
import android.webkit.CookieManager
import android.webkit.SslErrorHandler
import android.webkit.WebResourceError
import android.webkit.WebResourceRequest
import android.webkit.WebResourceResponse
import android.webkit.WebSettings
import android.webkit.WebView
import android.webkit.WebViewClient
import android.widget.Button
import android.widget.EditText
import android.widget.FrameLayout
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.TextView
import android.widget.Toast
import androidx.activity.ComponentActivity
import androidx.activity.OnBackPressedCallback
import androidx.activity.result.contract.ActivityResultContracts
import androidx.core.app.NotificationManagerCompat
import androidx.core.view.ViewCompat
import androidx.core.view.WindowCompat
import androidx.core.view.WindowInsetsCompat
import androidx.core.view.WindowInsetsControllerCompat
import androidx.lifecycle.Lifecycle
import androidx.webkit.ServiceWorkerClientCompat
import androidx.webkit.ServiceWorkerControllerCompat
import androidx.webkit.WebViewFeature

class MainActivity : ComponentActivity() {
    private var webView: WebView? = null
    private var androidWebBridge: AndroidWebBridge? = null
    private var rolltopWebChromeClient: RolltopWebChromeClient? = null
    private var loadingOverlay: FrameLayout? = null
    private var loadingAnimationView: RolltopLoadingView? = null
    private var loadingRevealGate: LoadingRevealGate? = null
    private val nativeShareStore by lazy { NativeShareStore(applicationContext) }
    private var updatePromptPolicy = UpdatePromptPolicy()

    /** Whether the page an intent asked for has been opened. Android hands a
     * recreated activity the intent it was first started with, however long ago
     * that was followed, so this outlives the activity in its saved state. A
     * later intent does not clear it: the first one is still what comes back. */
    private var navigationIntentConsumed = false

    /** The page an intent asked for, until the server has answered with it. It
     * is what "Try again" opens, since the intent itself is used up by then, and
     * it survives a rotation for the same reason. */
    private var unfinishedTarget: String? = null
    private val contactPermissionLauncher = registerForActivityResult(ActivityResultContracts.RequestPermission()) { granted ->
        androidWebBridge?.handleContactPermissionResult(granted)
    }
    private val notificationPermissionLauncher = registerForActivityResult(ActivityResultContracts.RequestPermission()) { granted ->
        if (granted) NativePushRegistration.maybeRegister(this)
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        updatePromptPolicy = UpdatePromptPolicy(savedInstanceState?.getInt(STATE_PROMPTED_UPDATE_CODE) ?: 0)
        val followedBefore = NavigationIntentPolicy.followedBefore(
            savedInstanceState?.getBoolean(STATE_NAVIGATION_INTENT_CONSUMED),
            intent.flags and Intent.FLAG_ACTIVITY_LAUNCHED_FROM_HISTORY != 0
        )
        if (followedBefore) consumeNavigationIntent()
        unfinishedTarget = savedInstanceState?.getString(STATE_UNFINISHED_TARGET)
        installBackNavigation()
        WindowCompat.setDecorFitsSystemWindows(window, false)
        WindowInsetsControllerCompat(window, window.decorView).apply {
            isAppearanceLightStatusBars = true
            isAppearanceLightNavigationBars = true
        }
        NotificationChannels.ensure(this)
        if (savedInstanceState == null) dismissNotificationNamedBy(intent)
        NewMailPollWorker.schedule(this)
        UpdateCheckWorker.schedule(this)
        // Whether to ask depends on the server (its installed PWA notifies
        // instead), so a first start asks once the server is known.
        if (RolltopPrefs.serverUrl(this).isNotBlank()) requestNotificationPermission()
        if (RolltopPrefs.serverUrl(this).isBlank()) {
            showSetup()
        } else {
            showWeb(
                intent,
                savedInstanceState?.getBundle(STATE_WEB_VIEW),
                savedInstanceState?.getLong(STATE_LOADING_ANIMATION_ELAPSED_MS) ?: 0L
            )
        }
    }

    override fun onStart() {
        super.onStart()
        checkForServerUpdate()
        NativePushRegistration.maybeRegister(this)
        PushSubscriptionWorker.schedule(this)
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        dismissNotificationNamedBy(intent)
        setIntent(intent)
        unfinishedTarget = null
        if (webView == null) {
            if (RolltopPrefs.serverUrl(this).isBlank()) showSetup() else showWeb(intent)
        } else {
            explicitUrlForIntent(intent)?.let { target ->
                unfinishedTarget = target
                webView?.loadUrl(target)
                consumeNavigationIntent()
            }
        }
    }

    override fun onPause() {
        rememberCurrentLocation()
        CookieManager.getInstance().flush()
        super.onPause()
    }

    override fun onStop() {
        // Whatever was just entered in the calendar belongs on the home screen.
        // A rotation stops the activity too, and leaves nothing.
        if (!isChangingConfigurations) AgendaWidget.requestRefresh(this)
        super.onStop()
    }

    override fun onSaveInstanceState(outState: Bundle) {
        rememberCurrentLocation()
        outState.putInt(STATE_PROMPTED_UPDATE_CODE, updatePromptPolicy.lastPromptedVersionCode)
        outState.putBoolean(STATE_NAVIGATION_INTENT_CONSUMED, navigationIntentConsumed)
        outState.putString(STATE_UNFINISHED_TARGET, unfinishedTarget)
        outState.putLong(
            STATE_LOADING_ANIMATION_ELAPSED_MS,
            loadingAnimationView?.elapsedMs ?: RolltopLoadingView.DURATION_MS
        )
        webView?.let { view ->
            val state = Bundle()
            view.saveState(state)
            outState.putBundle(STATE_WEB_VIEW, state)
        }
        super.onSaveInstanceState(outState)
    }

    override fun onDestroy() {
        cancelLoadingExperience()
        androidWebBridge?.close()
        androidWebBridge = null
        rolltopWebChromeClient?.cancelPendingRequest()
        rolltopWebChromeClient = null
        webView?.destroy()
        webView = null
        super.onDestroy()
    }

    @Deprecated("Android contact picking uses the platform activity result callback.")
    override fun onActivityResult(requestCode: Int, resultCode: Int, data: Intent?) {
        if (androidWebBridge?.handleActivityResult(requestCode, resultCode, data) == true) return
        if (rolltopWebChromeClient?.handleActivityResult(requestCode, resultCode, data) == true) return
        super.onActivityResult(requestCode, resultCode, data)
    }

    private fun showSetup(initialUrl: String = RolltopPrefs.serverUrl(this), message: String = "") {
        cancelLoadingExperience()
        val root = shellScreen("Rolltop")
        val feedback = TextView(this).apply {
            text = message
            setTextColor(SHELL_ERROR_TEXT)
            visibility = if (message.isBlank()) View.GONE else View.VISIBLE
        }
        val input = EditText(this).apply {
            hint = "https://mail.example.com"
            inputType = android.text.InputType.TYPE_CLASS_TEXT or android.text.InputType.TYPE_TEXT_VARIATION_URI
            setSingleLine(true)
            setText(initialUrl)
            setSelection(text.length)
        }
        val connect = Button(this).apply { text = "Connect" }
        connect.setOnClickListener {
            val normalized = RolltopPrefs.normalizeBaseUrl(input.text.toString())
            if (normalized.isEmpty()) {
                input.error = "Enter a valid HTTPS Rolltop server URL."
                input.requestFocus()
                return@setOnClickListener
            }

            input.isEnabled = false
            connect.isEnabled = false
            connect.text = "Checking..."
            feedback.setTextColor(SHELL_MUTED_TEXT)
            feedback.text = "Checking the Rolltop server..."
            feedback.visibility = View.VISIBLE

            Thread({
                val result = RolltopServerValidator.validate(normalized)
                runOnUiThread {
                    if (isFinishing || isDestroyed) return@runOnUiThread
                    input.isEnabled = true
                    connect.isEnabled = true
                    connect.text = "Connect"
                    if (!result.valid) {
                        feedback.setTextColor(SHELL_ERROR_TEXT)
                        feedback.text = result.message
                        return@runOnUiThread
                    }
                    RolltopPrefs.setServerUrl(this@MainActivity, normalized)
                    NewMailPollWorker.schedule(this@MainActivity)
                    requestNotificationPermission()
                    showWeb(intent)
                }
            }, "rolltop-server-check").start()
        }
        val role = Button(this).apply {
            text = "Set as default mail app"
            setOnClickListener { RoleHelper.requestDefaultMailRole(this@MainActivity) }
        }
        root.addView(feedback, spacedLayoutParams(bottom = 12))
        root.addView(input, spacedLayoutParams(bottom = 8))
        root.addView(connect, spacedLayoutParams(bottom = 4))
        root.addView(role, spacedLayoutParams())
        showShellScreen(root)
    }

    /** The root of a screen drawn in place of the web app, carrying its title. */
    private fun shellScreen(title: String): LinearLayout =
        LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            gravity = Gravity.CENTER
            setPadding(dp(24), dp(24), dp(24), dp(24))
            addView(
                TextView(context).apply {
                    text = title
                    textSize = 28f
                },
                spacedLayoutParams(top = 0, bottom = 12)
            )
        }

    /**
     * A shell screen scrolls. Centred in a view the height of the window, the
     * server form with the keyboard up in landscape was taller than what was
     * left of the window, and a centred column that does not fit is clipped at
     * both ends - the button below the fold could not be reached. The viewport
     * is still filled, so a column that fits stays centred.
     */
    private fun showShellScreen(root: View) {
        val scroller = ScrollView(this).apply {
            isFillViewport = true
            setBackgroundColor(SHELL_BACKGROUND)
            addView(root, FrameLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT))
        }
        applySystemBarInsets(scroller)
        setContentView(scroller)
    }

    private fun showWeb(
        sourceIntent: Intent?,
        restoredState: Bundle? = null,
        restoredLoadingElapsedMs: Long = 0L
    ) {
        cancelLoadingExperience()
        androidWebBridge?.close()
        androidWebBridge = null
        val view = WebView(this)
        view.importantForAccessibility = View.IMPORTANT_FOR_ACCESSIBILITY_NO_HIDE_DESCENDANTS
        webView = view
        val serverOrigin = RolltopPrefs.serverUrl(this)
        val loadingAnimation = RolltopLoadingView(this).apply {
            importantForAccessibility = View.IMPORTANT_FOR_ACCESSIBILITY_NO
        }
        val loadingOverlay = FrameLayout(this).apply {
            setBackgroundColor(SHELL_BACKGROUND)
            isClickable = true
            importantForAccessibility = View.IMPORTANT_FOR_ACCESSIBILITY_YES
            contentDescription = getString(R.string.app_name)
            addView(
                loadingAnimation,
                FrameLayout.LayoutParams(
                    ViewGroup.LayoutParams.MATCH_PARENT,
                    ViewGroup.LayoutParams.MATCH_PARENT
                )
            )
        }
        fun removeLoadingOverlay() {
            // The root keeps painting the system-bar inset areas after the
            // overlay goes, so it stays on the shell colour; white would leave
            // a bright band around a page whose own ground is the shell colour.
            (view.parent as? View)?.setBackgroundColor(SHELL_BACKGROUND)
            (loadingOverlay.parent as? ViewGroup)?.removeView(loadingOverlay)
            if (this.loadingOverlay === loadingOverlay) this.loadingOverlay = null
            if (loadingAnimationView === loadingAnimation) loadingAnimationView = null
        }
        lateinit var revealGate: LoadingRevealGate
        revealGate = LoadingRevealGate {
            if (webView !== view || loadingRevealGate !== revealGate || loadingOverlay.parent == null) {
                return@LoadingRevealGate
            }
            loadingRevealGate = null
            loadingOverlay.isClickable = false
            loadingOverlay.importantForAccessibility = View.IMPORTANT_FOR_ACCESSIBILITY_NO_HIDE_DESCENDANTS
            view.importantForAccessibility = View.IMPORTANT_FOR_ACCESSIBILITY_AUTO
            if (!loadingAnimation.animationsEnabled) {
                removeLoadingOverlay()
            } else {
                loadingOverlay.animate()
                    .alpha(0f)
                    .setDuration(LOADING_CROSSFADE_MS)
                    .withEndAction(::removeLoadingOverlay)
                    .start()
            }
        }
        loadingAnimation.onAnimationComplete = revealGate::markAnimationReady
        installNativeShareServiceWorkerInterceptor(serverOrigin)
        CookieManager.getInstance().setAcceptCookie(true)
        CookieManager.getInstance().setAcceptThirdPartyCookies(view, true)
        view.settings.apply {
            javaScriptEnabled = true
            domStorageEnabled = true
            databaseEnabled = true
            cacheMode = WebSettings.LOAD_DEFAULT
            mediaPlaybackRequiresUserGesture = true
            mixedContentMode = WebSettings.MIXED_CONTENT_NEVER_ALLOW
            setSupportMultipleWindows(true)
        }
        view.webViewClient = object : WebViewClient() {
            private var mainFrameCommitted = false
            private var failureHandled = false
            private var mainNavigationGeneration = 0L

            override fun shouldOverrideUrlLoading(view: WebView, request: WebResourceRequest): Boolean {
                val url = request.url.toString()
                val context = WebNavigationContext(
                    isMainFrame = request.isForMainFrame,
                    hasUserGesture = request.hasGesture(),
                    isRedirect = request.isRedirect
                )
                val action = WebNavigationPolicy.action(serverOrigin, url, context)
                val handled = handleWebNavigation(url, context, action)
                if (action == WebNavigationAction.BLOCK && request.isForMainFrame &&
                    (request.isRedirect || !request.hasGesture())
                ) {
                    failInitialLoad(view, "The server redirected outside the configured Rolltop address.")
                }
                return handled
            }

            override fun shouldInterceptRequest(view: WebView, request: WebResourceRequest): WebResourceResponse? =
                nativeShareStore.intercept(request, serverOrigin) ?: super.shouldInterceptRequest(view, request)

            override fun onPageStarted(view: WebView, url: String, favicon: Bitmap?) {
                mainNavigationGeneration += 1
                if (webView === view && loadingRevealGate === revealGate) {
                    revealGate.markContentPending()
                }
            }

            override fun onPageCommitVisible(view: WebView, url: String) {
                mainFrameCommitted = true
                if (!failureHandled) unfinishedTarget = null
                rememberServedLocation(url)
            }

            override fun onPageFinished(view: WebView, url: String) {
                rememberServedLocation(url)
                NativePushRegistration.maybeRegister(this@MainActivity)
                PushSubscriptionWorker.schedule(this@MainActivity)
                if (RolltopPrefs.internalLocation(serverOrigin, url) != null) {
                    val expectedGeneration = mainNavigationGeneration
                    view.postVisualStateCallback(System.nanoTime(), object : WebView.VisualStateCallback() {
                        override fun onComplete(requestId: Long) {
                            if (webView !== view || loadingRevealGate !== revealGate ||
                                mainNavigationGeneration != expectedGeneration ||
                                RolltopPrefs.internalLocation(serverOrigin, view.url.orEmpty()) == null
                            ) return
                            revealGate.markContentReady()
                        }
                    })
                }
            }

            override fun doUpdateVisitedHistory(view: WebView, url: String, isReload: Boolean) {
                rememberServedLocation(url)
            }

            /** A failed first load still commits an error page and finishes like
             * any other, and serverReachedBefore reads the remembered location as
             * proof that this server once served the app - so a load that has
             * already failed leaves none behind, or the first failure would
             * promote every later one to "offline". */
            private fun rememberServedLocation(url: String) {
                if (failureHandled) return
                RolltopPrefs.rememberVisitedUrl(this@MainActivity, url)
            }

            // The web app's service worker answers an offline navigation itself,
            // with the shell it kept or its offline page, so these only run when
            // nothing in the WebView could answer: before the worker is installed,
            // or when it had nothing stored. Which screen follows is the policy's
            // call - a server that has answered before is unreachable, not wrong.
            override fun onReceivedError(view: WebView, request: WebResourceRequest, error: WebResourceError) {
                if (!request.isForMainFrame) return
                failInitialLoad(
                    view,
                    ConnectionFailurePolicy.forLoadError(error.errorCode, serverReachedBefore()),
                    offlineMessage = "You are offline, or the Rolltop server cannot be reached from this network.",
                    setupMessage = "Could not connect to this Rolltop server. Check the address and try again."
                )
            }

            override fun onReceivedHttpError(view: WebView, request: WebResourceRequest, errorResponse: WebResourceResponse) {
                if (!request.isForMainFrame || errorResponse.statusCode < 400) return
                failInitialLoad(
                    view,
                    ConnectionFailurePolicy.forHttpError(errorResponse.statusCode, serverReachedBefore()),
                    offlineMessage = "The Rolltop server is not answering right now. Try again in a moment.",
                    setupMessage = "The server did not recognize Rolltop at this address. Check the URL and try again."
                )
            }

            override fun onReceivedSslError(view: WebView, handler: SslErrorHandler, error: SslError) {
                handler.cancel()
                failInitialLoad(view, "Rolltop could not verify this server's HTTPS certificate. Check the URL and certificate, then try again.")
            }

            private fun failInitialLoad(
                view: WebView,
                action: ConnectionFailureAction,
                offlineMessage: String,
                setupMessage: String
            ) = failInitialLoad(
                view,
                if (action == ConnectionFailureAction.OFFLINE_RETRY) offlineMessage else setupMessage,
                action
            )

            private fun failInitialLoad(
                view: WebView,
                message: String,
                action: ConnectionFailureAction = ConnectionFailureAction.SETUP
            ) {
                if (mainFrameCommitted || failureHandled) return
                failureHandled = true
                view.post { showConnectionFailure(view, message, action) }
            }
        }
        rolltopWebChromeClient = RolltopWebChromeClient(this) { navigation ->
            handleWebNavigation(
                navigation.url,
                WebNavigationContext(
                    isMainFrame = true,
                    hasUserGesture = navigation.hasUserGesture,
                    isRedirect = navigation.isRedirect,
                    isNewWindow = true
                )
            )
        }.also { view.webChromeClient = it }
        androidWebBridge = AndroidWebBridge(
            this,
            view,
            serverOrigin,
            nativeShareStore,
            requestNotificationPermission = { requestNotificationPermission() }
        ) {
            contactPermissionLauncher.launch(Manifest.permission.READ_CONTACTS)
        }.also { it.attach() }
        val root = FrameLayout(this).apply {
            setBackgroundColor(SHELL_BACKGROUND)
            addView(view, FrameLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.MATCH_PARENT))
            addView(loadingOverlay, FrameLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.MATCH_PARENT))
        }
        this.loadingOverlay = loadingOverlay
        loadingAnimationView = loadingAnimation
        loadingRevealGate = revealGate
        applySystemBarInsets(root)
        setContentView(root)
        if (lifecycle.currentState.isAtLeast(Lifecycle.State.STARTED)) checkForServerUpdate()

        val explicitTarget = explicitUrlForIntent(sourceIntent)
            ?: unfinishedTarget?.takeIf { RolltopPrefs.internalLocation(serverOrigin, it) != null }
        unfinishedTarget = explicitTarget
        val restored = explicitTarget == null && restoredState != null && view.restoreState(restoredState) != null
        if (restored) view.reload() else view.loadUrl(explicitTarget ?: urlForIntent(sourceIntent))
        loadingAnimation.start(restoredLoadingElapsedMs)
        if (explicitTarget != null) consumeNavigationIntent()
    }

    private fun urlForIntent(sourceIntent: Intent?): String {
        return explicitUrlForIntent(sourceIntent)
            ?: RolltopPrefs.lastVisitedUrl(this).takeIf { it.isNotBlank() }
            ?: RolltopPrefs.buildUrl(this, RolltopPrefs.DEFAULT_PATH)
    }

    private fun explicitUrlForIntent(sourceIntent: Intent?): String? {
        sourceIntent?.getStringExtra(AgendaWidget.EXTRA_PATH)?.let { path ->
            return AgendaWidgetModel.calendarTarget(RolltopPrefs.serverUrl(this), path)
        }
        if (sourceIntent?.hasExtra(NotificationIntentPolicy.EXTRA_TARGET_PATH) == true) {
            val expectedServer = sourceIntent.getStringExtra(
                NotificationIntentPolicy.EXTRA_EXPECTED_SERVER_URL
            ).orEmpty()
            val expectedUserID = sourceIntent.getLongExtra(
                NotificationIntentPolicy.EXTRA_EXPECTED_USER_ID,
                0
            )
            val currentUserID = RolltopPrefs.newMailCursor(this)?.userId ?: 0
            if (!NotificationIntentPolicy.contextMatches(
                    expectedServer,
                    expectedUserID,
                    RolltopPrefs.serverUrl(this),
                    currentUserID
                )
            ) return null
            return RolltopPrefs.resolveInternalUrl(
                this,
                sourceIntent.getStringExtra(NotificationIntentPolicy.EXTRA_TARGET_PATH)
            )
        }

        return when (sourceIntent?.action) {
            Intent.ACTION_SENDTO, Intent.ACTION_VIEW -> {
                val data = sourceIntent.data
                when {
                    data?.scheme == "mailto" -> composeUrlFromMailto(data)
                    sourceIntent.action == Intent.ACTION_VIEW && NativeSharePolicy.acceptsScheme(data?.scheme) ->
                        calendarFileUrl(sourceIntent)
                    else -> null
                }
            }
            Intent.ACTION_SEND, Intent.ACTION_SEND_MULTIPLE -> composeUrlFromShare(sourceIntent)
            else -> null
        }
    }

    private fun showConnectionFailure(failedView: WebView, message: String, action: ConnectionFailureAction) {
        if (webView !== failedView || isFinishing || isDestroyed) return
        cancelLoadingExperience()
        androidWebBridge?.close()
        androidWebBridge = null
        rolltopWebChromeClient?.cancelPendingRequest()
        rolltopWebChromeClient = null
        webView = null
        failedView.stopLoading()
        when (action) {
            ConnectionFailureAction.OFFLINE_RETRY -> showOffline(message)
            ConnectionFailureAction.SETUP -> showSetup(RolltopPrefs.serverUrl(this), message)
        }
        failedView.destroy()
    }

    /** serverReachedBefore says whether this server has ever served the app to
     * this install. A location is remembered from the pages the WebView drew and
     * never from a first load that failed (`rememberServedLocation`), so a
     * failed attempt cannot turn the next one into "offline". */
    private fun serverReachedBefore(): Boolean = RolltopPrefs.lastVisitedUrl(this).isNotBlank()

    /**
     * The screen for a server that has answered before and cannot be reached
     * now. It keeps the configured server and offers to try again - which is a
     * fresh load, so the service worker's stored shell gets its chance once it
     * is installed - and the server form only as the second choice.
     */
    private fun showOffline(message: String) {
        cancelLoadingExperience()
        val root = shellScreen("Rolltop is offline")
        val feedback = TextView(this).apply {
            text = message
            setTextColor(SHELL_MUTED_TEXT)
        }
        val retry = Button(this).apply {
            text = "Try again"
            setOnClickListener { showWeb(intent) }
        }
        val changeServer = Button(this).apply {
            text = "Change server"
            setOnClickListener { showSetup() }
        }
        root.addView(feedback, spacedLayoutParams(bottom = 12))
        root.addView(retry, spacedLayoutParams(bottom = 4))
        root.addView(changeServer, spacedLayoutParams())
        showShellScreen(root)
    }

    private fun cancelLoadingExperience() {
        loadingRevealGate?.cancel()
        loadingRevealGate = null
        loadingAnimationView?.cancel()
        loadingAnimationView = null
        loadingOverlay?.animate()?.cancel()
        (loadingOverlay?.parent as? ViewGroup)?.removeView(loadingOverlay)
        loadingOverlay = null
    }

    private fun rememberCurrentLocation() {
        RolltopPrefs.rememberVisitedUrl(this, webView?.url)
    }

    private fun handleWebNavigation(
        candidate: String,
        context: WebNavigationContext,
        action: WebNavigationAction = WebNavigationPolicy.action(RolltopPrefs.serverUrl(this), candidate, context)
    ): Boolean {
        return when (action) {
            WebNavigationAction.ALLOW_IN_WEBVIEW -> false
            WebNavigationAction.OPEN_INTERNAL -> {
                webView?.loadUrl(candidate)
                true
            }
            WebNavigationAction.COMPOSE_MAILTO -> {
                webView?.loadUrl(composeUrlFromMailto(Uri.parse(candidate)))
                true
            }
            WebNavigationAction.OPEN_EXTERNAL -> {
                openExternalWebUrl(candidate)
                true
            }
            WebNavigationAction.BLOCK -> {
                if (context.isMainFrame && context.hasUserGesture && !context.isRedirect) {
                    Toast.makeText(this, "Rolltop blocked an unsupported link.", Toast.LENGTH_SHORT).show()
                }
                true
            }
        }
    }

    private fun openExternalWebUrl(candidate: String) {
        val uri = Uri.parse(candidate)
        if (uri.scheme?.lowercase() !in setOf("http", "https")) return
        try {
            startActivity(Intent(Intent.ACTION_VIEW, uri).addCategory(Intent.CATEGORY_BROWSABLE))
        } catch (_: ActivityNotFoundException) {
            Toast.makeText(this, "No browser can open this link.", Toast.LENGTH_SHORT).show()
        }
    }

    private fun checkForServerUpdate() {
        if (RolltopPrefs.serverUrl(this).isBlank()) return
        UpdateChecker.checkInForeground(this, force = true, shouldPrompt = updatePromptPolicy::shouldPrompt)
    }

    private fun installNativeShareServiceWorkerInterceptor(serverOrigin: String) {
        if (!WebViewFeature.isFeatureSupported(WebViewFeature.SERVICE_WORKER_BASIC_USAGE) ||
            !WebViewFeature.isFeatureSupported(WebViewFeature.SERVICE_WORKER_SHOULD_INTERCEPT_REQUEST)
        ) return
        // Fetches owned by an active service worker bypass the page WebViewClient.
        ServiceWorkerControllerCompat.getInstance().setServiceWorkerClient(object : ServiceWorkerClientCompat() {
            override fun shouldInterceptRequest(request: WebResourceRequest): WebResourceResponse? =
                nativeShareStore.intercept(request, serverOrigin)
        })
    }

    private fun installBackNavigation() {
        onBackPressedDispatcher.addCallback(this, object : OnBackPressedCallback(true) {
            override fun handleOnBackPressed() {
                val view = webView
                if (view?.canGoBack() == true) {
                    view.goBack()
                    return
                }
                AndroidBackNavigation.messageFallbackUrl(RolltopPrefs.serverUrl(this@MainActivity), view?.url)
                    ?.let {
                        view?.loadUrl(it)
                        return
                    }

                isEnabled = false
                onBackPressedDispatcher.onBackPressed()
            }
        })
    }

    private fun dismissNotificationNamedBy(sourceIntent: Intent?) {
        val tag = sourceIntent?.getStringExtra(NotificationIntentPolicy.EXTRA_DISMISS_TAG)
        val id = sourceIntent?.getIntExtra(NotificationIntentPolicy.EXTRA_DISMISS_ID, 0) ?: 0
        if (!NotificationIntentPolicy.dismissible(id, tag)) return
        NotificationManagerCompat.from(this).cancel(tag, id)
    }

    private fun consumeNavigationIntent() {
        navigationIntentConsumed = true
        setIntent(Intent(this, MainActivity::class.java).setAction(Intent.ACTION_MAIN))
    }

    private fun applySystemBarInsets(view: View, contentPadding: Int = 0) {
        ViewCompat.setOnApplyWindowInsetsListener(view) { target, insets ->
            val safe = insets.getInsets(WindowInsetsCompat.Type.systemBars() or WindowInsetsCompat.Type.displayCutout())
            val keyboard = insets.getInsets(WindowInsetsCompat.Type.ime())
            target.setPadding(
                contentPadding + safe.left,
                contentPadding + safe.top,
                contentPadding + safe.right,
                contentPadding + maxOf(safe.bottom, keyboard.bottom)
            )
            insets
        }
        ViewCompat.requestApplyInsets(view)
    }

    private fun spacedLayoutParams(top: Int = 0, bottom: Int = 0) =
        LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
            topMargin = dp(top)
            bottomMargin = dp(bottom)
        }

    private fun dp(value: Int): Int = (value * resources.displayMetrics.density).toInt()

    private fun composeUrlFromMailto(uri: Uri): String {
        val to = uri.schemeSpecificPart.substringBefore('?')
        val subject = uri.getQueryParameter("subject").orEmpty()
        val body = uri.getQueryParameter("body").orEmpty()
        return composeUrl(to = to, subject = subject, body = body)
    }

    private fun composeUrlFromShare(intent: Intent): String {
        val subject = intent.getStringExtra(Intent.EXTRA_SUBJECT).orEmpty()
        val text = intent.getStringExtra(Intent.EXTRA_TEXT).orEmpty()
        return composeUrl(subject = subject, body = text, nativeShareID = nativeShareStore.capture(intent).orEmpty())
    }

    /** The manifest offers this app for calendar files only, so a file it is
     * asked to open is one. A file that cannot be held still opens the page,
     * which says so. */
    private fun calendarFileUrl(intent: Intent): String =
        Uri.parse(RolltopPrefs.buildUrl(this, NativeSharePolicy.CALENDAR_FILE_PATH)).buildUpon()
            .appendQueryParameter("android_share", nativeShareStore.captureOpenedFile(intent) ?: "unavailable")
            .build()
            .toString()

    private fun composeUrl(
        to: String = "",
        subject: String = "",
        body: String = "",
        nativeShareID: String = ""
    ): String {
        val builder = Uri.parse(RolltopPrefs.buildUrl(this, "/compose")).buildUpon()
        if (to.isNotBlank()) builder.appendQueryParameter("to", to)
        if (subject.isNotBlank()) builder.appendQueryParameter("subject", subject)
        if (body.isNotBlank()) builder.appendQueryParameter("body", body)
        if (nativeShareID.isNotBlank()) builder.appendQueryParameter("android_share", nativeShareID)
        return builder.build().toString()
    }

    private fun requestNotificationPermission() {
        // Hosting the agenda widget for the server's PWA asks for nothing: the
        // PWA has notifications of its own.
        if (PwaHandoff.isWidgetHost(this)) return
        if (Build.VERSION.SDK_INT >= 33 && checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED) {
            notificationPermissionLauncher.launch(Manifest.permission.POST_NOTIFICATIONS)
        }
    }

    companion object {
        private const val STATE_WEB_VIEW = "rolltop.web_view_state"
        private const val STATE_PROMPTED_UPDATE_CODE = "rolltop.prompted_update_code"
        private const val STATE_NAVIGATION_INTENT_CONSUMED = "rolltop.navigation_intent_consumed"
        private const val STATE_UNFINISHED_TARGET = "rolltop.unfinished_target"
        private const val STATE_LOADING_ANIMATION_ELAPSED_MS = "rolltop.loading_animation_elapsed_ms"
        private const val LOADING_CROSSFADE_MS = 160L
        // Mirrors R.color.shell_background and theme.LightChrome / the --chrome
        // token in frontend/src/styles/mixins/_classic-theme.scss. A stale value
        // here shows as a coloured seam around the web content on startup.
        private val SHELL_BACKGROUND = Color.rgb(246, 248, 252)
        private val SHELL_MUTED_TEXT = Color.rgb(74, 81, 78)
        private val SHELL_ERROR_TEXT = Color.rgb(151, 43, 43)
    }
}
