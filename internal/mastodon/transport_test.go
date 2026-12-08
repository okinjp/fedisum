package mastodon

import (
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/netguard"
)

// Clients use netguard's shared transport (leak audit 2026-12-08), and the
// guard stays on (TestGuardRefusesPrivate).
func TestClientsShareTransport(t *testing.T) {
	if New("a.example", "").HTTP.Transport != netguard.Transport(false) ||
		NewAllowPrivate("b.example", "", true).HTTP.Transport != netguard.Transport(true) {
		t.Fatal("clients do not use netguard's shared transport")
	}
}
