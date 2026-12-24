// Package store owns the Postgres read model: schema, event application, and
// the queries the REST API serves.
package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PoolConfig holds connection-pool tuning knobs exposed through environment
// variables so the service works well behind a connection-limited free-tier
// Postgres without a code change.
type PoolConfig struct {
	MaxConns            int32
	MaxConnLifetimeSecs int
}

type Store struct {
	pool *pgxpool.Pool

	statsMu     sync.Mutex
	statsCached Stats
	statsAt     time.Time
}

func Connect(ctx context.Context, databaseURL string, opts ...PoolConfig) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	cfg.MaxConns = 4
	if len(opts) > 0 {
		if opts[0].MaxConns > 0 {
			cfg.MaxConns = opts[0].MaxConns
		}
		if opts[0].MaxConnLifetimeSecs > 0 {
			cfg.MaxConnLifetime = time.Duration(opts[0].MaxConnLifetimeSecs) * time.Second
		}
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	s := &Store{pool: pool}
	if err := s.migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return s, nil
}

// ConnectWithRetry is Connect with bounded retry, for a long-lived service
// whose database may not be reachable the instant it boots. A platform that
// provisions the database and the service together — Render, for one — often
// starts the service before the database resolves in DNS or accepts
// connections; a just-recreated free database behaves the same. Without retry
// the process exits and crash-loops through those first seconds instead of
// riding them out. It retries with capped exponential backoff until Connect
// succeeds, maxWait elapses, or ctx is cancelled; maxWait <= 0 tries exactly
// once (the fail-fast behaviour of plain Connect).
func ConnectWithRetry(ctx context.Context, databaseURL string, maxWait time.Duration, opts ...PoolConfig) (*Store, error) {
	var st *Store
	err := retryUntil(ctx, maxWait, 500*time.Millisecond, 5*time.Second, func() error {
		var err error
		st, err = Connect(ctx, databaseURL, opts...)
		return err
	})
	return st, err
}

// retryUntil runs fn, retrying while it returns an error, with exponential
// backoff capped at maxBackoff, until fn succeeds, maxWait elapses, or ctx is
// cancelled. fn always runs at least once. On failure it returns fn's last
// error, not a context error, so the caller logs why the database was
// unreachable rather than a bare "context cancelled".
func retryUntil(ctx context.Context, maxWait, initialBackoff, maxBackoff time.Duration, fn func() error) error {
	deadline := time.Now().Add(maxWait)
	backoff := initialBackoff
	for attempt := 1; ; attempt++ {
		err := fn()
		if err == nil {
			return nil
		}
		if !time.Now().Before(deadline) {
			return err
		}
		slog.Default().Warn("database not ready, retrying", "attempt", attempt, "retry_in", backoff.String(), "error", err)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return err
		case <-timer.C:
		}
		if backoff *= 2; backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func (s *Store) Close() { s.pool.Close() }

func (s *Store) migrate(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, schema)
	return err
}

