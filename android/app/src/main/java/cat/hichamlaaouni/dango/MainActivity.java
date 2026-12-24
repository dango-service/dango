package cat.hichamlaaouni.dango;

import android.app.Activity;
import android.app.AlertDialog;
import android.animation.AnimatorSet;
import android.animation.ObjectAnimator;
import android.animation.ValueAnimator;
import android.content.SharedPreferences;
import android.content.pm.ApplicationInfo;
import android.graphics.Color;
import android.graphics.Typeface;
import android.graphics.drawable.GradientDrawable;
import android.net.ConnectivityManager;
import android.net.Network;
import android.os.Build;
import android.os.Bundle;
import android.view.Gravity;
import android.view.View;
import android.view.WindowInsets;
import android.view.inputmethod.InputMethodManager;
import android.webkit.CookieManager;
import android.webkit.WebChromeClient;
import android.webkit.WebResourceError;
import android.webkit.WebResourceRequest;
import android.webkit.WebResourceResponse;
import android.webkit.WebSettings;
import android.webkit.WebView;
import android.webkit.WebViewClient;
import android.widget.Button;
import android.widget.EditText;
import android.widget.FrameLayout;
import android.widget.ImageView;
import android.widget.LinearLayout;
import android.widget.ProgressBar;
import android.widget.ScrollView;
import android.widget.TextView;
import java.io.BufferedReader;
import java.io.InputStreamReader;
import java.nio.charset.StandardCharsets;
import java.util.Locale;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;

public final class MainActivity extends Activity {
    private static final int BACKGROUND = Color.rgb(18, 13, 17);
    private static final int CARD = Color.rgb(28, 20, 26);
    private static final int SUBTLE = Color.rgb(34, 24, 32);
    private static final int BORDER = Color.rgb(56, 34, 47);
    private static final int ACCENT = Color.rgb(217, 130, 137);
    private static final int ACCENT_TEXT = Color.rgb(36, 10, 21);
    private static final int TEXT = Color.rgb(255, 242, 245);
    private static final int TEXT_SECONDARY = Color.rgb(201, 175, 186);
    private static final int TEXT_MUTED = Color.rgb(130, 102, 115);
    private static final int BADGE_BG = Color.rgb(46, 8, 15);
    private static final int BADGE_BORDER = Color.rgb(89, 2, 2);
    private static final int BADGE_TEXT = Color.rgb(245, 125, 137);
    private final ExecutorService network = Executors.newSingleThreadExecutor();
    private LinearLayout root;
    private FrameLayout content;
    private SharedPreferences preferences;
    private WebView web;
    private WebView popup;
    private FrameLayout loading;
    private AnimatorSet loadingAnimation;
    private View errorPanel;
    private boolean showingError;
    private ConnectivityManager.NetworkCallback reconnectCallback;
    private String server;
    private int connectionGeneration;
    private String loginScript;
    private String hostScript;

    @Override public void onCreate(Bundle state) {
        super.onCreate(state);
        preferences = getSharedPreferences("dango_server", MODE_PRIVATE);
        loginScript = readScript("login.js");
        hostScript = readScript("host.js");
        root = column();
        root.setBackgroundColor(BACKGROUND);
        root.setOnApplyWindowInsetsListener((view, insets) -> {
            if (Build.VERSION.SDK_INT >= 30) {
                android.graphics.Insets bars = insets.getInsets(WindowInsets.Type.systemBars() | WindowInsets.Type.ime());
                view.setPadding(bars.left, bars.top, bars.right, bars.bottom);
            } else {
                view.setPadding(insets.getSystemWindowInsetLeft(), insets.getSystemWindowInsetTop(),
                        insets.getSystemWindowInsetRight(), insets.getSystemWindowInsetBottom());
            }
            return insets;
        });
        setContentView(root);
        WebView.setWebContentsDebuggingEnabled((getApplicationInfo().flags & ApplicationInfo.FLAG_DEBUGGABLE) != 0);
        CookieManager.getInstance().setAcceptCookie(true);
        server = preferences.getString("base_url", "");
        if (server.isEmpty()) showServerForm(); else showWeb(state);
        if (Build.VERSION.SDK_INT >= 33) {
            getOnBackInvokedDispatcher().registerOnBackInvokedCallback(
                    android.window.OnBackInvokedDispatcher.PRIORITY_DEFAULT, this::goBack);
        }
    }

