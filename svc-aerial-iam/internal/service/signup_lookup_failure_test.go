package service

import (
	"context"
	"errors"
	"testing"

	"github.com/amayabdaniel/aerial-ran-platform/svc-aerial-iam/internal/model"
)

// These tests cover one error-swallow: Signup's duplicate-email guard used to
// read `if existing, _ := s.repo.GetUserByEmail(...); existing != nil`.
//
// Why the discarded error mattered more here than in the usual swallow: the
// production repository returned a NON-NIL pointer alongside a non-nil error.
// repository/postgres.go allocates `u := &model.User{}`, scans into it, maps
// only pgx.ErrNoRows to (nil, ErrUserNotFound), and otherwise ended with
// `return u, err`. So on any other failure -- a dropped connection mid-scan, a
// statement timeout, a type mismatch after a migration -- the caller got
// (non-nil, err). With the error discarded, `existing != nil` was TRUE and the
// signup was refused with ErrUserExists: "user already exists", for an address
// nobody has ever used. The caller cannot retry out of it and the operator
// sees no error at all. ErrUserNotFound hit the same branch whenever the
// repository's nil-on-miss was not the thing supplying the pointer.
//
// The existing fakeRepo could not catch this: it returns (nil, ErrUserNotFound)
// on a miss and has no failure mode, so every fake lookup failure was kinder
// than the real one. lookupRepo below drives the pointer and the error
// independently, which is the shape the repository actually had.
//
// The repository was ALSO changed to return (nil, err) on every failure, so
// the shape can no longer re-enable this. That invariant is not covered by a
// unit test -- the repository package has none, it needs Postgres -- it is
// asserted in postgres_integration_test.go via a closed pool.

// lookupRepo is a fakeRepo whose GetUserByEmail returns a caller-chosen
// (pointer, error) pair, and which counts the writes Signup performs after it.
type lookupRepo struct {
	*fakeRepo
	user            *model.User
	err             error
	createUserCalls int
	createOrgCalls  int
}

func (r *lookupRepo) GetUserByEmail(context.Context, string) (*model.User, error) {
	return r.user, r.err
}

func (r *lookupRepo) CreateUser(ctx context.Context, u *model.User) (*model.User, error) {
	r.createUserCalls++
	return r.fakeRepo.CreateUser(ctx, u)
}

func (r *lookupRepo) CreateOrg(ctx context.Context, name, slug string) (*model.Organization, error) {
	r.createOrgCalls++
	return r.fakeRepo.CreateOrg(ctx, name, slug)
}

var errLookupDown = errors.New("conn closed: unexpected EOF during scan")

// failing returns the repository's old failure shape: a non-nil pointer to a
// half-scanned struct AND a non-nil error.
func failingLookup(err error) *lookupRepo {
	return &lookupRepo{fakeRepo: newFakeRepo(), user: &model.User{}, err: err}
}

func TestSignup_LookupFailureIsNotReportedAsUserExists(t *testing.T) {
	repo := failingLookup(errLookupDown)
	svc := newSvc(repo)

	_, err := svc.Signup(context.Background(), model.SignupRequest{
		Email: "brand-new@home.local", Password: "longenoughpw",
	})

	if err == nil {
		t.Fatal("a failed email lookup must not be reported as a successful signup")
	}
	if errors.Is(err, model.ErrUserExists) {
		t.Fatalf("lookup failure reported as ErrUserExists: the address is free, the DB was unreachable; got %v", err)
	}
	if !errors.Is(err, errLookupDown) {
		t.Fatalf("want the underlying lookup error surfaced for retry/alert, got %v", err)
	}
}

func TestSignup_LookupFailureWritesNothing(t *testing.T) {
	repo := failingLookup(errLookupDown)
	svc := newSvc(repo)

	if _, err := svc.Signup(context.Background(), model.SignupRequest{
		Email: "brand-new@home.local", Password: "longenoughpw",
	}); err == nil {
		t.Fatal("want an error")
	}

	// Fail closed BEFORE the org/user writes, not after: a signup that cannot
	// establish whether the email is taken must not create half an account.
	if repo.createOrgCalls != 0 {
		t.Fatalf("created %d org(s) after an unresolved duplicate check", repo.createOrgCalls)
	}
	if repo.createUserCalls != 0 {
		t.Fatalf("created %d user(s) after an unresolved duplicate check", repo.createUserCalls)
	}
}

// Deliberately-green siblings: the two outcomes the guard must keep.
//
// The duplicate one asserts the refusal AND that nothing was written. Asserting
// only ErrUserExists is not enough: fakeRepo.CreateUser returns ErrUserExists
// by itself, so a test that just checks the error stays green with the
// service-level guard deleted entirely -- it would be pinning the fake's
// UNIQUE constraint, not Signup's check. The write counters are what make the
// difference visible, and they are the real contract too: the duplicate must
// be refused before an org is created for it.

func TestSignup_RealDuplicateIsRefusedBeforeAnyWrite(t *testing.T) {
	repo := &lookupRepo{
		fakeRepo: newFakeRepo(),
		user:     &model.User{ID: "u-1", Email: "taken@home.local"},
		err:      nil,
	}
	svc := newSvc(repo)

	_, err := svc.Signup(context.Background(), model.SignupRequest{
		Email: "taken@home.local", Password: "longenoughpw",
	})
	if !errors.Is(err, model.ErrUserExists) {
		t.Fatalf("want ErrUserExists for a genuinely taken address, got %v", err)
	}
	if repo.createOrgCalls != 0 || repo.createUserCalls != 0 {
		t.Fatalf("duplicate refused only after writing: %d org(s), %d user(s)",
			repo.createOrgCalls, repo.createUserCalls)
	}
}

func TestSignup_UserNotFoundIsNotAFailure(t *testing.T) {
	repo := &lookupRepo{fakeRepo: newFakeRepo(), user: nil, err: model.ErrUserNotFound}
	svc := newSvc(repo)

	u, err := svc.Signup(context.Background(), model.SignupRequest{
		Email: "free@home.local", Password: "longenoughpw",
	})
	if err != nil {
		t.Fatalf("ErrUserNotFound means the address is free; signup must proceed, got %v", err)
	}
	if u == nil || u.Email != "free@home.local" {
		t.Fatalf("want the created user back, got %+v", u)
	}
	if repo.createUserCalls != 1 {
		t.Fatalf("want exactly one CreateUser, got %d", repo.createUserCalls)
	}
}
