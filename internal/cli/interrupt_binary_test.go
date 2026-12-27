//go:build unix

package cli_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// blockingStub is a provider that never answers. It reports the first
// request's arrival, so a test can send its signal while a provider call is
// known to be in flight rather than after a sleep, and it reports when the
// client has gone away — which, with the process still alive, is the request's
// context being cancelled.
type blockingStub struct {
	arrived      chan struct{}
	disconnected chan struct{}
	release      chan struct{}
	arrive, gone sync.Once
}

func newBlockingStub() *blockingStub {
	return &blockingStub{arrived: make(chan struct{}), disconnected: make(chan struct{}),
		release: make(chan struct{})}
}

func (b *blockingStub) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Drained first: net/http only starts watching for the client going
		// away once the request body has been consumed, so an unread body
		// leaves r.Context() live after the client has cancelled.
		_, _ = io.Copy(io.Discard, r.Body)
		b.arrive.Do(func() { close(b.arrived) })
		select {
		case <-r.Context().Done():
			b.gone.Do(func() { close(b.disconnected) })
		case <-b.release:
		}
	})
}

const (
	interruptParagraph = "A paragraph of ordinary prose that runs on past a single sentence so the " +
		"structure pass reads it as prose rather than as a heading; it says a thing about café."
	interruptSecondParagraph = "A second paragraph doing likewise, at enough length to clear the " +
		"floor and be measured on its own terms rather than skipped."
	interruptDraft = interruptParagraph + "\n\n" + interruptSecondParagraph + "\n"
)

// interruptibleRun is a rewrite of a fresh draft in root against a blocking
// provider, started, with a provider call in flight, and not yet signalled.
type interruptibleRun struct {
	cmd    *exec.Cmd
	stub   *blockingStub
	exited chan struct{}
	draft  string
}

// startInterruptible writes the draft, starts the binary, and returns once the
// provider has the request. stderr, when non-nil, replaces errOut as the
// process's stderr.
func startInterruptible(t *testing.T, binary, root, name, destination string, asJSON bool, stderr *os.File, stdout, errOut *bytes.Buffer) *interruptibleRun {
	t.Helper()
	draft := filepath.Join(root, name)
	write(t, draft, interruptDraft)
	revised := draft + ".revised"
	// Removed afterwards: a sibling draft with the same bytes left in the root
	// makes the next subtest's draft ineligible, and it then refuses before
	// ever calling the provider.
	t.Cleanup(func() { _ = os.Remove(draft); _ = os.Remove(revised) })
	// Without a target there is no provider call and the arrival handshake
	// never completes, so the test would fail for the wrong reason.
	requireDraftIsATarget(t, binary, root, draft)

	stub := newBlockingStub()
	server := httptest.NewServer(stub.handler())
	t.Cleanup(func() {
		close(stub.release)
		server.Close()
	})

	args := []string{"rewrite", draft, "--profile", "essays",
		"--provider", "ollama", "--model", "llama3",
		"--local-endpoint", server.URL, "--local-only"}
	if asJSON {
		args = append([]string{"--json"}, args...)
	}
	if destination == "--out" {
		args = append(args, "--out", revised)
	} else {
		args = append(args, "--in-place")
	}
	cmd := exec.Command(binary, args...)
	cmd.Dir = root
	cmd.Stdout = stdout
	if stderr != nil {
		cmd.Stderr = stderr
	} else {
		cmd.Stderr = errOut
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })

	select {
	case <-stub.arrived:
	case <-exited:
		t.Fatalf("the binary exited before calling the provider; stderr %q", errOut.String())
	case <-time.After(30 * time.Second):
		t.Fatalf("the provider was not called within 30s; stderr %q", errOut.String())
	}
	return &interruptibleRun{cmd: cmd, stub: stub, exited: exited, draft: draft}
}

