// Command hold is the process of the allocation pod: it blocks until the
// kubelet stops it with SIGTERM (or SIGINT) and exits 0. It has no flags, no
// listener, no file access and no Kubernetes client, so the allocation pod
// runs on the project image without carrying any of its other code paths. It
// is a separate binary, not a subcommand of the controller, because
// controller-restrictions-pods compares the pod's command exactly.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	hold(ctx, os.Stderr)
}

// hold writes one line, blocks until ctx ends, then writes one more line.
func hold(ctx context.Context, w io.Writer) {
	_, _ = fmt.Fprintln(w, "hold: holding until stopped")
	<-ctx.Done()
	_, _ = fmt.Fprintln(w, "hold: stopped")
}