const schema = `
CREATE TABLE IF NOT EXISTS indexer_state (
    id            INT PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    cursor_ledger BIGINT NOT NULL DEFAULT 0
);

-- Added after the initial release; ALTER keeps existing deployments working.
ALTER TABLE indexer_state ADD COLUMN IF NOT EXISTS chain_tip BIGINT NOT NULL DEFAULT 0;
ALTER TABLE indexer_state ADD COLUMN IF NOT EXISTS updated_at TIMESTAMPTZ;
ALTER TABLE indexer_state ADD COLUMN IF NOT EXISTS last_gap_from BIGINT;
ALTER TABLE indexer_state ADD COLUMN IF NOT EXISTS last_gap_to BIGINT;
ALTER TABLE indexer_state ADD COLUMN IF NOT EXISTS last_gap_at TIMESTAMPTZ;
ALTER TABLE indexer_state ADD COLUMN IF NOT EXISTS last_reconcile_at TIMESTAMPTZ;
ALTER TABLE indexer_state ADD COLUMN IF NOT EXISTS last_reconcile_repairs INT;

CREATE TABLE IF NOT EXISTS institutions (
    address       TEXT PRIMARY KEY,
    payout        TEXT NOT NULL,
    name          TEXT NOT NULL,
    country       TEXT NOT NULL,
    status        TEXT NOT NULL DEFAULT 'pending',
    registered_at BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS grants (
    grant_id     BIGINT PRIMARY KEY,
    sponsor      TEXT NOT NULL,
    beneficiary  TEXT NOT NULL,
    institution  TEXT NOT NULL,
    token        TEXT NOT NULL,
    term_amount  BIGINT NOT NULL,
    terms_total  INT NOT NULL,
    next_term    INT NOT NULL DEFAULT 0,
    status       TEXT NOT NULL DEFAULT 'active',
    created_at   BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS terms (
    grant_id      BIGINT NOT NULL,
    term_index    INT NOT NULL,
    status        TEXT NOT NULL,
    attested_at   BIGINT NOT NULL DEFAULT 0,
    release_after BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (grant_id, term_index)
);

CREATE TABLE IF NOT EXISTS activity (
    event_key TEXT PRIMARY KEY,
    ledger    BIGINT NOT NULL,
    tx_hash   TEXT NOT NULL,
    contract  TEXT NOT NULL,
    event     TEXT NOT NULL,
    payload   JSONB NOT NULL,
    seen_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
ALTER TABLE activity ADD COLUMN IF NOT EXISTS event_xdr TEXT;
CREATE INDEX IF NOT EXISTS activity_ledger_idx ON activity (ledger DESC);

-- Covering indexes for the hot list queries: GrantsPage filters on sponsor,
-- institution and status (singly or combined) and always orders by grant_id
-- DESC, so each filter column gets an index with grant_id trailing to serve
-- both the filter and the sort without a separate sort step.
CREATE INDEX IF NOT EXISTS grants_sponsor_idx ON grants (sponsor, grant_id DESC);
CREATE INDEX IF NOT EXISTS grants_institution_idx ON grants (institution, grant_id DESC);
CREATE INDEX IF NOT EXISTS grants_status_idx ON grants (status, grant_id DESC);

-- InstitutionsPage keyset-paginates on (registered_at, address); the primary
-- key alone (address) cannot serve that order.
CREATE INDEX IF NOT EXISTS institutions_registered_idx ON institutions (registered_at DESC, address DESC);

INSERT INTO indexer_state (id, cursor_ledger) VALUES (1, 0)
ON CONFLICT (id) DO NOTHING;

CREATE TABLE IF NOT EXISTS subscriptions (
    id          BIGSERIAL PRIMARY KEY,
    address     TEXT NOT NULL,
    target_type TEXT NOT NULL CHECK (target_type IN ('grant', 'institution')),
    target_id   TEXT NOT NULL,
    channel     TEXT NOT NULL CHECK (channel IN ('webhook', 'sse')),
    webhook_url TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (address, target_type, target_id, channel, webhook_url)
);
CREATE INDEX IF NOT EXISTS subscriptions_address_idx ON subscriptions (address);

CREATE TABLE IF NOT EXISTS notifications (
    id              BIGSERIAL PRIMARY KEY,
    subscription_id BIGINT NOT NULL REFERENCES subscriptions(id) ON DELETE CASCADE,
    event_key       TEXT NOT NULL,
    ledger          BIGINT NOT NULL,
    tx_hash         TEXT NOT NULL,
    contract        TEXT NOT NULL,
    event           TEXT NOT NULL,
    payload         JSONB NOT NULL,
    channel         TEXT NOT NULL,
    webhook_url     TEXT NOT NULL DEFAULT '',
    status          TEXT NOT NULL DEFAULT 'pending',
    attempts        INT NOT NULL DEFAULT 0,
    last_error      TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    delivered_at    TIMESTAMPTZ,
    UNIQUE (subscription_id, event_key)
);
CREATE INDEX IF NOT EXISTS notifications_pending_idx ON notifications (status, id) WHERE status = 'pending';
`

// ----- indexer state --------------------------------------------------------

func (s *Store) Cursor(ctx context.Context) (int64, error) {
	var cursor int64
	err := s.pool.QueryRow(ctx, `SELECT cursor_ledger FROM indexer_state WHERE id = 1`).Scan(&cursor)
	return cursor, err
}

