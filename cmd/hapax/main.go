package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/fissible/hapax/internal/cli"
	"github.com/fissible/hapax/internal/llm"
	"github.com/fissible/hapax/internal/publish"
	"github.com/fissible/hapax/internal/rewrite"
	"github.com/fissible/hapax/internal/workflow"
)

func main() {
	os.Exit(run(os.Args[1:], cli.Run))
}

// run owns the binary's lifecycle: it builds the real dependencies, turns SIGINT
// and SIGTERM into cancellation, and waits for invoke to return its exit code.
// It unregisters asynchronously after the first signal and before returning,
// since a defer in main would not survive os.Exit. An inherited ignored SIGINT
// stays ignored.
func run(args []string, invoke func(context.Context, []string, cli.Deps) int) int {
	signals := []os.Signal{syscall.SIGTERM}
	// Background jobs may inherit SIGINT ignored; NotifyContext would re-enable it.
	if !signal.Ignored(os.Interrupt) {
		signals = append(signals, os.Interrupt)
	}
	ctx, stop := signal.NotifyContext(context.Background(), signals...)
	defer stop()
	go func() {
		<-ctx.Done()
		// Restore the default disposition so a later signal can end a hung shutdown.
		stop()
	}()

	runner := workflow.Default()
	dial := (&net.Dialer{}).DialContext
	runner.Providers = workflow.ProviderFactory{
		Local: func(choice workflow.ProviderChoice) (rewrite.Provider, error) {
			cfg := llm.DefaultLocalConfig()
			cfg.Model = choice.Model
			if choice.Endpoint != "" {
				cfg.Endpoint = choice.Endpoint
			}
			return llm.NewLocal(cfg, dial, nil)
		},
		Cloud: func(choice workflow.ProviderChoice) (rewrite.Provider, error) {
			cfg := llm.DefaultCloudConfig()
			cfg.Model = choice.Model
			return llm.NewCloud(cfg, llm.CloudDeps{
				Dial: dial,
				Credentials: func(context.Context) (string, error) {
					key, ok := os.LookupEnv("ANTHROPIC_API_KEY")
					if !ok {
						return "", errors.New("ANTHROPIC_API_KEY is not set")
					}
					return key, nil
				},
			})
		},
	}
	return invoke(ctx, args, cli.Deps{
		Stdout:    os.Stdout,
		Stderr:    os.Stderr,
		Env:       os.LookupEnv,
		Now:       time.Now,
		ReadFile:  os.ReadFile,
		Getwd:     os.Getwd,
		Service:   runner,
		Publisher: publisher{},
	})
}

// publisher is the composition root's adapter over internal/publish. It lives
// here rather than in cli because cli's own import guard forbids reaching a
// filesystem package directly — the seam is an interface, and wiring the real
// one is this file's job.
type publisher struct{}

func (publisher) Create(source, destination string, content []byte) error {
	return translate(publish.Create(source, destination, content))
}
func (publisher) Replace(source string, content []byte) error {
	return translate(publish.Replace(source, content))
}

// translate maps publish's refusals into cli's, so cli can classify them without
// naming — and therefore without being able to call — the package that writes.
func translate(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, publish.ErrExists):
		return fmt.Errorf("%w: %v", cli.ErrDestinationExists, err)
	case errors.Is(err, publish.ErrAliasesInput):
		return fmt.Errorf("%w: %v", cli.ErrDestinationIsInput, err)
	default:
		return err
	}
}
