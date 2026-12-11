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
// client-credentials or workload token, is a service account keyed on the
// first of "sub", "azp", "cid" and "client_id" it carries as a string, and
// its events carry subjects.actor_fallback naming that claim. A token with
// none of them gets no Actor: its requests are served, and the audit
// middleware counts each event it cannot build.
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

	for _, claim := range fallbackClaims {
		id := claimString(claims, claim)
		if id == "" {
			continue
		}
		opts := []audit.ActorOption{audit.WithActorIssuer(issuer)}
		if clientID != "" {
			opts = append(opts, audit.WithActorClientID(clientID))
		}
		auditmw.RecordActorFallback(ctx, claim)
		return audit.ContextWithActor(ctx, audit.NewServiceAccountActor(id, opts...))
	}
	auditmw.RecordUnidentifiedCaller(ctx)
	return ctx
}

// fallbackClaims are the claims a token without its provider's subject claim
// is keyed on, in the order they are read.
var fallbackClaims = append([]string{config.DefaultSubjectClaim}, clientIDClaims...)

// firstClaim returns the first of keys that claims holds as a non-empty string.
func firstClaim(claims jwt.MapClaims, keys []string) string {
	for _, key := range keys {
		if v := claimString(claims, key); v != "" {
			return v
		}
	}
	return ""
}
