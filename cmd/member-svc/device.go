package main

// device.go — Wave 26 (ML-A5-H9 §6): OPTIONAL device_id capture on the
// member-facing money paths.
//
// The production contribution extract carries no device context
// (employer remittance files — docs/ML-A5-H9.md §6), but the
// member-facing routes DO: the PWA top-up / instant rails, micropension
// withdrawal, and autopay plan registration all originate from a member
// device. When the client supplies a device id — X-Device-ID header
// (preferred) or the device_id body field — it is recorded on the
// transaction record (instant_topup / micropension_withdrawal) and in
// the member_device first-seen registry (migration 0042).
//
// Capture is FAIL-OPEN by contract: a missing device id is never an
// error (the column stays NULL), and the id is an OPAQUE
// client-generated token — never derived from hardware ids or any other
// PII (privacy stance documented in db/migrations/
// 0042_device_capture.sql).

import (
	"context"
	"log"
	"net/http"
	"strings"
	"time"
)

// deviceIDHeader is the preferred capture channel for the opaque client
// device id.
const deviceIDHeader = "X-Device-ID"

// deviceIDMaxLen bounds the stored id (opaque token; anything longer is
// truncated, never rejected — fail-open).
const deviceIDMaxLen = 128

// deviceIDFrom resolves the OPTIONAL client device id: the X-Device-ID
// header wins over the device_id body field (a proxy/staff tool may set
// the header while the body carries the client's own value). Empty when
// the client supplies neither — never an error.
func deviceIDFrom(r *http.Request, bodyDeviceID string) string {
	id := strings.TrimSpace(r.Header.Get(deviceIDHeader))
	if id == "" {
		id = strings.TrimSpace(bodyDeviceID)
	}
	if len(id) > deviceIDMaxLen {
		id = id[:deviceIDMaxLen]
	}
	return id
}

// registerDevice write-throughs one (member, device) observation into the
// durable member_device registry (best-effort, mirroring the other
// write-throughs: a persistence failure is logged, never fatal to the
// member flow). Empty ids and a nil repo are no-ops (fail-open).
func (d *deps) registerDevice(ctx context.Context, tenant, memberID, deviceID string) {
	if d.deviceRepo == nil || memberID == "" || deviceID == "" {
		return
	}
	if err := d.deviceRepo.Touch(ctx, tenant, memberID, deviceID, time.Now().UTC()); err != nil {
		log.Printf("member-svc: member_device %s/%s write-through: %v", memberID, deviceID, err)
	}
}
