package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/tetedu/tuitio-backend/internal/store"
)

// notificationPreferenceInput is the request body for create and update. The
// event flags are pointers so an omitted field can be told apart from an
// explicit false; an omitted flag defaults to true, matching the table default
// (a new sponsor starts with every event enabled).
type notificationPreferenceInput struct {
	SponsorAddress string `json:"sponsor_address"`
	Attestation    *bool  `json:"attestation"`
	Dispute        *bool  `json:"dispute"`
	Release        *bool  `json:"release"`
	Expiry         *bool  `json:"expiry"`
}

func boolOrTrue(b *bool) bool {
	if b == nil {
		return true
	}
	return *b
}

// decodeNotificationPreferenceInput reads and validates a JSON request body.
// Unknown fields are rejected so a typo'd flag fails loudly instead of silently
// leaving that event at its default.
func decodeNotificationPreferenceInput(w http.ResponseWriter, r *http.Request) (notificationPreferenceInput, bool) {
	var in notificationPreferenceInput
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		if errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "request body is required")
		} else {
			writeError(w, http.StatusBadRequest, "invalid JSON body")
		}
		return in, false
	}
	// Reject trailing data after the object so malformed payloads do not pass.
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return in, false
	}
	return in, true
}

// validateSponsorAddress normalizes and checks a sponsor address. It only
// requires a non-empty value with no whitespace: the read model does not own
// Stellar address format rules, and tests use short synthetic addresses.
func validateSponsorAddress(raw string) (string, bool) {
	addr := strings.TrimSpace(raw)
	if addr == "" || strings.ContainsAny(addr, " \t\r\n") || len(addr) > 128 {
		return "", false
	}
	return addr, true
}

// createNotificationPreferences handles POST /api/notification-preferences. The
// sponsor address comes from the body; an existing row is a 409 conflict so a
// client can switch to PUT to update it.
func (s *Server) createNotificationPreferences(w http.ResponseWriter, r *http.Request) {
	in, ok := decodeNotificationPreferenceInput(w, r)
	if !ok {
		return
	}
	addr, ok := validateSponsorAddress(in.SponsorAddress)
	if !ok {
		writeError(w, http.StatusBadRequest, "sponsor_address is required")
		return
	}
	p, err := s.store.CreateNotificationPreferences(r.Context(), store.NotificationPreference{
		SponsorAddress: addr,
		Attestation:    boolOrTrue(in.Attestation),
		Dispute:        boolOrTrue(in.Dispute),
		Release:        boolOrTrue(in.Release),
		Expiry:         boolOrTrue(in.Expiry),
	})
	if errors.Is(err, store.ErrAlreadyExists) {
		writeError(w, http.StatusConflict, "notification preferences already exist")
		return
	}
	if err != nil {
		writeInternal(w, r, "create notification preferences", err)
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

// getNotificationPreferences handles GET /api/notification-preferences/{address}.
func (s *Server) getNotificationPreferences(w http.ResponseWriter, r *http.Request) {
	addr, ok := validateSponsorAddress(r.PathValue("address"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid sponsor address")
		return
	}
	p, err := s.store.NotificationPreferences(r.Context(), addr)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "notification preferences not found")
		return
	}
	if err != nil {
		writeInternal(w, r, "get notification preferences", err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// updateNotificationPreferences handles PUT /api/notification-preferences/{address}.
// It creates the row when absent and replaces it when present.
func (s *Server) updateNotificationPreferences(w http.ResponseWriter, r *http.Request) {
	addr, ok := validateSponsorAddress(r.PathValue("address"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid sponsor address")
		return
	}
	in, ok := decodeNotificationPreferenceInput(w, r)
	if !ok {
		return
	}
	if in.SponsorAddress != "" && strings.TrimSpace(in.SponsorAddress) != addr {
		writeError(w, http.StatusBadRequest, "sponsor_address in body must match the path address")
		return
	}
	p, err := s.store.UpsertNotificationPreferences(r.Context(), store.NotificationPreference{
		SponsorAddress: addr,
		Attestation:    boolOrTrue(in.Attestation),
		Dispute:        boolOrTrue(in.Dispute),
		Release:        boolOrTrue(in.Release),
		Expiry:         boolOrTrue(in.Expiry),
	})
	if err != nil {
		writeInternal(w, r, "update notification preferences", err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// deleteNotificationPreferences handles DELETE /api/notification-preferences/{address}.
func (s *Server) deleteNotificationPreferences(w http.ResponseWriter, r *http.Request) {
	addr, ok := validateSponsorAddress(r.PathValue("address"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid sponsor address")
		return
	}
	err := s.store.DeleteNotificationPreferences(r.Context(), addr)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "notification preferences not found")
		return
	}
	if err != nil {
		writeInternal(w, r, "delete notification preferences", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
