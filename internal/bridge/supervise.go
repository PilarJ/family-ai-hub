package bridge

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/time/rate"
)

const (
	maxLine = 2 << 20 // one message of the program
	// The program's output is read no faster than this; a flood only fills its
	// own pipe.
	outputPerSecond = 4 << 20
	outputBurst     = 2 * maxLine
	logPerSecond    = 8 << 10
	logBurst        = 64 << 10
	stopGrace       = 3 * time.Second
	stableAfter     = time.Minute
)

// Run keeps the program running until ctx ends. Restarts back off so a broken
// program cannot spin.
func (b *Bridge) Run(ctx context.Context) {
	backoff := b.cfg.MinBackoff
	for ctx.Err() == nil {
		started := time.Now()
		err := b.runOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) >= stableAfter {
			backoff = b.cfg.MinBackoff
		}
		slog.Warn("app stopped, restarting", "err", err, "in", backoff.String())
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, b.cfg.MaxBackoff)
	}
}

func childEnv(env []string) []string {
	out := []string{}
	for _, v := range env {
		// The language is no secret and hubd started here speaks it too.
		if !strings.HasPrefix(v, "HUB_") || strings.HasPrefix(v, "HUB_LANG=") {
			out = append(out, v)
		}
	}
	return out
}

// runOnce starts the program and returns when it is gone or unusable.
func (b *Bridge) runOnce(ctx context.Context) error {
	cmd := exec.Command(b.cfg.Command[0], b.cfg.Command[1:]...)
	cmd.Env = childEnv(b.cfg.Env)
	// Its own process group, so helpers it starts die with it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stderr = b.stderr
	cmd.WaitDelay = stopGrace
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	// Not StdoutPipe: Wait must not close the reading end under the decoder.
	stdout, write, err := os.Pipe()
	if err != nil {
		return err
	}
	defer stdout.Close()
	cmd.Stdout = write
	err = cmd.Start()
	write.Close()
	if err != nil {
		return err
	}
	b.starts.Add(1)
	exited := make(chan error, 1)
	gone := make(chan struct{})
	go func() {
		exited <- cmd.Wait()
		close(gone)
	}()
	defer stop(cmd.Process.Pid, gone)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "family-ai-hub-bridge", Version: b.cfg.Version}, &mcp.ClientOptions{
		Capabilities: &mcp.ClientCapabilities{}, MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true},
	})
	handshake, done := context.WithTimeout(ctx, b.cfg.StartTimeout)
	defer done()
	// A program that exits during the handshake must not wait out the timeout.
	go func() {
		select {
		case <-gone:
			done()
		case <-handshake.Done():
		}
	}()
	cs, err := client.Connect(handshake, &mcp.IOTransport{
		Reader: jsonLines(ctx, stdout), Writer: stdin, MaxLineLength: maxLine,
	}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"}) // the handshake every stdio server knows
	if err != nil {
		return errors.New("handshake failed")
	}
	b.session.Store(cs)
	defer func() {
		b.session.Store(nil)
		// Closing waits for calls in flight, which end once the process is gone.
		go cs.Close()
	}()
	closed := make(chan error, 1)
	go func() { closed <- cs.Wait() }()
	ping := time.NewTicker(b.cfg.PingInterval)
	defer ping.Stop()
	alive := time.Now()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-exited:
			return err
		case <-closed:
			return errors.New("connection to the program broke")
		case <-ping.C:
			check, cancel := context.WithTimeout(ctx, b.cfg.PingTimeout)
			err := cs.Ping(check, nil)
			timedOut := check.Err() != nil
			cancel()
			// A single-threaded program may be busy with a call, but not for
			// longer than any call may take.
			switch {
			case err == nil || !timedOut:
				alive = time.Now()
			case len(b.slots) == 0 || time.Since(alive) > b.cfg.CallTimeout+b.cfg.PingTimeout:
				return errors.New("the program does not respond")
			}
		}
	}
}

// stop ends the process group, politely first.
func stop(pid int, gone <-chan struct{}) {
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	select {
	case <-gone:
	case <-time.After(stopGrace):
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	<-gone
}

// jsonLines passes on the lines that can be messages, so a start-up banner does
// not break the connection, and reads at a bounded speed.
func jsonLines(ctx context.Context, r io.Reader) io.ReadCloser {
	out, in := io.Pipe()
	limit := rate.NewLimiter(outputPerSecond, outputBurst)
	go func() {
		s := bufio.NewScanner(r)
		s.Buffer(make([]byte, 64<<10), maxLine)
		for s.Scan() {
			line := s.Bytes()
			if limit.WaitN(ctx, min(len(line)+1, outputBurst)) != nil {
				break
			}
			if trimmed := bytes.TrimSpace(line); len(trimmed) == 0 || trimmed[0] != '{' {
				continue
			}
			if _, err := in.Write(append(line, '\n')); err != nil {
				return
			}
		}
		err := s.Err()
		if err == nil {
			err = io.EOF
		}
		in.CloseWithError(err)
	}()
	return out
}

type limited struct {
	w     io.Writer
	limit *rate.Limiter
}

func limitedWriter(w io.Writer) io.Writer {
	return &limited{w: w, limit: rate.NewLimiter(logPerSecond, logBurst)}
}

// Write drops what exceeds the rate and always reports success, so the program
// is never blocked by its own logging.
func (l *limited) Write(p []byte) (int, error) {
	if l.limit.AllowN(time.Now(), len(p)) {
		_, _ = l.w.Write(p)
	}
	return len(p), nil
}
