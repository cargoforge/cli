//go:build !windows

package cli

import "os"

// enableVT: other terminals take escape codes as they are.
func enableVT(*os.File) bool { return true }
