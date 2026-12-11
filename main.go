package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil && ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, "codexp:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, input io.Reader, output, diagnostic io.Writer) error {
	flags := flag.NewFlagSet("codexp", flag.ContinueOnError)
	flags.SetOutput(diagnostic)
	adapter := flags.String("adapter", "codex-acp", "ACP adapter executable")
	codex := flags.String("codex", "codex", "Codex CLI executable for classification")
	model := flags.String("classifier-model", "", "classification model (default: Codex's native default)")
	timeout := flags.Duration("timeout", 20*time.Second, "maximum time for an automatic route")
	history := flags.Int("history", 3, "number of previous user messages to include (0–8)")
	flags.Usage = func() {
		fmt.Fprintln(diagnostic, "Usage: codexp [flags] [-- adapter arguments...]")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *timeout <= 0 || *history < 0 || *history > 8 {
		return errors.New("timeout must be positive and history must be between 0 and 8")
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	child := exec.CommandContext(ctx, *adapter, flags.Args()...)
	child.Env = subscriptionEnv(os.Environ())
	child.Stderr = diagnostic
	toChild, err := child.StdinPipe()
	if err != nil {
		return err
	}
	fromChild, err := child.StdoutPipe()
	if err != nil {
		return err
	}
	if err := child.Start(); err != nil {
		return fmt.Errorf("start ACP adapter: %w", err)
	}

	p := newProxy(output, toChild, diagnostic, classifier{*codex, *model}.choose, *timeout, *history)
	err = p.run(ctx, input, fromChild)
	cancel()
	waitErr := child.Wait()
	if errors.Is(err, errAdapterClosed) && waitErr != nil {
		return fmt.Errorf("ACP adapter stopped: %w", waitErr)
	}
	return err
}
