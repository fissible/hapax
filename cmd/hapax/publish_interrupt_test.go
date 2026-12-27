//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/fissible/hapax/internal/eval/evaltest"
	"github.com/fissible/hapax/internal/store"
)

// The paragraph and the reply are internal/cli's rewrite smoke's, where the
// reply is measured against the real scorer as an improvement. Here that is
// not re-measured: if the reply were refused, nothing would be published,
// RecordPublication would never be called, and the "recording" handshake below
// fails the test by name. The handshake is the existence check.
const (
	targetParagraph = "A paragraph of ordinary prose that runs on past a single sentence so the " +
		"structure pass reads it as prose rather than as a heading; it says a thing about café."
	acceptedReply = "A paragraph of ordinary prose runs on past a single sentence. The structure " +
		"pass reads it as prose rather than as a heading, and it says a thing about café."
)

// A signal that arrives AFTER publication was admitted must not abandon the
// publication or its evidence. Slice 1 pinned this at cli.Run with a cancelled
// context; this is the composition root under a real signal, with the real
// publisher, the real store, and run's own signal handling.
//
// What it establishes: the signal lands while RecordPublication is in progress
// (the destination already written), run neither exits nor is killed, the
// evidence write completes against the real store, the exit is 3, and stderr
// says the destination was published and its evidence recorded. What it does
// not: staging cleanup DURING an interrupted publisher call — the publisher
// takes no context and has returned before this pause point.
func TestASignalAfterAdmissionStillRecordsTheEvidence(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "hapax")
	if out, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("building cmd/hapax: %v\n%s", err, out)
	}
	for _, c := range []struct {
		sig         syscall.Signal
		destination string
	}{
		{syscall.SIGINT, "--out"},
		{syscall.SIGINT, "--in-place"},
		{syscall.SIGTERM, "--out"},
	} {
		t.Run(c.sig.String()+"/"+c.destination, func(t *testing.T) {
			requireDefaultSIGINT(t, c.sig)
			// A fresh corpus and store each time. PublishedParagraphs counts
			// DISTINCT paragraph hashes, and every subtest publishes the same
			// accepted paragraph, so on a shared store a correct second run
			// cannot raise the count.
			root := rewritableCorpus(t, binary)
			draft := filepath.Join(root, "draft.md")
			body := targetParagraph + "\n"
			write(t, draft, body)
			revised := draft + ".revised"
			published := revised
			args := []string{"--json", "rewrite", draft, "--profile", "essays",
				"--provider", "ollama", "--model", "llama3", "--local-only"}
			if c.destination == "--out" {
				args = append(args, "--out", revised)
			} else {
				args = append(args, "--in-place")
				published = draft
			}

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				encoded, _ := json.Marshal(acceptedReply)
				_, _ = w.Write([]byte(`{"response":` + string(encoded) + `,"done":true}`))
			}))
			t.Cleanup(server.Close)
			args = append(args, "--local-endpoint", server.URL)

			before := publishedCount(t, root)

			reportR, reportW, err := os.Pipe()
			if err != nil {
				t.Fatalf("pipe: %v", err)
			}
			releaseR, releaseW, err := os.Pipe()
			if err != nil {
				t.Fatalf("pipe: %v", err)
			}
			encodedArgs, _ := json.Marshal(args)
			cmd := exec.Command(os.Args[0], "-test.run=^$")
			cmd.Dir = root
			cmd.Env = append(os.Environ(), childEnv+"=publish", childArgsEnv+"="+string(encodedArgs))
			cmd.ExtraFiles = []*os.File{reportW, releaseR}
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Start(); err != nil {
				t.Fatalf("start: %v", err)
			}
			_ = reportW.Close()
			_ = releaseR.Close()
			t.Cleanup(func() { _ = reportR.Close(); _ = releaseW.Close() })
			exited := make(chan struct{})
			go func() { _ = cmd.Wait(); close(exited) }()
			t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })
			lines := readLines(reportR)

			expectReport := func(want string) {
				t.Helper()
				select {
				case got, ok := <-lines:
					if !ok {
						t.Fatalf("child exited before reporting %q; stderr %q", want, stderr.String())
					}
					if got != want {
						t.Fatalf("child reported %q, want %q; stderr %q", got, want, stderr.String())
					}
				case <-time.After(60 * time.Second):
					t.Fatalf("child did not report %q within 60s; stderr %q", want, stderr.String())
				}
			}

			expectReport("recording")
			if err := cmd.Process.Signal(c.sig); err != nil {
				t.Fatalf("signal: %v", err)
			}
			expectReport("cancelled")
			// The recorder is held unreleased for a while before anything else:
			// the child is blocked on the release, so exiting inside this window
			// means run gave up on invoke after cancellation. A bounded window,
			// so it establishes "run does not abandon invoke within 2s", and a
			// run that abandoned it only after a longer grace period would pass.
			select {
			case <-exited:
				t.Fatalf("the process exited while publication evidence was still being "+
					"recorded; stderr %q", stderr.String())
			case <-time.After(2 * time.Second):
			}
			if _, err := releaseW.Write([]byte("release\n")); err != nil {
				t.Fatalf("release: %v", err)
			}
			expectReport("recorded: <nil>")
			select {
			case <-exited:
			case <-time.After(20 * time.Second):
				t.Fatalf("still running 20s after the evidence was recorded")
			}

			status := cmd.ProcessState.Sys().(syscall.WaitStatus)
			if status.Signaled() {
				t.Fatalf("killed by %v; stderr %q", status.Signal(), stderr.String())
			}
			if code := status.ExitStatus(); code != 3 {
				t.Errorf("exit %d, want 3 (interrupted); stderr %q", code, stderr.String())
			}
			if stdout.Len() != 0 {
				t.Errorf("an interrupted run wrote a result to stdout: %q", stdout.String())
			}
			low := strings.ToLower(stderr.String())
			for _, want := range []string{"interrupted", "published", "recorded", strings.ToLower(published)} {
				if !strings.Contains(low, want) {
					t.Errorf("stderr = %q, want it to contain %q", stderr.String(), want)
				}
			}
			for _, denial := range []string{"nothing was published", "not recorded", "could not record", "unchanged"} {
				if strings.Contains(low, denial) {
					t.Errorf("stderr = %q contains %q; the destination was published and its "+
						"evidence recorded", stderr.String(), denial)
				}
			}

			written, err := os.ReadFile(published)
			if err != nil {
				t.Fatalf("read %s: %v", published, err)
			}
			// The exact bytes, not a fragment: a publisher that wrote part of
			// the document while the evidence described all of it would pass a
			// substring check. The one paragraph is replaced by the reply; the
			// loop's later attempts get the same reply back for the accepted
			// text, which is no improvement on itself, so nothing else changes.
			if want := acceptedReply + "\n"; string(written) != want {
				t.Errorf("%s = %q, want exactly %q", published, written, want)
			}
			if c.destination == "--out" {
				if got, _ := os.ReadFile(draft); string(got) != body {
					t.Errorf("--out modified the draft")
				}
			}
			if after := publishedCount(t, root); after <= before {
				t.Errorf("published paragraphs in the store: %d before, %d after; the evidence "+
					"was not written", before, after)
			}
			requireNoStaging(t, root)
		})
	}
}

