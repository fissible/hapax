//go:build unix

package main

// #149 slice 2. The binary turns its first SIGINT or SIGTERM into cancellation of
// the context cli.Run is given, and stops listening once it has, so a later
// signal still ends a shutdown that is not finishing.
//
// Contract, as these tests pin it:
//   - run(args, invoke) is the binary's whole lifecycle. It builds the real
//     dependencies, calls invoke with a context and those dependencies, and
//     returns invoke's code. main is os.Exit(run(os.Args[1:], cli.Run)).
//   - The first SIGINT or SIGTERM cancels that context and does not end the
//     process; run still waits for invoke to return.
//   - After that first signal the handler is unregistered, so a LATER signal
//     takes the default disposition. "Later", not "the second": unregistering
//     follows the cancellation asynchronously, so a signal sent in between may
//     be absorbed. What is pinned is that resending ends the process within the
//     deadline.
//   - When run returns normally the handler is unregistered too, before run
//     returns, so the process does not rely on a defer that os.Exit skips.
//   - A SIGINT the process inherited as ignored stays ignored, the way Go
//     itself treats one (os/signal: "If the program is started with SIGHUP or
//     SIGINT ignored ... they will remain ignored"). signal.Notify would
//     re-enable it, and a job started with `&` from a non-interactive shell
//     inherits SIGINT ignored.
//
// These run in a child process — this test binary re-executed — because a
// signal that takes its default disposition would end the test run itself.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/fissible/hapax/internal/cli"
	"github.com/fissible/hapax/internal/workflow"
)

const (
	childEnv     = "HAPAX_INTERRUPT_CHILD"
	childArgsEnv = "HAPAX_INTERRUPT_ARGS"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv(childEnv); mode != "" {
		os.Exit(interruptChild(mode))
	}
	os.Exit(m.Run())
}

// interruptChild is the re-executed process. Every mode goes through run. That
// main is nothing but os.Exit(run(os.Args[1:], cli.Run)) is a separate,
// structural check (TestMainIsOnlyRun), because a main that wrapped cli.Run
// before handing it to run would pass everything here.
func interruptChild(mode string) int {
	if mode == "publish" {
		return publishChild()
	}
	code := run(nil, func(ctx context.Context, _ []string, _ cli.Deps) int {
		// No signal has been sent yet, so a context already done was cancelled
		// by something other than a signal.
		if err := ctx.Err(); err != nil {
			fmt.Printf("done before any signal: %v\n", err)
			return 9
		}
		if mode == "ignored" {
			fmt.Printf("sigint ignored: %v\n", signal.Ignored(os.Interrupt))
		}
		fmt.Println("ready")
		if mode == "returned" {
			return 0
		}
		select {
		case <-ctx.Done():
		case <-time.After(30 * time.Second):
			fmt.Println("never cancelled")
			return 7
		}
		fmt.Printf("cancelled: %v\n", ctx.Err())
		if mode == "linger" {
			// A shutdown that does not finish. Only a later signal ends it.
			time.Sleep(time.Hour)
			return 6
		}
		return 0
	})
	if mode == "returned" {
		// run has returned normally. Nothing is listening any more, so the
		// parent's one signal must end this process.
		fmt.Println("returned")
		time.Sleep(time.Hour)
		return 8
	}
	return code
}

type child struct {
	cmd   *exec.Cmd
	lines chan string
}

func readLines(r io.Reader) chan string {
	lines := make(chan string, 16)
	go func() {
		reader := bufio.NewReader(r)
		for {
			line, err := reader.ReadString('\n')
			if line != "" {
				lines <- strings.TrimRight(line, "\n")
			}
			if err != nil {
				close(lines)
				return
			}
		}
	}()
	return lines
}

// startChild re-executes this test binary in mode. With viaShell, it is started
// through `sh -c 'trap "" INT; exec ...'`, so it inherits SIGINT ignored.
func startChild(t *testing.T, mode string, viaShell bool) *child {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if viaShell {
		cmd = exec.Command("/bin/sh", "-c", `trap "" INT; exec "$0" -test.run='^$'`, os.Args[0])
	}
	cmd.Env = append(os.Environ(), childEnv+"="+mode)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return &child{cmd: cmd, lines: readLines(stdout)}
}

