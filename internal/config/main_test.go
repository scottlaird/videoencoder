package config

import (
	"os"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	growthWait = 50 * time.Millisecond // Discover waits this long for files just written
	os.Exit(m.Run())
}
