//go:build !linux && !darwin

package guest

import (
	"os"
	"time"
)

// takeNow takes nothing here: a sandbox is Linux.
func takeNow(*os.File, int, time.Duration) []byte { return nil }
