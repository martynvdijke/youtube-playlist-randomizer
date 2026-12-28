// Package audit holds shared helpers for the append-only audit trail:
// request client-IP and User-Agent extraction and request audit state used to
// avoid double-logging an explicitly recorded mutation.
package audit

import (
	"context"
	"net"
	"net/http"
	"strings"
	"sync"

	"github.com/martynvdijke/youtube-playlist-randomizer/internal/store"
)

const maxUserAgentLen = 256

type stateKey struct{}

// RequestState tracks whether a request has already been recorded by an
// explicit audit call so the fallback middleware does not log it twice.
type RequestState struct {
	mu       sync.Mutex
	recorded bool
}

// MarkRecorded marks the request's state, if any, as audited.
func (s *RequestState) MarkRecorded() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.recorded = true
	s.mu.Unlock()
}

// Recorded reports whether the request was already audited.
func (s *RequestState) Recorded() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recorded
}

// WithState returns a context carrying a fresh request audit state.
func WithState(ctx context.Context) (context.Context, *RequestState) {
	st := &RequestState{}
	return context.WithValue(ctx, stateKey{}, st), st
}

// StateFrom returns the audit state stored in ctx, or nil.
func StateFrom(ctx context.Context) *RequestState {
	st, _ := ctx.Value(stateKey{}).(*RequestState)
	return st
}

// MarkRecorded marks the audit state on r's context as recorded.
func MarkRecorded(r *http.Request) {
	if r == nil {
		return
	}
	StateFrom(r.Context()).MarkRecorded()
}

// TruncateUserAgent bounds the User-Agent header length.
func TruncateUserAgent(ua string) string {
	if len(ua) <= maxUserAgentLen {
		return ua
	}
	return ua[:maxUserAgentLen]
}

// IsLoopbackRequest reports whether the direct peer of r is a loopback
// address. Like the auth middleware, forwarding headers make a request count
// as proxied/remote rather than a local loopback request.
func IsLoopbackRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("X-Real-IP") != "" {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(strings.TrimSpace(host))
	return ip != nil && ip.IsLoopback()
}

// ClientIP returns the client address for r. It uses the direct remote host.
// Forwarding headers are honored only when the direct peer is loopback (a
// co-located reverse proxy); arbitrary public X-Forwarded-For values are
// never trusted.
func ClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSpace(host)
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			first := strings.TrimSpace(strings.Split(xff, ",")[0])
			if net.ParseIP(first) != nil {
				return first
			}
		}
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" && net.ParseIP(xri) != nil {
			return xri
		}
	}
	return host
}

// OutcomeForStatus maps an HTTP status code to an audit outcome.
func OutcomeForStatus(code int) string {
	switch {
	case code >= 200 && code < 400:
		return store.AuditStatusSuccess
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return store.AuditStatusDenied
	default:
		return store.AuditStatusFailure
	}
}

// RouteTemplate normalizes a request path into a route template suitable for
// a generic fallback audit action.
func RouteTemplate(path string) string {
	if strings.HasPrefix(path, "/api/jobs/") {
		rest := strings.TrimPrefix(path, "/api/jobs/")
		switch rest {
		case "resume", "undo", "archive", "delete", "queue/html", "archived/html":
			return path
		}
		if rest != "" && !strings.Contains(rest, "/") {
			return "/api/jobs/{id}"
		}
		if strings.HasSuffix(rest, "/html") {
			return "/api/jobs/{id}/html"
		}
	}
	return path
}

// Record stores entry for request r, filling IP, User-Agent and CreatedAt when
// missing and marking the request as audited.
func Record(s *store.Store, r *http.Request, entry store.AuditEntry) error {
	if s == nil {
		MarkRecorded(r)
		return nil
	}
	if r != nil {
		if entry.IP == "" {
			entry.IP = ClientIP(r)
		}
		if entry.UserAgent == "" {
			entry.UserAgent = TruncateUserAgent(r.UserAgent())
		}
	}
	MarkRecorded(r)
	return s.RecordAudit(entry)
}
