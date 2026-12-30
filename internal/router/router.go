// Package router puts the parts together.
package router

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	hconfig "github.com/htcondor/golang-htcondor/config"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/bbockelm/htc-llm-router/internal/api"
	"github.com/bbockelm/htc-llm-router/internal/auth"
	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/fairshare"
	"github.com/bbockelm/htc-llm-router/internal/fleet"
	"github.com/bbockelm/htc-llm-router/internal/metrics"
	"github.com/bbockelm/htc-llm-router/internal/perf"
	"github.com/bbockelm/htc-llm-router/internal/pool"
	"github.com/bbockelm/htc-llm-router/internal/sched"
	"github.com/bbockelm/htc-llm-router/internal/stats"
	"github.com/bbockelm/htc-llm-router/internal/store"
	"github.com/bbockelm/htc-llm-router/internal/tunnel"
)

const (
	saveEvery    = 30 * time.Second
	shutdownTime = 20 * time.Second
)

// Router is a running router.
type Router struct {
	// API, Admin and Workers are the addresses being listened on. Workers is
	// empty without a direct listener.
	API, Admin, Workers string
	// URL is where clients reach the API.
	URL string

	srv  *api.Server
	stop context.CancelFunc
	done chan struct{}
	err  error
}

// Start runs a router until ctx ends or Stop is called.
func Start(outer context.Context, cfg *config.Config, log *slog.Logger) (*Router, error) {
	return startOn(outer, cfg, log, nil)
}

