package store

import (
	"context"
	"testing"
)

func seedSubscriptionFixture(t *testing.T, st *Store) {
	t.Helper()
	events := []Applied{
		{Event: "institution_registered", Ledger: 1, TxHash: "i1", Contract: "registry", Decoded: UpsertInstitution{
			Address: "GSCHOOL", Payout: "GSCHOOL", Name: "Kigali Technical College", Country: "RW", Status: "verified", RegisteredAt: 10,
		}},
		{Event: "grant_created", Ledger: 2, TxHash: "g0", Contract: "escrow", Decoded: UpsertGrant{
			GrantID: 7, Sponsor: "GSPONSOR", Beneficiary: "GSTUDENT", Institution: "GSCHOOL",
			Token: "CTOKEN", TermAmount: 500000000, TermsTotal: 3, CreatedAt: 100,
		}},
	}
	if err := st.Apply(context.Background(), events, 2); err != nil {
		t.Fatalf("apply fixture: %v", err)
	}
}

func TestSubscriptionCreateListDelete(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	seedSubscriptionFixture(t, st)

	sub := Subscription{
		Address: "GWATCHER", TargetType: TargetGrant, TargetID: "7",
		Channel: ChannelWebhook, WebhookURL: "https://example.com/hook",
	}
	first, created, err := st.CreateSubscription(ctx, sub)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !created || first.ID == 0 {
		t.Fatalf("first create created=%v id=%d, want created with id", created, first.ID)
	}

	// An identical subscription is idempotent and returns the same row.
	second, created, err := st.CreateSubscription(ctx, sub)
	if err != nil {
		t.Fatalf("duplicate create: %v", err)
	}
	if created || second.ID != first.ID {
		t.Fatalf("duplicate create created=%v id=%d, want existing id %d", created, second.ID, first.ID)
	}

	// The same address can subscribe to another target.
	other := Subscription{
		Address: "GWATCHER", TargetType: TargetInstitution, TargetID: "GSCHOOL", Channel: ChannelSSE,
	}
	if _, created, err := st.CreateSubscription(ctx, other); err != nil || !created {
		t.Fatalf("second subscription created=%v err=%v", created, err)
	}

	list, err := st.ListSubscriptions(ctx, "GWATCHER")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("list len = %d, want 2", len(list))
	}
	empty, err := st.ListSubscriptions(ctx, "GNOBODY")
	if err != nil {
		t.Fatalf("list unknown address: %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("list unknown address len = %d, want 0", len(empty))
	}

	found, err := st.DeleteSubscription(ctx, first.ID)
	if err != nil || !found {
		t.Fatalf("delete found=%v err=%v, want true", found, err)
	}
	found, err = st.DeleteSubscription(ctx, first.ID)
	if err != nil || found {
		t.Fatalf("second delete found=%v err=%v, want false", found, err)
	}
}

func TestApplyQueuesMatchingNotificationsAndDedupesReplays(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	seedSubscriptionFixture(t, st)

	grantSub, _, err := st.CreateSubscription(ctx, Subscription{
		Address: "GWATCHER", TargetType: TargetGrant, TargetID: "7",
		Channel: ChannelWebhook, WebhookURL: "https://example.com/hook",
	})
	if err != nil {
		t.Fatalf("create grant sub: %v", err)
	}
	instSub, _, err := st.CreateSubscription(ctx, Subscription{
		Address: "GWATCHER", TargetType: TargetInstitution, TargetID: "GSCHOOL", Channel: ChannelSSE,
	})
	if err != nil {
		t.Fatalf("create institution sub: %v", err)
	}
	// A subscription on a different grant must not match.
	if _, _, err := st.CreateSubscription(ctx, Subscription{
		Address: "GOTHER", TargetType: TargetGrant, TargetID: "99",
		Channel: ChannelWebhook, WebhookURL: "https://example.com/other",
	}); err != nil {
		t.Fatalf("create non-matching sub: %v", err)
	}

	event := Applied{
		Event: "term_attested", Ledger: 3, TxHash: "t0", Contract: "escrow",
		Decoded: UpsertTerm{
			GrantID: 7, TermIndex: 0, Status: "attested", AttestedAt: 200, ReleaseAfter: 1000,
			Institution: "GSCHOOL",
		},
	}
	if err := st.Apply(ctx, []Applied{event}, 3); err != nil {
		t.Fatalf("apply term event: %v", err)
	}

	pending, err := st.PendingWebhookNotifications(ctx, 10)
	if err != nil {
		t.Fatalf("pending webhooks: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending webhooks = %d, want 1", len(pending))
	}
	n := pending[0]
	if n.SubscriptionID != grantSub.ID || n.Event != "term_attested" || n.Ledger != 3 || n.TxHash != "t0" {
		t.Errorf("notification = %+v", n)
	}
	if n.Status != NotificationPending || n.Channel != ChannelWebhook || n.WebhookURL != "https://example.com/hook" {
		t.Errorf("notification delivery fields wrong: %+v", n)
	}

	sse, err := st.PendingSSENotifications(ctx, "GWATCHER", 0, 10)
	if err != nil {
		t.Fatalf("pending sse: %v", err)
	}
	if len(sse) != 1 || sse[0].SubscriptionID != instSub.ID {
		t.Fatalf("pending sse = %+v, want 1 for institution sub", sse)
	}

	// Replaying the same event must not queue duplicates.
	if err := st.Apply(ctx, []Applied{event}, 3); err != nil {
		t.Fatalf("replay term event: %v", err)
	}
	pending, err = st.PendingWebhookNotifications(ctx, 10)
	if err != nil {
		t.Fatalf("pending after replay: %v", err)
	}
	if len(pending) != 1 {
		t.Errorf("pending webhooks after replay = %d, want 1", len(pending))
	}

	// Deleting the subscription cascades its queued notifications away.
	if found, err := st.DeleteSubscription(ctx, grantSub.ID); err != nil || !found {
		t.Fatalf("delete grant sub found=%v err=%v", found, err)
	}
	pending, err = st.PendingWebhookNotifications(ctx, 10)
	if err != nil {
		t.Fatalf("pending after delete: %v", err)
	}
	if len(pending) != 0 {
		t.Errorf("pending webhooks after delete = %d, want 0", len(pending))
	}
}