    private int dp(int value) { return Math.round(value * getResources().getDisplayMetrics().density); }
    private LinearLayout column() { LinearLayout layout = new LinearLayout(this); layout.setOrientation(LinearLayout.VERTICAL); return layout; }
    private TextView text(String value, int size) {
        TextView view = new TextView(this); view.setText(value); view.setTextSize(size); view.setTextColor(TEXT); return view;
    }
    private Button button(String value, View.OnClickListener action) {
        Button button = new Button(this); button.setText(value); button.setAllCaps(false); button.setMinHeight(dp(48)); button.setOnClickListener(action); return button;
    }
    private void clearErrorOverlay() {
        unregisterReconnectCallback();
        if (errorPanel != null && content != null) content.removeView(errorPanel);
        errorPanel = null;
        showingError = false;
        if (web != null) web.setVisibility(View.VISIBLE);
    }

    private void unregisterReconnectCallback() {
        if (reconnectCallback == null) return;
        ConnectivityManager cm = (ConnectivityManager) getSystemService(CONNECTIVITY_SERVICE);
        if (cm != null) {
            try { cm.unregisterNetworkCallback(reconnectCallback); } catch (IllegalArgumentException ignored) {}
        }
        reconnectCallback = null;
    }

    private void closeWebViews() {
        clearErrorOverlay();
        if (loadingAnimation != null) loadingAnimation.cancel();
        loading = null; loadingAnimation = null;
        if (popup != null) { popup.destroy(); popup = null; }
        if (web != null) { web.stopLoading(); web.destroy(); web = null; }
    }

    private void showServerForm() {
        connectionGeneration++;
        closeWebViews();
        root.removeAllViews();
        ScrollView scroll = new ScrollView(this);
        scroll.setFillViewport(true);
        LinearLayout form = column();
        form.setGravity(Gravity.CENTER_VERTICAL);
        form.setPadding(dp(28), dp(28), dp(28), dp(28));
        ImageView logo = new ImageView(this); logo.setImageResource(R.drawable.dango_logo); logo.setContentDescription("Dango");
        form.addView(logo, new LinearLayout.LayoutParams(dp(80), dp(80)));
        TextView title = text("Connect to Dango", 28); title.setPadding(0, dp(24), 0, dp(12)); form.addView(title);
        TextView description = text("Enter the address of your Dango server. After connecting, sign in with your Dango account.", 16);
        description.setPadding(0, 0, 0, dp(24)); form.addView(description);
        TextView label = text("Server URL", 14); form.addView(label);
        EditText address = new EditText(this);
        address.setTextColor(TEXT); address.setHintTextColor(Color.LTGRAY);
        address.setHint("https://dango.example.com"); address.setSingleLine(true);
        address.setInputType(android.text.InputType.TYPE_CLASS_TEXT | android.text.InputType.TYPE_TEXT_VARIATION_URI);
        address.setText(server);
        form.addView(address, new LinearLayout.LayoutParams(-1, dp(56)));
        TextView error = text("", 14); error.setTextColor(Color.rgb(255, 160, 170)); error.setPadding(0, dp(12), 0, dp(12)); form.addView(error);
        ProgressBar spinner = new ProgressBar(this); spinner.setVisibility(View.GONE); form.addView(spinner);
        Button connect = button("Connect", null);
        connect.setOnClickListener(view -> {
            final String candidate;
            try { candidate = ServerAddress.normalize(address.getText().toString()); }
            catch (IllegalArgumentException exception) { error.setText(exception.getMessage()); return; }
            error.setText(""); connect.setEnabled(false); address.setEnabled(false); spinner.setVisibility(View.VISIBLE);
            ((InputMethodManager) getSystemService(INPUT_METHOD_SERVICE)).hideSoftInputFromWindow(address.getWindowToken(), 0);
            int generation = ++connectionGeneration;
            network.execute(() -> {
                try {
                    String verified = ServerProbe.connect(candidate);
                    runOnUiThread(() -> {
                        if (isDestroyed() || generation != connectionGeneration) return;
                        server = verified; preferences.edit().putString("base_url", server).apply(); showWeb(null);
                    });
                } catch (Exception exception) {
                    runOnUiThread(() -> {
                        if (isDestroyed() || generation != connectionGeneration) return;
                        String message = exception.getMessage();
                        if (exception instanceof javax.net.ssl.SSLException) message = "The server's TLS certificate could not be verified.";
                        else if (exception instanceof java.net.SocketTimeoutException) message = "The server did not respond. Check its address and your connection.";
                        error.setText(message == null ? "Could not connect to this server." : message);
                        connect.setEnabled(true); address.setEnabled(true); spinner.setVisibility(View.GONE);
                    });
                }
            });
        });
        form.addView(connect, new LinearLayout.LayoutParams(-1, dp(52)));
        if (!server.isEmpty()) form.addView(button("Back to saved server", view -> showWeb(null)));
        scroll.addView(form, new ScrollView.LayoutParams(-1, -1));
        root.addView(scroll, new LinearLayout.LayoutParams(-1, -1));
    }