// RecordProgress notes how far the indexer has read and when, so staleness is
// observable rather than silent.
func (s *Store) RecordProgress(ctx context.Context, cursor, chainTip int64) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE indexer_state
		SET cursor_ledger = $1,
		    chain_tip = GREATEST(chain_tip, $2),
		    updated_at = now()
		WHERE id = 1`, cursor, chainTip)
	return err
}

// RecordGap notes that history was skipped because it aged out of the RPC's
// retention window. The read model is incomplete across this range.
func (s *Store) RecordGap(ctx context.Context, from, to int64) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE indexer_state
		SET last_gap_from = $1, last_gap_to = $2, last_gap_at = now()
		WHERE id = 1`, from, to)
	return err
}

// RecordReconcile notes when a reconciliation pass last ran and how many rows
// it had to repair.
func (s *Store) RecordReconcile(ctx context.Context, repairs int) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE indexer_state
		SET last_reconcile_at = now(), last_reconcile_repairs = $1
		WHERE id = 1`, repairs)
	return err
}

// IndexerStatus is the health of the indexing pipeline.
type IndexerStatus struct {
	CursorLedger int64      `json:"cursor_ledger"`
	ChainTip     int64      `json:"chain_tip"`
	LagLedgers   int64      `json:"lag_ledgers"`
	UpdatedAt    *time.Time `json:"updated_at"`
	StaleSeconds *int64     `json:"stale_seconds"`
	LastGapFrom  *int64     `json:"last_gap_from"`
	LastGapTo    *int64     `json:"last_gap_to"`
	LastGapAt    *time.Time `json:"last_gap_at"`

	LastReconcileAt      *time.Time `json:"last_reconcile_at"`
	LastReconcileRepairs *int       `json:"last_reconcile_repairs"`
}

// IndexerStatus reports indexing progress and any skipped history.
func (s *Store) IndexerStatus(ctx context.Context) (IndexerStatus, error) {
	var st IndexerStatus
	err := s.pool.QueryRow(ctx, `
		SELECT cursor_ledger, chain_tip, updated_at, last_gap_from, last_gap_to, last_gap_at,
		       last_reconcile_at, last_reconcile_repairs
		FROM indexer_state WHERE id = 1`,
	).Scan(&st.CursorLedger, &st.ChainTip, &st.UpdatedAt, &st.LastGapFrom, &st.LastGapTo, &st.LastGapAt,
		&st.LastReconcileAt, &st.LastReconcileRepairs)
	if err != nil {
		return st, err
	}
	if st.ChainTip > st.CursorLedger {
		st.LagLedgers = st.ChainTip - st.CursorLedger
	}
	if st.UpdatedAt != nil {
		secs := int64(time.Since(*st.UpdatedAt).Seconds())
		st.StaleSeconds = &secs
	}
	return st, nil
}

func (s *Store) SetCursor(ctx context.Context, cursor int64) error {
	_, err := s.pool.Exec(ctx, `UPDATE indexer_state SET cursor_ledger = $1 WHERE id = 1`, cursor)
	return err
}

// Apply runs one event batch in a transaction so the cursor and the state it
// reflects always commit together.
func (s *Store) Apply(ctx context.Context, events []Applied, cursor int64) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	// Rollback is a no-op once the transaction has committed, so its error on
	// the happy path is intentionally ignored.
	defer func() { _ = tx.Rollback(ctx) }()

	for _, e := range events {
		if err := applyOne(ctx, tx, e); err != nil {
			return fmt.Errorf("apply %s ledger %d: %w", e.Event, e.Ledger, err)
		}
		if err := enqueueNotifications(ctx, tx, e); err != nil {
			return fmt.Errorf("queue notifications %s ledger %d: %w", e.Event, e.Ledger, err)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE indexer_state SET cursor_ledger = $1 WHERE id = 1`, cursor); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Applied is a decoded event plus its chain position.
type Applied struct {
	Event    string
	Ledger   int64
	TxHash   string
	Contract string
	Decoded  any
}