func TestInstitutionEventQueuesInstitutionSubscription(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	seedSubscriptionFixture(t, st)

	if _, _, err := st.CreateSubscription(ctx, Subscription{
		Address: "GWATCHER", TargetType: TargetInstitution, TargetID: "GSCHOOL", Channel: ChannelSSE,
	}); err != nil {
		t.Fatalf("create sub: %v", err)
	}
	if err := st.Apply(ctx, []Applied{{
		Event: "institution_suspended", Ledger: 4, TxHash: "s0", Contract: "registry",
		Decoded: SetInstitutionStatus{Address: "GSCHOOL", Status: "suspended"},
	}}, 4); err != nil {
		t.Fatalf("apply institution event: %v", err)
	}
	sse, err := st.PendingSSENotifications(ctx, "GWATCHER", 0, 10)
	if err != nil {
		t.Fatalf("pending sse: %v", err)
	}
	if len(sse) != 1 || sse[0].Event != "institution_suspended" {
		t.Fatalf("pending sse = %+v, want institution_suspended", sse)
	}
}

func TestNotificationDeliveryStateTransitions(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	seedSubscriptionFixture(t, st)
	if _, _, err := st.CreateSubscription(ctx, Subscription{
		Address: "GWATCHER", TargetType: TargetGrant, TargetID: "7",
		Channel: ChannelWebhook, WebhookURL: "https://example.com/hook",
	}); err != nil {
		t.Fatalf("create sub: %v", err)
	}
	if err := st.Apply(ctx, []Applied{{
		Event: "term_attested", Ledger: 5, TxHash: "t1", Contract: "escrow",
		Decoded: UpsertTerm{GrantID: 7, TermIndex: 0, Status: "attested", Institution: "GSCHOOL"},
	}}, 5); err != nil {
		t.Fatalf("apply: %v", err)
	}
	pending, err := st.PendingWebhookNotifications(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending = %v err=%v", pending, err)
	}
	id := pending[0].ID

	// Failure below the attempt cap keeps the notification pending.
	if err := st.RecordNotificationFailure(ctx, id, "status 500", 3); err != nil {
		t.Fatalf("record failure: %v", err)
	}
	pending, err = st.PendingWebhookNotifications(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("after 1 failure pending = %d err=%v, want 1", len(pending), err)
	}
	if pending[0].Attempts != 1 || pending[0].LastError != "status 500" {
		t.Errorf("after 1 failure = %+v", pending[0])
	}

	// Reaching the cap moves it to failed and out of the pending queue.
	_ = st.RecordNotificationFailure(ctx, id, "status 500", 2)
	pending, err = st.PendingWebhookNotifications(ctx, 10)
	if err != nil {
		t.Fatalf("pending after cap: %v", err)
	}
	if len(pending) != 0 {
		t.Errorf("pending after cap = %d, want 0", len(pending))
	}

	// Marking delivered removes it from the queue too.
	if err := st.Apply(ctx, []Applied{{
		Event: "term_attested", Ledger: 6, TxHash: "t2", Contract: "escrow",
		Decoded: UpsertTerm{GrantID: 7, TermIndex: 1, Status: "attested", Institution: "GSCHOOL"},
	}}, 6); err != nil {
		t.Fatalf("apply second: %v", err)
	}
	pending, err = st.PendingWebhookNotifications(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("second pending = %v err=%v", pending, err)
	}
	if err := st.MarkNotificationDelivered(ctx, pending[0].ID); err != nil {
		t.Fatalf("mark delivered: %v", err)
	}
	pending, err = st.PendingWebhookNotifications(ctx, 10)
	if err != nil {
		t.Fatalf("pending after delivered: %v", err)
	}
	if len(pending) != 0 {
		t.Errorf("pending after delivered = %d, want 0", len(pending))
	}
}
