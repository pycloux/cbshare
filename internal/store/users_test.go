package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)

func mustCreate(t *testing.T, s *Store, nu NewUser) User {
	t.Helper()
	u, err := s.CreateUser(context.Background(), nu, 10, t0)
	if err != nil {
		t.Fatalf("CreateUser(%q): %v", nu.Name, err)
	}
	return u
}

func TestCreateAndFindUsers(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)

	admin := mustCreate(t, s, NewUser{Name: "admin", Admin: true, Status: StatusActive, Secret: "AAAA"})
	alice := mustCreate(t, s, NewUser{Name: "Alice", Status: StatusPending, Secret: "BBBB", EnrolExpiresAt: t0.Add(24 * time.Hour)})

	got, err := s.UserByName(ctx, "ALICE")
	if err != nil || got.ID != alice.ID || got.Name != "Alice" || got.Secret != "BBBB" || got.Status != StatusPending {
		t.Fatalf("UserByName = %+v, %v", got, err)
	}
	if got.EnrolExpiresAt == nil || !got.EnrolExpiresAt.Equal(t0.Add(24*time.Hour)) {
		t.Fatalf("EnrolExpiresAt = %v", got.EnrolExpiresAt)
	}
	if a, err := s.AdminUser(ctx); err != nil || a.ID != admin.ID || !a.Admin || a.ActivatedAt == nil {
		t.Fatalf("AdminUser = %+v, %v", a, err)
	}
	if _, err := s.UserByName(ctx, "bob"); !errors.Is(err, ErrNoUser) {
		t.Fatalf("unknown user: %v", err)
	}
	if _, err := s.UserByID(ctx, 999); !errors.Is(err, ErrNoUser) {
		t.Fatalf("unknown id: %v", err)
	}

	// Names are unique whatever their letter case.
	if _, err := s.CreateUser(ctx, NewUser{Name: "aLiCe", Status: StatusPending}, 10, t0); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("duplicate name: %v", err)
	}
	// Only one admin.
	if _, err := s.CreateUser(ctx, NewUser{Name: "boss", Admin: true, Status: StatusActive}, 10, t0); err == nil {
		t.Fatal("a second admin was accepted")
	}

	users, err := s.ListUsers(ctx)
	if err != nil || len(users) != 2 || !users[0].Admin || users[1].Name != "Alice" {
		t.Fatalf("ListUsers = %+v, %v", users, err)
	}
	if n, _ := s.CountUsers(ctx); n != 2 {
		t.Fatalf("CountUsers = %d", n)
	}
}

