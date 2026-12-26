package main

// Wave 21 (Permify completion): staff-authorization choke point for the
// benefit approval/payout families — a minimal replication of the
// member-svc middleware (docs/PERMIFY.md). Mounted INSIDE the
// verified-claims chain (RequireAuth sets the claims this reads).
// Passthrough unless PERMIFY_URL is set, so the default deployment and
// every existing test are byte-for-byte unchanged; shadow by default,
// enforce opt-in via PERMIFY_MODE=enforce.
//
// Member self-service is deliberately OUT of scope: GET /v1/claims/{id}
// is member-facing (claim-based authn.OwnsRSA) and is NOT classified.

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/permify"
)

// authzMiddleware mirrors cmd/member-svc's choke point: in shadow mode it
// logs divergences only; in enforce mode Permify's verdict is live with
// the class failure policy (reads fail open, approve/move-money fail
// closed).
func authzMiddleware(authz permify.Authorizer, mode string, next http.Handler) http.Handler {
	if authz == nil || mode == "" || mode == permify.ModeInProcess {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		perm, ent, class, ok := permifyRoute(r.Method, r.URL.Path)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		claims := authn.ClaimsOf(r)
		if claims == nil { // public path; RequireAuth already applied
			next.ServeHTTP(w, r)
			return
		}
		dec := authz.Authorize(r.Context(), claims, perm, ent, class, nil)
		if mode == permify.ModeShadow {
			inproc := permify.InProcessAuthorizer{}.Authorize(r.Context(), claims, perm, ent, class, nil)
			if dec.Allowed != inproc.Allowed || dec.Err != nil {
				log.Printf("benefit: authz shadow %s %s (%s#%s %s): permify=%t source=%s inprocess=%t err=%v",
					r.Method, r.URL.Path, ent.Type, ent.ID, perm, dec.Allowed, dec.Source, inproc.Allowed, dec.Err)
			}
			next.ServeHTTP(w, r)
			return
		}
		// enforce
		if !dec.Allowed {
			if dec.Err != nil && class.FailClosed() {
				appx.Err(w, http.StatusServiceUnavailable, "AUTHZ_UNAVAILABLE",
					errors.New("authorization policy plane unreachable; this endpoint class is fail-closed"))
				return
			}
			appx.Err(w, http.StatusForbidden, "FORBIDDEN",
				fmt.Errorf("permify: %s on %s:%s denied", perm, ent.Type, ent.ID))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// permifyRoute classifies the benefit staff approval/payout families
// onto the schema.perm benefit_claim entity. Everything else returns
// ok=false and keeps its existing in-handler checks — coverage is
// widened deliberately, never silently.
//
//	POST /v1/claims                                     -> benefit_claim:claims       review  (read-class)
//	POST /v1/claims/{id}/decision                       -> benefit_claim:{id}         approve (approve, fail-closed)
//	POST /v1/claims/{id}/pencom-decision                -> benefit_claim:{id}         approve (approve, fail-closed)
//	POST /v1/claims/{id}/instruct-payment               -> benefit_claim:{id}         payout  (move-money, fail-closed)
//	POST /v1/claims/{id}/confirm-paid                   -> benefit_claim:{id}         payout  (move-money, fail-closed)
//	POST /v1/death-claims                               -> benefit_claim:death-claims review  (read-class)
//	GET  /v1/death-claims                               -> benefit_claim:death-claims read    (read, fail-open)
//	GET  /v1/death-claims/{id}                          -> benefit_claim:{id}         read    (read, fail-open)
//	POST /v1/death-claims/{id}/verify-docs              -> benefit_claim:{id}         review  (read-class)
//	POST /v1/death-claims/{id}/approve                  -> benefit_claim:{id}         approve (approve, fail-closed)
//	POST /v1/death-claims/{id}/pencom-submit            -> benefit_claim:{id}         review  (read-class)
//	POST /v1/death-claims/{id}/pencom-decision          -> benefit_claim:{id}         approve (approve, fail-closed)
//
// GET /v1/claims/{id} is member-facing (OwnsRSA) and deliberately NOT
// classified.
func permifyRoute(method, path string) (perm string, ent permify.EntityRef, class permify.Class, ok bool) {
	s := strings.Split(strings.Trim(path, "/"), "/")
	if len(s) < 2 || s[0] != "v1" {
		return "", permify.EntityRef{}, permify.ClassRead, false
	}
	switch s[1] {
	case "claims":
		// GET /v1/claims/{id} stays claim-based (member self-service).
		if method != http.MethodPost {
			return "", permify.EntityRef{}, permify.ClassRead, false
		}
		if len(s) == 2 {
			// Claim submission = case creation (review-class, fail-open).
			return "review", permify.EntityRef{Type: "benefit_claim", ID: "claims"}, permify.ClassRead, true
		}
		if len(s) == 4 {
			ent := permify.EntityRef{Type: "benefit_claim", ID: s[2]}
			switch s[3] {
			case "decision", "pencom-decision":
				return "approve", ent, permify.ClassApprove, true
			case "instruct-payment", "confirm-paid":
				// Moves/settles real money through the shared ledger.
				return "payout", ent, permify.ClassMoveMoney, true
			}
		}
	case "death-claims":
		ent := permify.EntityRef{Type: "benefit_claim", ID: "death-claims"}
		if len(s) >= 3 {
			ent.ID = s[2]
		}
		switch {
		case len(s) == 2 && method == http.MethodGet:
			return "read", ent, permify.ClassRead, true
		case len(s) == 2 && method == http.MethodPost:
			return "review", ent, permify.ClassRead, true
		case len(s) == 3 && method == http.MethodGet:
			return "read", ent, permify.ClassRead, true
		case len(s) == 4 && method == http.MethodPost:
			switch s[3] {
			case "verify-docs", "pencom-submit":
				return "review", ent, permify.ClassRead, true
			case "approve", "pencom-decision":
				return "approve", ent, permify.ClassApprove, true
			}
		}
	}
	return "", permify.EntityRef{}, permify.ClassRead, false
}
