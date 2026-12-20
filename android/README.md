# Dango Android

Lightweight, platform-only WebView client. Application ID: `cat.hichamlaaouni.dango`. Supports Android 8.0+ and targets Android 16 (API 36).

On first launch, enter the Dango server URL. The client verifies the login page, remembers the server and opens Dango inside the app. Browser visits to Dango do not show this native setup screen. There is no permanent URL bar or extra header. Open **App options** in Settings or below the login form to reload or change servers. HTTP is supported for local servers; HTTPS certificates are always verified.

The app uses the system WebView and has no bundled browser, analytics SDK, native runtime library or JavaScript bridge. OAuth popup windows stay inside the app. Sign-in remains English; authenticated Dango preferences continue to control the dashboard language. Version 1.0.1 bundles the shared login handler so older servers also provide immediate sign-in feedback, prevent duplicate submissions, verify the saved session and report a timeout after 12 seconds. The client releases older loading screens once the authenticated library is ready, without waiting for unrelated integrations.

Version 1.0.2 replaces the page-loading progress bar with an animated vector version of the Dango SVG logo. The animation respects the system animation setting and stops when the app is paused or the page becomes visible.

The native root reserves system-bar and keyboard insets outside the WebView. The web UI recognizes the `DangoApp/` User-Agent and avoids adding the bottom safe-area inset again. Preserve this contract when changing native window layout.

## Build

Use JDK 17, Android SDK 36, Build Tools 36.0.0 and the included Gradle wrapper. Set `ANDROID_HOME` or create an ignored `local.properties` with the SDK path.

```sh
./gradlew testDebugUnitTest lintDebug
./gradlew assembleRelease bundleRelease
```

On Windows, use `gradlew.bat`. Tests cover server address normalization, recognizing Dango, wrong servers, redirect loops and configured-origin checks. Run `node --test web/login.test.mjs` and `node scripts/verify_android_login.mjs` from the repository root for login and host-script behavior, including an older server with stalled settings. The APK/AAB require a device or emulator for full UI verification.

## Signing and Google Play

Create an upload keystore and an ignored `signing.properties`:

```properties
storeFile=/absolute/path/to/upload.p12
storePassword=YOUR_STORE_PASSWORD
keyAlias=dango-upload
keyPassword=YOUR_KEY_PASSWORD
```

The release build uses this key when the file is present. Keep the keystore and signing configuration backed up outside Git; neither belongs in a distributable ZIP. Upload the signed AAB to Google Play with Play App Signing. The signed APK is available for direct device installation.

Keep the application ID stable after publishing and increment `versionCode` for updates. The app loads your selected server's current UI; deploying web UI fixes to that server is independent of updating this client.
