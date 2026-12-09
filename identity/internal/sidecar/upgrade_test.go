package sidecar

import (
	"net/http/httptest"
	"testing"
)

func TestUpgradeAttributesMarkWebSocketSessionsOnly(t *testing.T) {
	ws := httptest.NewRequest("GET", "/v1/notifications/ws", nil)
	ws.Header.Set("Upgrade", "WebSocket")
	if got := upgradeAttributes(ws); len(got) != 1 || got[0].Key != "http.upgrade" || got[0].Value.AsString() != "websocket" {
		t.Fatalf("a WebSocket upgrade: %v", got)
	}
	if got := upgradeAttributes(httptest.NewRequest("GET", "/v1/events", nil)); got != nil {
		t.Fatalf("a plain request: %v", got)
	}
}
