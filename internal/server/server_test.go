package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/anmaso/kproxy/internal/capture"
	"github.com/anmaso/kproxy/internal/config"
)

type fakeMgr struct {
	addr string
}

func (f *fakeMgr) List() []capture.View { return nil }
func (f *fakeMgr) Get(id string) (capture.Capture, bool) {
	return capture.Capture{ID: id, Kind: "deployment", Name: "web", Pod: "web-1", PodPort: 8080, Mode: capture.ModeEphemeral, Status: capture.StatusRunning}, id == "c1"
}
func (f *fakeMgr) WebAddr(id string) (string, bool) { return f.addr, id == "c1" }
func (f *fakeMgr) Create(context.Context, capture.CreateRequest) (capture.View, error) {
	return capture.View{}, nil
}
func (f *fakeMgr) Delete(context.Context, string) error { return nil }

func newTestServer(addr string, password string) *Server {
	cfg := config.Config{Namespace: "demo", Password: password}
	return New(&fakeMgr{addr: addr}, nil, cfg, fstest.MapFS{"index.html": {Data: []byte("<h1>kproxy</h1>")}})
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func TestProxyRewritesHostAndInjectsBanner(t *testing.T) {
	var gotHost, gotOrigin string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost, gotOrigin = r.Host, r.Header.Get("Origin")
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, "<html><body>mitmweb</body></html>")
	}))
	defer backend.Close()
	addr := strings.TrimPrefix(backend.URL, "http://")
	ts := httptest.NewServer(newTestServer(addr, ""))
	defer ts.Close()

	req, _ := http.NewRequest("GET", ts.URL+"/", nil)
	req.AddCookie(&http.Cookie{Name: CookieName, Value: "c1"})
	req.Header.Set("Origin", ts.URL)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if gotHost != addr || gotOrigin != "http://"+addr {
		t.Fatalf("Host=%q Origin=%q", gotHost, gotOrigin)
	}
	if !strings.Contains(string(body), "kproxy-bar") || !strings.HasSuffix(string(body), "</body></html>") {
		t.Fatalf("sin barra de Kproxy: %s", body)
	}
}

// La barra cambia según la captura, así que la página principal no se puede cachear.
func TestIndexWithBannerIsNotCached(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Etag", `"v1"`)
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, "<html><body>mitmweb</body></html>")
	}))
	defer backend.Close()
	ts := httptest.NewServer(newTestServer(strings.TrimPrefix(backend.URL, "http://"), ""))
	defer ts.Close()

	req, _ := http.NewRequest("GET", ts.URL+"/", nil)
	req.AddCookie(&http.Cookie{Name: CookieName, Value: "c1"})
	req.Header.Set("If-None-Match", `"v1"`)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Etag") != "" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %v", resp.StatusCode, resp.Header)
	}
}

func TestRootWithoutCaptureRedirectsToUI(t *testing.T) {
	ts := httptest.NewServer(newTestServer("127.0.0.1:1", ""))
	defer ts.Close()
	c := &http.Client{CheckRedirect: noRedirect}
	resp, err := c.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != Prefix {
		t.Fatalf("%d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	resp, _ = c.Get(ts.URL + "/_kproxy/open/c1")
	if resp.StatusCode != http.StatusFound || !strings.Contains(resp.Header.Get("Set-Cookie"), CookieName+"=c1") {
		t.Fatalf("open: %d %v", resp.StatusCode, resp.Header)
	}
}

func TestBasicAuth(t *testing.T) {
	ts := httptest.NewServer(newTestServer("127.0.0.1:1", "secreto"))
	defer ts.Close()
	resp, _ := http.Get(ts.URL + "/_kproxy/")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("sin credenciales: %d", resp.StatusCode)
	}
	req, _ := http.NewRequest("GET", ts.URL+"/_kproxy/", nil)
	req.SetBasicAuth("kproxy", "secreto")
	resp, _ = http.DefaultClient.Do(req)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("con credenciales: %d", resp.StatusCode)
	}
	resp, _ = http.Get(ts.URL + "/_kproxy/healthz")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz: %d", resp.StatusCode)
	}
}

// TestRealMitmweb comprueba el proxy contra un mitmweb de verdad:
// KPROXY_TEST_MITMWEB=ip:15081 go test ./internal/server -run RealMitmweb
func TestRealMitmweb(t *testing.T) {
	addr := os.Getenv("KPROXY_TEST_MITMWEB")
	if addr == "" {
		t.Skip("KPROXY_TEST_MITMWEB no definido")
	}
	ts := httptest.NewServer(newTestServer(addr, ""))
	defer ts.Close()
	jar := &cookieJar{c: []*http.Cookie{{Name: CookieName, Value: "c1"}}}
	get := func(path string) (int, string) {
		req, _ := http.NewRequest("GET", ts.URL+path, nil)
		for _, c := range jar.c {
			req.AddCookie(c)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		jar.c = append(jar.c, resp.Cookies()...)
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	code, body := get("/")
	if code != 200 || !strings.Contains(body, "kproxy-bar") {
		t.Fatalf("index: %d %.200s", code, body)
	}
	code, body = get("/flows")
	if code != 200 || !strings.HasPrefix(body, "[") {
		t.Fatalf("flows: %d %.200s", code, body)
	}
	t.Logf("flows: %.300s", body)
}

type cookieJar struct{ c []*http.Cookie }
