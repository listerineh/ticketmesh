// Package grpcapi serves the inventory gRPC contract
// (contracts/proto/ticketmesh/inventory/v1) to service callers.
//
// It sits behind the inventory sidecar's h2c listener: the sidecar verifies
// the caller's token, requires the "service" role and passes the identity
// as x-user-id / x-user-roles metadata.
package grpcapi

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	inventoryv1 "github.com/listerineh/ticketmesh/inventory/gen/ticketmesh/inventory/v1"
	"github.com/listerineh/ticketmesh/inventory/internal/store"
)

// Store is what the gRPC API needs.
type Store interface {
	PlaceHold(ctx context.Context, r store.HoldRequest, now time.Time) (store.Hold, bool, error)
	GetHold(ctx context.Context, id, buyerID string, now time.Time) (store.Hold, error)
	ReleaseHold(ctx context.Context, id, buyerID string, now time.Time) error
	ConfirmHold(ctx context.Context, id string, now time.Time) error
}

// Server implements inventoryv1.InventoryServiceServer.
type Server struct {
	inventoryv1.UnimplementedInventoryServiceServer
	Store   Store
	HoldTTL time.Duration
	Now     func() time.Time
}

var (
	uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	keyRe  = regexp.MustCompile(`^[A-Za-z0-9._-]{8,128}$`)
	seatRe = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
)

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) HoldSeats(ctx context.Context, r *inventoryv1.HoldSeatsRequest) (*inventoryv1.HoldSeatsResponse, error) {
	if err := validateHold(r); err != nil {
		return nil, err
	}
	ttl := s.HoldTTL
	if ttl == 0 {
		ttl = 10 * time.Minute
	}
	h, replayed, err := s.Store.PlaceHold(ctx, store.HoldRequest{
		EventID: r.GetEventId(), BuyerID: r.GetBuyerId(), SeatIDs: r.GetSeatIds(), IdempotencyKey: r.GetIdempotencyKey(), TTL: ttl,
	}, s.now())
	if err != nil {
		return nil, toStatus(err)
	}
	return &inventoryv1.HoldSeatsResponse{Hold: toProto(h), Replayed: replayed}, nil
}

func (s *Server) ConfirmHold(ctx context.Context, r *inventoryv1.ConfirmHoldRequest) (*inventoryv1.ConfirmHoldResponse, error) {
	if !uuidRe.MatchString(r.GetHoldId()) {
		return nil, status.Error(codes.InvalidArgument, "hold_id must be a UUID")
	}
	if err := s.Store.ConfirmHold(ctx, r.GetHoldId(), s.now()); err != nil {
		return nil, toStatus(err)
	}
	return &inventoryv1.ConfirmHoldResponse{}, nil
}

func (s *Server) ReleaseHold(ctx context.Context, r *inventoryv1.ReleaseHoldRequest) (*inventoryv1.ReleaseHoldResponse, error) {
	if !uuidRe.MatchString(r.GetHoldId()) || r.GetBuyerId() == "" {
		return nil, status.Error(codes.InvalidArgument, "hold_id must be a UUID and buyer_id is required")
	}
	if err := s.Store.ReleaseHold(ctx, r.GetHoldId(), r.GetBuyerId(), s.now()); err != nil {
		return nil, toStatus(err)
	}
	return &inventoryv1.ReleaseHoldResponse{}, nil
}

func (s *Server) GetHold(ctx context.Context, r *inventoryv1.GetHoldRequest) (*inventoryv1.GetHoldResponse, error) {
	if !uuidRe.MatchString(r.GetHoldId()) || r.GetBuyerId() == "" {
		return nil, status.Error(codes.InvalidArgument, "hold_id must be a UUID and buyer_id is required")
	}
	h, err := s.Store.GetHold(ctx, r.GetHoldId(), r.GetBuyerId(), s.now())
	if err != nil {
		return nil, toStatus(err)
	}
	return &inventoryv1.GetHoldResponse{Hold: toProto(h)}, nil
}

func validateHold(r *inventoryv1.HoldSeatsRequest) error {
	var bad []*errdetails.BadRequest_FieldViolation
	add := func(field, desc string) {
		bad = append(bad, &errdetails.BadRequest_FieldViolation{Field: field, Description: desc})
	}
	if !uuidRe.MatchString(r.GetEventId()) {
		add("event_id", "must be a UUID")
	}
	if r.GetBuyerId() == "" {
		add("buyer_id", "required")
	}
	if !keyRe.MatchString(r.GetIdempotencyKey()) {
		add("idempotency_key", "8-128 of A-Z a-z 0-9 . _ -")
	}
	ids := r.GetSeatIds()
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	switch {
	case len(ids) == 0 || len(ids) > 10:
		add("seat_ids", "1 to 10 seats")
	case len(slices.Compact(sorted)) != len(ids):
		add("seat_ids", "duplicates")
	default:
		for _, id := range ids {
			if !seatRe.MatchString(id) {
				add("seat_ids", "invalid seat id "+id)
				break
			}
		}
	}
	if len(bad) == 0 {
		return nil
	}
	st, _ := status.New(codes.InvalidArgument, "invalid HoldSeats request").WithDetails(&errdetails.BadRequest{FieldViolations: bad})
	return st.Err()
}

