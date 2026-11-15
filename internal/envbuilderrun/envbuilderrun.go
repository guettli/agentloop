// Package envbuilderrun runs the build step of a devcontainer prebuild:
// envbuilder with ENVBUILDER_PUSH_IMAGE, supervised so that a hang after a
// successful push does not wedge the prebuild Job.
//
// envbuilder 1.3.0 can hang for good after it pushed the image: when it
// switches to the devcontainer's remote user, syscall.Setgid's all-threads
// syscall (runtime.doAllThreadsSyscall) spins, waiting on threads that never
// apply the change. The main thread has the new gid, every other thread still
// the old one, and nothing ever completes. Seen with PUSH_IMAGE only; the
// worker path (no push) passes the same Setgid fine.
//
// The prebuild needs nothing envbuilder does after the push: the image is in
// the registry, and the lifecycle scripts it would still run are not part of
// the image (each worker runs them). So once envbuilder reports the push, Run
// gives it a grace period to exit on its own and then kills it and reports
// success.
package envbuilderrun

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// PushedMarker is the stage line envbuilder logs once the image push
// succeeded ("🏗️ Pushed image! [5.19s]"). A failed push logs "Failed to push
// image!" or an error instead, so the marker only ever means success.
const PushedMarker = "Pushed image!"

// DefaultGrace is how long envbuilder may keep running after the push before
// Run kills it.
const DefaultGrace = 2 * time.Minute

// Options configure Run. Zero values take the defaults.
type Options struct {
	Stdout, Stderr io.Writer
	Grace          time.Duration
}

// Run starts argv, copies its output to opts.Stdout/opts.Stderr, and returns
// nil when it exits 0, or when it reported a successful push and then did not
// exit within the grace period (it is killed). Otherwise it returns an error
// carrying the exit status. Cancelling ctx sends the child SIGTERM.
func Run(ctx context.Context, argv []string, opts Options) error {
	if len(argv) == 0 {
		return errors.New("envbuilderrun: no command")
	}
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}
	if opts.Grace <= 0 {
		opts.Grace = DefaultGrace
	}
	cmd := exec.Command(argv[0], argv[1:]...) //nolint:gosec // argv is the prebuild Pod's own command
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("envbuilderrun: start %s: %w", argv[0], err)
	}

	pushed := make(chan struct{})
	var once sync.Once
	var copies sync.WaitGroup
	for _, s := range []struct {
		r io.Reader
		w io.Writer
	}{{stdout, opts.Stdout}, {stderr, opts.Stderr}} {
		copies.Add(1)
		go func() {
			defer copies.Done()
			scanLines(s.r, s.w, func(line string) {
				if strings.Contains(line, PushedMarker) {
					once.Do(func() { close(pushed) })
				}
			})
		}()
	}
	exited := make(chan error, 1)
	go func() {
		// Wait closes the pipes, so all output has to be read first.
		copies.Wait()
		exited <- cmd.Wait()
	}()

	var grace <-chan time.Time
	for {
		select {
		case err := <-exited:
			if err != nil {
				return fmt.Errorf("envbuilderrun: %s: %w", argv[0], err)
			}
			return nil
		case <-pushed:
			pushed = nil
			grace = time.After(opts.Grace)
		case <-grace:
			_, _ = fmt.Fprintf(opts.Stderr, "envbuilderrun: image pushed, but %s did not exit within %s; killing it and reporting success\n", argv[0], opts.Grace)
			_ = cmd.Process.Kill()
			// The killed process's pipes may stay open in grandchildren; do
			// not wait for the copies.
			return nil
		case <-ctx.Done():
			_ = cmd.Process.Signal(syscall.SIGTERM)
			ctx = context.Background()
		}
	}
}

// scanLines copies r to w line by line, calling seen for each line.
func scanLines(r io.Reader, w io.Writer, seen func(string)) {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := br.ReadString('\n')
		if line != "" {
			_, _ = io.WriteString(w, line)
			seen(line)
		}
		if err != nil {
			return
		}
	}
}
