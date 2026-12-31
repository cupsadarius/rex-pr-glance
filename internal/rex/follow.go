package rex

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

//go:embed follow.lua
var followScript string

const (
	firstDelay = time.Second
	maxDelay   = time.Minute
)

// Follow keeps the state for Resolve current until ctx ends. Only a run longer
// than maxDelay resets the delay, so a stream that fails early cannot loop fast.
func (r *Resolver) Follow(ctx context.Context) {
	for delay := firstDelay; ; delay = min(2*delay, maxDelay) {
		start, live := time.Now(), false
		err := r.stream(ctx, func(line []byte) { live = r.update(line) || live })
		if time.Since(start) > maxDelay {
			delay = firstDelay
		}
		if !live || delay == maxDelay {
			r.fail(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

// run gives each line that script prints to emit, until the script or ctx ends.
// It always returns the reason.
func run(ctx context.Context, script, self string, emit func([]byte)) error {
	// Without autostart, a pane never brings back a server the user stopped.
	cmd := exec.CommandContext(ctx, "rex", "do", "--autostart=false", "--fail-fast", "-s", self, "-b", self, "-")
	// Rex lists a killed client for 60 s more; an interrupted one says goodbye.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = time.Second
	cmd.Stdin = strings.NewReader(script)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	for lines := bufio.NewReader(out); ; {
		b, err := lines.ReadBytes('\n')
		if err != nil {
			break
		}
		emit(b)
	}
	if err = cmd.Wait(); err == nil {
		err = errors.New("ended")
	}
	// rex do also prints a note that it listens; the reason follows "Error: ".
	reason := stderr.String()
	if _, after, ok := strings.Cut(reason, "Error: "); ok {
		reason = after
	}
	return fmt.Errorf("rex do: %w: %s", err, strings.TrimSpace(reason))
}