func TestUserLimit(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	for _, name := range []string{"admin", "a", "b"} {
		if _, err := s.CreateUser(ctx, NewUser{Name: name, Status: StatusActive}, 3, t0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.CreateUser(ctx, NewUser{Name: "c", Status: StatusActive}, 3, t0); !errors.Is(err, ErrUserLimit) {
		t.Fatalf("over the limit: %v", err)
	}
}

func TestUserLifecycle(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	admin := mustCreate(t, s, NewUser{Name: "admin", Admin: true, Status: StatusActive, Secret: "AAAA"})
	bob := mustCreate(t, s, NewUser{Name: "bob", Status: StatusPending, Secret: "BBBB", EnrolExpiresAt: t0.Add(time.Hour)})

	// First sign-in activates.
	if activated, err := s.RecordLogin(ctx, bob.ID, "BBBB", 100, t0.Add(time.Minute)); err != nil || !activated {
		t.Fatalf("RecordLogin = %v, %v", activated, err)
	}
	if activated, err := s.RecordLogin(ctx, bob.ID, "BBBB", 101, t0.Add(2*time.Minute)); err != nil || activated {
		t.Fatalf("second RecordLogin = %v, %v", activated, err)
	}
	got, _ := s.UserByID(ctx, bob.ID)
	if got.Status != StatusActive || got.EnrolExpiresAt != nil || got.ActivatedAt == nil || !got.LastLoginAt.Equal(t0.Add(2*time.Minute)) {
		t.Fatalf("after sign-in: %+v", got)
	}

	// Revoke erases the secret; the admin cannot be revoked.
	if err := s.RevokeUser(ctx, bob.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.UserByID(ctx, bob.ID); got.Status != StatusRevoked || got.Secret != "" {
		t.Fatalf("after revoke: %+v", got)
	}
	if err := s.RevokeUser(ctx, admin.ID); !errors.Is(err, ErrNoUser) {
		t.Fatalf("revoking the admin: %v", err)
	}

	// A new QR code makes the user pending again.
	exp := t0.Add(3 * time.Hour)
	if err := s.SetUserSecret(ctx, bob.ID, "CCCC", &exp); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.UserByID(ctx, bob.ID); got.Status != StatusPending || got.Secret != "CCCC" || !got.EnrolExpiresAt.Equal(exp) {
		t.Fatalf("after new QR code: %+v", got)
	}

	// The admin replacing their own code stays active.
	if err := s.SetUserSecret(ctx, admin.ID, "DDDD", nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.UserByID(ctx, admin.ID); got.Status != StatusActive || got.Secret != "DDDD" {
		t.Fatalf("admin after new code: %+v", got)
	}
}

func TestExpirePending(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	early := mustCreate(t, s, NewUser{Name: "early", Status: StatusPending, Secret: "A", EnrolExpiresAt: t0.Add(time.Hour)})
	late := mustCreate(t, s, NewUser{Name: "late", Status: StatusPending, Secret: "B", EnrolExpiresAt: t0.Add(48 * time.Hour)})

	expired, err := s.ExpirePending(ctx, t0.Add(2*time.Hour))
	if err != nil || len(expired) != 1 || expired[0].ID != early.ID || expired[0].Status != StatusExpired {
		t.Fatalf("ExpirePending = %+v, %v", expired, err)
	}
	if got, _ := s.UserByID(ctx, early.ID); got.Status != StatusExpired || got.Secret != "" {
		t.Fatalf("expired user: %+v", got)
	}
	if got, _ := s.UserByID(ctx, late.ID); got.Status != StatusPending || got.Secret != "B" {
		t.Fatalf("pending user changed: %+v", got)
	}
	if again, err := s.ExpirePending(ctx, t0.Add(2*time.Hour)); err != nil || len(again) != 0 {
		t.Fatalf("second sweep = %+v, %v", again, err)
	}
}

func TestDeleteUserKeepsMessages(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	admin := mustCreate(t, s, NewUser{Name: "admin", Admin: true, Status: StatusActive})
	carol := mustCreate(t, s, NewUser{Name: "carol", Status: StatusActive})

	m, err := s.AddMessage(ctx, KindText, carol.ID, "carol", "hello", 20)
	if err != nil || m.UserID != carol.ID || m.AuthorDeleted {
		t.Fatalf("AddMessage = %+v, %v", m, err)
	}
	sys, _ := s.AddMessage(ctx, KindSystem, 0, SystemAuthor, "note", 20)

	if err := s.DeleteUser(ctx, carol.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteUser(ctx, admin.ID); !errors.Is(err, ErrNoUser) {
		t.Fatalf("deleting the admin: %v", err)
	}
	got, err := s.Message(ctx, m.ID)
	if err != nil || got.UserID != 0 || !got.AuthorDeleted || got.Author != "carol" {
		t.Fatalf("message of a deleted user = %+v, %v", got, err)
	}
	if got, _ := s.Message(ctx, sys.ID); got.AuthorDeleted {
		t.Fatal("a system message is marked as from a deleted user")
	}

	// The name is free again, and the new carol does not own the old messages.
	carol2 := mustCreate(t, s, NewUser{Name: "Carol", Status: StatusActive})
	if carol2.ID == carol.ID {
		t.Fatal("user ids are reused")
	}
	if got, _ := s.Message(ctx, m.ID); got.UserID == carol2.ID {
		t.Fatal("the new user inherited the old messages")
	}
}

// A sign-in is decided on the account as it is when it is recorded, not as
// it was when the code was checked.
func TestRecordLoginChecksTheAccount(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	exp := t0.Add(time.Hour)
	create := func(name, status string) User {
		return mustCreate(t, s, NewUser{Name: name, Status: status, Secret: "OLD", EnrolExpiresAt: exp})
	}
	refused := func(what string, u User, now time.Time) {
		t.Helper()
		before, _ := s.UserByID(ctx, u.ID)
		if _, err := s.RecordLogin(ctx, u.ID, "OLD", 100, now); !errors.Is(err, ErrNoUser) {
			t.Fatalf("%s: RecordLogin = %v, want ErrNoUser", what, err)
		}
		if after, _ := s.UserByID(ctx, u.ID); !reflect.DeepEqual(before, after) {
			t.Fatalf("%s: a refused sign-in changed the account from %+v to %+v", what, before, after)
		}
	}

	revoked := create("revoked", StatusActive)
	s.RevokeUser(ctx, revoked.ID)
	refused("revoked", revoked, t0)

	deleted := create("deleted", StatusActive)
	s.DeleteUser(ctx, deleted.ID)
	refused("deleted", deleted, t0)

	// The new code must stay unused, with its time limit.
	renewed := create("renewed", StatusActive)
	s.SetUserSecret(ctx, renewed.ID, "NEW", &exp)
	refused("new QR code", renewed, t0)
	if u, _ := s.UserByID(ctx, renewed.ID); u.Status != StatusPending || u.EnrolExpiresAt == nil {
		t.Fatalf("the new QR code is no longer pending: %+v", u)
	}

	refused("expired QR code", create("late", StatusPending), exp)
}

func TestRecordLoginAcceptsEachCodeOnce(t *testing.T) {
	ctx := context.Background()
	s, path := newStore(t)
	bob := mustCreate(t, s, NewUser{Name: "bob", Status: StatusActive, Secret: "S"})
	kim := mustCreate(t, s, NewUser{Name: "kim", Status: StatusActive, Secret: "S"})
	login := func(u User, secret string, step int64, want error) {
		t.Helper()
		if _, err := s.RecordLogin(ctx, u.ID, secret, step, t0); !errors.Is(err, want) {
			t.Fatalf("step %d: RecordLogin = %v, want %v", step, err, want)
		}
	}
	login(bob, "S", 100, nil)
	login(bob, "S", 100, ErrCodeUsed)
	login(bob, "S", 99, ErrCodeUsed)
	login(kim, "S", 100, nil) // each user has their own codes
	login(bob, "S", 101, nil)

	// A restart does not make a used code valid again.
	s.Close()
	s, err := Open(path, testKey(3))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	login(bob, "S", 101, ErrCodeUsed)

	// A new secret starts afresh.
	exp := t0.Add(time.Hour)
	if err := s.SetUserSecret(ctx, bob.ID, "T", &exp); err != nil {
		t.Fatal(err)
	}
	login(bob, "T", 101, nil)
	if err := s.SetUserSecret(ctx, bob.ID, "U", nil); err != nil {
		t.Fatal(err)
	}
	login(bob, "U", 101, nil)
}

func TestOldSchemaRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	s, err := Create(path, testKey(5))
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	setVersion := func(v int) {
		t.Helper()
		db, err := open(path, testKey(5))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.db.Exec(fmt.Sprintf("PRAGMA user_version = %d", v)); err != nil {
			t.Fatal(err)
		}
	}
	// 1 is the old format with one authenticator code for everyone.
	setVersion(1)
	if _, err := Open(path, testKey(5)); !errors.Is(err, ErrOldSchema) {
		t.Fatalf("Open schema 1 database: %v", err)
	}
	for v, want := range map[int]string{schemaVersion - 1: "older", schemaVersion + 1: "newer"} {
		setVersion(v)
		if _, err := Open(path, testKey(5)); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("Open schema %d database: %v, want an error saying it is %s", v, err, want)
		}
	}
	setVersion(schemaVersion)
	if s, err = Open(path, testKey(5)); err != nil {
		t.Fatal(err)
	}
	s.Close()
}
