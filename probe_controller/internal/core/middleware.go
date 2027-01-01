package core

import (
	"compress/gzip"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
)

func enforceProbeScopeMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hasProbeHeaders := strings.TrimSpace(r.Header.Get("X-Probe-Node-Id")) != "" ||
			strings.TrimSpace(r.Header.Get("X-Probe-Rand")) != "" ||
			strings.TrimSpace(r.Header.Get("X-Probe-Signature")) != ""

		if hasProbeHeaders {
			path := strings.TrimSpace(r.URL.Path)
			if path != "/api/probe" && !strings.HasPrefix(path, "/api/probe/") {
				writeJSON(w, http.StatusForbidden, map[string]string{
					"error": "probe identity is restricted to /api/probe/* endpoints",
				})
				return
			}
		}

		next.ServeHTTP(w, r)
	})
}

func enforceSensitiveTransportMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimSpace(r.URL.Path)
		probeProxyPath := path == "/api/probe/proxy" || strings.HasPrefix(path, "/api/probe/proxy/")
		sensitive := path == "/mng" || strings.HasPrefix(path, "/mng/") ||
			((path == "/api/probe" || strings.HasPrefix(path, "/api/probe/")) && !probeProxyPath) ||
			path == "/api/controller/migration/script"
		if sensitive && !isHTTPSRequest(r) && !isLoopbackSocketPeer(r) {
			writeJSON(w, http.StatusUpgradeRequired, map[string]string{"error": "https is required"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func corsMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		if origin != "" {
			if !isAllowedCORSOrigin(r, origin) {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "origin is not allowed"})
				return
			}
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			w.Header().Add("Vary", "Origin")
		}
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Content-Length, Accept-Encoding, X-CSRF-Token, Authorization, Accept, Cache-Control, X-Requested-With")
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS, GET, PUT, DELETE")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next(w, r)
	}
}

func isAllowedCORSOrigin(r *http.Request, origin string) bool {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return true
	}
	scheme := "http"
	if isHTTPSRequest(r) {
		scheme = "https"
	}
	if strings.EqualFold(origin, scheme+"://"+strings.TrimSpace(r.Host)) {
		return true
	}
	for _, configured := range strings.Split(os.Getenv("PROBE_ALLOWED_ORIGINS"), ",") {
		if strings.EqualFold(origin, strings.TrimSpace(configured)) {
			return true
		}
	}
	return false
}

func authRequiredMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, err := extractBearerToken(r)
		if err != nil || !IsTokenValid(token) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{
				"error": "invalid or expired session token",
			})
			return
		}
		next(w, r)
	}
}

var mngGzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return w
	},
}

type mngGzipResponseWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer
	decided     bool
	useGzip     bool
	wroteHeader bool
}

func (w *mngGzipResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *mngGzipResponseWriter) decide(status int) {
	if w.decided {
		return
	}
	w.decided = true
	if status == http.StatusNoContent || status == http.StatusNotModified || (status >= 100 && status < 200) {
		return
	}
	h := w.ResponseWriter.Header()
	if strings.TrimSpace(h.Get("Content-Encoding")) != "" {
		return
	}
	ct := strings.ToLower(strings.TrimSpace(h.Get("Content-Type")))
	if strings.HasPrefix(ct, "text/event-stream") {
		return
	}
	if strings.HasPrefix(ct, "text/") || strings.HasPrefix(ct, "application/json") || strings.HasPrefix(ct, "application/javascript") {
		w.useGzip = true
		h.Del("Content-Length")
		h.Set("Content-Encoding", "gzip")
		h.Add("Vary", "Accept-Encoding")
		gz := mngGzipWriterPool.Get().(*gzip.Writer)
		gz.Reset(w.ResponseWriter)
		w.gz = gz
	}
}

func (w *mngGzipResponseWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.decide(status)
	w.ResponseWriter.WriteHeader(status)
}

func (w *mngGzipResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		if w.ResponseWriter.Header().Get("Content-Type") == "" {
			w.ResponseWriter.Header().Set("Content-Type", http.DetectContentType(p))
		}
		w.WriteHeader(http.StatusOK)
	}
	if w.useGzip && w.gz != nil {
		return w.gz.Write(p)
	}
	return w.ResponseWriter.Write(p)
}

func (w *mngGzipResponseWriter) Flush() {
	if w.useGzip && w.gz != nil {
		_ = w.gz.Flush()
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *mngGzipResponseWriter) close() {
	if w.gz != nil {
		_ = w.gz.Close()
		w.gz.Reset(io.Discard)
		mngGzipWriterPool.Put(w.gz)
		w.gz = nil
	}
}

func shouldGzipMngRequest(r *http.Request) bool {
	if r == nil || !strings.Contains(strings.ToLower(r.Header.Get("Accept-Encoding")), "gzip") {
		return false
	}
	if strings.TrimSpace(r.Header.Get("Upgrade")) != "" {
		return false
	}
	p := strings.TrimSpace(r.URL.Path)
	if strings.HasSuffix(p, "/ws") || strings.HasSuffix(p, "/media") || strings.HasSuffix(p, "/download") {
		return false
	}
	return true
}

func mngAuthRequiredMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session, token, refreshed, err := currentMngSessionWithRefresh(r, true)
		if err != nil {
			if strings.HasPrefix(strings.TrimSpace(r.URL.Path), "/mng/api/") {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid or expired mng session"})
				return
			}
			http.Redirect(w, r, "/mng", http.StatusFound)
			return
		}
		if refreshed {
			setMngSessionCookie(w, r, token, session.ExpiresAt)
		}
		if shouldGzipMngRequest(r) {
			gzw := &mngGzipResponseWriter{ResponseWriter: w}
			defer gzw.close()
			next(gzw, r)
			return
		}
		next(w, r)
	}
}

func requireHTTPSMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !isHTTPSRequest(r) {
			writeJSON(w, http.StatusUpgradeRequired, map[string]string{
				"error": "https is required",
			})
			return
		}
		next(w, r)
	}
}

func isHTTPSRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if strings.TrimSpace(os.Getenv("PROBE_TRUSTED_PROXY_CIDRS")) != "" && !isTrustedProxyRequest(r) {
		return false
	}

	xfp := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))
	if xfp != "" {
		parts := strings.Split(xfp, ",")
		if len(parts) > 0 && strings.EqualFold(strings.TrimSpace(parts[0]), "https") {
			return true
		}
	}

	if strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Ssl")), "on") {
		return true
	}

	forwarded := strings.ToLower(strings.TrimSpace(r.Header.Get("Forwarded")))
	return strings.Contains(forwarded, "proto=https")
}

func isTrustedProxyRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		host = strings.TrimSpace(r.RemoteAddr)
	}
	remote, err := netip.ParseAddr(strings.Trim(host, "[]"))
	if err != nil {
		return false
	}
	if remote.IsLoopback() {
		return true
	}
	for _, raw := range strings.Split(os.Getenv("PROBE_TRUSTED_PROXY_CIDRS"), ",") {
		value := strings.TrimSpace(raw)
		if value == "" {
			continue
		}
		if addr, err := netip.ParseAddr(value); err == nil && addr == remote {
			return true
		}
		if prefix, err := netip.ParsePrefix(value); err == nil && prefix.Contains(remote) {
			return true
		}
	}
	return false
}

func isLoopbackSocketPeer(r *http.Request) bool {
	if r == nil {
		return false
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		host = strings.TrimSpace(r.RemoteAddr)
	}
	remote, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return err == nil && remote.IsLoopback()
}
