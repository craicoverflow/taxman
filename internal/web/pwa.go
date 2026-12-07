package web

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
)

// PWA support: a web app manifest, a minimal service worker and
// generated icons, so the dashboard can be installed to the home
// screen on iOS (Safari → Share → Add to Home Screen) and Android
// (Chrome → Install app) and opens standalone, without browser chrome.
//
// The service worker deliberately caches nothing: every page holds
// personal financial figures, and a stale cached tax number is worse
// than no number. It exists only because some browsers still gate the
// install prompt on a registered worker with a fetch handler.

const manifestJSON = `{
  "name": "taxman",
  "short_name": "taxman",
  "description": "Irish CGT and exit-tax liability tracker",
  "start_url": "/",
  "scope": "/",
  "display": "standalone",
  "background_color": "#f6f7f9",
  "theme_color": "#3a66db",
  "icons": [
    {"src": "/static/icon-192.png", "sizes": "192x192", "type": "image/png", "purpose": "any"},
    {"src": "/static/icon-512.png", "sizes": "512x512", "type": "image/png", "purpose": "any"},
    {"src": "/static/icon-512.png", "sizes": "512x512", "type": "image/png", "purpose": "maskable"}
  ]
}
`

const serviceWorkerJS = `// taxman service worker: network only, no caching (see pwa.go).
self.addEventListener("install", () => self.skipWaiting());
self.addEventListener("activate", (e) => e.waitUntil(self.clients.claim()));
self.addEventListener("fetch", (e) => e.respondWith(fetch(e.request)));
`

// pwaHead is spliced into pageShell's <head>.
const pwaHead = `<link rel="manifest" href="/manifest.webmanifest">
<meta name="theme-color" content="#3a66db">
<meta name="mobile-web-app-capable" content="yes">
<meta name="apple-mobile-web-app-capable" content="yes">
<meta name="apple-mobile-web-app-title" content="taxman">
<meta name="apple-mobile-web-app-status-bar-style" content="default">
<link rel="apple-touch-icon" href="/static/apple-touch-icon.png">
<link rel="icon" type="image/png" sizes="192x192" href="/static/icon-192.png">
<script>if ("serviceWorker" in navigator) navigator.serviceWorker.register("/sw.js");</script>
`

var (
	icon192   = renderIcon(192)
	icon512   = renderIcon(512)
	iconApple = renderIcon(180)
)

// renderIcon draws the app icon: three rising bars on the accent blue,
// full-bleed (so it also works as a maskable icon) and kept inside the
// central safe zone.
func renderIcon(size int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	bg := color.RGBA{0x3a, 0x66, 0xdb, 0xff}
	fg := color.RGBA{0xff, 0xff, 0xff, 0xff}
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			img.Set(x, y, bg)
		}
	}
	u := float64(size) / 100
	base := int(70 * u)
	bars := []struct{ x0, x1, top float64 }{
		{28, 38, 52}, {45, 55, 40}, {62, 72, 28},
	}
	for _, b := range bars {
		for y := int(b.top * u); y < base; y++ {
			for x := int(b.x0 * u); x < int(b.x1*u); x++ {
				img.Set(x, y, fg)
			}
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func (s *Server) handleManifest(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/manifest+json")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = io.WriteString(w, manifestJSON)
}

func (s *Server) handleServiceWorker(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = io.WriteString(w, serviceWorkerJS)
}

func pngHandler(b []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(b)
	}
}
