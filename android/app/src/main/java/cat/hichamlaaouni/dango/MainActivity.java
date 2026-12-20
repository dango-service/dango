package cat.hichamlaaouni.dango;

import android.app.Activity;
import android.app.AlertDialog;
import android.animation.AnimatorSet;
import android.animation.ObjectAnimator;
import android.animation.ValueAnimator;
import android.content.SharedPreferences;
import android.content.pm.ApplicationInfo;
import android.graphics.Color;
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
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;

public final class MainActivity extends Activity {
    private static final int BACKGROUND = Color.rgb(18, 13, 17);
    private static final int TEXT = Color.rgb(255, 242, 245);
    private final ExecutorService network = Executors.newSingleThreadExecutor();
    private LinearLayout root;
    private FrameLayout content;
    private SharedPreferences preferences;
    private WebView web;
    private WebView popup;
    private FrameLayout loading;
    private AnimatorSet loadingAnimation;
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
    private void closeWebViews() {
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
            @Override public void onPageStarted(WebView source, String url, android.graphics.Bitmap favicon) { if (!isPopup && source == web) showLoading(); }
            @Override public void onPageCommitVisible(WebView source, String url) { if (!isPopup && source == web) hideLoading(); installHostUI(source); }
            @Override public void onPageFinished(WebView source, String url) {
                if (!isPopup && source == web) { hideLoading(); installHostUI(source); }
                CookieManager.getInstance().flush();
            }
            @Override public void onReceivedSslError(WebView source, android.webkit.SslErrorHandler handler, android.net.http.SslError error) {
                handler.cancel();
                if (!isPopup) showConnectionError("The server's TLS certificate could not be verified.");
            }
            @Override public void onReceivedError(WebView source, WebResourceRequest request, WebResourceError error) {
                if (request.isForMainFrame() && !isPopup) showConnectionError("Could not load your Dango server.");
            }
            @Override public void onReceivedHttpError(WebView source, WebResourceRequest request, WebResourceResponse error) {
                if (request.isForMainFrame() && error.getStatusCode() >= 500 && !isPopup) showConnectionError("Your server returned HTTP " + error.getStatusCode() + ".");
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

    private void showConnectionError(String message) {
        if (content == null || isDestroyed()) return;
        for (int i = content.getChildCount() - 1; i >= 0; i--) if (content.getChildAt(i) != web && content.getChildAt(i) != loading) content.removeViewAt(i);
        LinearLayout panel = column(); panel.setGravity(Gravity.CENTER); panel.setPadding(dp(28), dp(28), dp(28), dp(28)); panel.setBackgroundColor(BACKGROUND);
        panel.addView(text(message, 20));
        panel.addView(button("Retry", view -> { content.removeView(panel); web.loadUrl(server); }));
        panel.addView(button("Change server", view -> showServerForm()));
        content.addView(panel, new FrameLayout.LayoutParams(-1, -1)); hideLoading();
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
