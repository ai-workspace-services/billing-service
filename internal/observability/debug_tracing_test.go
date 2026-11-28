//go:build !no_apm

package observability

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDebugTracingHandlerAuthAndTTLRevert(t *testing.T) {
	t.Setenv("DD_TRACE_ENABLED", "false")
	t.Setenv("DD_AGENT_HOST", "127.0.0.1")
	t.Setenv("DD_TRACE_AGENT_PORT", "19529")
	recordConfiguredTracingState(ProviderNone, "web-saas-billing")

	h := DebugTracingHandler("web-saas-billing", "billing-internal-secret")

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/internal/debug/tracing", nil))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", rr.Code)
	}

	req := httptest.NewRequest(http.MethodPost, "/internal/debug/tracing?enabled=true&ttl=120ms", nil)
	req.Header.Set("Authorization", "Bearer billing-internal-secret")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	var st TracingDebugStatus
	if err := json.Unmarshal(rr.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !st.Enabled || !IsTracingEnabled() || st.ExpiresAt == nil {
		t.Fatalf("expected enabled with TTL, got %+v", st)
	}

	time.Sleep(220 * time.Millisecond)
	if IsTracingEnabled() {
		t.Fatalf("expected auto-revert after TTL")
	}

	req = httptest.NewRequest(http.MethodPost, "/internal/debug/tracing", bytes.NewBufferString(`{"enabled":false}`))
	req.Header.Set("Authorization", "Bearer billing-internal-secret")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || IsTracingEnabled() {
		t.Fatalf("expected clean disable, code=%d enabled=%v", rr.Code, IsTracingEnabled())
	}
}
