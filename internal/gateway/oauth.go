package gateway

import (
	"context"
	"errors"

	"familyhub/internal/gateway/gwapi"
	"familyhub/internal/gateway/oauth"
	"familyhub/internal/netguard"
)

// authorize runs one OAuth step with the limits and the network rules of the
// target. The limits are separate from the tool calls: a broken authorization
// server does not close the MCP server to members who are signed in.
func (g *gateway) authorize(ctx context.Context, t gwapi.Target, step func(context.Context, *oauth.Client) (any, error)) (any, string, *gwapi.Error) {
	tg, fail := g.target(t)
	if fail != nil {
		return nil, "", fail
	}
	host := tg.url.Host
	release, code := g.limits.enter(ctx, tg.key+signInKey)
	if code != "" {
		return nil, host, failure(code, gwapi.OutcomeNotSent)
	}
	result := ignored
	defer func() { release(result) }()
	ctx, cancel := context.WithTimeout(ctx, tg.timeout)
	defer cancel()
	client := tg.policy.Client(tg.timeout, 1<<20)
	defer client.CloseIdleConnections()
	out, err := step(ctx, &oauth.Client{HTTP: client, Allow: tg.policy.Allow})
	if err != nil {
		fail = oauthFailure(ctx, err)
	}
	result = judge(fail)
	if fail != nil {
		return nil, host, fail
	}
	return out, host, nil
}

func oauthFailure(ctx context.Context, err error) *gwapi.Error {
	code := gwapi.CodeUpstream
	var e *oauth.Error
	if errors.As(err, &e) {
		code = e.Code
	}
	switch {
	case errors.Is(err, netguard.ErrBlocked):
		code = gwapi.CodeBlockedTarget
	case errors.Is(err, netguard.ErrInsecure):
		code = gwapi.CodeInsecureTarget
	case errors.Is(err, netguard.ErrTooLarge):
		code = gwapi.CodeTooLarge
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		code = gwapi.CodeTimeout
	case errors.Is(err, netguard.ErrDial), errors.Is(err, netguard.ErrResolve):
		code = gwapi.CodeUnreachable
	}
	return failure(code, gwapi.OutcomeUnknown)
}

func (g *gateway) discover(ctx context.Context, r gwapi.DiscoverRequest) (any, string, *gwapi.Error) {
	return g.authorize(ctx, r.Target, func(ctx context.Context, c *oauth.Client) (any, error) {
		return c.Discover(ctx, r.Target.URL, r.AllowWiderResource)
	})
}

func (g *gateway) register(ctx context.Context, r gwapi.RegisterRequest) (any, string, *gwapi.Error) {
	return g.authorize(ctx, r.Target, func(ctx context.Context, c *oauth.Client) (any, error) {
		return c.Register(ctx, r.RegisterRequest)
	})
}

func (g *gateway) exchange(ctx context.Context, r gwapi.ExchangeRequest) (any, string, *gwapi.Error) {
	return g.authorize(ctx, r.Target, func(ctx context.Context, c *oauth.Client) (any, error) {
		return c.Exchange(ctx, r.ExchangeRequest)
	})
}

func (g *gateway) refresh(ctx context.Context, r gwapi.RefreshRequest) (any, string, *gwapi.Error) {
	return g.authorize(ctx, r.Target, func(ctx context.Context, c *oauth.Client) (any, error) {
		return c.Refresh(ctx, r.RefreshRequest)
	})
}

func (g *gateway) revoke(ctx context.Context, r gwapi.RevokeRequest) (any, string, *gwapi.Error) {
	return g.authorize(ctx, r.Target, func(ctx context.Context, c *oauth.Client) (any, error) {
		ok, err := c.Revoke(ctx, r.RevokeRequest)
		return gwapi.RevokeResponse{Revoked: ok}, err
	})
}
