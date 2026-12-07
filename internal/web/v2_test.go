package web

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"
)

func TestSocketsYetToSignInAreBoundedPerAddress(t *testing.T) {
	h := &Handler{logger: zap.NewNop(), unsigned: newIPSlots(maxUnsignedSockets)}
	for range maxUnsignedSockets {
		if !h.unsigned.take("10.0.0.1") {
			t.Fatal("refused a socket under the bound")
		}
	}
	r := httptest.NewRequest(http.MethodGet, "/api/v2/socket", nil)
	r.RemoteAddr = "10.0.0.1:5000"
	w := httptest.NewRecorder()
	h.apiSocket(w, r)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("one socket too many: %d", w.Code)
	}
	if !h.unsigned.take("10.0.0.2") {
		t.Fatal("another address was refused")
	}
	h.unsigned.give("10.0.0.1")
	if !h.unsigned.take("10.0.0.1") || h.unsigned.take("10.0.0.1") {
		t.Fatal("a freed place was not taken exactly once")
	}
}