func applyOne(ctx context.Context, tx pgx.Tx, e Applied) error {
	if c, ok := e.Decoded.(Composite); ok {
		for _, w := range c.Writes {
			if err := applyOne(ctx, tx, Applied{Event: e.Event, Ledger: e.Ledger, TxHash: e.TxHash, Contract: e.Contract, Decoded: w}); err != nil {
				return err
			}
		}
		return nil
	}
	switch d := e.Decoded.(type) {
	case UpsertInstitution:
		_, err := tx.Exec(ctx, `
			INSERT INTO institutions (address, payout, name, country, status, registered_at)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (address) DO NOTHING`,
			d.Address, d.Payout, d.Name, d.Country, d.Status, d.RegisteredAt)
		return err
	case SetInstitutionStatus:
		_, err := tx.Exec(ctx, `UPDATE institutions SET status = $1 WHERE address = $2`, d.Status, d.Address)
		return err
	case SetPayout:
		_, err := tx.Exec(ctx, `UPDATE institutions SET payout = $1 WHERE address = $2`, d.Payout, d.Address)
		return err
	case UpsertGrant:
		_, err := tx.Exec(ctx, `
			INSERT INTO grants (grant_id, sponsor, beneficiary, institution, token, term_amount, terms_total, next_term, status, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
			ON CONFLICT (grant_id) DO NOTHING`,
			d.GrantID, d.Sponsor, d.Beneficiary, d.Institution, d.Token, d.TermAmount, d.TermsTotal, 0, "active", d.CreatedAt)
		return err
	case UpsertTerm:
		_, err := tx.Exec(ctx, `
			INSERT INTO terms (grant_id, term_index, status, attested_at, release_after)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (grant_id, term_index) DO UPDATE
			  SET status = EXCLUDED.status,
			      attested_at = GREATEST(terms.attested_at, EXCLUDED.attested_at),
			      release_after = GREATEST(terms.release_after, EXCLUDED.release_after)`,
			d.GrantID, d.TermIndex, d.Status, d.AttestedAt, d.ReleaseAfter)
		return err
	case AdvanceTerm:
		// next_term only ever moves forward, so replays cannot rewind state.
		_, err := tx.Exec(ctx, `
			UPDATE grants
			SET next_term = GREATEST(next_term, $1),
			    status = CASE WHEN GREATEST(next_term, $1) >= terms_total THEN $2 ELSE status END
			WHERE grant_id = $3`,
			d.NextTerm, d.StatusIfDone, d.GrantID)
		return err
	case SetGrantStatus:
		_, err := tx.Exec(ctx, `UPDATE grants SET status = $1 WHERE grant_id = $2`, d.Status, d.GrantID)
		return err
	}
	return nil
}

// Composite bundles several store writes that originate from one contract
// event and must commit together.
type Composite struct {
	Writes []any
}

// Typed write operations the indexer produces.
type UpsertInstitution struct {
	Address, Payout, Name, Country, Status string
	RegisteredAt                           int64
}

type SetInstitutionStatus struct {
	Address, Status string
}

type SetPayout struct {
	Address, Payout string
}

type UpsertGrant struct {
	GrantID                                  int64
	Sponsor, Beneficiary, Institution, Token string
	TermAmount                               int64
	TermsTotal                               int
	CreatedAt                                int64
}

type UpsertTerm struct {
	GrantID                  int64
	TermIndex                int
	Status                   string
	AttestedAt, ReleaseAfter int64
	// Institution is optional context carried by the term_attested event so
	// institution subscriptions match without a lookup when possible.
	Institution string
}

type AdvanceTerm struct {
	GrantID      int64
	NextTerm     int
	StatusIfDone string
}

type SetGrantStatus struct {
	GrantID int64
	Status  string
}

// ----- reconciliation writes -------------------------------------------------
//
// Event application is deliberately conservative: inserts do nothing on
// conflict and counters only move forward, so a replay cannot corrupt state.
// Reconciliation is the opposite — it trusts the chain and overwrites, which
// is how a read model with a hole in its history gets repaired.

