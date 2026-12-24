// wf-smoke starts a live TransferWorkflow against a running Temporal
// server + worker and drives it to completion.
//
// Wave 6: activities are REAL HTTP calls (see internal/workflow), so this
// smoke now needs the transfer service reachable (TRANSFER_SERVICE_URL,
// default http://localhost:8093) in addition to Temporal on
// localhost:7233. It first creates the transfer via the service API so
// ValidateTransfer / SubmitToRTS / SettleTransferValue hit real state.
// The member-notification activity tolerates a missing notification
// service (the workflow treats NotifyMember as best-effort).
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	pfawf "github.com/munisp/pfaengine/internal/workflow"
	"go.temporal.io/sdk/client"
)

func main() {
	transferURL := envOr("TRANSFER_SERVICE_URL", "http://localhost:8093")
	tenant := envOr("TENANT_ID", "t1")

	trID, err := createTransfer(transferURL, tenant)
	if err != nil {
		fmt.Println("wf-smoke: could not create transfer via", transferURL, "(is transfer-svc running?):", err)
		os.Exit(1)
	}
	fmt.Println("created transfer:", trID)

	c, err := client.Dial(client.Options{HostPort: envOr("TEMPORAL_HOST_PORT", "localhost:7233")})
	if err != nil {
		fmt.Println("wf-smoke: temporal dial failed (is a Temporal server running?):", err)
		os.Exit(1)
	}
	defer c.Close()
	ctx := context.Background()

	run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: "live-transfer-1", TaskQueue: "pfaengine-core",
	}, "TransferWorkflow", pfawf.TransferInput{
		TenantID: tenant, TransferID: trID, RSAPIN: "PEN123", ValueKobo: 14400000, Quarter: "2026-Q4",
	})
	if err != nil {
		fmt.Println("wf-smoke: start failed:", err)
		os.Exit(1)
	}
	fmt.Println("started:", run.GetID())

	time.Sleep(3 * time.Second)
	qr, err := c.QueryWorkflow(ctx, run.GetID(), "", pfawf.QueryState)
	if err != nil {
		fmt.Println("wf-smoke: query failed:", err)
		os.Exit(1)
	}
	var state string
	_ = qr.Get(&state)
	fmt.Println("state after start:", state)

	if err := c.SignalWorkflow(ctx, run.GetID(), "", pfawf.SignalRTSSettlement, nil); err != nil {
		fmt.Println("wf-smoke: signal failed:", err)
		os.Exit(1)
	}
	var final string
	if err := run.Get(ctx, &final); err != nil {
		// Real activities surface failures now: an unreachable transfer /
		// benefit service fails the workflow after activity retries.
		fmt.Println("wf-smoke: workflow failed (check worker activity logs — backing services reachable?):", err)
		os.Exit(1)
	}
	fmt.Println("LIVE RESULT:", final)
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return strings.TrimRight(v, "/")
	}
	return def
}

// createTransfer initiates a real transfer and returns its ID.
func createTransfer(baseURL, tenant string) (string, error) {
	body, _ := json.Marshal(map[string]any{
		"rsa_id": "rsa-live-1", "rsa_pin": "PEN123",
		"direction": "OUT", "counterparty_pfa": "PFA-B", "value_kobo": 14400000,
	})
	req, err := http.NewRequest(http.MethodPost, baseURL+"/v1/transfers", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-ID", tenant)
	cli := &http.Client{Timeout: 10 * time.Second}
	resp, err := cli.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("POST /v1/transfers -> %d", resp.StatusCode)
	}
	var tr struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tr); err != nil {
		return "", err
	}
	if tr.ID == "" {
		return "", fmt.Errorf("no transfer id in response")
	}
	return tr.ID, nil
}
