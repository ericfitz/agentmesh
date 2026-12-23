package access

import "testing"

// The zero value of a session's state fails closed: an unset view is gone.
func TestSessionView_ZeroIsGone(t *testing.T) {
	if SessionGone != 0 {
		t.Fatalf("SessionGone = %d, want 0", SessionGone)
	}
	if (SessionView{}).state != SessionGone {
		t.Error("a zero SessionView is not gone")
	}
	if SessionLive == SessionGone || SessionLapsed == SessionGone || SessionLive == SessionLapsed {
		t.Error("the session states are not distinct")
	}
}
