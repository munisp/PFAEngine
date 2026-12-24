package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/transfer"
)

// fakeTransferSvc serves one transfer like cmd/transfer's GET /v1/transfers/{id}.
func fakeTransferSvc(t *testing.T, tr transfer.Request) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/transfers/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") != tr.ID {
			http.Error(w, `{"code":"NOT_FOUND"}`, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(tr)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func sampleTransfer() transfer.Request {
	return transfer.Request{
		ID: "trf-7", TenantID: "t1", RSAID: "rsa-owner-1", RSAPIN: "PIN1",
		Direction: transfer.Outgoing, CounterpartyPFA: "PFA-B",
		Value: money.NGN(1000000), State: transfer.SubmittedToRTS,
		Quarter: "2026-Q1", ETD: time.Date(2026, 3, 31, 0, 0, 0, 0, time.UTC),
		InitiatedAt: time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC),
	}
}

func TestTransferTracking(t *testing.T) {
	srv := fakeTransferSvc(t, sampleTransfer())
	t.Setenv("TRANSFER_SVC_URL", srv.URL)
	h := newTestDeps().handler()
	path := "/api/v1/transfers/trf-7/tracking"

	// Staff: 200.
	rr := doHdr(t, h, http.MethodGet, path, "t1", "", staffHdr)
	if rr.Code != 200 {
		t.Fatalf("staff status = %d (%s)", rr.Code, rr.Body.String())
	}
	var out struct {
		TransferID string    `json:"transfer_id"`
		Status     string    `json:"status"`
		Quarter    string    `json:"quarter"`
		ETD        time.Time `json:"etd"`
		Milestones []struct {
			At     time.Time `json:"at"`
			Status string    `json:"status"`
			Note   string    `json:"note"`
		} `json:"milestones"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.TransferID != "trf-7" || out.Status != "SUBMITTED_TO_RTS" || out.Quarter != "2026-Q1" {
		t.Fatalf("tracking = %+v", out)
	}
	if out.ETD.Format("2006-01-02") != "2026-03-31" {
		t.Fatalf("etd = %s", out.ETD)
	}
	if len(out.Milestones) < 2 || out.Milestones[0].Status != "INITIATED" {
		t.Fatalf("milestones = %+v", out.Milestones)
	}

	// Self (the RSA owner, dev-bridge subject == RSA id): 200.
	rr = doHdr(t, h, http.MethodGet, path, "t1", "", map[string]string{"X-Actor": "rsa-owner-1"})
	if rr.Code != 200 {
		t.Fatalf("self status = %d, want 200", rr.Code)
	}
	// Another member: 403.
	rr = doHdr(t, h, http.MethodGet, path, "t1", "", map[string]string{"X-Actor": "rsa-other"})
	if rr.Code != 403 {
		t.Fatalf("other-member status = %d, want 403", rr.Code)
	}
	// Unknown transfer: 404.
	rr = doHdr(t, h, http.MethodGet, "/api/v1/transfers/nope/tracking", "t1", "", staffHdr)
	if rr.Code != 404 {
		t.Fatalf("unknown status = %d, want 404", rr.Code)
	}
}

func TestTransferTrackingUnconfigured(t *testing.T) {
	t.Setenv("TRANSFER_SVC_URL", "")
	h := newTestDeps().handler()
	rr := doHdr(t, h, http.MethodGet, "/api/v1/transfers/trf-1/tracking", "t1", "", staffHdr)
	if rr.Code != 503 {
		t.Fatalf("status = %d, want 503", rr.Code)
	}
	var env struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&env); err != nil {
		t.Fatal(err)
	}
	if env.Code != "RAIL_UNCONFIGURED" {
		t.Fatalf("code = %q", env.Code)
	}
}
