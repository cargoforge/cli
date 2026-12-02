//go:build windows

package cli

import (
	"context"
	"os"
	"time"

	"golang.org/x/term"
)

// watchResize polls the console size: Windows has no SIGWINCH.
func watchResize(ctx context.Context, send func()) func() {
	go func() {
		lastW, lastH, _ := term.GetSize(int(os.Stdout.Fd()))
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				w, h, err := term.GetSize(int(os.Stdout.Fd()))
				if err == nil && (w != lastW || h != lastH) {
					lastW, lastH = w, h
					send()
				}
			}
		}
	}()
	return func() {}
}
