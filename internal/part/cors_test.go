package part

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCORSAllowsLoopbackOnAnyPort(t *testing.T) {
	p := New("test", map[string]string{"t": "owner"}, []string{"https://ygg.example.com"})
	for origin, allowed := range map[string]bool{
		"https://ygg.example.com":         true,
		"http://localhost:17555":          true,
		"http://127.0.0.1:3000":           true,
		"http://[::1]:8080":               true,
		"http://localhost":                true,
		"https://evil.example.com":        false,
		"http://localhost.evil.com:17555": false,
		"http://127.0.0.2:17555":          false,
		"file://localhost":                false,
		"null":                            false,
	} {
		r := httptest.NewRequest(http.MethodOptions, "/v1/anything", nil)
		r.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		if got := w.Header().Get("Access-Control-Allow-Origin") == origin; got != allowed {
			t.Errorf("%s: allowed %v, want %v", origin, got, allowed)
		}
	}
}
