package lsppool

import (
	"os"
	"testing"

	"github.com/plumbkit/plumb/internal/testkit"
)

// TestMain keeps the user's own data directory out of these tests.
func TestMain(m *testing.M) { os.Exit(testkit.RunIsolated(m)) }
