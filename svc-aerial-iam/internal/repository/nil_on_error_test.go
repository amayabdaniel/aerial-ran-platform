package repository

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Every method here must return a nil pointer when it returns an error.
//
// Four of them used to end in `return <ptr>, err` after scanning into a
// pointer allocated before the query, so a failure handed back a non-nil
// pointer to a half-scanned struct. A caller that tested the pointer instead
// of the error then read a failure as a found row -- which is what turned
// Signup's discarded error into "user already exists" for free addresses
// (service/signup_lookup_failure_test.go has that half).
//
// This runs without Docker and without a database: a pgxpool that has been
// closed fails every query immediately, which is exactly the class of error
// the old code mishandled -- a non-ErrNoRows failure. It is deliberately NOT
// behind the `integration` tag; the invariant is cheap to check and a guard
// that only runs when someone has Docker up is a guard that does not run.
func TestRepo_ErrorReturnsNilPointer(t *testing.T) {
	cfg, err := pgxpool.ParseConfig("postgres://u:p@127.0.0.1:5432/none")
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("new pool: %v", err)
	}
	pool.Close() // every subsequent query fails without touching the network

	repo := New(pool)
	ctx := context.Background()

	t.Run("GetUserByEmail", func(t *testing.T) {
		got, err := repo.GetUserByEmail(ctx, "someone@home.local")
		assertNilOnError(t, got == nil, err)
	})
	t.Run("GetUserByID", func(t *testing.T) {
		got, err := repo.GetUserByID(ctx, "11111111-1111-1111-1111-111111111111")
		assertNilOnError(t, got == nil, err)
	})
	t.Run("GetOrgBySlug", func(t *testing.T) {
		got, err := repo.GetOrgBySlug(ctx, "home")
		assertNilOnError(t, got == nil, err)
	})
	t.Run("UpsertDevice", func(t *testing.T) {
		got, err := repo.UpsertDevice(ctx, "11111111-1111-1111-1111-111111111111", "fp", "laptop")
		assertNilOnError(t, got == nil, err)
	})
	t.Run("CreateOrg", func(t *testing.T) {
		got, err := repo.CreateOrg(ctx, "Home", "home")
		assertNilOnError(t, got == nil, err)
	})
	t.Run("FindRefreshToken", func(t *testing.T) {
		got, err := repo.FindRefreshToken(ctx, "deadbeef")
		assertNilOnError(t, got == nil, err)
	})
}

// assertNilOnError takes the nil-ness as a bool because the methods return
// different pointer types; passing an interface would make a typed nil
// pointer compare non-nil and the assertion would pass for the wrong reason.
func assertNilOnError(t *testing.T, gotIsNil bool, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("a closed pool must produce an error; this test's premise is gone, so it is no longer checking anything")
	}
	if !gotIsNil {
		t.Fatalf("returned a non-nil pointer alongside err=%v; a caller testing the pointer reads this failure as a found row", err)
	}
}
