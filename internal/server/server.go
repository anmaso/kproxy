// Package server sirve la UI y la API de Kproxy, y hace de proxy hacia mitmweb.
package server

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"k8s.io/client-go/kubernetes"

	"github.com/anmaso/kproxy/internal/capture"
	"github.com/anmaso/kproxy/internal/config"
)

// Prefix es la ruta reservada para la UI y la API de Kproxy. Todo lo demás va a mitmweb,
// que solo funciona servido desde la raíz.
const Prefix = "/_kproxy/"

// CookieName guarda qué captura está viendo el usuario en mitmweb.
const CookieName = "kproxy_capture"

// Manager es lo que el servidor necesita de capture.Manager.
type Manager interface {
	List() []capture.View
	Get(id string) (capture.Capture, bool)
	WebAddr(id string) (string, bool)
	Create(ctx context.Context, req capture.CreateRequest) (capture.View, error)
	Delete(ctx context.Context, id string) error
}

// Server es el handler HTTP de Kproxy.
type Server struct {
	mgr     Manager
	cs      kubernetes.Interface
	cfg     config.Config
	static  fs.FS
	mux     *http.ServeMux
	targets func(ctx context.Context) (any, error)
}

// New crea el servidor. static contiene index.html.
func New(mgr Manager, cs kubernetes.Interface, cfg config.Config, static fs.FS) *Server {
	s := &Server{mgr: mgr, cs: cs, cfg: cfg, static: static, mux: http.NewServeMux()}
	s.targets = func(ctx context.Context) (any, error) { return capture.ListTargets(ctx, s.cs, s.cfg.Namespace) }
	s.mux.HandleFunc("GET /_kproxy/healthz", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") })
	s.mux.HandleFunc("GET /_kproxy/{$}", s.index)
	s.mux.HandleFunc("GET /_kproxy/api/targets", s.listTargets)
	s.mux.HandleFunc("GET /_kproxy/api/captures", s.listCaptures)
	s.mux.HandleFunc("POST /_kproxy/api/captures", s.createCapture)
	s.mux.HandleFunc("DELETE /_kproxy/api/captures/{id}", s.deleteCapture)
	s.mux.HandleFunc("GET /_kproxy/open/{id}", s.open)
	s.mux.HandleFunc("/", s.proxy)
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Password != "" && r.URL.Path != "/_kproxy/healthz" {
		_, pass, ok := r.BasicAuth()
		if !ok || subtle.ConstantTimeCompare([]byte(pass), []byte(s.cfg.Password)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="kproxy"`)
			http.Error(w, "autenticación requerida", http.StatusUnauthorized)
			return
		}
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	b, err := fs.ReadFile(s.static, "index.html")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(b)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func (s *Server) listTargets(w http.ResponseWriter, r *http.Request) {
	t, err := s.targets(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (s *Server) listCaptures(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.mgr.List())
}

func (s *Server) createCapture(w http.ResponseWriter, r *http.Request) {
	var req capture.CreateRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("petición inválida: %w", err))
		return
	}
	v, err := s.mgr.Create(r.Context(), req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusCreated, v)
}

func (s *Server) deleteCapture(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	err := s.mgr.Delete(ctx, r.PathValue("id"))
	switch {
	case errors.Is(err, capture.ErrNotFound):
		writeErr(w, http.StatusNotFound, err)
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// open fija la captura a ver y lleva al usuario a mitmweb.
func (s *Server) open(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.mgr.WebAddr(id); !ok {
		http.Redirect(w, r, Prefix, http.StatusFound)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: CookieName, Value: id, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, "/", http.StatusFound)
}

// proxy reenvía a mitmweb de la captura elegida con la cookie.
func (s *Server) proxy(w http.ResponseWriter, r *http.Request) {
	id := ""
	if c, err := r.Cookie(CookieName); err == nil {
		id = c.Value
	}
	addr, ok := s.mgr.WebAddr(id)
	if !ok {
		if r.URL.Path == "/" {
			http.Redirect(w, r, Prefix, http.StatusFound)
			return
		}
		http.Error(w, "no hay ninguna captura abierta; vuelve a "+Prefix, http.StatusNotFound)
		return
	}
	c, _ := s.mgr.Get(id)
	newProxy(addr, bannerHTML(&c)).ServeHTTP(w, r)
}

func newProxy(addr string, banner []byte) *httputil.ReverseProxy {
	target := &url.URL{Scheme: "http", Host: addr}
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			// mitmweb rechaza Host u Origin que no sean suyos (protección contra DNS rebinding
			// y comprobación de origen del websocket), así que los reescribimos.
			pr.Out.Host = addr
			if pr.In.Header.Get("Origin") != "" {
				pr.Out.Header.Set("Origin", "http://"+addr)
			}
			pr.Out.Header.Del("Accept-Encoding")
			// La página principal lleva la barra de la captura, pero el ETag de mitmweb es igual
			// en todas: sin esto el navegador recibe un 304 y muestra la barra de otra captura.
			if pr.In.URL.Path == "/" {
				pr.Out.Header.Del("If-None-Match")
				pr.Out.Header.Del("If-Modified-Since")
			}
			// No enviar a mitmweb las credenciales de Kproxy.
			pr.Out.Header.Del("Authorization")
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp.Request.URL.Path != "/" || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
				return nil
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				return err
			}
			body = injectBanner(body, banner)
			resp.Body = io.NopCloser(bytes.NewReader(body))
			resp.ContentLength = int64(len(body))
			resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
			resp.Header.Del("Etag")
			resp.Header.Del("Last-Modified")
			resp.Header.Set("Cache-Control", "no-store")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			slog.Warn("proxy a mitmweb", "addr", addr, "err", err)
			http.Error(w, "no se pudo conectar con mitmweb ("+addr+"): "+err.Error(), http.StatusBadGateway)
		},
	}
}

// injectBanner añade una barra de Kproxy a la página de mitmweb.
func injectBanner(body, banner []byte) []byte {
	if i := bytes.LastIndex(body, []byte("</body>")); i >= 0 {
		out := make([]byte, 0, len(body)+len(banner))
		out = append(out, body[:i]...)
		out = append(out, banner...)
		return append(out, body[i:]...)
	}
	return append(body, banner...)
}

func bannerHTML(c *capture.Capture) []byte {
	target := fmt.Sprintf("%s/%s", c.Kind, c.Name)
	detail := fmt.Sprintf("pod %s · puerto %d · contenedor efímero", c.Pod, c.PodPort)
	if c.Mode == capture.ModeService {
		detail = fmt.Sprintf("service %s · puerto %d · modo Service", c.Service, c.ServicePort)
	}
	return []byte(`<div id="kproxy-bar" style="position:fixed;right:12px;bottom:34px;z-index:99999;` +
		`font:13px system-ui,sans-serif;background:#1f2937;color:#f9fafb;border-radius:8px;` +
		`padding:8px 12px;box-shadow:0 4px 14px rgba(0,0,0,.25);display:flex;gap:12px;align-items:center">` +
		`<span><b>Kproxy</b> · ` + html.EscapeString(target) + ` <span style="opacity:.7">(` + html.EscapeString(detail) + `)</span></span>` +
		`<a href="/_kproxy/" style="color:#93c5fd;text-decoration:none">← Volver a Kproxy</a></div>`)
}
