package auth

import (
	"context"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stacklok/toolhive-core/audit"

	auditmw "github.com/stacklok/toolhive-registry-server/internal/audit"
	"github.com/stacklok/toolhive-registry-server/internal/config"
)

// clientIDClaims are the claims that name the OAuth client a token was issued
// to, in the order they are read.
var clientIDClaims = []string{"azp", "cid", "client_id"}

// ContextWithVerifiedClaims returns ctx with a verified token's claims and the
// audit.Actor they name, which every audit event of the request is built from.
// subjectClaim names the claim that holds the caller's stable id; empty means
// "sub".
//
// A token whose subject claim is missing, empty or not a string, such as a
// client-credentials or workload token, is a service account keyed on its
// "sub", and its events carry subjects.actor_fallback=sub. A token with no
// "sub" either gets no Actor, and its requests are not audited.
func ContextWithVerifiedClaims(ctx context.Context, claims jwt.MapClaims, subjectClaim string) context.Context {
	ctx = ContextWithClaims(ctx, claims)
	if subjectClaim == "" {
		subjectClaim = config.DefaultSubjectClaim
	}
	issuer := claimString(claims, "iss")
	clientID := firstClaim(claims, clientIDClaims)

	if userID := claimString(claims, subjectClaim); userID != "" {
		var opts []audit.ActorOption
		if _, displayName := IdentityFromClaims(claims); displayName != "" {
			opts = append(opts, audit.WithActorDisplayName(displayName))
		}
		if clientID != "" {
			opts = append(opts, audit.WithActorClientID(clientID))
		}
		return audit.ContextWithActor(ctx, audit.NewUserActor(userID, issuer, opts...))
	}

	sub := claimString(claims, config.DefaultSubjectClaim)
	if sub == "" {
		return ctx
	}
	opts := []audit.ActorOption{audit.WithActorIssuer(issuer)}
	if clientID != "" {
		opts = append(opts, audit.WithActorClientID(clientID))
	}
	auditmw.RecordActorFallback(ctx, config.DefaultSubjectClaim)
	return audit.ContextWithActor(ctx, audit.NewServiceAccountActor(sub, opts...))
}

// firstClaim returns the first of keys that claims holds as a non-empty string.
func firstClaim(claims jwt.MapClaims, keys []string) string {
	for _, key := range keys {
		if v := claimString(claims, key); v != "" {
			return v
		}
	}
	return ""
}