    private void showWeb(Bundle state) {
        closeWebViews(); root.removeAllViews();
        content = new FrameLayout(this); root.addView(content, new LinearLayout.LayoutParams(-1, 0, 1));
        web = createWebView(false); content.addView(web, new FrameLayout.LayoutParams(-1, -1));
        loading = new FrameLayout(this); loading.setBackgroundColor(BACKGROUND); loading.setClickable(true);
        ImageView mark = new ImageView(this); mark.setImageResource(R.drawable.dango_loading); mark.setContentDescription("Loading Dango");
        FrameLayout.LayoutParams logoPosition = new FrameLayout.LayoutParams(dp(80), dp(80), Gravity.CENTER);
        loading.addView(mark, logoPosition); content.addView(loading, new FrameLayout.LayoutParams(-1, -1));
        loadingAnimation = new AnimatorSet();
        ObjectAnimator alpha = ObjectAnimator.ofFloat(mark, "alpha", 0.6f, 1f);
        ObjectAnimator x = ObjectAnimator.ofFloat(mark, "scaleX", 0.92f, 1f);
        ObjectAnimator y = ObjectAnimator.ofFloat(mark, "scaleY", 0.92f, 1f);
        for (ObjectAnimator animator : new ObjectAnimator[]{alpha, x, y}) {
            animator.setDuration(650); animator.setRepeatCount(ValueAnimator.INFINITE); animator.setRepeatMode(ValueAnimator.REVERSE);
        }
        loadingAnimation.playTogether(alpha, x, y);
        showLoading();
        if (state == null || web.restoreState(state) == null) web.loadUrl(server);
    }

    private void showLoading() {
        if (loading == null) return;
        loading.setVisibility(View.VISIBLE);
        if (ValueAnimator.areAnimatorsEnabled() && !loadingAnimation.isStarted()) loadingAnimation.start();
    }

    private void hideLoading() {
        if (loadingAnimation != null) loadingAnimation.cancel();
        if (loading != null) loading.setVisibility(View.GONE);
    }

    private String readScript(String name) {
        try (BufferedReader reader = new BufferedReader(new InputStreamReader(getAssets().open(name), StandardCharsets.UTF_8))) {
            StringBuilder script = new StringBuilder();
            String line;
            while ((line = reader.readLine()) != null) script.append(line).append('\n');
            return script.toString();
        } catch (java.io.IOException exception) {
            throw new IllegalStateException("Missing app asset: " + name, exception);
        }
    }

    private void installHostUI(WebView source) {
        if (source != web || !AppNavigation.sameOrigin(server, source.getUrl())) return;
        source.evaluateJavascript(loginScript, null);
        source.evaluateJavascript(hostScript, null);
    }

    private void showAppOptions() {
        new AlertDialog.Builder(this).setTitle("Dango")
                .setItems(new String[]{"Reload", "Change server", "Cancel"}, (dialog, selected) -> {
                    if (selected == 0 && web != null) web.reload();
                    if (selected == 1) showServerForm();
                }).show();
    }

