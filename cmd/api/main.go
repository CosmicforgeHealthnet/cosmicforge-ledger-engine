package main

import (
	"context"
	"errors"
	"github.com/cosmicforge-fintech/cufs/internal/api"
	"github.com/cosmicforge-fintech/cufs/internal/config"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/jobs"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/ratelimit"
	"github.com/cosmicforge-fintech/cufs/internal/secondstep"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/telemetry"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if e := run(log); e != nil {
		log.Error("startup/shutdown failed", "reason", e.Error())
		os.Exit(1)
	}
}
func run(log *slog.Logger) error {
	c, e := config.Load()
	if e != nil {
		return e
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	start, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	p, e := store.Connect(start, c)
	if e != nil {
		return e
	}
	defer p.Close()
	if e = store.CheckRuntime(start, p, "cufs_api", c.Environment); e != nil {
		return e
	}
	lim, e := ratelimit.New(c.RedisURL, "cufs:"+c.Environment)
	if e != nil {
		return e
	}
	defer lim.Client.Close()
	if lim.Client.Ping(start).Err() != nil {
		return errors.New("Redis unavailable")
	}
	jc, e := jobs.Inserter(p)
	if e != nil {
		return errors.New("River initialization failed")
	}
	// Signed-in people use a session cookie. Bearer tokens exist only on a developer's computer.
	var a identity.Verifier
	if c.LocalAuth {
		a = identity.Local{Directory: store.Directory{Pool: p}}
	}
	publisher := jobs.Publisher{Client: jc}
	steps, e := secondstep.New(c.StepKey, c.OtherKeys...)
	if e != nil {
		return e
	}
	if steps, e = store.KeyInUse(start, p, steps); e != nil {
		return e
	}
	accounts := store.Accounts{Pool: p, Announce: publisher.Announce, AnnounceSignUp: publisher.AnnounceSignUp, AnnounceCode: publisher.AnnounceCode, AnnounceInvitation: publisher.AnnounceInvitation, AnnounceTeam: publisher.AnnounceTeam, AnnounceMail: publisher.AnnounceMail, Queues: publisher, Steps: steps}
	metrics := &telemetry.Metrics{}
	service := api.Service{Finance: store.Financial{Pool: p, MainKey: steps, Publisher: publisher, Providers: provider.Connected(steps.ProviderSecret), QueueMessage: publisher.QueueMessage}, Auth: a, Accounts: accounts, Limit: lim, Log: log, Metrics: metrics, Origin: c.Origin, CheckoutOrigin: c.CheckoutOrigin, APIOrigin: c.APIOrigin, StaffOrigin: c.StaffOrigin, Environment: c.Environment, PerShop: max(1, int(c.PoolSize)/3), Checks: []api.Check{
		{Name: "postgres", Required: true, Run: p.Ping},
		{Name: "redis", Required: true, Run: func(ctx context.Context) error { return lim.Client.Ping(ctx).Err() }},
		{Name: "river", Required: true, Run: func(ctx context.Context) error { return jobs.CheckQueue(ctx, p) }},
		{Name: "worker", Run: func(ctx context.Context) error { return jobs.CheckWorker(ctx, p) }},
	}}
	server := &http.Server{Addr: c.Listen, Handler: service.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	mon := &http.Server{Addr: c.MetricsListen, Handler: metrics, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 20 * time.Second, MaxHeaderBytes: 8 << 10}
	errs := make(chan error, 2)
	go func() { errs <- server.ListenAndServe() }()
	go func() { errs <- mon.ListenAndServe() }()
	go resolveCharges(ctx, service.Finance, log)
	log.Info("api starting", "environment", c.Environment, "mode", "sandbox")
	var runErr error
	select {
	case <-ctx.Done():
	case e := <-errs:
		if !errors.Is(e, http.ErrServerClosed) {
			runErr = errors.New("listener failed")
		}
	}
	finish, done := context.WithTimeout(context.Background(), 20*time.Second)
	defer done()
	_ = mon.Shutdown(finish)
	if e = server.Shutdown(finish); e != nil {
		_ = server.Close()
		return errors.New("API shutdown timeout")
	}
	return runErr
}

// resolveCharges keeps asking about card payments that the provider has not answered, and about money that it says came in. Every API may do it: each payment is
// given to one of them at a time.
func resolveCharges(ctx context.Context, f store.Financial, log *slog.Logger) {
	every := time.NewTicker(10 * time.Second)
	defer every.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-every.C:
		}
		if _, e := f.ResolveCharges(ctx); e != nil && ctx.Err() == nil {
			log.Error("could not finish pending card payments", "reason", telemetry.Describe(e))
		}
		if _, e := f.ResolveCredits(ctx); e != nil && ctx.Err() == nil {
			log.Error("could not book money that came in", "reason", telemetry.Describe(e))
		}
	}
}
