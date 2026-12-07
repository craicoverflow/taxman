package web

import (
	"bytes"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPWAAssets(t *testing.T) {
	s := &Server{}
	mux := http.NewServeMux()
	mux.HandleFunc("/manifest.webmanifest", s.handleManifest)
	mux.HandleFunc("/sw.js", s.handleServiceWorker)
	mux.HandleFunc("/static/icon-512.png", pngHandler(icon512))

	for path, ctype := range map[string]string{
		"/manifest.webmanifest": "application/manifest+json",
		"/sw.js":                "text/javascript",
		"/static/icon-512.png":  "image/png",
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), ctype) {
			t.Errorf("%s: code %d, type %q", path, rec.Code, rec.Header().Get("Content-Type"))
		}
	}
	img, err := png.Decode(bytes.NewReader(icon512))
	if err != nil || img.Bounds().Dx() != 512 {
		t.Fatalf("icon512 invalid: %v", err)
	}
	if !strings.Contains(pageShell("t", "", ""), `rel="manifest"`) {
		t.Error("pageShell missing manifest link")
	}
}