// startOn is Start, with workers, when not nil, an open listener that takes
// the place of cfg.Workers.Listen. The router closes it.
func startOn(outer context.Context, cfg *config.Config, log *slog.Logger, workers net.Listener) (_ *Router, err error) {
	// stopping begins the shutdown. ctx carries the worker connections and ends
	// later, when the requests on them have finished.
	stopping, stop := context.WithCancel(outer)
	ctx, cancel := context.WithCancel(context.WithoutCancel(outer))
	var closers []func()
	cleanup := func() {
		stop()
		cancel()
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}
	defer func() {
		if err != nil {
			cleanup()
		}
	}()
	if workers != nil {
		closers = append(closers, func() { _ = workers.Close() })
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return nil, err
	}

	var keys []string
	if cfg.API.KeyFile != "" {
		if keys, err = auth.LoadKeys(cfg.API.KeyFile); err != nil {
			return nil, err
		}
	} else if !cfg.API.RequireToken {
		log.Warn("api.key_file is not set: anyone who can connect can use any user name")
	}
	adminKeys, err := loadAdminKeys(cfg)
	if err != nil {
		return nil, err
	}
	token := ""
	if f := cfg.Workers.CCB.WorkerTokenFile; f != "" {
		raw, err := os.ReadFile(f) //nolint:gosec // the operator names the file
		if err != nil {
			return nil, err
		}
		token = strings.TrimSpace(string(raw))
	}

	st, err := store.Open(ctx, filepath.Join(cfg.StateDir, "router.db"))
	if err != nil {
		return nil, err
	}
	closers = append(closers, func() { _ = st.Close() })

	book := perf.NewBook(cfg.Models, cfg.Hardware)
	ps, err := st.Profiles(ctx)
	if err != nil {
		return nil, err
	}
	book.Load(ps)
	fs := cfg.Fairshare
	ledgers := fairshare.Ledgers{}
	for _, m := range cfg.Models {
		ledgers[m.Name] = fairshare.New(fs.HalfLife.D(), fs.DefaultWeight, fs.Weights)
	}
	us, err := st.Usage(ctx)
	if err != nil {
		return nil, err
	}
	ledgers.Restore(us)

	var (
		p       pool.Pool
		hc      *pool.HTCondor
		brokers = cfg.Workers.CCB.Brokers
	)
	if cfg.Pool == "htcondor" || len(brokers) > 0 {
		hc = pool.NewHTCondor(cfg.Instance, cfg.HTCondor, cfg.HTC(), log)
		p = hc
	}
	if cfg.Pool == "local" {
		l := pool.NewLocal(filepath.Join(cfg.StateDir, "workers"), log)
		closers = append(closers, l.Close)
		p = l
	}

	var ccb *tunnel.CCBListener
	endpoints := func() tunnel.Endpoints {
		e := tunnel.Endpoints{Direct: cfg.Workers.Advertise}
		if ccb != nil {
			e.CCB = ccb.Contacts()
			e.CCBToken = token
		}
		return e
	}
	met := metrics.New()
	fl, err := fleet.New(ctx, cfg, p, st, book, met, log, endpoints)
	if err != nil {
		return nil, err
	}
	sc := sched.New(cfg.Models, cfg.Queue, book, ledgers, fl.Outlook, sched.Events{
		Preempted:   func(m string) { met.Preemptions.WithLabelValues(m).Inc() },
		Throttled:   func(m string, c sched.Class) { met.Throttled.WithLabelValues(m, c.String()).Inc() },
		Quarantined: fl.Quarantine,
		FellBack:    fl.FellBack,
	})
	ts, err := tunnel.NewServer(filepath.Join(cfg.StateDir, "worker-key.pem"), log, fl.Authorize, fl.Handle)
	if err != nil {
		return nil, err
	}
	fl.SetScheduler(sc, ts.Pin())
	met.Registry.MustRegister(&fleet.Collector{Fleet: fl, Sched: sc, Book: book, Models: cfg.Models, Users: *cfg.API.UserMetrics})

	tokens := auth.NewTokens(st)
	authn := auth.New(cfg.API, tokens, keys)
	srv := &api.Server{Config: cfg, Sched: sc, Book: book, Members: fl.Members, Metrics: met, Log: log,
		Auth: authn, Warm: fl.Warm, Leases: fl.Leases, EndToken: fl.EndToken, WillStart: fl.WillStart, Started: time.Now()}
	admin := http.NewServeMux()
	admin.Handle("GET /metrics", promhttp.HandlerFor(met.Registry, promhttp.HandlerOpts{}))
	admin.HandleFunc("GET /status", srv.Status)
	srv.RegisterAdmin(admin)
	ui := &stats.Server{Config: cfg, Sched: sc, Book: book, Ledgers: ledgers, Members: fl.Members, Outlook: fl.Outlook, Triggered: fl.Triggered, Auth: authn,
		Metrics: met, Store: st, Log: log, Started: srv.Started}
	ui.Register(admin)
	adminH := http.Handler(admin)
	if len(adminKeys) > 0 {
		// Only /public/ is served without a key.
		public, top := http.NewServeMux(), http.NewServeMux()
		ui.RegisterPublic(public)
		top.Handle("/public/", public)
		top.Handle("/", api.RequireAdminKey(adminKeys, admin))
		adminH = top
	} else {
		ui.RegisterPublic(admin)
	}

	r := &Router{srv: srv, stop: stop, done: make(chan struct{})}
	failed := make(chan error, 8)
	var waits []func()
	background := func(f func() error) {
		done := make(chan struct{})
		waits = append(waits, func() { <-done })
		go func() {
			defer close(done)
			if err := f(); err != nil && ctx.Err() == nil {
				failed <- err
			}
		}()
	}

	var lc net.ListenConfig
	listen := func(addr string) (net.Listener, error) {
		l, err := lc.Listen(ctx, network(addr), addr)
		if err == nil {
			closers = append(closers, func() { _ = l.Close() })
		}
		return l, err
	}
	apiL, err := listen(cfg.API.Listen)
	if err != nil {
		return nil, err
	}
	adminL, err := listen(cfg.API.MetricsListen)
	if err != nil {
		return nil, err
	}
	r.API, r.Admin = apiL.Addr().String(), adminL.Addr().String()
	if workers == nil && cfg.Workers.Listen != "" {
		if workers, err = listen(cfg.Workers.Listen); err != nil {
			return nil, err
		}
	}
	if workers != nil {
		r.Workers = workers.Addr().String()
		background(func() error { return ts.Serve(ctx, workers) })
	}
	if len(brokers) > 0 {
		sec, err := hc.BrokerSecurity()
		if err != nil {
			return nil, err
		}
		ccb = ts.ListenCCB(ctx, brokers, "htc-llm-router "+cfg.Instance, sec)
		background(func() error { return ccb.Run(ctx) })
		// Jobs need the address, and a changed one makes old jobs useless, so
		// find out what it is before looking at the queue.
		for deadline := time.Now().Add(30 * time.Second); len(ccb.Contacts()) == 0 && time.Now().Before(deadline) && stopping.Err() == nil; {
			time.Sleep(50 * time.Millisecond)
		}
		if c := ccb.Contacts(); len(c) > 0 {
			log.Info("registered with a connection broker", "contacts", c)
		} else {
			log.Error("no connection broker answers yet; still trying", "brokers", brokers)
		}
	}

	save := func(ctx context.Context) {
		if err := errors.Join(st.SaveProfiles(ctx, book.TakeDirty()), st.SaveUsage(ctx, ledgers.Snapshot(time.Now())), tokens.Save(ctx)); err != nil {
			log.Error("cannot save state", "err", err)
		}
	}
	background(func() error {
		t := time.NewTicker(saveEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-t.C:
				save(ctx)
			}
		}
	})
	background(func() error { fl.Run(ctx); return nil })
	background(func() error { ui.Run(ctx); return nil })

	// Requests may take as long as they like; only the headers are hurried.
	apiS := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 15 * time.Second, IdleTimeout: 2 * time.Minute}
	adminS := &http.Server{Handler: adminH, ReadHeaderTimeout: 15 * time.Second}
	go func() {
		var err error
		if cfg.API.TLSCert != "" {
			err = apiS.ServeTLS(apiL, cfg.API.TLSCert, cfg.API.TLSKey)
		} else {
			err = apiS.Serve(apiL)
		}
		if !errors.Is(err, http.ErrServerClosed) {
			failed <- fmt.Errorf("api: %w", err)
		}
	}()
	go func() {
		if err := adminS.Serve(adminL); !errors.Is(err, http.ErrServerClosed) {
			failed <- fmt.Errorf("metrics: %w", err)
		}
	}()
	r.URL = cfg.API.URL
	if r.URL == "" {
		r.URL = apiURL(r.API, cfg.API.TLSCert != "", cfg.HTC())
	}
	log.Info("router running", "instance", cfg.Instance, "api", r.API, "metrics", r.Admin, "workers", r.Workers, "models", len(cfg.Models))

	go func() { //nolint:gosec // shutting down outlives the context that asks for it
		defer close(r.done)
		select {
		case <-stopping.Done():
		case r.err = <-failed:
		}
		log.Info("stopping")
		sctx, scancel := context.WithTimeout(context.Background(), shutdownTime)
		defer scancel()
		if apiS.Shutdown(sctx) != nil {
			_ = apiS.Close()
		}
		_ = adminS.Close()
		cancel()
		for _, w := range waits {
			w()
		}
		save(context.Background())
		cleanup()
	}()
	return r, nil
}

