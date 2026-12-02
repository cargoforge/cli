//go:build !windows

package cli

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

// watchResize calls send whenever the terminal is resized (SIGWINCH).
func watchResize(ctx context.Context, send func()) func() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGWINCH)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-ch:
				send()
			}
		}
	}()
	return func() { signal.Stop(ch) }
}
