package main

// Wave 26 reindex route tests: staff gate, OPENSEARCH fail-soft 503,
// and the mounted RequireAuth chain (strict 401 / dev-header bridge).

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/httpsrv"
)

// reindexFakeOS is a minimal stateful fake OpenSearch node (mget + bulk).
func reindexFakeOS(t *testing.T) *httptest.Server {
	t.Helper()
	docs := map[string]bool{}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/_mget"):
			var in struct {
				IDs []string `json:"ids"`
			}
			_ = json.Unmarshal(body, &in)
			var out []map[string]any
			for _, id := range in.IDs {
				out = append(out, map[string]any{"_id": id, "found": docs[id]})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"docs": out})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/_bulk"):
			lines := strings.Split(strings.TrimSpace(string(body)), "\n")
			var items []map[string]any
			for i := 0; i+1 < len(lines); i += 2 {
				var meta struct {
					Index struct {
						ID string `json:"_id"`
					} `json:"index"`
				}
				_ = json.Unmarshal([]byte(lines[i]), &meta)
				docs[meta.Index.ID] = true
				items = append(items, map[string]any{"index": map[string]any{"_id": meta.Index.ID, "status": 200}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"errors": false, "items": items})
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
}

func withRoles(r *http.Request, roles ...authn.Role) *http.Request {
	return r.WithContext(authn.WithClaims(r.Context(), &authn.Claims{
		Actor: "ops-1", Roles: roles,
	}))
}

func TestReindexHandlerStaffGate(t *testing.T) {
	aud := audit.NewStore()
	h := reindexHandler(aud, nil)
	// No claims → 403 (fail-closed); member role → 403.
	req := httptest.NewRequest(http.MethodPost, "/v1/audit/reindex", nil)
	if rr := httptest.NewRecorder(); func() int { h.ServeHTTP(rr, req); return rr.Code }() != http.StatusForbidden {
		t.Fatal("no claims must be 403")
	}
	member := withRoles(httptest.NewRequest(http.MethodPost, "/v1/audit/reindex", nil), authn.Role("MEMBER"))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, member)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("member role = %d, want 403", rr.Code)
	}
}

func TestReindexHandlerFailSoft(t *testing.T) {
	aud := audit.NewStore()
	h := reindexHandler(aud, nil) // OPENSEARCH_URL unset
	req := withRoles(httptest.NewRequest(http.MethodPost, "/v1/audit/reindex", nil), authn.RoleOps)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("unset OPENSEARCH_URL = %d, want 503 fail-soft (%s)", rr.Code, rr.Body.String())
	}
}

func TestReindexHandlerHappyPath(t *testing.T) {
	aud := audit.NewStore()
	aud.Append(audit.Record{TenantID: "t1", Actor: "ops", Action: "case.reassign", EntityType: "case", EntityID: "C-1"})
	aud.Append(audit.Record{TenantID: "t1", Actor: "ops", Action: "case.close", EntityType: "case", EntityID: "C-2"})
	srv := reindexFakeOS(t)
	defer srv.Close()
	h := reindexHandler(aud, audit.NewOSIndexer(srv.URL))
	req := withRoles(httptest.NewRequest(http.MethodPost, "/v1/audit/reindex", nil), authn.RoleOps)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("reindex = %d (%s)", rr.Code, rr.Body.String())
	}
	var rep audit.ReindexReport
	if err := json.Unmarshal(rr.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Tenants != 1 || rep.Scanned != 2 || rep.Indexed != 2 || rep.AlreadyPresent != 0 {
		t.Fatalf("report = %+v", rep)
	}
	// Idempotent re-run through the handler.
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, withRoles(httptest.NewRequest(http.MethodPost, "/v1/audit/reindex", nil), authn.RoleOps))
	_ = json.Unmarshal(rr.Body.Bytes(), &rep)
	if rep.Indexed != 0 || rep.AlreadyPresent != 2 {
		t.Fatalf("re-run = %+v, want all already_present", rep)
	}
}

func TestReindexMountedAuthChain(t *testing.T) {
	aud := audit.NewStore()
	h := reindexHandler(aud, nil) // 503 path keeps the auth assertion simple
	// Strict mode: no bearer token → 401 before the handler runs.
	strict := httpsrv.RequireAuth(authn.NewVerifier("secret-0123456789abcdef"), false, nil)(h)
	rr := httptest.NewRecorder()
	strict.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/v1/audit/reindex", nil))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("strict no-token = %d, want 401", rr.Code)
	}
	// Dev bridge: X-Actor/X-Actor-Role headers reify into claims (the
	// api-gateway edge rewrites these from verified tokens in prod).
	dev := httpsrv.RequireAuth(authn.NewVerifier("secret-0123456789abcdef"), true, nil)(h)
	req := httptest.NewRequest(http.MethodPost, "/v1/audit/reindex", nil)
	req.Header.Set("X-Actor", "ops-1")
	req.Header.Set("X-Actor-Role", "OPS")
	rr = httptest.NewRecorder()
	dev.ServeHTTP(rr, req)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("dev staff = %d, want 503 (OS unset, auth passed)", rr.Code)
	}
	// Dev bridge, non-staff → 403.
	req = httptest.NewRequest(http.MethodPost, "/v1/audit/reindex", nil)
	req.Header.Set("X-Actor", "member-1")
	req.Header.Set("X-Actor-Role", "MEMBER")
	rr = httptest.NewRecorder()
	dev.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("dev non-staff = %d, want 403", rr.Code)
	}
}