// Check reads the files the router reads at startup that -check can check
// without starting it: LLM_ROUTER_ADMIN_KEY_FILE.
func Check(cfg *config.Config) error {
	_, err := loadAdminKeys(cfg)
	return err
}

// loadAdminKeys reads LLM_ROUTER_ADMIN_KEY_FILE, if it is set.
func loadAdminKeys(cfg *config.Config) ([]string, error) {
	if cfg.API.AdminKeyFile == "" {
		return nil, nil
	}
	keys, err := api.LoadAdminKeys(cfg.API.AdminKeyFile)
	if err != nil {
		return nil, fmt.Errorf("LLM_ROUTER_ADMIN_KEY_FILE: %w", err)
	}
	return keys, nil
}

// Publish adds the router's state to its collector ad.
func (r *Router) Publish(ad *classad.ClassAd) { r.srv.Publish(ad, r.URL) }

// network is "tcp4" for an address whose host is an IPv4 address, such as
// 0.0.0.0:9090, so that it listens on IPv4 only, and "tcp" otherwise.
func network(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return "tcp"
	}
	if ip, err := netip.ParseAddr(host); err == nil && ip.Is4() {
		return "tcp4"
	}
	return "tcp"
}

// apiURL is the API's address as a client elsewhere would write it.
func apiURL(listen string, tls bool, h *hconfig.Config) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return ""
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host, _ = os.Hostname()
		if h != nil {
			if v, ok := h.Get("FULL_HOSTNAME"); ok && v != "" {
				host = v
			}
		}
	}
	scheme := "http"
	if tls {
		scheme = "https"
	}
	return scheme + "://" + net.JoinHostPort(host, port) + "/v1"
}

// Wait returns when the router has stopped, with the reason if it failed.
func (r *Router) Wait() error {
	<-r.done
	return r.err
}

// Stop ends the router and waits for it.
func (r *Router) Stop() error {
	r.stop()
	return r.Wait()
}
