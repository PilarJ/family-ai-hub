package domain

import "context"

type ctxKey int

const (
	identityKey ctxKey = iota
	correlationKey
)

func WithIdentity(ctx context.Context, id *Identity) context.Context {
	return context.WithValue(ctx, identityKey, id)
}

func IdentityFrom(ctx context.Context) *Identity {
	id, _ := ctx.Value(identityKey).(*Identity)
	return id
}

func WithCorrelation(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, correlationKey, id)
}

func CorrelationFrom(ctx context.Context) string {
	s, _ := ctx.Value(correlationKey).(string)
	return s
}
