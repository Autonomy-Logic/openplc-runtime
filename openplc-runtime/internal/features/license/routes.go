// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

// Package license serves the hardware ID and the commercial runtime licence (webserver/hardware_id.py,
// webserver/runtime_license.py and their restapi routes) and answers the VPP licence debug codes.
package license

import (
	"io"
	"log/slog"
	"net/http"

	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/auth"
	"github.com/Autonomy-Logic/openplc-runtime/openplc-runtime/internal/httpx"
)

// Deps are the collaborators of the licence routes.
type Deps struct {
	Auth       *auth.Store
	Logger     *slog.Logger
	HardwareID *HardwareID
	Licenses   *Licenses
}

// Register adds GET /api/hardware-id and GET, POST and DELETE /api/runtime-license.
func Register(mux *http.ServeMux, deps Deps) {
	mux.HandleFunc("GET /api/hardware-id", httpx.Allow(deps.Auth, deps.Logger, "hardware-id", deps.getHardwareID))
	mux.HandleFunc("GET /api/runtime-license", deps.getRuntimeLicenses)
	mux.HandleFunc("POST /api/runtime-license", httpx.Allow(deps.Auth, deps.Logger, "runtime-license", deps.uploadRuntimeLicense))
	mux.HandleFunc("DELETE /api/runtime-license", httpx.Allow(deps.Auth, deps.Logger, "runtime-license", deps.deleteRuntimeLicense))
}

func (d Deps) getHardwareID(w http.ResponseWriter, _ *http.Request) {
	record := d.HardwareID.Current()
	if record == nil {
		httpx.JSON(w, http.StatusOK, map[string]any{"hardwareId": nil, "elements": []any{}})
		return
	}
	elements := make([]map[string]string, len(record.Elements))
	for i, element := range record.Elements {
		elements[i] = map[string]string{"kind": element.Kind, "hash": element.Hash}
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"hardwareId": record.Value, "elements": elements})
}

func (d Deps) getRuntimeLicenses(w http.ResponseWriter, _ *http.Request) {
	httpx.JSON(w, http.StatusOK, d.Licenses.Report())
}

func (d Deps) uploadRuntimeLicense(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength > MaxLicenseBytes {
		httpx.JSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": TooLargeMessage()})
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, MaxLicenseBytes+1))
	if err != nil {
		d.Logger.Warn("Reading the runtime licence upload failed", "err", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if len(raw) > MaxLicenseBytes {
		httpx.JSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": TooLargeMessage()})
		return
	}
	result := d.Licenses.Store(raw)
	if !result.OK {
		status := http.StatusBadRequest
		if result.Internal {
			status = http.StatusInternalServerError
		}
		httpx.JSON(w, status, map[string]string{"error": result.Error})
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]string{"orderId": result.OrderID})
}

func (d Deps) deleteRuntimeLicense(w http.ResponseWriter, _ *http.Request) {
	removed, err := d.Licenses.Remove()
	if err != nil {
		d.Logger.Error("Could not remove the runtime licence", "err", err)
		httpx.JSON(w, http.StatusInternalServerError, map[string]string{"error": "Licence could not be removed"})
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"removed": removed})
}
