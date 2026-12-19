package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func TestMapTilesHandlerAC1AC2AC3(t *testing.T) {
	files := fstest.MapFS{"index.html": {Data: []byte("<html>ui</html>")}}
	cases := map[string]string{
		"":          `{"tiles":""}`,
		"off":       `{"tiles":""}`,
		"OSM":       `{"tiles":""}`,
		"custom":    `{"tiles":""}`,
		MapTilesOSM: `{"tiles":"https://tile.openstreetmap.org/{z}/{x}/{y}.png"}`,
	}
	for option, want := range cases {
		recorder := httptest.NewRecorder()
		newUIHandler(files, option).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, mapTilesPath, nil))
		if recorder.Code != http.StatusOK || strings.TrimSpace(recorder.Body.String()) != want {
			t.Fatalf("option %q: status %d body %q, want %s", option, recorder.Code, recorder.Body.String(), want)
		}
		if recorder.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("option %q: tile switch must not be cached", option)
		}
	}
}

func TestMapTilesDoNotChangeStaticFileServingOrHeaders(t *testing.T) {
	files := fstest.MapFS{"index.html": {Data: []byte("<html>ui</html>")}}
	handler := newRouter(Options{UI: files, MapTiles: MapTilesOSM})
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/", nil))
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "ui") {
		t.Fatalf("static file changed: status %d body %q", recorder.Code, recorder.Body.String())
	}
	assertGlobalPolicy(t, recorder)

	redirect := httptest.NewRecorder()
	handler.ServeHTTP(redirect, httptest.NewRequest(http.MethodGet, "/index.html", nil))
	if redirect.Code != http.StatusMovedPermanently || redirect.Header().Get("Location") != "./" {
		t.Fatalf("/index.html must keep its canonical redirect, got %d %q", redirect.Code, redirect.Header().Get("Location"))
	}
}

func TestMapTilesThroughFullRouterAC2AC3(t *testing.T) {
	files := fstest.MapFS{"index.html": {Data: []byte("<html>ui</html>")}}
	for option, want := range map[string]string{"": `{"tiles":""}`, MapTilesOSM: `{"tiles":"` + osmTileURL + `"}`} {
		recorder := httptest.NewRecorder()
		newRouter(Options{UI: files, MapTiles: option}).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, mapTilesPath, nil))
		if recorder.Code != http.StatusOK || strings.TrimSpace(recorder.Body.String()) != want {
			t.Fatalf("option %q: status %d body %q, want %s", option, recorder.Code, recorder.Body.String(), want)
		}
		if recorder.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("option %q: must not be cached", option)
		}
		assertGlobalPolicy(t, recorder)
	}
}

func assertGlobalPolicy(t *testing.T, recorder *httptest.ResponseRecorder) {
	t.Helper()
	if got := recorder.Header().Get("Referrer-Policy"); got != "no-referrer" {
		t.Fatalf("global Referrer-Policy must stay no-referrer, got %q", got)
	}
	if got := recorder.Header().Get("Content-Security-Policy"); got != contentSecurityPolicy {
		t.Fatalf("global CSP changed: %q", got)
	}
}

func TestDefaultUIHandlerReportsNoTiles(t *testing.T) {
	recorder := httptest.NewRecorder()
	newUIHandler(nil, "").ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, mapTilesPath, nil))
	if !strings.Contains(recorder.Body.String(), `"tiles":""`) {
		t.Fatalf("default must be off, got %q", recorder.Body.String())
	}
}
