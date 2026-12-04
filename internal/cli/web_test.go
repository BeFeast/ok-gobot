package cli

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWebControlTokenRequiresSingleUseTicketAndLocalOrigin(t *testing.T) {
	const origin = "http://127.0.0.1:8788"
	handler := controlTokenHandler(origin, "test-ticket", "test-control-token")
	for _, test := range []struct {
		origin, auth string
		status       int
	}{
		{"https://example.org", "Bearer test-ticket", http.StatusForbidden},
		{origin, "", http.StatusUnauthorized},
		{origin, "Bearer test-ticket", http.StatusOK},
		{origin, "Bearer test-ticket", http.StatusUnauthorized},
	} {
		req := httptest.NewRequest(http.MethodPost, origin+"/api/control-token", nil)
		req.Header.Set("Origin", test.origin)
		req.Header.Set("Authorization", test.auth)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		if recorder.Code != test.status {
			t.Errorf("got %d, want %d", recorder.Code, test.status)
		}
		if test.status == http.StatusOK && (recorder.Body.String() != "\"test-control-token\"\n" || recorder.Header().Get("Cache-Control") != "no-store") {
			t.Error("invalid token response")
		}
	}
}
