package users

import "testing"

func TestPasswordCacheFollowsChangesAndDisable(t *testing.T) {
	s, ctx := testService(t)
	u := mustCreate(t, s, ctx, "alice", false)
	if _, ok, _ := s.CheckPassword(ctx, "alice", "test-password-123"); !ok {
		t.Fatal("first check failed")
	}
	if _, ok, _ := s.CheckPassword(ctx, "alice", "test-password-123"); !ok {
		t.Fatal("cached check failed")
	}
	if err := s.SetPassword(ctx, u.ID, "new-password-456"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.CheckPassword(ctx, "alice", "test-password-123"); ok {
		t.Fatal("old password still accepted after change")
	}
	if _, ok, _ := s.CheckPassword(ctx, "alice", "new-password-456"); !ok {
		t.Fatal("new password refused")
	}
	if err := s.Update(ctx, u.ID, u.DisplayName, u.Email, false, true, u.Quota); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.CheckPassword(ctx, "alice", "new-password-456"); ok {
		t.Fatal("disabled account accepted from cache")
	}
}
