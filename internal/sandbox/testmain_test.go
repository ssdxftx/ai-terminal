package sandbox

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	_ = os.Setenv("AT_ALLOW_TMP_DATA", "1")
	os.Exit(m.Run())
}
