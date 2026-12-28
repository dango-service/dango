package web

import "embed"

// StaticFS holds all embedded frontend files for the Dango web UI.
//
//go:embed index.html login.html login.js offline.html sw.js setup.html style.css mobile.css mobile.js app.js js/*.js i18n.js i18n.css rating_policies.js locales/*.json assets/*.svg dango.svg logo*.png
var StaticFS embed.FS
