package main

// tracking.go — G14: "where is my transfer?"
// (GET /api/v1/transfers/{id}/tracking).
//
// The RTS transfer state machine lives in transfer-svc (cmd/transfer,
// internal/transfer). member-svc owns the MEMBER-facing route and proxies
// the transfer read: it fetches the transfer from transfer-svc
// (TRANSFER_SVC_URL; unconfigured → 503 RAIL_UNCONFIGURED, fail-closed),
// authorises the caller against the transfer's RSA (staff, or the member
// self-serving their OWN RSA via Wave-6 OwnsRSA), and projects the
// member-facing tracking view with internal/transfer's read model
// (transfer.TrackingOf — status, RTS quarter, Effective Transfer Date
// (FR-509), milestones).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/transfer"
)

// transferHTTP is the transfer-svc client seam (stubbed in tests).
var transferHTTP = &http.Client{Timeout: 10 * time.Second}

// transferSvcURL resolves the transfer-svc base URL ("" = unconfigured,
// fail-closed). A var so tests can point at an httptest server.
var transferSvcURL = func() string {
	return httpsrv.Getenv("TRANSFER_SVC_URL", "")
}

// fetchTransfer reads one transfer from transfer-svc's GET /v1/transfers/{id}.
func fetchTransfer(ctx context.Context, baseURL, tenant, id string) (*transfer.Request, int, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", baseURL+"/v1/transfers/"+id, nil)
	if err != nil {
		return nil, 0, err
	}
	if tenant != "" {
		req.Header.Set(httpsrv.TenantHeader, tenant)
	}
	resp, err := transferHTTP.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusNotFound {
		return nil, http.StatusNotFound, nil
	}
	if resp.StatusCode >= 300 {
		return nil, resp.StatusCode, fmt.Errorf("transfer-svc: %s: %s", resp.Status, string(raw))
	}
	var tr transfer.Request
	if err := json.Unmarshal(raw, &tr); err != nil {
		return nil, resp.StatusCode, err
	}
	return &tr, resp.StatusCode, nil
}

// transferTracking handles GET /api/v1/transfers/{id}/tracking.
func (d *deps) transferTracking(w http.ResponseWriter, r *http.Request) {
	base := transferSvcURL()
	if base == "" {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "RAIL_UNCONFIGURED",
			errRail("transfer-svc (set TRANSFER_SVC_URL)"))
		return
	}
	id := r.PathValue("id")
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	tr, status, err := fetchTransfer(ctx, base, httpsrv.TenantOf(r), id)
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadGateway, "TRANSFER_SVC_ERROR", err)
		return
	}
	if status == http.StatusNotFound {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", errors.New("transfer not found"))
		return
	}
	// Staff, or the member tracking their OWN RSA's transfer.
	if cl := authn.ClaimsOf(r); cl != nil && !cl.HasStaffRole() {
		if !cl.OwnsRSA(tr.RSAID) {
			httpsrv.WriteError(w, http.StatusForbidden, "FORBIDDEN",
				errors.New("members may only track their own RSA's transfers"))
			return
		}
	}
	httpsrv.WriteJSON(w, http.StatusOK, transfer.TrackingOf(tr, time.Now().UTC()))
}