    private WebView createWebView(boolean isPopup) {
        WebView view = new WebView(this); view.setBackgroundColor(BACKGROUND);
        WebSettings settings = view.getSettings();
        settings.setJavaScriptEnabled(true); settings.setDomStorageEnabled(true);
        settings.setAllowFileAccess(false); settings.setAllowContentAccess(false);
        settings.setMixedContentMode(WebSettings.MIXED_CONTENT_NEVER_ALLOW);
        settings.setSupportMultipleWindows(true);
        settings.setJavaScriptCanOpenWindowsAutomatically(true);
        settings.setUserAgentString(settings.getUserAgentString() + " DangoApp/1.0.2");
        view.setWebViewClient(new WebViewClient() {
            @Override public boolean shouldOverrideUrlLoading(WebView source, WebResourceRequest request) {
                String scheme = request.getUrl().getScheme();
                if ("dango-app".equalsIgnoreCase(scheme)) {
                    if (!isPopup && request.isForMainFrame() && request.hasGesture()
                            && AppNavigation.sameOrigin(server, source.getUrl())
                            && "options".equals(request.getUrl().getHost())) showAppOptions();
                    return true;
                }
                return !("https".equalsIgnoreCase(scheme) || "http".equalsIgnoreCase(scheme));
            }
            @Override public void onPageStarted(WebView source, String url, android.graphics.Bitmap favicon) {
                if (!isPopup && source == web && !showingError) showLoading();
            }
            @Override public void onPageCommitVisible(WebView source, String url) {
                if (!isPopup && source == web) {
                    if (url != null && !url.startsWith("chrome-error://") && !url.equals("about:blank") && !showingError) {
                        clearErrorOverlay();
                        hideLoading();
                    }
                    installHostUI(source);
                }
            }
            @Override public void onPageFinished(WebView source, String url) {
                if (!isPopup && source == web) {
                    if (!showingError && url != null && !url.startsWith("chrome-error://")) hideLoading();
                    installHostUI(source);
                }
                CookieManager.getInstance().flush();
            }
            @Override public void onReceivedSslError(WebView source, android.webkit.SslErrorHandler handler, android.net.http.SslError error) {
                handler.cancel();
                if (!isPopup) showConnectionError("TLS", offlineText("tls_title"), offlineText("tls_desc"), false);
            }
            @Override public void onReceivedError(WebView source, WebResourceRequest request, WebResourceError error) {
                if (!request.isForMainFrame() || isPopup) return;
                int code = error.getErrorCode();
                if (code == WebViewClient.ERROR_HOST_LOOKUP) {
                    showConnectionError("DNS", offlineText("dns_title"), offlineText("dns_desc"), true);
                } else if (code == WebViewClient.ERROR_TIMEOUT) {
                    showConnectionError("TIMEOUT", offlineText("timeout_title"), offlineText("timeout_desc"), true);
                } else if (code == WebViewClient.ERROR_CONNECT || code == WebViewClient.ERROR_IO || code == WebViewClient.ERROR_UNKNOWN) {
                    showConnectionError("OFFLINE", offlineText("offline_title"), offlineText("offline_desc"), true);
                } else {
                    showConnectionError("ERROR " + code, offlineText("offline_title"), offlineText("offline_desc"), true);
                }
            }
            @Override public void onReceivedHttpError(WebView source, WebResourceRequest request, WebResourceResponse error) {
                if (request.isForMainFrame() && error.getStatusCode() >= 500 && !isPopup) {
                    int status = error.getStatusCode();
                    showConnectionError("HTTP " + status, offlineText("server_title"), offlineText("server_desc"), false);
                }
            }
        });
        view.setWebChromeClient(new WebChromeClient() {
            @Override public boolean onCreateWindow(WebView source, boolean dialog, boolean userGesture, android.os.Message message) {
                if (popup != null) return false;
                boolean ownServer = AppNavigation.sameOrigin(server, source.getUrl());
                if (!userGesture && !ownServer) return false;
                LinearLayout panel = column(); panel.setBackgroundColor(BACKGROUND);
                Button close = button("Close", clicked -> { content.removeView(panel); if (popup != null) { popup.destroy(); popup = null; } });
                panel.addView(close); popup = createWebView(true); panel.addView(popup, new LinearLayout.LayoutParams(-1, 0, 1));
                content.addView(panel, new FrameLayout.LayoutParams(-1, -1));
                ((WebView.WebViewTransport) message.obj).setWebView(popup); message.sendToTarget(); return true;
            }
            @Override public void onCloseWindow(WebView source) {
                if (source == popup) { content.removeView((View) source.getParent()); source.destroy(); popup = null; }
            }
        });
        return view;
    }

