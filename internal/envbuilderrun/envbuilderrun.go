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
// the registry, and what follows (lifecycle scripts, the init script) is not
// part of the image and runs in every worker. So once envbuilder reports the
// push, the step has succeeded, whatever envbuilder does next: Run gives it a
// grace period to exit, kills it if it does not, and reports success either
// way.
package envbuilderrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"sync"
	"syscall"
	"time"
)

// Command is the agentloop subcommand that runs the step:
// `agentloop envbuilder-build -- ENVBUILDER [ARGS...]`.
const Command = "envbuilder-build"

// DefaultGrace is how long envbuilder may keep running after the push before
// Run kills it.
const DefaultGrace = 2 * time.Minute

// waitDelay bounds how long Run waits for the output pipes after the child
// exited: a background process the build left behind may hold them open.
const waitDelay = 10 * time.Second

// envbuilder's push stage, in v1.3.0's log format:
//
//	#2: 🏗️ Pushing image...
//	#2: Pushing image to registry.example/repo
//	#2: Pushed registry.example/repo@sha256:…
//	#2: 🏗️ Pushed image! [5.19s]
//
// The stage-end line is logged only after the push succeeded. Dockerfile RUN
// output shares the "#N: " prefix (in the build stage), so the marker counts
// only as the end of a push stage that started earlier.
var (
	pushStartRE = regexp.MustCompile(`^#(\d+): \S+ Pushing image\.\.\.$`)
	pushDoneRE  = regexp.MustCompile(`^#(\d+): \S+ Pushed image! \[`)
)

// Options configure Run. Zero values take the defaults.
type Options struct {
	Stdout, Stderr io.Writer
	Grace          time.Duration
}

// Run starts argv, copies its output to opts.Stdout/opts.Stderr, and returns
// the exit code the step should end with: 0 once envbuilder reported a
// successful push (it is killed if it does not exit within the grace
// period), the child's own exit code otherwise. Cancelling ctx sends the
// child SIGTERM.
func Run(ctx context.Context, argv []string, opts Options) (int, error) {
	if len(argv) == 0 {
		return 2, errors.New("envbuilderrun: no command")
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
	pushed := make(chan struct{})
	watch := &pushWatch{done: pushed}
	cmd := exec.Command(argv[0], argv[1:]...) //nolint:gosec // argv is the prebuild Pod's own command
	cmd.Stdout = &lineWriter{w: opts.Stdout, seen: watch.line}
	cmd.Stderr = &lineWriter{w: opts.Stderr, seen: watch.line}
	cmd.WaitDelay = waitDelay
	if err := cmd.Start(); err != nil {
		return 2, fmt.Errorf("envbuilderrun: start %s: %w", argv[0], err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	var grace <-chan time.Time
	done := ctx.Done()
	for {
		select {
		case err := <-exited:
			if watch.pushed() {
				return 0, nil
			}
			var exit *exec.ExitError
			switch {
			case err == nil:
				return 0, nil
			case errors.As(err, &exit) && exit.ExitCode() > 0:
				return exit.ExitCode(), nil
			case errors.Is(err, exec.ErrWaitDelay):
				// Exited 0, but something it started kept the output open.
				return 0, nil
			default:
				return 1, fmt.Errorf("envbuilderrun: %s: %w", argv[0], err)
			}
		case <-pushed:
			pushed = nil
			grace = time.After(opts.Grace)
		case <-grace:
			_, _ = fmt.Fprintf(opts.Stderr, "envbuilderrun: image pushed, but %s did not exit within %s; killing it and reporting success\n", argv[0], opts.Grace)
			_ = cmd.Process.Kill()
			<-exited
			return 0, nil
		case <-done:
			done = nil
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
	}
}

// pushWatch follows envbuilder's output for the end of a successful push.
type pushWatch struct {
	mu    sync.Mutex
	stage string // stage number of the "Pushing image..." line, once seen
	ok    bool
	done  chan struct{}
}

func (p *pushWatch) line(line []byte) {
	line = bytes.TrimRight(line, "\r\n")
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ok {
		return
	}
	if m := pushStartRE.FindSubmatch(line); m != nil {
		p.stage = string(m[1])
		return
	}
	if m := pushDoneRE.FindSubmatch(line); m != nil && p.stage != "" && string(m[1]) == p.stage {
		p.ok = true
		close(p.done)
	}
}

func (p *pushWatch) pushed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ok
}

// lineWriter passes everything through to w and hands each complete line to
// seen. A line longer than maxLine is passed through but not inspected.
type lineWriter struct {
	w    io.Writer
	seen func([]byte)
	buf  []byte
	long bool // the current line overflowed maxLine
}

const maxLine = 64 << 10

func (l *lineWriter) Write(p []byte) (int, error) {
	n, err := l.w.Write(p)
	rest := p
	for len(rest) > 0 {
		i := bytes.IndexByte(rest, '\n')
		if i < 0 {
			l.add(rest)
			break
		}
		l.add(rest[:i+1])
		if !l.long {
			l.seen(l.buf)
		}
		l.buf, l.long = l.buf[:0], false
		rest = rest[i+1:]
	}
	return n, err
}

func (l *lineWriter) add(b []byte) {
	if l.long {
		return
	}
	if len(l.buf)+len(b) > maxLine {
		l.buf, l.long = l.buf[:0], true
		return
	}
	l.buf = append(l.buf, b...)
}
