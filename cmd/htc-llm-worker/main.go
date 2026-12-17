// Command htc-llm-worker runs inside an HTCondor job. It starts an inference
// engine and connects it to the htc-llm-router that submitted the job.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/bbockelm/htc-llm-router/internal/tunnel"
	"github.com/bbockelm/htc-llm-router/internal/worker"
)

var version = "dev"

func main() {
	file := flag.String("bootstrap", "bootstrap.json", "file written by the router")
	show := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *show {
		fmt.Println(version)
		return
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	b, err := worker.LoadBootstrap(*file)
	if err != nil {
		log.Error("cannot start", "err", err)
		os.Exit(2)
	}
	// SIGTERM is how HTCondor says the machine is wanted back.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	err = worker.Run(ctx, worker.Options{Bootstrap: b, MachineAd: os.Getenv("_CONDOR_MACHINE_AD"),
		Version: version, Log: log, EngineOutput: os.Stdout})
	if err != nil {
		log.Error("worker stopped", "err", err)
		stop()
		if errors.Is(err, worker.ErrUnreachable) {
			os.Exit(tunnel.ExitUnreachable) //nolint:gocritic // stop has been called
		}
		os.Exit(1)
	}
}
