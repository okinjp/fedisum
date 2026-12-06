package mastodon

import (
	"context"
	"strings"
	"testing"
)

// Production clients (https) refuse non-public addresses, as the Misskey
// client does.
func TestGuardRefusesPrivate(t *testing.T) {
	_, err := New("127.0.0.1:9", "tok").VerifyCredentials(context.Background())
	if err == nil || !strings.Contains(err.Error(), "non-public") {
		t.Errorf("guarded: err = %v, want non-public refusal", err)
	}
}
