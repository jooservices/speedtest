//go:build speedtest_public

package install

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Fixture assumes: SHA256SUMS lines "<sha256hex>  <name>", manifestPin = sha256hex(manifest).
var testArtifacts = []string{"speedtest-agent-linux-amd64", "speedtest-agent-linux-arm64", "speedtest-agent.service"}

func setPin(t *testing.T, v string) {
	old := manifestPin
	manifestPin = v
	t.Cleanup(func() { manifestPin = old })
}

func writeFixture(t *testing.T, names []string) string {
	t.Helper()
	dir := t.TempDir()
	var b strings.Builder
	for _, n := range names {
		data := []byte("bin:" + n)
		if err := os.WriteFile(filepath.Join(dir, n), data, 0o644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		fmt.Fprintf(&b, "%s  %s\n", hex.EncodeToString(sum[:]), n)
	}
	m := []byte(b.String())
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), m, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(m)
	setPin(t, hex.EncodeToString(sum[:]))
	return dir
}

func newTestHandler(dir string) (http.Handler, error) {
	return Handler(Config{PublicURL: "https://center.example", ReleaseDir: dir})
}

func do(h http.Handler, method, path, rng string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestPublicServesPinnedArtifacts(t *testing.T) {
	dir := writeFixture(t, testArtifacts)
	h, err := newTestHandler(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := "bin:speedtest-agent-linux-arm64"
	if rec := do(h, "GET", "/download/speedtest-agent-linux-arm64", ""); rec.Code != 200 || rec.Body.String() != want {
		t.Fatalf("GET arm64: %d %q", rec.Code, rec.Body.String())
	}
	if rec := do(h, "HEAD", "/download/speedtest-agent-linux-arm64", ""); rec.Code != 200 || rec.Body.Len() != 0 ||
		rec.Header().Get("Content-Length") != fmt.Sprint(len(want)) {
		t.Fatalf("HEAD arm64: %d len=%s", rec.Code, rec.Header().Get("Content-Length"))
	}
	if rec := do(h, "GET", "/download/speedtest-agent-linux-arm64", "bytes=0-2"); rec.Code != 206 || rec.Body.String() != "bin" {
		t.Fatalf("range: %d %q", rec.Code, rec.Body.String())
	}
	_ = os.WriteFile(filepath.Join(dir, "speedtest-agent-linux-386"), []byte("x"), 0o644)
	if rec := do(h, "GET", "/download/speedtest-agent-linux-386", ""); rec.Code != 404 {
		t.Fatalf("non-allowlisted: %d", rec.Code)
	}
}

func TestPublicRejectsUnsetOrMismatchedPin(t *testing.T) {
	for _, p := range []string{"", strings.Repeat("0", 64)} {
		dir := writeFixture(t, testArtifacts)
		setPin(t, p)
		if _, err := newTestHandler(dir); err == nil {
			t.Fatalf("pin %q accepted", p)
		}
	}
}

func TestPublicRejectsMissingListedFile(t *testing.T) {
	dir := writeFixture(t, testArtifacts)
	if err := os.Remove(filepath.Join(dir, "speedtest-agent-linux-arm64")); err != nil {
		t.Fatal(err)
	}
	if _, err := newTestHandler(dir); err == nil {
		t.Fatal("missing listed file accepted")
	}
}

func TestPublicRejectsExtraManifestName(t *testing.T) {
	dir := writeFixture(t, append(append([]string{}, testArtifacts...), "speedtest-agent-linux-386"))
	if _, err := newTestHandler(dir); err == nil {
		t.Fatal("extra manifest name accepted")
	}
}

func TestPublicBytesImmutableAfterDiskChange(t *testing.T) {
	dir := writeFixture(t, testArtifacts)
	h, err := newTestHandler(dir)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "speedtest-agent-linux-arm64"), []byte("tampered"), 0o644)
	if rec := do(h, "GET", "/download/speedtest-agent-linux-arm64", ""); rec.Body.String() != "bin:speedtest-agent-linux-arm64" {
		t.Fatalf("served changed bytes: %q", rec.Body.String())
	}
}
