# Database data model

The read model is created and upgraded by the `schema` DDL in
[`internal/store/store.go`](../internal/store/store.go). The tables below show
the final schema after all `ALTER TABLE` statements in that DDL have run.
Postgres types are written as declared; nullable columns are marked `NULL`.

The Go test `TestDataModelDocsMatchSchema` compares this page's schema checksum
with the embedded DDL, so changes to the schema require an intentional update
to this reference. Run `go test ./internal/store` after editing either.

<!-- schema-sha256: 6c312a03eaeaaf95293c28f9ad29601de9ff12731ea822d51f72acda818e365f -->

## Entity relationship diagram

```mermaid
flowchart LR
    contracts["Soroban contracts"]
    indexer["Event indexer"]
    state["indexer_state"]
    institutions["institutions"]
    grants["grants"]
    terms["terms"]
    activity["activity (audit log)"]

    contracts -->|events| indexer
    indexer -->|cursor and progress| state
    indexer -->|decoded events| institutions
    indexer -->|decoded events| grants
    indexer -->|decoded events| terms
    indexer -->|event payload and XDR| activity
    grants -. "institution address; logical, not FK" .-> institutions
    terms -. "grant_id; logical, not FK" .-> grants
```

Events are read from Soroban contracts and applied to the three entity tables;
the separate `activity` table retains decoded events for the audit feed. The
dashed relationships are logical associations only. The schema deliberately
does not declare foreign keys between the indexed records.

## Tables

### `indexer_state`

Tracks the single indexer cursor, chain tip, data freshness, skipped history,
and last reconciliation. Startup inserts the singleton row with `id = 1`.

| Column | Type | Constraints |
|---|---|---|
| `id` | `INT` | Primary key; `NOT NULL`; default `1`; check `id = 1` |
| `cursor_ledger` | `BIGINT` | `NOT NULL`; default `0` |
| `chain_tip` | `BIGINT` | `NOT NULL`; default `0` |
| `updated_at` | `TIMESTAMPTZ` | Nullable |
| `last_gap_from` | `BIGINT` | Nullable |
| `last_gap_to` | `BIGINT` | Nullable |
| `last_gap_at` | `TIMESTAMPTZ` | Nullable |
| `last_reconcile_at` | `TIMESTAMPTZ` | Nullable |
| `last_reconcile_repairs` | `INT` | Nullable |

### `institutions`

One row per institution registered by the protocol.

| Column | Type | Constraints |
|---|---|---|
| `address` | `TEXT` | Primary key; `NOT NULL` |
| `payout` | `TEXT` | `NOT NULL` |
| `name` | `TEXT` | `NOT NULL` |
| `country` | `TEXT` | `NOT NULL` |
| `status` | `TEXT` | `NOT NULL`; default `'pending'` |
| `registered_at` | `BIGINT` | `NOT NULL`; default `0` |

### `grants`

One row per indexed grant. `institution` is the associated institution
address, but is not a database foreign key.

| Column | Type | Constraints |
|---|---|---|
| `grant_id` | `BIGINT` | Primary key; `NOT NULL` |
| `sponsor` | `TEXT` | `NOT NULL` |
| `beneficiary` | `TEXT` | `NOT NULL` |
| `institution` | `TEXT` | `NOT NULL`; logical association to `institutions.address` |
| `token` | `TEXT` | `NOT NULL` |
| `term_amount` | `BIGINT` | `NOT NULL` |
| `terms_total` | `INT` | `NOT NULL` |
| `next_term` | `INT` | `NOT NULL`; default `0` |
| `status` | `TEXT` | `NOT NULL`; default `'active'` |
| `created_at` | `BIGINT` | `NOT NULL` |

### `terms`

One row per grant milestone. The composite primary key identifies a term within
its grant. `grant_id` is not declared as a database foreign key.

| Column | Type | Constraints |
|---|---|---|
| `grant_id` | `BIGINT` | `NOT NULL`; first column of composite primary key |
| `term_index` | `INT` | `NOT NULL`; second column of composite primary key |
| `status` | `TEXT` | `NOT NULL` |
| `attested_at` | `BIGINT` | `NOT NULL`; default `0` |
| `release_after` | `BIGINT` | `NOT NULL`; default `0` |

**Primary key:** (`grant_id`, `term_index`).

### `activity`

Append-only audit records for decoded contract events. The optional `event_xdr`
column preserves the event's raw XDR representation.

| Column | Type | Constraints |
|---|---|---|
| `event_key` | `TEXT` | Primary key; `NOT NULL` |
| `ledger` | `BIGINT` | `NOT NULL` |
| `tx_hash` | `TEXT` | `NOT NULL` |
| `contract` | `TEXT` | `NOT NULL` |
| `event` | `TEXT` | `NOT NULL` |
| `payload` | `JSONB` | `NOT NULL` |
| `seen_at` | `TIMESTAMPTZ` | `NOT NULL`; default `now()` |
| `event_xdr` | `TEXT` | Nullable |

## Indexes

Primary keys create their corresponding unique B-tree indexes. The schema also
creates these explicit indexes:

| Index | Table | Columns and order | Purpose |
|---|---|---|---|
| `activity_ledger_idx` | `activity` | (`ledger` DESC) | Recent activity ordering |
| `grants_sponsor_idx` | `grants` | (`sponsor`, `grant_id` DESC) | Sponsor filter and grant ordering |
| `grants_institution_idx` | `grants` | (`institution`, `grant_id` DESC) | Institution filter and grant ordering |
| `grants_status_idx` | `grants` | (`status`, `grant_id` DESC) | Status filter and grant ordering |
| `institutions_registered_idx` | `institutions` | (`registered_at` DESC, `address` DESC) | Institution keyset pagination |

## Constraints and relationships

- Primary keys: `indexer_state.id`, `institutions.address`, `grants.grant_id`,
  `activity.event_key`, and the composite `terms(grant_id, term_index)`.
- The singleton indexer row is constrained to `id = 1`.
- Required fields, defaults, and nullable columns are listed in each table.
- There are no foreign-key constraints or additional unique/check constraints.
  The relationships between grants, institutions, terms, and activity are
  maintained by event application and reconciliation in the service.
