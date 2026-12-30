// Command htc-llm-router serves LLM inference APIs from engines that run as
// HTCondor jobs.
//
// Started by condor_master, it is a DaemonCore daemon of subsystem LLM_ROUTER:
// it logs to LLM_ROUTER_LOG, answers the standard daemon commands on the
// command socket the master gives it, and stops on condor_off. Started any
// other way, it logs to standard error. Both advertise an LLMRouter ad to
// COLLECTOR_HOST.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/commands"
	cedarserver "github.com/htcondor/cedar/server"
	hconfig "github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/daemon"
	"github.com/htcondor/golang-htcondor/logging"

	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/router"
)

var version = "dev"

// adType is the MyType of the router's collector ad.
const adType = "LLMRouter"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "htc-llm-router:", err)
		os.Exit(1)
	}
}

func run() error {
	file := flag.String("config", "", "root HTCondor configuration file to read instead of CONDOR_CONFIG")
	localName := flag.String("local-name", "", "read LLM_ROUTER.<name>.* and <name>.* before the plain knobs")
	check := flag.Bool("check", false, "check the configuration and exit")
	debug := flag.Bool("debug", false, "log every request")
	show := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *show {
		fmt.Println(version)
		return nil
	}
	cfg, err := config.Load(config.Options{File: *file, LocalName: *localName})
	if err != nil {
		return err
	}
	if *check {
		if err := router.Check(cfg); err != nil {
			return err
		}
		for _, w := range cfg.Warnings {
			fmt.Println("warning:", w)
		}
		fmt.Printf("configuration is valid: %d models\n", len(cfg.Models))
		return nil
	}

	master := daemon.UnderCondorMaster()
	opts := daemon.Options{Subsys: config.Subsystem, LocalName: *localName, Config: cfg.HTC()}
	if !master {
		// The daemon package's own messages; the router's go to log below.
		if opts.Logger, err = logging.New(nil); err != nil {
			return err
		}
		// Without a command socket there is nothing to audit.
		if _, ok := opts.Config.Get(config.Subsystem + "_AUDIT_LOG"); !ok {
			opts.Config.Set(config.Subsystem+"_AUDIT_LOG", "")
		}
	}
	d, err := daemon.New(opts)
	if err != nil {
		return err
	}
	var log *slog.Logger
	if master {
		log = d.Slog()
	} else {
		level := slog.LevelInfo
		if *debug {
			level = slog.LevelDebug
		}
		log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	}
	for _, w := range cfg.Warnings {
		log.Warn(w)
	}
	d.OnReconfig(func(*hconfig.Config) {
		log.Warn("configuration changes take effect when the router restarts")
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, err := router.Start(ctx, cfg, log)
	if err != nil {
		return err
	}
	var advertising sync.WaitGroup
	advertising.Go(func() {
		d.Advertise(ctx, daemon.AdvertiseConfig{MyType: adType, Augment: func(ad *classad.ClassAd) {
			ad.InsertAttrString("LLMRouterVersion", version)
			r.Publish(ad)
		}, Logger: log})
	})
	// The collector ad is withdrawn before the process ends.
	defer advertising.Wait()
	defer cancel()

	if !master {
		sig, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		go func() {
			<-sig.Done()
			cancel()
		}()
		return r.Wait()
	}

	ln, err := d.Listener(func() (net.Listener, error) {
		return net.Listen("tcp", ":0") //nolint:gosec // a command port, as every DaemonCore daemon has
	})
	if err != nil {
		return err
	}
	defer func() { _ = ln.Close() }()
	sec, err := d.ServerSecurityConfig(commands.DC_NOP, "READ")
	if err != nil {
		return err
	}
	srv := cedarserver.New(sec)
	d.RegisterDefaultCommands(srv)
	az, err := d.NewAuthz(daemon.AuthzOptions{})
	if err != nil {
		return err
	}
	// A router that fails on its own takes the daemon down with it.
	failed := make(chan error, 1)
	go func() {
		err := r.Wait()
		if ctx.Err() == nil {
			failed <- err
			d.Shutdown()
		}
	}()
	err = d.Serve(ctx, ln, az.Serve(srv, log))
	cancel()
	select {
	case rerr := <-failed:
		return errors.Join(err, rerr)
	default:
	}
	return errors.Join(err, r.Wait())
}