// ReconcileGrant overwrites a grant row with authoritative contract state.
func (s *Store) ReconcileGrant(ctx context.Context, g Grant) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO grants (grant_id, sponsor, beneficiary, institution, token,
		                    term_amount, terms_total, next_term, status, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		ON CONFLICT (grant_id) DO UPDATE SET
		  sponsor = EXCLUDED.sponsor,
		  beneficiary = EXCLUDED.beneficiary,
		  institution = EXCLUDED.institution,
		  token = EXCLUDED.token,
		  term_amount = EXCLUDED.term_amount,
		  terms_total = EXCLUDED.terms_total,
		  next_term = EXCLUDED.next_term,
		  status = EXCLUDED.status,
		  created_at = EXCLUDED.created_at`,
		g.GrantID, g.Sponsor, g.Beneficiary, g.Institution, g.Token,
		g.TermAmount, g.TermsTotal, g.NextTerm, g.Status, g.CreatedAt)
	return err
}

// ReconcileTerm overwrites a term row with authoritative contract state.
func (s *Store) ReconcileTerm(ctx context.Context, t Term) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO terms (grant_id, term_index, status, attested_at, release_after)
		VALUES ($1,$2,$3,$4,$5)
		ON CONFLICT (grant_id, term_index) DO UPDATE SET
		  status = EXCLUDED.status,
		  attested_at = EXCLUDED.attested_at,
		  release_after = EXCLUDED.release_after`,
		t.GrantID, t.TermIndex, t.Status, t.AttestedAt, t.ReleaseAfter)
	return err
}

// ReconcileInstitution overwrites an institution row with contract state.
func (s *Store) ReconcileInstitution(ctx context.Context, i Institution) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO institutions (address, payout, name, country, status, registered_at)
		VALUES ($1,$2,$3,$4,$5,$6)
		ON CONFLICT (address) DO UPDATE SET
		  payout = EXCLUDED.payout,
		  name = EXCLUDED.name,
		  country = EXCLUDED.country,
		  status = EXCLUDED.status,
		  registered_at = EXCLUDED.registered_at`,
		i.Address, i.Payout, i.Name, i.Country, i.Status, i.RegisteredAt)
	return err
}

// RecordActivity writes an event to the audit feed, keyed by a hash of its
// identity so replays are no-ops. The optional eventXDR preserves the raw
// envelope so any decoding can be re-derived and audited later.
func (s *Store) RecordActivity(ctx context.Context, ledger int64, txHash, contract, event string, payload any, eventXDR string) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	key := sha256.Sum256([]byte(fmt.Sprintf("%d|%s|%s|%s|%s", ledger, txHash, contract, event, raw)))
	var xdrVal *string
	if eventXDR != "" {
		xdrVal = &eventXDR
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO activity (event_key, ledger, tx_hash, contract, event, payload, event_xdr)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (event_key) DO NOTHING`,
		hex.EncodeToString(key[:]), ledger, txHash, contract, event, raw, xdrVal)
	return err
}

// ----- read model types ------------------------------------------------------

type Institution struct {
	Address      string `json:"address"`
	Payout       string `json:"payout"`
	Name         string `json:"name"`
	Country      string `json:"country"`
	Status       string `json:"status"`
	RegisteredAt int64  `json:"registered_at"`
}

type Grant struct {
	GrantID      int64  `json:"grant_id"`
	Sponsor      string `json:"sponsor"`
	Beneficiary  string `json:"beneficiary"`
	Institution  string `json:"institution"`
	Token        string `json:"token"`
	TermAmount   int64  `json:"term_amount"`
	TermsTotal   int    `json:"terms_total"`
	NextTerm     int    `json:"next_term"`
	Status       string `json:"status"`
	CreatedAt    int64  `json:"created_at"`
	LockedAmount int64  `json:"locked_amount"`
}

type Term struct {
	GrantID      int64  `json:"grant_id"`
	TermIndex    int    `json:"term_index"`
	Status       string `json:"status"`
	AttestedAt   int64  `json:"attested_at"`
	ReleaseAfter int64  `json:"release_after"`
}

type TermDetail struct {
	GrantID         int64  `json:"grant_id"`
	TermIndex       int    `json:"term_index"`
	Amount          int64  `json:"amount"`
	Status          string `json:"status"`
	AttestedAt      int64  `json:"attested_at"`
	DisputeWindow   int64  `json:"dispute_window"`
	ReleaseAfter    int64  `json:"release_after"`
	ReleaseEligible bool   `json:"release_eligible"`
}

