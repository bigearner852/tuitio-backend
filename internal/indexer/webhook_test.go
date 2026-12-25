package indexer

import (
	"reflect"
	"testing"

	"github.com/tetedu/tuitio-backend/internal/webhook"
)

func TestWebhookTypesForGrantStateChanges(t *testing.T) {
	tests := []struct {
		name      string
		decoded   any
		wantTypes []string
		wantGrant int64
	}{
		{"created and funded", GrantCreated{GrantID: 3}, []string{webhook.EventGrantCreated, webhook.EventGrantFunded}, 3},
		{"attested", TermAttested{GrantID: 4}, []string{webhook.EventGrantAttested}, 4},
		{"disputed", TermDisputed{GrantID: 5}, []string{webhook.EventGrantDisputed}, 5},
		{"released", TermReleased{GrantID: 6}, []string{webhook.EventGrantReleased}, 6},
		{"dispute released", DisputeResolved{GrantID: 7, Released: true}, []string{webhook.EventGrantReleased}, 7},
		{"dispute refunded ignored", DisputeResolved{GrantID: 8, Released: false}, nil, 0},
		{"cancelled", GrantCancelled{GrantID: 9}, []string{webhook.EventGrantCancelled}, 9},
		{"unrelated event", InstitutionVerified{}, nil, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			types, gid := webhookTypes(tc.decoded)
			if !reflect.DeepEqual(types, tc.wantTypes) {
				t.Errorf("types = %v, want %v", types, tc.wantTypes)
			}
			if gid != tc.wantGrant {
				t.Errorf("grant id = %d, want %d", gid, tc.wantGrant)
			}
		})
	}
}
