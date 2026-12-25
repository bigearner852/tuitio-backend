package store

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func requirePgCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected Postgres error %s, got nil", code)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("expected Postgres error %s, got %T: %v", code, err, err)
	}
	if pgErr.Code != code {
		t.Fatalf("Postgres error code = %s, want %s (constraint %s)", pgErr.Code, code, pgErr.ConstraintName)
	}
}

func TestDatabaseConstraints(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	pool := st.pool

	_, err := pool.Exec(ctx, `INSERT INTO institutions(address,payout,name,country,status,registered_at) VALUES ('GSCHOOL','GPAYOUT','School','RW','verified',1)`)
	if err != nil {
		t.Fatalf("seed institution: %v", err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO grants(grant_id,sponsor,beneficiary,institution,token,term_amount,terms_total,next_term,status,created_at) VALUES (1,'GSPONSOR','GBENEFICIARY','GSCHOOL','CTOKEN',100,2,0,'active',1)`)
	if err != nil {
		t.Fatalf("seed grant: %v", err)
	}

	t.Run("primary key unique", func(t *testing.T) {
		_, err := pool.Exec(ctx, `INSERT INTO institutions(address,payout,name,country) VALUES ('GSCHOOL','P','N','C')`)
		requirePgCode(t, err, "23505")
	})
	t.Run("not null", func(t *testing.T) {
		_, err := pool.Exec(ctx, `INSERT INTO institutions(address,payout,name,country) VALUES ('GNULL',NULL,'N','C')`)
		requirePgCode(t, err, "23502")
	})
	t.Run("institution status check", func(t *testing.T) {
		_, err := pool.Exec(ctx, `INSERT INTO institutions(address,payout,name,country,status) VALUES ('GBAD','P','N','C','invalid')`)
		requirePgCode(t, err, "23514")
	})
	t.Run("institution foreign key", func(t *testing.T) {
		_, err := pool.Exec(ctx, `INSERT INTO grants(grant_id,sponsor,beneficiary,institution,token,term_amount,terms_total,status,created_at) VALUES (2,'S','B','MISSING','T',100,1,'active',1)`)
		requirePgCode(t, err, "23503")
	})
	t.Run("term foreign key", func(t *testing.T) {
		_, err := pool.Exec(ctx, `INSERT INTO terms(grant_id,term_index,status) VALUES (999,0,'pending')`)
		requirePgCode(t, err, "23503")
	})
	t.Run("grant and next term checks", func(t *testing.T) {
		_, err := pool.Exec(ctx, `INSERT INTO grants(grant_id,sponsor,beneficiary,institution,token,term_amount,terms_total,next_term,status,created_at) VALUES (3,'S','B','GSCHOOL','T',100,1,2,'active',1)`)
		requirePgCode(t, err, "23514")
	})
	t.Run("review rating check", func(t *testing.T) {
		_, err := pool.Exec(ctx, `INSERT INTO reviews(sponsor,institution,grant_id,rating,review_text) VALUES ('S','GSCHOOL',1,6,'bad')`)
		requirePgCode(t, err, "23514")
	})
	t.Run("review unique", func(t *testing.T) {
		_, err := pool.Exec(ctx, `UPDATE grants SET status='completed' WHERE grant_id=1`)
		if err != nil {
			t.Fatal(err)
		}
		_, err = pool.Exec(ctx, `INSERT INTO reviews(sponsor,institution,grant_id,rating,review_text) VALUES ('S','GSCHOOL',1,5,'one')`)
		if err != nil {
			t.Fatalf("seed review: %v", err)
		}
		_, err = pool.Exec(ctx, `INSERT INTO reviews(sponsor,institution,grant_id,rating,review_text) VALUES ('S','GSCHOOL',1,4,'two')`)
		requirePgCode(t, err, "23505")

		reviews, rating, err := st.InstitutionReviews(ctx, "GSCHOOL")
		if err != nil {
			t.Fatalf("read cached rating: %v", err)
		}
		if len(reviews) != 1 || rating.RatingCount != 1 {
			t.Fatalf("reviews/rating count = %d/%d, want 1/1", len(reviews), rating.RatingCount)
		}
	})
}
