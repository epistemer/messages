package messagesschema

import "testing"

// The groups are checked end to end by internal/testapp, whose generated
// settings must satisfy the Config interfaces of messages, messages/smtp,
// messages/dir, messages/webpush, and messages/fcm.
func TestGroup(t *testing.T) {
	if Group() == nil {
		t.Fatal("Group returned nil")
	}
	if SMTP() == nil {
		t.Fatal("SMTP returned nil")
	}
	if Dir() == nil {
		t.Fatal("Dir returned nil")
	}
	if WebPush() == nil {
		t.Fatal("WebPush returned nil")
	}
	if FCM() == nil {
		t.Fatal("FCM returned nil")
	}
}