func expectLine(t *testing.T, lines chan string, want string) {
	t.Helper()
	select {
	case got, ok := <-lines:
		if !ok {
			t.Fatalf("child exited before reporting %q", want)
		}
		if got != want {
			t.Fatalf("child reported %q, want %q", got, want)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("child did not report %q within 30s", want)
	}
}

// waitExit returns the child's exit status, or fails if it is still running at
// the deadline. resend, when non-zero, is sent every 20ms until the child exits.
func waitExit(t *testing.T, cmd *exec.Cmd, resend syscall.Signal) syscall.WaitStatus {
	t.Helper()
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	deadline := time.After(10 * time.Second)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return cmd.ProcessState.Sys().(syscall.WaitStatus)
		case <-tick.C:
			if resend != 0 {
				_ = cmd.Process.Signal(resend)
			}
		case <-deadline:
			t.Fatalf("child still running 10s after the signal")
		}
	}
}

// requireDefaultSIGINT skips a case that needs SIGINT to cancel or to end a
// child, when this process — and so every child — inherited SIGINT ignored. In
// that environment the policy above makes the expectation false, not broken.
func requireDefaultSIGINT(t *testing.T, sig syscall.Signal) {
	t.Helper()
	if sig == syscall.SIGINT && signal.Ignored(os.Interrupt) {
		t.Skip("this test process inherited SIGINT ignored; its children cannot be ended by it")
	}
}

var interrupts = []syscall.Signal{syscall.SIGINT, syscall.SIGTERM}

func TestTheFirstSignalCancelsTheContextAndRunWaitsForInvoke(t *testing.T) {
	for _, sig := range interrupts {
		t.Run(sig.String(), func(t *testing.T) {
			requireDefaultSIGINT(t, sig)
			c := startChild(t, "cancel", false)
			expectLine(t, c.lines, "ready")
			if err := c.cmd.Process.Signal(sig); err != nil {
				t.Fatalf("signal: %v", err)
			}
			expectLine(t, c.lines, "cancelled: "+context.Canceled.Error())
			status := waitExit(t, c.cmd, 0)
			// Exit 0 is invoke's own return, passed through run, after it
			// observed the cancellation.
			if status.Signaled() || status.ExitStatus() != 0 {
				t.Fatalf("child ended %v (signalled %v, exit %d); the first signal must "+
					"only cancel", status, status.Signaled(), status.ExitStatus())
			}
		})
	}
}

func TestALaterSignalEndsAShutdownThatDoesNotFinish(t *testing.T) {
	for _, first := range interrupts {
		for _, later := range interrupts {
			t.Run(first.String()+" then "+later.String(), func(t *testing.T) {
				requireDefaultSIGINT(t, first)
				requireDefaultSIGINT(t, later)
				c := startChild(t, "linger", false)
				expectLine(t, c.lines, "ready")
				if err := c.cmd.Process.Signal(first); err != nil {
					t.Fatalf("signal: %v", err)
				}
				// The first is observed as cancellation BEFORE any later one is
				// sent, so a later one cannot be what cancelled.
				expectLine(t, c.lines, "cancelled: "+context.Canceled.Error())
				status := waitExit(t, c.cmd, later)
				if !status.Signaled() || status.Signal() != later {
					t.Fatalf("child ended %v (signalled %v by %v); a later %v must end "+
						"it by that signal", status, status.Signaled(), status.Signal(), later)
				}
			})
		}
	}
}