// #149 slice 2. The shipped binary passed context.Background(), so SIGINT and
// SIGTERM took their default disposition and the process died wherever it
// was. Slice 1 made an interruption safe GIVEN a cancellable context; this is
// the binary supplying one.
//
// Scope: the signal arrives while the provider call is in flight, which is
// before the admission boundary, so nothing may be published. The tree check
// says nothing of the user's changed and no staging file exists — but nothing
// was ever staged in this window, so it does not exercise staging cleanup. The
// signal AFTER admission is cmd/hapax's publish_interrupt_test.go.
func TestTheBinaryStopsAtASignalBeforePublishing(t *testing.T) {
	binary := buildBinary(t)
	root := rewritableCorpus(t)

	for _, c := range []struct {
		sig         syscall.Signal
		destination string
		asJSON      bool
	}{
		{syscall.SIGINT, "--out", true},
		{syscall.SIGINT, "--in-place", true},
		{syscall.SIGTERM, "--out", true},
		{syscall.SIGTERM, "--in-place", true},
		// Rendered for a person: cancellation must not depend on the output form.
		{syscall.SIGINT, "--out", false},
	} {
		form := "json"
		if !c.asJSON {
			form = "human"
		}
		t.Run(c.sig.String()+"/"+c.destination+"/"+form, func(t *testing.T) {
			skipIfSIGINTIgnored(t, c.sig)
			name := strings.NewReplacer(" ", "-").Replace(c.sig.String()) +
				strings.TrimPrefix(c.destination, "-") + form + ".md"
			before := corpusTree(t, root)
			var stdout, stderr bytes.Buffer
			run := startInterruptible(t, binary, root, name, c.destination, c.asJSON, nil, &stdout, &stderr)
			// The draft is written after the snapshot. Adding it here makes the
			// tree check also say the draft itself is byte-identical.
			before[filepath.Base(run.draft)] = entry{Kind: "file", Body: interruptDraft, Perm: 0o644}

			if err := run.cmd.Process.Signal(c.sig); err != nil {
				t.Fatalf("signal: %v", err)
			}
			select {
			case <-run.exited:
			case <-time.After(20 * time.Second):
				t.Fatalf("still running 20s after %v; the in-flight provider call was "+
					"not cancelled", c.sig)
			}

			status := run.cmd.ProcessState.Sys().(syscall.WaitStatus)
			if status.Signaled() {
				t.Fatalf("the binary was killed by %v; it must turn the signal into "+
					"cancellation and exit on its own. stderr %q", status.Signal(), stderr.String())
			}
			if code := status.ExitStatus(); code != 3 {
				t.Errorf("exit %d, want 3 (interrupted); stderr %q", code, stderr.String())
			}
			if stdout.Len() != 0 {
				t.Errorf("an interrupted run wrote a result to stdout: %q", stdout.String())
			}
			low := strings.ToLower(stderr.String())
			if !strings.Contains(low, "interrupted") || !strings.Contains(low, "nothing was published") {
				t.Errorf("stderr = %q, want it to say the run was interrupted and nothing "+
					"was published", stderr.String())
			}
			requireTree(t, root, before)
		})
	}
}