    private String offlineText(String key) {
        String lang = Locale.getDefault().getLanguage();
        if ("es".equals(lang)) {
            switch (key) {
                case "offline_title": return "Sin conexión con Dango";
                case "offline_desc": return "Comprueba tu internet o asegúrate de que tu servidor Dango esté encendido y accesible.";
                case "dns_title": return "No se encontró el servidor";
                case "dns_desc": return "No se pudo resolver la dirección del servidor. Revisa el DNS o tu conexión.";
                case "timeout_title": return "El servidor tardó demasiado";
                case "timeout_desc": return "La conexión agotó el tiempo de espera. Comprueba que el servidor esté activo.";
                case "tls_title": return "Certificado TLS no válido";
                case "tls_desc": return "No se pudo verificar el certificado HTTPS del servidor.";
                case "server_title": return "El servidor no está disponible";
                case "server_desc": return "Dango devolvió un error temporal. Inténtalo de nuevo en unos segundos.";
                case "retry": return "Reintentar";
                case "change_server": return "Cambiar servidor";
                default: break;
            }
        } else if ("ca".equals(lang)) {
            switch (key) {
                case "offline_title": return "Sense connexió amb Dango";
                case "offline_desc": return "Comprova la connexió a internet o assegura’t que el servidor Dango estigui engegat i accessible.";
                case "dns_title": return "No s’ha trobat el servidor";
                case "dns_desc": return "No s’ha pogut resoldre l’adreça del servidor. Revisa el DNS o la connexió.";
                case "timeout_title": return "El servidor ha trigat massa";
                case "timeout_desc": return "La connexió ha superat el temps d’espera. Comprova que el servidor estigui actiu.";
                case "tls_title": return "Certificat TLS no vàlid";
                case "tls_desc": return "No s’ha pogut verificar el certificat HTTPS del servidor.";
                case "server_title": return "El servidor no està disponible";
                case "server_desc": return "Dango ha retornat un error temporal. Torna-ho a provar en uns segons.";
                case "retry": return "Torna-ho a provar";
                case "change_server": return "Canviar servidor";
                default: break;
            }
        }
        switch (key) {
            case "offline_title": return "No connection to Dango";
            case "offline_desc": return "Check your internet connection or make sure your Dango server is running and reachable.";
            case "dns_title": return "Server not found";
            case "dns_desc": return "Could not resolve the server address. Check DNS or your connection.";
            case "timeout_title": return "Connection timed out";
            case "timeout_desc": return "The server took too long to respond. Make sure it is running.";
            case "tls_title": return "TLS certificate error";
            case "tls_desc": return "The server's HTTPS certificate could not be verified.";
            case "server_title": return "Server unavailable";
            case "server_desc": return "Dango returned a temporary error. Please try again shortly.";
            case "retry": return "Retry";
            case "change_server": return "Change server";
            default: return "";
        }
    }

    private GradientDrawable roundedBox(int fill, int stroke, int radiusDp) {
        GradientDrawable drawable = new GradientDrawable();
        drawable.setColor(fill);
        drawable.setCornerRadius(dp(radiusDp));
        if (stroke != Color.TRANSPARENT) drawable.setStroke(dp(1), stroke);
        return drawable;
    }

    private void retryFromError() {
        clearErrorOverlay();
        showLoading();
        if (web != null) web.loadUrl(server);
    }