func TestRunUnregistersBeforeReturning(t *testing.T) {
	for _, sig := range interrupts {
		t.Run(sig.String(), func(t *testing.T) {
			requireDefaultSIGINT(t, sig)
			c := startChild(t, "returned", false)
			expectLine(t, c.lines, "ready")
			expectLine(t, c.lines, "returned")
			// ONE signal, not resent: run had returned before "returned" was
			// printed, so a handler still registered would absorb it.
			if err := c.cmd.Process.Signal(sig); err != nil {
				t.Fatalf("signal: %v", err)
			}
			status := waitExit(t, c.cmd, 0)
			if !status.Signaled() || status.Signal() != sig {
				t.Fatalf("child ended %v (signalled %v by %v); after run returns a %v "+
					"must take the default disposition", status, status.Signaled(), status.Signal(), sig)
			}
		})
	}
}

func TestAnInheritedIgnoredSIGINTStaysIgnored(t *testing.T) {
	c := startChild(t, "ignored", true)
	// Measured, not assumed: with Notify(os.Interrupt) this reads false even
	// when the process started with SIGINT ignored.
	expectLine(t, c.lines, "sigint ignored: true")
	expectLine(t, c.lines, "ready")
	// SIGTERM is still handled.
	if err := c.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal: %v", err)
	}
	expectLine(t, c.lines, "cancelled: "+context.Canceled.Error())
	if status := waitExit(t, c.cmd, 0); status.Signaled() || status.ExitStatus() != 0 {
		t.Fatalf("child ended %v; SIGTERM must still only cancel", status)
	}
}

// pausingRecorder holds the evidence write open across a signal. It is the
// only point in the real binary's composition where a signal can be made to
// land AFTER publication was admitted: the publisher has already written the
// destination by the time RecordPublication is called.
type pausingRecorder struct {
	workflow.Service
	root    context.Context
	report  io.Writer
	release *bufio.Reader
}

func (p *pausingRecorder) RecordPublication(ctx context.Context, publication workflow.Publication) error {
	fmt.Fprintln(p.report, "recording")
	select {
	case <-p.root.Done():
		fmt.Fprintln(p.report, "cancelled")
	case <-time.After(30 * time.Second):
		fmt.Fprintln(p.report, "never cancelled")
	}
	if _, err := p.release.ReadString('\n'); err != nil {
		fmt.Fprintf(p.report, "release failed: %v\n", err)
	}
	err := p.Service.RecordPublication(ctx, publication)
	fmt.Fprintf(p.report, "recorded: %v\n", err)
	return err
}

// publishChild runs a real rewrite through run, with the real service and
// publisher, decorating only the evidence write. fd 3 carries its reports and
// fd 4 the parent's release, so stdout and stderr stay the CLI's own.
func publishChild() int {
	var args []string
	if err := json.Unmarshal([]byte(os.Getenv(childArgsEnv)), &args); err != nil {
		fmt.Fprintf(os.Stderr, "child args: %v\n", err)
		return 10
	}
	report := os.NewFile(3, "report")
	release := bufio.NewReader(os.NewFile(4, "release"))
	return run(args, func(ctx context.Context, args []string, deps cli.Deps) int {
		deps.Service = &pausingRecorder{Service: deps.Service, root: ctx, report: report, release: release}
		return cli.Run(ctx, args, deps)
	})
}

// main must be exactly os.Exit(run(os.Args[1:], cli.Run)). Everything above
// exercises run; this is what makes that the binary's lifecycle. A structural
// check: main has one statement, and that statement is this expression as
// types.ExprString renders it, which ignores layout and comments — so how
// gofmt breaks the line does not matter, and anything other than this call does.
func TestMainIsOnlyRun(t *testing.T) {
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	var body []ast.Stmt
	found := 0
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "main" {
			body = fn.Body.List
			found++
		}
	}
	if found != 1 {
		t.Fatalf("main.go declares main %d times, want 1", found)
	}
	const want = "os.Exit(run(os.Args[1:], cli.Run))"
	if len(body) != 1 {
		t.Fatalf("main has %d statements, want exactly one: %s", len(body), want)
	}
	stmt, ok := body[0].(*ast.ExprStmt)
	if !ok {
		t.Fatalf("main's statement is a %T, want the expression %s", body[0], want)
	}
	if got := types.ExprString(stmt.X); got != want {
		t.Fatalf("main is %q, want exactly %q", got, want)
	}
}