// A shutdown that does not finish must still be ended by a later signal. The
// real binary is made to hang on its OWN shutdown, not on a test seam: its
// stderr is a pipe already filled to capacity, so the interruption diagnostic
// blocks.
//
// The first signal is known to have become cancellation when the provider sees
// its request's context end while the process is still running. A later signal
// is then resent until the process ends, because unregistering follows
// cancellation asynchronously; what is pinned is that the process ends BY that
// signal within the deadline, not that the very next one does it.
func TestTheBinaryEndsAtALaterSignalWhenShutdownHangs(t *testing.T) {
	binary := buildBinary(t)
	root := rewritableCorpus(t)
	for _, c := range []struct{ first, later syscall.Signal }{
		{syscall.SIGINT, syscall.SIGINT},
		{syscall.SIGTERM, syscall.SIGTERM},
		{syscall.SIGINT, syscall.SIGTERM},
	} {
		t.Run(c.first.String()+" then "+c.later.String(), func(t *testing.T) {
			skipIfSIGINTIgnored(t, c.first)
			skipIfSIGINTIgnored(t, c.later)
			stderr := fullPipe(t)
			var stdout, unused bytes.Buffer
			name := strings.NewReplacer(" ", "-").Replace(c.first.String()+c.later.String()) + ".md"
			run := startInterruptible(t, binary, root, name, "--out", true, stderr, &stdout, &unused)
			if err := run.cmd.Process.Signal(c.first); err != nil {
				t.Fatalf("signal: %v", err)
			}
			select {
			case <-run.stub.disconnected:
			case <-run.exited:
				t.Fatalf("the binary exited on the first signal (%v) although its stderr "+
					"cannot be written; it did not reach the shutdown this test hangs",
					run.cmd.ProcessState)
			case <-time.After(20 * time.Second):
				t.Fatal("the provider request was not cancelled within 20s of the first signal")
			}
			select {
			case <-run.exited:
				t.Fatalf("the binary exited (%v) with its stderr full; the test's hang did "+
					"not hold", run.cmd.ProcessState)
			default:
			}

			deadline := time.After(10 * time.Second)
			tick := time.NewTicker(20 * time.Millisecond)
			defer tick.Stop()
		wait:
			for {
				select {
				case <-run.exited:
					break wait
				case <-tick.C:
					_ = run.cmd.Process.Signal(c.later)
				case <-deadline:
					t.Fatalf("still running 10s into resending %v; a hung shutdown cannot be "+
						"ended", c.later)
				}
			}
			status := run.cmd.ProcessState.Sys().(syscall.WaitStatus)
			if !status.Signaled() || status.Signal() != c.later {
				t.Fatalf("ended %v (signalled %v by %v); want it ended by %v",
					run.cmd.ProcessState, status.Signaled(), status.Signal(), c.later)
			}
		})
	}
}

// skipIfSIGINTIgnored skips a case that needs SIGINT to cancel or end the
// binary when this test process inherited SIGINT ignored. The binary inherits
// it too and, by design, keeps ignoring it (cmd/hapax's interrupt_test.go), so
// in that environment the expectation is false rather than broken. SIGTERM
// cases still run.
func skipIfSIGINTIgnored(t *testing.T, sig syscall.Signal) {
	t.Helper()
	if sig == syscall.SIGINT && signal.Ignored(os.Interrupt) {
		t.Skip("this test process inherited SIGINT ignored, and so does the binary it starts")
	}
}

// fullPipe returns the write end of a pipe whose buffer is full, in blocking
// mode, so the next write to it blocks. The read end stays open for the test's
// lifetime, so the write blocks rather than failing with EPIPE.
func fullPipe(t *testing.T) *os.File {
	t.Helper()
	var fds [2]int
	if err := syscall.Pipe(fds[:]); err != nil {
		t.Fatalf("pipe: %v", err)
	}
	// Close-on-exec, so no other process this test starts inherits either end.
	// exec.Cmd's own dup onto fd 2 is not affected.
	syscall.CloseOnExec(fds[0])
	syscall.CloseOnExec(fds[1])
	if err := syscall.SetNonblock(fds[1], true); err != nil {
		t.Fatalf("nonblock: %v", err)
	}
	chunk := []byte{'x'}
	for {
		_, err := syscall.Write(fds[1], chunk)
		if err == syscall.EAGAIN {
			break
		}
		if err != nil {
			t.Fatalf("filling pipe: %v", err)
		}
	}
	if err := syscall.SetNonblock(fds[1], false); err != nil {
		t.Fatalf("block: %v", err)
	}
	reader := os.NewFile(uintptr(fds[0]), "full-pipe-read")
	writer := os.NewFile(uintptr(fds[1]), "full-pipe-write")
	t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
	return writer
}
