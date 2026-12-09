package e2e

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// wsConn is a minimal, read-only RFC 6455 client: enough to prove that the
// upgrade crosses the gateway and the sidecar and that frames arrive. The
// stdlib has no WebSocket client; the e2e's one dependency is the JSON Schema
// validator its contract checks need.
type wsConn struct {
	conn net.Conn
	r    *bufio.Reader
	path string // checked against its contract on every message (contract_test.go)
}

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11" // RFC 6455 §1.3

// dialWS performs the opening handshake. It returns the HTTP status when the
// server refuses the upgrade (no error), so callers can assert a 401.
func dialWS(t *testing.T, base, path string) (*wsConn, int) {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialTimeout("tcp", u.Host, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	keyBytes := make([]byte, 16)
	_, _ = rand.Read(keyBytes)
	key := base64.StdEncoding.EncodeToString(keyBytes)
	req := "GET " + path + " HTTP/1.1\r\nHost: " + u.Host + "\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\nSec-WebSocket-Version: 13\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	r := bufio.NewReader(conn)
	resp, err := http.ReadResponse(r, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, resp.StatusCode
	}
	sum := sha1.Sum([]byte(key + wsGUID))
	if got, want := resp.Header.Get("Sec-WebSocket-Accept"), base64.StdEncoding.EncodeToString(sum[:]); got != want {
		t.Fatalf("Sec-WebSocket-Accept %q, want %q", got, want)
	}
	return &wsConn{conn: conn, r: r, path: path}, resp.StatusCode
}

// next returns the next text message, skipping control frames (the server's
// heartbeat pings). Server frames are never masked.
func (c *wsConn) next(timeout time.Duration) (map[string]any, error) {
	_ = c.conn.SetReadDeadline(time.Now().Add(timeout))
	for {
		var h [2]byte
		if _, err := io.ReadFull(c.r, h[:]); err != nil {
			return nil, err
		}
		opcode, n := h[0]&0x0f, uint64(h[1]&0x7f)
		switch n {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(c.r, ext[:]); err != nil {
				return nil, err
			}
			n = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(c.r, ext[:]); err != nil {
				return nil, err
			}
			n = binary.BigEndian.Uint64(ext[:])
		}
		if h[0]&0x80 == 0 || n > 1<<20 {
			return nil, fmt.Errorf("unsupported frame (fragmented or %d bytes)", n)
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(c.r, payload); err != nil {
			return nil, err
		}
		switch opcode {
		case 0x1: // text
			if err := checkMessage(c.path, payload); err != nil {
				return nil, err
			}
			var m map[string]any
			return m, json.Unmarshal(payload, &m)
		case 0x8: // close
			return nil, fmt.Errorf("closed by server: %x", payload)
		}
	}
}

func (c *wsConn) close() { _ = c.conn.Close() }

func wsTicket(t *testing.T, base, token string) string {
	t.Helper()
	r, body := do(t, http.MethodPost, base+"/v1/notifications/ws-ticket", nil, bearer(token))
	if r.StatusCode != http.StatusCreated {
		t.Fatalf("ws-ticket: %d %s", r.StatusCode, body)
	}
	var out struct {
		Ticket string `json:"ticket"`
	}
	_ = json.Unmarshal(body, &out)
	return out.Ticket
}

// waitForOrder reads until a notification for orderID arrives.
func waitForOrder(t *testing.T, ws *wsConn, orderID string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		m, err := ws.next(time.Until(deadline))
		if err != nil {
			t.Fatalf("waiting for order %s: %v", orderID, err)
		}
		if n, ok := m["notification"].(map[string]any); ok && n["orderId"] == orderID {
			return n
		}
	}
	t.Fatalf("no notification for order %s", orderID)
	return nil
}

// TestNotificationsOverWebSocket is phase 8a end to end: the buyer opens a
// WebSocket through gateway → sidecar → notifier with a single-use ticket,
// then each order outcome travels orders → NATS → notifier → the socket.
func TestNotificationsOverWebSocket(t *testing.T) {
	base := gatewayURL(t)
	ev := publishedEvent(t, base)
	buyer := newBuyer(t, base)

	ticket := wsTicket(t, base, buyer)
	ws, status := dialWS(t, base, "/v1/notifications/ws?ticket="+url.QueryEscape(ticket))
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade through the gateway: %d", status)
	}
	defer ws.close()
	if m, err := ws.next(10 * time.Second); err != nil || m["type"] != "ready" {
		t.Fatalf("first message %v, %v", m, err)
	}

	t.Run("a paid order is pushed to the buyer's socket", func(t *testing.T) {
		_, o := placeOrderPaying(t, base, buyer, "notify-paid-1", ev, "tok_ok", "platea-B-1")
		n := waitForOrder(t, ws, o.OrderID)
		if n["kind"] != "paid" || n["paymentId"] == nil || n["totalCents"] != 5000.0 {
			t.Fatalf("paid notification %v", n)
		}
	})

	t.Run("a declined order arrives as cancelled, with the reason", func(t *testing.T) {
		_, o := placeOrderPaying(t, base, buyer, "notify-declined-1", ev, "tok_declined", "platea-B-2")
		n := waitForOrder(t, ws, o.OrderID)
		if n["kind"] != "cancelled" || n["reason"] != "declined" {
			t.Fatalf("cancelled notification %v", n)
		}
	})

	t.Run("the history has both, newest first", func(t *testing.T) {
		_, b := do(t, http.MethodGet, base+"/v1/notifications", nil, bearer(buyer))
		var h struct {
			Items []struct {
				Kind string `json:"kind"`
			} `json:"items"`
		}
		_ = json.Unmarshal(b, &h)
		if len(h.Items) != 2 || h.Items[0].Kind != "cancelled" || h.Items[1].Kind != "paid" {
			t.Fatalf("history: %s", b)
		}
	})

	t.Run("another buyer sees none of it", func(t *testing.T) {
		_, b := do(t, http.MethodGet, base+"/v1/notifications", nil, bearer(newBuyer(t, base)))
		if !strings.Contains(string(b), `"items":[]`) {
			t.Fatalf("other buyer's history: %s", b)
		}
	})

	t.Run("a ticket opens one socket only", func(t *testing.T) {
		if _, status := dialWS(t, base, "/v1/notifications/ws?ticket="+url.QueryEscape(ticket)); status != http.StatusUnauthorized {
			t.Fatalf("reused ticket: %d", status)
		}
	})

	t.Run("no ticket, no socket; no token, no ticket", func(t *testing.T) {
		if _, status := dialWS(t, base, "/v1/notifications/ws"); status != http.StatusUnauthorized {
			t.Fatalf("upgrade without a ticket: %d", status)
		}
		if r, _ := do(t, http.MethodPost, base+"/v1/notifications/ws-ticket", nil, nil); r.StatusCode != http.StatusUnauthorized {
			t.Fatalf("ticket without a token: %d", r.StatusCode)
		}
		if r, _ := do(t, http.MethodPost, base+"/v1/notifications/ws-ticket", nil, asOrganizer(t)); r.StatusCode != http.StatusForbidden {
			t.Fatalf("ticket for an organizer: %d", r.StatusCode)
		}
	})
}
