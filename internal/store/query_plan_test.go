package store

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

var queryPlanCases = map[string]string{
	"grant_list":         `SELECT grant_id FROM grants WHERE sponsor = 'SPONSOR0001' ORDER BY grant_id DESC LIMIT 50`,
	"institution_lookup": `SELECT address, payout, name, country, status, registered_at FROM institutions WHERE address = 'INSTITUTION0999'`,
	"activity_feed":      `SELECT ledger, tx_hash, contract, event, payload, seen_at FROM activity ORDER BY ledger DESC, seen_at DESC LIMIT 50`,
}

func TestHotQueryPlansUseIndexes(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	_, err := st.currentPool().Exec(ctx, `
		INSERT INTO institutions(address,payout,name,country,status,registered_at)
		SELECT 'INSTITUTION'||LPAD(i::text,4,'0'), 'PAYOUT'||i, 'Institution'||i, 'US', 'verified', i
		FROM generate_series(1,2000) i
		ON CONFLICT DO NOTHING`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.currentPool().Exec(ctx, `
		INSERT INTO grants(grant_id,sponsor,beneficiary,institution,token,term_amount,terms_total,status,created_at)
		SELECT i, 'SPONSOR'||LPAD((i%1000)::text,4,'0'), 'BENEFICIARY'||i,
		       'INSTITUTION'||LPAD((i%2000+1)::text,4,'0'), 'TOKEN', 100, 1, 'active', i
		FROM generate_series(1,10000) i
		ON CONFLICT DO NOTHING`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.currentPool().Exec(ctx, `
		INSERT INTO activity(event_key,ledger,tx_hash,contract,event,payload)
		SELECT 'event'||i, i, 'tx'||i, 'contract', 'test', '{}'::jsonb
		FROM generate_series(1,10000) i
		ON CONFLICT DO NOTHING`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.currentPool().Exec(ctx, `ANALYZE institutions; ANALYZE grants; ANALYZE activity`); err != nil {
		t.Fatal(err)
	}

	baseline, err := os.ReadFile("query_plan_baseline.json")
	if err != nil {
		t.Fatal(err)
	}
	var expected map[string][]string
	if err := json.Unmarshal(baseline, &expected); err != nil {
		t.Fatal(err)
	}

	for name, query := range queryPlanCases {
		var planJSON []byte
		if err := st.currentPool().QueryRow(ctx, `EXPLAIN (ANALYZE, FORMAT JSON) `+query).Scan(&planJSON); err != nil {
			t.Fatalf("%s explain: %v", name, err)
		}
		plan := string(planJSON)
		if strings.Contains(plan, "Seq Scan") {
			t.Errorf("%s plan used a sequential scan:\n%s", name, plan)
		}
		for _, required := range expected[name] {
			if !strings.Contains(plan, required) {
				t.Errorf("%s plan missing baseline index/node %q:\n%s", name, required, plan)
			}
		}
	}
}
