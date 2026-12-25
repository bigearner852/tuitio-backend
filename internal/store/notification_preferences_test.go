package store

import (
	"context"
	"errors"
	"testing"
)

func TestNotificationPreferencesCRUD(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	// Absent row reads as not found.
	if _, err := st.NotificationPreferences(ctx, "GSPONSOR"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get absent: err = %v, want ErrNotFound", err)
	}

	// Create stores the flags and returns the row.
	created, err := st.CreateNotificationPreferences(ctx, NotificationPreference{
		SponsorAddress: "GSPONSOR",
		Attestation:    true,
		Dispute:        false,
		Release:        true,
		Expiry:         false,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created.SponsorAddress != "GSPONSOR" || !created.Attestation || created.Dispute || !created.Release || created.Expiry {
		t.Errorf("created = %+v", created)
	}
	if created.UpdatedAt.IsZero() {
		t.Error("updated_at not populated on create")
	}

	// A duplicate create conflicts instead of overwriting.
	if _, err := st.CreateNotificationPreferences(ctx, NotificationPreference{
		SponsorAddress: "GSPONSOR", Attestation: false,
	}); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate create: err = %v, want ErrAlreadyExists", err)
	}
	got, err := st.NotificationPreferences(ctx, "GSPONSOR")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !got.Attestation {
		t.Errorf("duplicate create overwrote attestation: %+v", got)
	}

	// Upsert replaces every flag.
	updated, err := st.UpsertNotificationPreferences(ctx, NotificationPreference{
		SponsorAddress: "GSPONSOR",
		Attestation:    false,
		Dispute:        true,
		Release:        false,
		Expiry:         true,
	})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if updated.Attestation || !updated.Dispute || updated.Release || !updated.Expiry {
		t.Errorf("updated = %+v", updated)
	}

	// Preferences are stored per sponsor address.
	if _, err := st.UpsertNotificationPreferences(ctx, NotificationPreference{
		SponsorAddress: "GOTHER", Attestation: true, Dispute: true, Release: true, Expiry: true,
	}); err != nil {
		t.Fatalf("upsert other: %v", err)
	}
	other, err := st.NotificationPreferences(ctx, "GOTHER")
	if err != nil {
		t.Fatalf("get other: %v", err)
	}
	if !other.Attestation || !other.Dispute || !other.Release || !other.Expiry {
		t.Errorf("other = %+v", other)
	}
	still, err := st.NotificationPreferences(ctx, "GSPONSOR")
	if err != nil {
		t.Fatalf("get after other upsert: %v", err)
	}
	if still.Attestation || !still.Dispute || still.Release || !still.Expiry {
		t.Errorf("sponsor row changed by other upsert: %+v", still)
	}

	// Delete removes the row; a second delete is not found.
	if err := st.DeleteNotificationPreferences(ctx, "GSPONSOR"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := st.NotificationPreferences(ctx, "GSPONSOR"); !errors.Is(err, ErrNotFound) {
		t.Errorf("get after delete: err = %v, want ErrNotFound", err)
	}
	if err := st.DeleteNotificationPreferences(ctx, "GSPONSOR"); !errors.Is(err, ErrNotFound) {
		t.Errorf("second delete: err = %v, want ErrNotFound", err)
	}
}
