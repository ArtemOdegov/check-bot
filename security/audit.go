// security/audit.go
package security

import (
	"log"
	"net"
	"net/http"
	"strings"
)

type SecurityAudit struct {
	logger *log.Logger
}

func NewSecurityAudit(logger *log.Logger) *SecurityAudit {
	return &SecurityAudit{logger: logger}
}

func (sa *SecurityAudit) LogRequest(r *http.Request, requestID string) {
	sa.logger.Printf("[SECURITY][%s] %s %s from %s", requestID, r.Method, r.URL.Path, getRealIP(r))
}

func (sa *SecurityAudit) LogRateLimitHit(r *http.Request, requestID string) {
	sa.logger.Printf("[RATE_LIMIT][%s] Rate limit hit for %s", requestID, getRealIP(r))
}

func (sa *SecurityAudit) LogFileValidation(r *http.Request, requestID, filename string, success bool) {
	status := "SUCCESS"
	if !success {
		status = "FAILED"
	}
	sa.logger.Printf("[FILE_VALIDATION][%s] %s - %s from %s", requestID, filename, status, getRealIP(r))
}

func getRealIP(r *http.Request) string {
	// Проверяем заголовки, которые обычно устанавливаются прокси
	if ip := r.Header.Get("X-Real-IP"); ip != "" {
		return ip
	}

	if ips := r.Header.Get("X-Forwarded-For"); ips != "" {
		// X-Forwarded-For может содержать цепочку IP через запятую
		// Берем первый IP из списка (оригинальный клиент)
		ipList := strings.Split(ips, ",")
		if len(ipList) > 0 {
			return strings.TrimSpace(ipList[0])
		}
	}

	if ip := r.Header.Get("CF-Connecting-IP"); ip != "" {
		// Cloudflare заголовок
		return ip
	}

	if ip := r.Header.Get("True-Client-IP"); ip != "" {
		// Akamai и другие CDN
		return ip
	}

	// Если заголовков нет, используем стандартный RemoteAddr
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		// Если не удалось распарсить, возвращаем как есть
		return r.RemoteAddr
	}

	return host
}
