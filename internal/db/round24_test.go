package db

import (
	"testing"
	"time"
)

func TestDeleteUserAtomicLastAdminFailureKeepsCredentials(t *testing.T) {
	s := openTest(t)
	u, err := s.CreateUser("admin", "hash", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSession("last-admin-session", u.ID, time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateKey(u.ID, "k", "prefix", "last-admin-key", 0); err != nil {
		t.Fatal(err)
	}
	ok, err := s.DeleteUserAtomic(u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("last administrator was deleted")
	}
	if _, err := s.GetUserByID(u.ID); err != nil {
		t.Fatalf("last admin account missing: %v", err)
	}
	if _, err := s.GetSession("last-admin-session"); err != nil {
		t.Fatalf("credential session was removed on failed delete: %v", err)
	}
	if _, err := s.GetKeyByHash("last-admin-key"); err != nil {
		t.Fatalf("api key was removed on failed delete: %v", err)
	}
}

func TestHasUserRuntimeResiduals(t *testing.T) {
	s := openTest(t)
	u, err := s.CreateUser("bob", "hash", "user")
	if err != nil {
		t.Fatal(err)
	}
	has, err := s.HasUserRuntimeResiduals(u.ID)
	if err != nil || has {
		t.Fatalf("fresh user residuals = %v, err=%v", has, err)
	}
	if err := s.SetSessionOwner("sess-1", u.ID); err != nil {
		t.Fatal(err)
	}
	has, err = s.HasUserRuntimeResiduals(u.ID)
	if err != nil || !has {
		t.Fatalf("session owner residual = %v, err=%v", has, err)
	}
	if err := s.DeleteSessionOwner("sess-1"); err != nil {
		t.Fatal(err)
	}
	has, err = s.HasUserRuntimeResiduals(u.ID)
	if err != nil || has {
		t.Fatalf("residual after cleanup = %v, err=%v", has, err)
	}
}
