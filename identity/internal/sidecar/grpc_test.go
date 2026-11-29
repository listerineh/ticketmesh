package sidecar

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/listerineh/ticketmesh/identity/internal/token"
)

// grpcHarness: gRPC client → sidecar (h2c, GRPC mode) → real gRPC server.
type grpcHarness struct {
	client healthpb.HealthClient
	key    *rsa.PrivateKey
	kid    string

	mu   sync.Mutex
	seen metadata.MD // metadata the upstream received on its last call
}

func newGRPCHarness(t *testing.T) *grpcHarness {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	h := &grpcHarness{key: key, kid: token.Thumbprint(&key.PublicKey)}

	upLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	up := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		h.mu.Lock()
		h.seen = md
		h.mu.Unlock()
		return next(ctx, req)
	}))
	healthpb.RegisterHealthServer(up, health.NewServer())
	go func() { _ = up.Serve(upLn) }()
	t.Cleanup(up.Stop)

	upstream, _ := url.Parse("http://" + upLn.Addr().String())
	policy, _ := ParsePolicy("POST /grpc.health.v1.Health=role:service")
	sc := New(Config{
		Upstream: upstream,
		Policy:   policy,
		Verifier: token.Verifier{Keys: func(k string) (*rsa.PublicKey, bool) { return &key.PublicKey, k == h.kid }, Issuer: iss, Audience: aud},
		Ready:    func() bool { return true },
		Timeout:  2 * time.Second,
		Logger:   slog.New(slog.DiscardHandler),
		GRPC:     true,
	})
	scLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: sc, Protocols: H2COnly()}
	go func() { _ = srv.Serve(scLn) }()
	t.Cleanup(func() { _ = srv.Close() })

	conn, err := grpc.NewClient(scLn.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	h.client = healthpb.NewHealthClient(conn)
	return h
}

func (h *grpcHarness) call(t *testing.T, roles ...string) (*healthpb.HealthCheckResponse, error) {
	t.Helper()
	ctx := context.Background()
	if roles != nil {
		now := time.Now()
		raw, err := token.Sign(h.key, h.kid, token.Claims{
			Issuer: iss, Subject: "svc:orders", Audience: token.Audience{aud},
			IssuedAt: now.Unix(), NotBefore: now.Unix(), ExpiresAt: now.Add(time.Minute).Unix(), Roles: roles,
		})
		if err != nil {
			t.Fatal(err)
		}
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+raw)
	}
	// A client trying to impersonate someone through metadata.
	ctx = metadata.AppendToOutgoingContext(ctx, "x-user-id", "spoofed", "x-user-roles", "service")
	return h.client.Check(ctx, &healthpb.HealthCheckRequest{})
}

func TestGRPCSidecarRejectsWithGRPCStatus(t *testing.T) {
	h := newGRPCHarness(t)
	if _, err := h.call(t); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("no token: %v, want Unauthenticated", err)
	}
	if _, err := h.call(t, "buyer"); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("buyer token: %v, want PermissionDenied", err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.seen != nil {
		t.Fatal("a rejected call reached the upstream")
	}
}

func TestGRPCSidecarForwardsServiceCalls(t *testing.T) {
	h := newGRPCHarness(t)
	resp, err := h.call(t, "service")
	if err != nil {
		t.Fatalf("service token: %v", err)
	}
	// The status lives in the gRPC body and trailers, so this proves both
	// made it through the reverse proxy over h2c.
	if resp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("status %v", resp.GetStatus())
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if got := h.seen.Get("x-user-id"); len(got) != 1 || got[0] != "svc:orders" {
		t.Errorf("upstream x-user-id = %v, want only the verified subject", got)
	}
	if got := h.seen.Get("authorization"); len(got) != 0 {
		t.Error("bearer token forwarded to the service")
	}
}
