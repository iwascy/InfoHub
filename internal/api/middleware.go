package api

import (
	"crypto/subtle"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

func withLogging(next http.Handler, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startedAt := time.Now()
		recorder := &statusRecorder{ResponseWriter: w, statusCode: http.StatusOK}

		next.ServeHTTP(recorder, r)

		logger.Info("http request completed",
			"method", r.Method,
			"path", r.URL.Path,
			"status", recorder.statusCode,
			"duration_ms", time.Since(startedAt).Milliseconds(),
		)
	})
}

func withAuth(next http.Handler, token string) http.Handler {
	if strings.TrimSpace(token) == "" {
		return next
	}

	expected := "Bearer " + strings.TrimSpace(token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dashboard/eink" || r.URL.Path == "/dashboard/eink.json" || r.URL.Path == "/dashboard/eink/device.json" {
			next.ServeHTTP(w, r)
			return
		}
		// Ingest routes authenticate against their own token at the route level.
		if strings.HasPrefix(r.URL.Path, "/api/v1/ingest/") {
			next.ServeHTTP(w, r)
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte(expected)) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func withIngestAuth(next http.Handler, token string) http.Handler {
	expected := "Bearer " + strings.TrimSpace(token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimSpace(token) == "" {
			next.ServeHTTP(w, r)
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte(expected)) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// withDashboardAccess enforces token auth on dashboard endpoints.
// 推荐通过 Authorization: Bearer <token> 或 X-Dashboard-Token Header 传参，
// 避免 token 泄露在 URL/日志中；Query 参数 ?token= 仅作 E-Ink 硬件兼容保留。
func withDashboardAccess(next http.Handler, authToken string, dashboardToken string) http.Handler {
	authToken = strings.TrimSpace(authToken)
	dashboardToken = strings.TrimSpace(dashboardToken)
	expectedAuth := "Bearer " + authToken
	expectedDashboardBearer := "Bearer " + dashboardToken

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if authToken == "" && dashboardToken == "" {
			next.ServeHTTP(w, r)
			return
		}

		// 优先从 Header 读取凭据（Authorization: Bearer 或 X-Dashboard-Token）
		authHeader := r.Header.Get("Authorization")
		if authToken != "" && subtle.ConstantTimeCompare([]byte(authHeader), []byte(expectedAuth)) == 1 {
			next.ServeHTTP(w, r)
			return
		}
		if dashboardToken != "" && subtle.ConstantTimeCompare([]byte(authHeader), []byte(expectedDashboardBearer)) == 1 {
			next.ServeHTTP(w, r)
			return
		}
		if dashboardToken != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Dashboard-Token")), []byte(dashboardToken)) == 1 {
			next.ServeHTTP(w, r)
			return
		}

		// 兼容 E-Ink 设备通过 URL Query 参数传入 ?token=
		if dashboardToken != "" && subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("token")), []byte(dashboardToken)) == 1 {
			next.ServeHTTP(w, r)
			return
		}

		writeDashboardUnauthorized(w)
	})
}

func writeDashboardUnauthorized(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`<!doctype html><html lang="zh-CN"><meta charset="utf-8"><title>Unauthorized</title><body style="font-family:sans-serif;padding:24px">dashboard token required</body></html>`))
}

type statusRecorder struct {
	http.ResponseWriter
	statusCode int
}

func (r *statusRecorder) WriteHeader(statusCode int) {
	r.statusCode = statusCode
	r.ResponseWriter.WriteHeader(statusCode)
}