    private void showConnectionError(String badge, String title, String message, boolean autoRetry) {
        if (content == null || isDestroyed()) return;
        clearErrorOverlay();
        showingError = true;
        if (web != null) web.setVisibility(View.INVISIBLE);

        ScrollView scroller = new ScrollView(this);
        scroller.setFillViewport(true);
        scroller.setBackgroundColor(BACKGROUND);

        LinearLayout wrapper = column();
        wrapper.setGravity(Gravity.CENTER);
        wrapper.setPadding(dp(20), dp(24), dp(20), dp(24));

        LinearLayout card = column();
        card.setGravity(Gravity.CENTER_HORIZONTAL);
        card.setPadding(dp(24), dp(28), dp(24), dp(24));
        card.setBackground(roundedBox(CARD, BORDER, 20));

        ImageView logo = new ImageView(this);
        logo.setImageResource(R.drawable.dango_logo);
        logo.setContentDescription("Dango");
        LinearLayout.LayoutParams logoParams = new LinearLayout.LayoutParams(dp(68), dp(68));
        logoParams.bottomMargin = dp(16);
        card.addView(logo, logoParams);

        TextView pill = text(badge, 11);
        pill.setTextColor(BADGE_TEXT);
        pill.setTypeface(Typeface.DEFAULT_BOLD);
        pill.setAllCaps(true);
        pill.setLetterSpacing(0.06f);
        pill.setPadding(dp(10), dp(4), dp(10), dp(4));
        pill.setBackground(roundedBox(BADGE_BG, BADGE_BORDER, 999));
        LinearLayout.LayoutParams pillParams = new LinearLayout.LayoutParams(-2, -2);
        pillParams.bottomMargin = dp(14);
        card.addView(pill, pillParams);

        TextView heading = text(title, 21);
        heading.setTypeface(Typeface.DEFAULT_BOLD);
        heading.setGravity(Gravity.CENTER);
        LinearLayout.LayoutParams headingParams = new LinearLayout.LayoutParams(-1, -2);
        headingParams.bottomMargin = dp(10);
        card.addView(heading, headingParams);

        TextView body = text(message, 15);
        body.setTextColor(TEXT_SECONDARY);
        body.setGravity(Gravity.CENTER);
        body.setLineSpacing(dp(3), 1.0f);
        LinearLayout.LayoutParams bodyParams = new LinearLayout.LayoutParams(-1, -2);
        bodyParams.bottomMargin = dp(22);
        card.addView(body, bodyParams);

        Button retry = button(offlineText("retry"), view -> retryFromError());
        retry.setBackground(roundedBox(ACCENT, Color.TRANSPARENT, 12));
        retry.setTextColor(ACCENT_TEXT);
        retry.setTypeface(Typeface.DEFAULT_BOLD);
        LinearLayout.LayoutParams retryParams = new LinearLayout.LayoutParams(-1, dp(48));
        retryParams.bottomMargin = dp(10);
        card.addView(retry, retryParams);

        Button change = button(offlineText("change_server"), view -> showServerForm());
        change.setBackground(roundedBox(SUBTLE, BORDER, 12));
        change.setTextColor(TEXT);
        LinearLayout.LayoutParams changeParams = new LinearLayout.LayoutParams(-1, dp(48));
        card.addView(change, changeParams);

        if (server != null && !server.isEmpty()) {
            View divider = new View(this);
            divider.setBackgroundColor(BORDER);
            LinearLayout.LayoutParams divParams = new LinearLayout.LayoutParams(-1, dp(1));
            divParams.topMargin = dp(18);
            divParams.bottomMargin = dp(12);
            card.addView(divider, divParams);

            TextView urlLabel = text(server, 12);
            urlLabel.setTextColor(TEXT_MUTED);
            urlLabel.setTypeface(Typeface.MONOSPACE);
            urlLabel.setGravity(Gravity.CENTER);
            card.addView(urlLabel, new LinearLayout.LayoutParams(-1, -2));
        }

        wrapper.addView(card, new LinearLayout.LayoutParams(-1, -2));
        scroller.addView(wrapper, new ScrollView.LayoutParams(-1, -1));
        errorPanel = scroller;
        content.addView(errorPanel, new FrameLayout.LayoutParams(-1, -1));
        hideLoading();

        if (autoRetry) {
            ConnectivityManager cm = (ConnectivityManager) getSystemService(CONNECTIVITY_SERVICE);
            if (cm != null) {
                final Network initial = cm.getActiveNetwork();
                reconnectCallback = new ConnectivityManager.NetworkCallback() {
                    @Override public void onAvailable(Network net) {
                        if (initial != null && initial.equals(net)) return;
                        runOnUiThread(() -> { if (showingError && !isDestroyed()) retryFromError(); });
                    }
                };
                try { cm.registerDefaultNetworkCallback(reconnectCallback); }
                catch (RuntimeException ignored) { reconnectCallback = null; }
            }
        }
    }

    private void goBack() {
        if (popup != null) {
            if (popup.canGoBack()) popup.goBack(); else { content.removeView((View) popup.getParent()); popup.destroy(); popup = null; }
        } else if (web != null && web.canGoBack()) web.goBack();
        else moveTaskToBack(true);
    }
    // API 33+ uses the native predictive-back callback registered in onCreate.
    @android.annotation.SuppressLint("GestureBackNavigation")
    @Override public void onBackPressed() { if (Build.VERSION.SDK_INT < 33) goBack(); else super.onBackPressed(); }
    @Override protected void onSaveInstanceState(Bundle state) { super.onSaveInstanceState(state); if (web != null) web.saveState(state); }
    @Override protected void onPause() { super.onPause(); if (loadingAnimation != null) loadingAnimation.cancel(); CookieManager.getInstance().flush(); if (web != null) web.onPause(); }
    @Override protected void onResume() { super.onResume(); if (web != null) web.onResume(); if (loading != null && loading.getVisibility() == View.VISIBLE) showLoading(); }
    @Override protected void onDestroy() { connectionGeneration++; network.shutdownNow(); closeWebViews(); super.onDestroy(); }
}
