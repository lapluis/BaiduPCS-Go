package rc

import (
	"os"
	"testing"

	"github.com/qjfoidnh/BaiduPCS-Go/internal/pcsconfig"
)

func TestMain(m *testing.M) {
	// Remotes without an explicit ConfigDir store checkpoints under the
	// default config directory. Keep fixture records out of the user's profile.
	dir, err := os.MkdirTemp("", "pcs-rc-test-")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(dir)
	pcsconfig.SetConfigDir(dir)
	m.Run()
}