// DueTerm is one entry in the settlement queue: a grant whose current term is
// releasable now. It carries just enough for a keeper to build a sweep call
// (grant_id, the institution to pay) and for a dashboard to show what is ready.
type DueTerm struct {
	GrantID      int64  `json:"grant_id"`
	TermIndex    int    `json:"term_index"`
	ReleaseAfter int64  `json:"release_after"`
	Institution  string `json:"institution"`
	TermAmount   int64  `json:"term_amount"`
	Token        string `json:"token"`
}

type Activity struct {
	Ledger   int64           `json:"ledger"`
	TxHash   string          `json:"tx_hash"`
	Contract string          `json:"contract"`
	Event    string          `json:"event"`
	Payload  json.RawMessage `json:"payload"`
	SeenAt   time.Time       `json:"seen_at"`
	EventXDR *string         `json:"event_xdr,omitempty"`
}

type Stats struct {
	InstitutionsTotal int `json:"institutions_total"`
	InstitutionsLive  int `json:"institutions_live"`
	GrantsTotal       int `json:"grants_total"`
	GrantsActive      int `json:"grants_active"`
	TermsReleased     int `json:"terms_released"`
	TermsDisputed     int `json:"terms_disputed"`
	TermsRefunded     int `json:"terms_refunded"`
}

// InstitutionStats aggregates one institution's grant and term activity from
// the indexed read model in a single query, so the institution page no longer
// needs N+1 lookups across grants and terms.
type InstitutionStats struct {
	Address       string  `json:"address"`
	GrantsTotal   int     `json:"grants_total"`
	TermsReleased int     `json:"terms_released"`
	TermsRefunded int     `json:"terms_refunded"`
	TotalReleased int64   `json:"total_released"`
	DisputeRate   float64 `json:"dispute_rate"`
}

// ----- queries ---------------------------------------------------------------