// requireNoStaging fails if a publisher staging file is left beside the
// destination.
func requireNoStaging(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".hapax-") {
			t.Errorf("staging file %s left in %s", e.Name(), dir)
		}
	}
}

func publishedCount(t *testing.T, root string) int {
	t.Helper()
	opened, err := store.Open(filepath.Join(root, ".hapax", "hapax.sqlite3"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer opened.Close()
	published, err := opened.PublishedParagraphs(context.Background())
	if err != nil {
		t.Fatalf("PublishedParagraphs: %v", err)
	}
	return len(published)
}

// The corpus below is internal/cli's rewritableCorpus, repeated because test
// helpers cannot cross packages. It is indexed by the real binary.
var rewriteShapes = []string{
	"The %d question here is a short one, and it is put plainly, without much in the way of hedging or apparatus.\n\n",
	"When the matter came up again in the %d meeting, which it did rather sooner than anyone had planned for, the argument that followed was long, circuitous, hedged about with qualifications, and in the end not especially conclusive about anything at all.\n\n",
	"Consider %d. Consider it again. The point is small. The point is repeated. Short sentences carry it.\n\n",
	"I had thought, before the %d revision, that the whole business would resolve itself; it did not, and the reasons why it did not are worth setting down at some length, because they recur.\n\n",
	"Numbers, commas, clauses, and a certain fondness for the list: these are the marks of the %d paragraph, and they are marks that a reader learns to recognise quickly enough.\n\n",
	"It is enough to say that the %d case failed, and that nobody involved was much surprised by it.\n\n",
	"Every so often a paragraph arrives that wants to be much longer than its neighbours, and this is one of them; it accumulates clauses, it doubles back on itself, it qualifies what it has just said, and it declines to stop until the reader has entirely lost the thread of the original claim about %d.\n\n",
	"Plain prose for %d, of moderate length, with one comma, and nothing else remarkable about it whatsoever.\n\n",
}

func rewritableCorpus(t *testing.T, binary string) string {
	t.Helper()
	root := t.TempDir()
	for i := 0; i < 60; i++ {
		body := ""
		for p := 0; p < 10; p++ {
			body += fmt.Sprintf(rewriteShapes[(i+p)%len(rewriteShapes)], i*100+p)
		}
		write(t, filepath.Join(root, fmt.Sprintf("doc%03d.md", i)), body)
	}
	index := exec.Command(binary, "--json", "index", "--profile", "essays", root)
	index.Dir = root
	if out, err := index.CombinedOutput(); err != nil {
		t.Fatalf("index: %v\n%s", err, out)
	}

	opened, err := store.Open(filepath.Join(root, ".hapax", "hapax.sqlite3"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer opened.Close()
	bundle, err := opened.LoadProfileBundle(context.Background(), "essays")
	if err != nil {
		t.Fatalf("LoadProfileBundle: %v", err)
	}
	release := evaltest.ReleaseAround(t, bundle.Profile.ID, bundle.Reference.ID, 0.05, 5.0)
	if err := opened.PutRelease(context.Background(), release, "", store.AdvanceHead); err != nil {
		t.Fatalf("PutRelease: %v", err)
	}
	return root
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
