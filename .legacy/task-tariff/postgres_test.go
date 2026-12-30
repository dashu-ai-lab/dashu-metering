package tasktariff

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"
)

const insertTariff = `INSERT INTO task_tariff.versions VALUES ($1,$2,$3,$4,$5,$6,$7::jsonb)`

func TestPostgresTariffRead(t *testing.T) {
	ownerDSN, readerDSN := os.Getenv("TARIFF_TEST_OWNER_DSN"), os.Getenv("TARIFF_TEST_READER_DSN")
	if ownerDSN == "" || readerDSN == "" {
		t.Skip("requires an isolated empty tariff schema and a dedicated read role")
	}
	owner, reader := openTariffTestDB(t, ownerDSN), openTariffTestDB(t, readerDSN)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := NewPostgresTariffs(ctx, owner); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("owner must be rejected: %v", err)
	}
	src, err := NewPostgresTariffs(ctx, reader)
	if err != nil {
		t.Fatal(err)
	}
	book := activeBook(time.Now().UTC())
	seedTariffTest(t, ctx, owner, book)
	for _, tc := range []struct {
		name, version string
		scope         TariffScope
		want          string
	}{
		{"active", "", book.Scope, "v1"},
		{"archived", "old", book.Scope, "old"},
		{"missing version", "absent", book.Scope, ""},
		{"wrong environment", "", TariffScope{book.Scope.Tenant, "other"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got TariffVersion
			var err error
			if tc.version == "" {
				got, err = src.CurrentTariff(ctx, tc.scope)
			} else {
				got, err = src.TariffAtVersion(ctx, tc.scope, tc.version)
			}
			if got.Version != tc.want || (tc.want == "" && !errors.Is(err, ErrUnavailable)) ||
				(tc.want != "" && err != nil) {
				t.Fatalf("version=%q err=%v", got.Version, err)
			}
		})
	}
	for _, tc := range []struct {
		name         string
		db           *sql.DB
		query, state string
	}{
		{"owner cannot rewrite history", owner, `UPDATE task_tariff.versions SET unit='changed'`, "55000"},
		{"reader cannot truncate", reader, `TRUNCATE task_tariff.versions`, "42501"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.db.ExecContext(ctx, tc.query)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != tc.state {
				t.Fatalf("want SQLSTATE %s, got %v", tc.state, err)
			}
		})
	}
}

func openTariffTestDB(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func seedTariffTest(t *testing.T, ctx context.Context, owner *sql.DB, book TariffVersion) {
	t.Helper()
	raw, err := json.Marshal(book.Resources)
	if err != nil {
		t.Fatal(err)
	}
	old := book
	old.Version, old.EndsAt = "old", book.EffectiveAt
	old.EffectiveAt = old.EndsAt.Add(-time.Hour)
	for _, item := range []TariffVersion{old, book} {
		_, err := owner.ExecContext(ctx, insertTariff, item.Scope.Tenant, item.Scope.Environment,
			item.Version, item.Unit, item.EffectiveAt, item.EndsAt, string(raw))
		if err != nil {
			t.Fatal(err)
		}
	}
}