// toStatus maps store errors to the codes documented in the .proto.
func toStatus(err error) error {
	var unavailable *store.UnavailableError
	switch {
	case errors.As(err, &unavailable):
		pf := &errdetails.PreconditionFailure{}
		for _, seat := range unavailable.Seats {
			pf.Violations = append(pf.Violations, &errdetails.PreconditionFailure_Violation{
				Type: "SEAT_UNAVAILABLE", Subject: seat, Description: "seat is held or sold",
			})
		}
		st, _ := status.New(codes.FailedPrecondition, "some seats are not available").WithDetails(pf)
		return st.Err()
	case errors.Is(err, store.ErrLimitExceeded):
		return status.Error(codes.FailedPrecondition, "over this event's purchase limit")
	case errors.Is(err, store.ErrOnePerAccount):
		return status.Error(codes.FailedPrecondition, "this account already holds or bought this event's one ticket")
	case errors.Is(err, store.ErrNotFound):
		return status.Error(codes.NotFound, "event has no inventory")
	case errors.Is(err, store.ErrHoldNotFound):
		return status.Error(codes.NotFound, "hold not found")
	case errors.Is(err, store.ErrIdempotencyReuse):
		return status.Error(codes.AlreadyExists, "idempotency key was used for a different request")
	case errors.Is(err, store.ErrHoldExpired):
		return status.Error(codes.FailedPrecondition, "hold expired and lost its seats")
	case errors.Is(err, store.ErrHoldNotActive):
		return status.Error(codes.FailedPrecondition, "hold is not active")
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, "deadline exceeded")
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, "canceled")
	}
	return status.Error(codes.Internal, "internal error")
}

var statuses = map[string]inventoryv1.HoldStatus{
	"held":      inventoryv1.HoldStatus_HOLD_STATUS_HELD,
	"confirmed": inventoryv1.HoldStatus_HOLD_STATUS_CONFIRMED,
	"released":  inventoryv1.HoldStatus_HOLD_STATUS_RELEASED,
	"expired":   inventoryv1.HoldStatus_HOLD_STATUS_EXPIRED,
}

func toProto(h store.Hold) *inventoryv1.Hold {
	seats := make([]*inventoryv1.HeldSeat, 0, len(h.Seats))
	for _, s := range h.Seats {
		seats = append(seats, &inventoryv1.HeldSeat{SeatId: s.ID, PriceCents: s.PriceCents})
	}
	zones := make([]*inventoryv1.HeldZone, 0, len(h.Zones))
	for _, z := range h.Zones {
		zones = append(zones, &inventoryv1.HeldZone{ZoneId: z.ZoneID, Quantity: int32(z.Quantity), PriceCents: z.PriceCents})
	}
	return &inventoryv1.Hold{
		HoldId: h.ID, EventId: h.EventID, BuyerId: h.BuyerID, Seats: seats, Zones: zones,
		Status: statuses[h.Status], ExpiresAt: timestamppb.New(h.ExpiresAt),
		Currency: h.Currency, TotalCents: h.TotalCents,
	}
}

var tracer = otel.Tracer("inventory-grpc")

// Interceptor traces each call and enforces the caller identity the sidecar
// set. It is a few lines instead of the otelgrpc dependency: extract the
// W3C traceparent from metadata, start a server span, record the status.
func Interceptor(logger *slog.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		ctx = otel.GetTextMapPropagator().Extract(ctx, metadataCarrier(md))
		ctx, span := tracer.Start(ctx, strings.TrimPrefix(info.FullMethod, "/"), trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(attribute.String("rpc.system", "grpc"), attribute.String("rpc.method", info.FullMethod)))
		defer span.End()

		// Defense in depth: the sidecar already required role:service.
		if roles := first(md, "x-user-roles"); !slices.Contains(strings.Split(roles, ","), "service") {
			span.SetStatus(otelcodes.Error, "missing service identity")
			return nil, status.Error(codes.PermissionDenied, "service identity required")
		}
		span.SetAttributes(attribute.String("enduser.id", first(md, "x-user-id")))

		resp, err := handler(ctx, req)
		st, _ := status.FromError(err)
		span.SetAttributes(attribute.String("rpc.grpc.status_code", st.Code().String()))
		if err != nil && st.Code() == codes.Internal {
			span.SetStatus(otelcodes.Error, st.Message())
			logger.ErrorContext(ctx, "grpc internal error", "method", info.FullMethod)
		}
		return resp, err
	}
}

func first(md metadata.MD, key string) string {
	if v := md.Get(key); len(v) > 0 {
		return v[0]
	}
	return ""
}

// metadataCarrier adapts gRPC metadata (lowercase keys) to OpenTelemetry.
type metadataCarrier metadata.MD

func (c metadataCarrier) Get(key string) string { return first(metadata.MD(c), strings.ToLower(key)) }
func (c metadataCarrier) Set(key, value string) { metadata.MD(c).Set(strings.ToLower(key), value) }
func (c metadataCarrier) Keys() []string {
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	return keys
}
