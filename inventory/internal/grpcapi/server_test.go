package grpcapi

import (
	"context"
	"log/slog"
	"net"
	"testing"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	inventoryv1 "github.com/listerineh/ticketmesh/inventory/gen/ticketmesh/inventory/v1"
	"github.com/listerineh/ticketmesh/inventory/internal/store"
)

type fakeStore struct {
	holdErr    error
	confirmErr error
	got        store.HoldRequest
}

func (f *fakeStore) PlaceHold(_ context.Context, r store.HoldRequest, now time.Time) (store.Hold, bool, error) {
	f.got = r
	if f.holdErr != nil {
		return store.Hold{}, false, f.holdErr
	}
	return store.Hold{
		ID: holdID, EventID: r.EventID, BuyerID: r.BuyerID, SeatIDs: r.SeatIDs, Status: "held", ExpiresAt: now.Add(r.TTL),
		Seats: []store.HeldSeat{{ID: "main-A-1", PriceCents: 5000}, {ID: "main-A-2", PriceCents: 5000}}, Currency: "USD", TotalCents: 10000,
	}, false, nil
}
func (f *fakeStore) GetHold(context.Context, string, string, time.Time) (store.Hold, error) {
	return store.Hold{}, store.ErrHoldNotFound
}
func (f *fakeStore) ReleaseHold(context.Context, string, string, time.Time) error { return nil }
func (f *fakeStore) ConfirmHold(context.Context, string, time.Time) error         { return f.confirmErr }

const (
	eventID = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
	holdID  = "0b8f5c1e-2f4a-4d7e-9c3b-6a1d2e3f4a5b"
)

func dial(t *testing.T, fs *fakeStore) inventoryv1.InventoryServiceClient {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(grpc.UnaryInterceptor(Interceptor(slog.New(slog.DiscardHandler))))
	inventoryv1.RegisterInventoryServiceServer(srv, &Server{Store: fs, HoldTTL: 10 * time.Minute, Now: func() time.Time { return time.Unix(1_800_000_000, 0) }})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return inventoryv1.NewInventoryServiceClient(conn)
}

// asService is the metadata the sidecar adds after verifying a service token.
func asService() context.Context {
	return metadata.AppendToOutgoingContext(context.Background(), "x-user-id", "svc:orders", "x-user-roles", "service")
}

func holdReq() *inventoryv1.HoldSeatsRequest {
	return &inventoryv1.HoldSeatsRequest{EventId: eventID, BuyerId: "buyer-1", SeatIds: []string{"main-A-1", "main-A-2"}, IdempotencyKey: "order-0b8f5c1e"}
}

func TestHoldSeats(t *testing.T) {
	fs := &fakeStore{}
	c := dial(t, fs)
	resp, err := c.HoldSeats(asService(), holdReq())
	if err != nil {
		t.Fatal(err)
	}
	h := resp.GetHold()
	if h.GetHoldId() != holdID || h.GetTotalCents() != 10000 || h.GetCurrency() != "USD" || len(h.GetSeats()) != 2 ||
		h.GetStatus() != inventoryv1.HoldStatus_HOLD_STATUS_HELD || !h.GetExpiresAt().AsTime().Equal(time.Unix(1_800_000_000, 0).Add(10*time.Minute)) {
		t.Fatalf("hold %v", h)
	}
	if fs.got.BuyerID != "buyer-1" || fs.got.IdempotencyKey != "order-0b8f5c1e" {
		t.Fatalf("store got %+v", fs.got)
	}
}

func TestSeatsUnavailableCarryPreconditionFailure(t *testing.T) {
	c := dial(t, &fakeStore{holdErr: &store.UnavailableError{Seats: []string{"main-A-2"}}})
	_, err := c.HoldSeats(asService(), holdReq())
	st, _ := status.FromError(err)
	if st.Code() != codes.FailedPrecondition {
		t.Fatalf("code %v", st.Code())
	}
	var found bool
	for _, d := range st.Details() {
		if pf, ok := d.(*errdetails.PreconditionFailure); ok {
			found = len(pf.GetViolations()) == 1 && pf.GetViolations()[0].GetType() == "SEAT_UNAVAILABLE" && pf.GetViolations()[0].GetSubject() == "main-A-2"
		}
	}
	if !found {
		t.Fatalf("details %v do not name the unavailable seat", st.Details())
	}
}

func TestErrorCodes(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want codes.Code
	}{
		{"unknown event", store.ErrNotFound, codes.NotFound},
		{"key reused", store.ErrIdempotencyReuse, codes.AlreadyExists},
		{"database down", context.DeadlineExceeded, codes.DeadlineExceeded},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := dial(t, &fakeStore{holdErr: tc.err}).HoldSeats(asService(), holdReq())
			if status.Code(err) != tc.want {
				t.Fatalf("got %v, want %v", status.Code(err), tc.want)
			}
		})
	}
	_, err := dial(t, &fakeStore{confirmErr: store.ErrHoldExpired}).ConfirmHold(asService(), &inventoryv1.ConfirmHoldRequest{HoldId: holdID})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("confirm expired: %v", err)
	}
}

func TestValidation(t *testing.T) {
	c := dial(t, &fakeStore{})
	bad := holdReq()
	bad.SeatIds = []string{"a", "a"}
	bad.IdempotencyKey = "short"
	_, err := c.HoldSeats(asService(), bad)
	st, _ := status.FromError(err)
	if st.Code() != codes.InvalidArgument {
		t.Fatalf("code %v", st.Code())
	}
	fields := map[string]bool{}
	for _, d := range st.Details() {
		if br, ok := d.(*errdetails.BadRequest); ok {
			for _, v := range br.GetFieldViolations() {
				fields[v.GetField()] = true
			}
		}
	}
	if !fields["seat_ids"] || !fields["idempotency_key"] {
		t.Fatalf("field violations %v", fields)
	}
}

func TestRequiresServiceIdentity(t *testing.T) {
	c := dial(t, &fakeStore{})
	for name, ctx := range map[string]context.Context{
		"no metadata": context.Background(),
		"buyer role":  metadata.AppendToOutgoingContext(context.Background(), "x-user-id", "u1", "x-user-roles", "buyer"),
	} {
		if _, err := c.HoldSeats(ctx, holdReq()); status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s: %v", name, err)
		}
	}
}
