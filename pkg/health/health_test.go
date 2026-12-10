package health

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReadinessCanRecoverWithoutLivenessFailure(t *testing.T) {
	s := NewServer(0)
	for _, ready := range []bool{false, true, false, true} {
		if ready {
			s.SetReady(3)
		} else {
			s.SetNotReady()
		}
		w := httptest.NewRecorder()
		s.handleReady(w, httptest.NewRequest("GET", "/readyz", nil))
		if (w.Code == 200) != ready {
			t.Fatalf("ready=%v, status=%d", ready, w.Code)
		}
		w = httptest.NewRecorder()
		s.handleLiveness(w, httptest.NewRequest("GET", "/livez", nil))
		if w.Code != 200 {
			t.Fatal("liveness failed during rediscovery")
		}
		w = httptest.NewRecorder()
		s.handleStatus(w, httptest.NewRequest("GET", "/status", nil))
		if strings.Contains(w.Body.String(), `"status":"healthy"`) != ready {
			t.Fatalf("misleading status: %s", w.Body.String())
		}
	}
}
