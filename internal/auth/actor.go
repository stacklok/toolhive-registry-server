package auth

import (
	"context"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stacklok/toolhive-core/audit"
)

// clientIDClaims are the claims that name the OAuth client a token was issued
// to, in the order they are read.
var clientIDClaims = []string{"azp", "cid", "client_id"}

// ContextWithVerifiedClaims returns ctx with a verified token's claims and the
// audit.Actor they name, which every audit event of the request is built from.
// A token with no subject gets no Actor, and its requests are not audited.
func ContextWithVerifiedClaims(ctx context.Context, claims jwt.MapClaims) context.Context {
	ctx = ContextWithClaims(ctx, claims)
	if actor, ok := actorFromClaims(claims); ok {
		ctx = audit.ContextWithActor(ctx, actor)
	}
	return ctx
}

// actorFromClaims returns the user Actor for a verified token: its subject,
// issuer, display name and client id.
func actorFromClaims(claims jwt.MapClaims) (audit.Actor, bool) {
	sub, displayName := IdentityFromClaims(claims)
	if sub == "" {
		return audit.Actor{}, false
	}
	var opts []audit.ActorOption
	if displayName != "" {
		opts = append(opts, audit.WithActorDisplayName(displayName))
	}
	for _, key := range clientIDClaims {
		if clientID := claimString(claims, key); clientID != "" {
			opts = append(opts, audit.WithActorClientID(clientID))
			break
		}
	}
	return audit.NewUserActor(sub, claimString(claims, "iss"), opts...), true
}