func (s *Store) Institutions(ctx context.Context) ([]Institution, error) {
	rows, err := s.pool.Query(ctx, `SELECT address, payout, name, country, status, registered_at FROM institutions ORDER BY registered_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Institution
	for rows.Next() {
		var i Institution
		if err := rows.Scan(&i.Address, &i.Payout, &i.Name, &i.Country, &i.Status, &i.RegisteredAt); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

func (s *Store) Institution(ctx context.Context, address string) (Institution, error) {
	var i Institution
	err := s.pool.QueryRow(ctx,
		`SELECT address, payout, name, country, status, registered_at FROM institutions WHERE address = $1`, address,
	).Scan(&i.Address, &i.Payout, &i.Name, &i.Country, &i.Status, &i.RegisteredAt)
	return i, err
}

// Grants lists grants with optional sponsor / institution / status filters.
func (s *Store) Grants(ctx context.Context, sponsor, institution, status string) ([]Grant, error) {
	sql := `
		SELECT grant_id, sponsor, beneficiary, institution, token, term_amount, terms_total, next_term, status, created_at,
		       CASE WHEN status = 'active' THEN term_amount * (terms_total - next_term) ELSE 0 END AS locked_amount
		FROM grants
		WHERE ($1 = '' OR sponsor = $1)
		  AND ($2 = '' OR institution = $2)
		  AND ($3 = '' OR status = $3)
		ORDER BY grant_id DESC`
	rows, err := s.pool.Query(ctx, sql, sponsor, institution, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Grant
	for rows.Next() {
		var g Grant
		if err := rows.Scan(&g.GrantID, &g.Sponsor, &g.Beneficiary, &g.Institution, &g.Token, &g.TermAmount, &g.TermsTotal, &g.NextTerm, &g.Status, &g.CreatedAt, &g.LockedAmount); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *Store) Grant(ctx context.Context, grantID int64) (Grant, error) {
	var g Grant
	err := s.pool.QueryRow(ctx, `
		SELECT grant_id, sponsor, beneficiary, institution, token, term_amount, terms_total, next_term, status, created_at,
		       CASE WHEN status = 'active' THEN term_amount * (terms_total - next_term) ELSE 0 END
		FROM grants WHERE grant_id = $1`, grantID,
	).Scan(&g.GrantID, &g.Sponsor, &g.Beneficiary, &g.Institution, &g.Token, &g.TermAmount, &g.TermsTotal, &g.NextTerm, &g.Status, &g.CreatedAt, &g.LockedAmount)
	return g, err
}

// Terms returns every term of a grant. Terms the contract never wrote default
// to pending, mirroring the contract's own storage semantics.
func (s *Store) Terms(ctx context.Context, grantID int64) ([]Term, error) {
	var total int
	var nextTerm int
	var status string
	if err := s.pool.QueryRow(ctx,
		`SELECT terms_total, next_term, status FROM grants WHERE grant_id = $1`, grantID,
	).Scan(&total, &nextTerm, &status); err != nil {
		return nil, err
	}

	rows, err := s.pool.Query(ctx, `
		SELECT grant_id, term_index, status, attested_at, release_after
		FROM terms WHERE grant_id = $1 ORDER BY term_index`, grantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byIndex := map[int]Term{}
	for rows.Next() {
		var t Term
		if err := rows.Scan(&t.GrantID, &t.TermIndex, &t.Status, &t.AttestedAt, &t.ReleaseAfter); err != nil {
			return nil, err
		}
		byIndex[t.TermIndex] = t
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]Term, 0, total)
	for i := 0; i < total; i++ {
		if t, ok := byIndex[i]; ok {
			out = append(out, t)
		} else {
			out = append(out, Term{GrantID: grantID, TermIndex: i, Status: "pending"})
		}
	}
	return out, nil
}

// TermDetail returns one term with its grant amount and whether it is currently
// eligible for release under the indexed grant, institution, and dispute-window state.
func (s *Store) TermDetail(ctx context.Context, grantID int64, termIndex int) (TermDetail, error) {
	var detail TermDetail
	err := s.pool.QueryRow(ctx, `
		SELECT g.grant_id, $2, g.term_amount,
		       COALESCE(t.status, 'pending'),
		       COALESCE(t.attested_at, 0),
		       COALESCE(t.release_after, 0),
		       g.status = 'active'
		         AND g.next_term = $2
		         AND COALESCE(t.status = 'attested', false)
		         AND COALESCE(t.release_after <= floor(extract(epoch FROM now()))::BIGINT, false)
		         AND COALESCE(i.status = 'verified', false)
		FROM grants g
		LEFT JOIN terms t ON t.grant_id = g.grant_id AND t.term_index = $2
		LEFT JOIN institutions i ON i.address = g.institution
		WHERE g.grant_id = $1 AND $2 >= 0 AND $2 < g.terms_total`,
		grantID, termIndex,
	).Scan(
		&detail.GrantID, &detail.TermIndex, &detail.Amount,
		&detail.Status, &detail.AttestedAt, &detail.ReleaseAfter,
		&detail.ReleaseEligible,
	)
	if err != nil {
		return TermDetail{}, err
	}
	detail.DisputeWindow = detail.ReleaseAfter - detail.AttestedAt
	return detail, nil
}

// DueTerms returns the settlement queue as of the unix timestamp `now`: each
// active grant's current term that is attested, past its dispute window, and
// whose institution is still verified. A suspended institution is excluded
// because the escrow contract's payout traps for one, so its term is not in
// fact settleable — this mirrors the contract's settleable view against the
// indexed read model, letting a keeper see the queue without an RPC round-trip
// and the dashboard show how many terms are ready. Soonest-due first.
func (s *Store) DueTerms(ctx context.Context, now int64, limit int) ([]DueTerm, error) {
	if limit < 1 || limit > 200 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		SELECT g.grant_id, g.next_term, t.release_after, g.institution, g.term_amount, g.token
		FROM grants g
		JOIN terms t ON t.grant_id = g.grant_id AND t.term_index = g.next_term
		JOIN institutions i ON i.address = g.institution
		WHERE g.status = 'active'
		  AND t.status = 'attested'
		  AND t.release_after <= $1
		  AND i.status = 'verified'
		ORDER BY t.release_after ASC, g.grant_id ASC
		LIMIT $2`, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]DueTerm, 0)
	for rows.Next() {
		var d DueTerm
		if err := rows.Scan(&d.GrantID, &d.TermIndex, &d.ReleaseAfter, &d.Institution, &d.TermAmount, &d.Token); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) Activity(ctx context.Context, limit int) ([]Activity, error) {
	if limit < 1 || limit > 200 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		SELECT ledger, tx_hash, contract, event, payload, seen_at, event_xdr
		FROM activity ORDER BY ledger DESC, seen_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Activity
	for rows.Next() {
		var a Activity
		if err := rows.Scan(&a.Ledger, &a.TxHash, &a.Contract, &a.Event, &a.Payload, &a.SeenAt, &a.EventXDR); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) Stats(ctx context.Context) (Stats, error) {
	var st Stats
	err := s.pool.QueryRow(ctx, `
		SELECT
		  (SELECT COUNT(*) FROM institutions),
		  (SELECT COUNT(*) FROM institutions WHERE status = 'verified'),
		  (SELECT COUNT(*) FROM grants),
		  (SELECT COUNT(*) FROM grants WHERE status = 'active'),
		  (SELECT COUNT(*) FROM terms WHERE status = 'released'),
		  (SELECT COUNT(*) FROM terms WHERE status = 'disputed'),
		  (SELECT COUNT(*) FROM terms WHERE status = 'refunded')`,
	).Scan(&st.InstitutionsTotal, &st.InstitutionsLive, &st.GrantsTotal, &st.GrantsActive,
		&st.TermsReleased, &st.TermsDisputed, &st.TermsRefunded)
	return st, err
}

// CachedStats serves Stats from an in-process cache good for ttl, so a burst
// of dashboard polls shares one aggregate query instead of each re-scanning
// institutions, grants and terms. A ttl <= 0 always queries. The cache is a
// single slot shared by every caller: Stats has no per-request parameters, so
// there is nothing to key on.
func (s *Store) CachedStats(ctx context.Context, ttl time.Duration) (Stats, error) {
	if ttl <= 0 {
		return s.Stats(ctx)
	}
	s.statsMu.Lock()
	if !s.statsAt.IsZero() && time.Since(s.statsAt) < ttl {
		st := s.statsCached
		s.statsMu.Unlock()
		return st, nil
	}
	s.statsMu.Unlock()

	st, err := s.Stats(ctx)
	if err != nil {
		return st, err
	}
	s.statsMu.Lock()
	s.statsCached = st
	s.statsAt = time.Now()
	s.statsMu.Unlock()
	return st, nil
}

// InstitutionStats returns per-institution totals joined from grants and
// terms in one query. It returns pgx.ErrNoRows when the address is not a known
// institution, so a typo'd address 404s instead of returning a row of zeros
// that looks like a real (empty) school.
func (s *Store) InstitutionStats(ctx context.Context, address string) (InstitutionStats, error) {
	var exists string
	if err := s.pool.QueryRow(ctx, `SELECT address FROM institutions WHERE address = $1`, address).Scan(&exists); err != nil {
		return InstitutionStats{}, err
	}

	var (
		grantsTotal   int
		totalTerms    int
		termsReleased int
		termsRefunded int
		termsDisputed int
		totalReleased int64
	)
	err := s.pool.QueryRow(ctx, `
		SELECT
			COUNT(DISTINCT g.grant_id),
			COUNT(t.term_index),
			COUNT(t.term_index) FILTER (WHERE t.status = 'released'),
			COUNT(t.term_index) FILTER (WHERE t.status = 'refunded'),
			COUNT(t.term_index) FILTER (WHERE t.status = 'disputed'),
			COALESCE(SUM(CASE WHEN t.status = 'released' THEN g.term_amount ELSE 0 END), 0)
		FROM grants g
		LEFT JOIN terms t ON t.grant_id = g.grant_id
		WHERE g.institution = $1`, address,
	).Scan(&grantsTotal, &totalTerms, &termsReleased, &termsRefunded, &termsDisputed, &totalReleased)
	if err != nil {
		return InstitutionStats{}, err
	}

	var disputeRate float64
	if totalTerms > 0 {
		disputeRate = float64(termsDisputed) / float64(totalTerms)
	}

	return InstitutionStats{
		Address:       address,
		GrantsTotal:   grantsTotal,
		TermsReleased: termsReleased,
		TermsRefunded: termsRefunded,
		TotalReleased: totalReleased,
		DisputeRate:   disputeRate,
	}, nil
}
