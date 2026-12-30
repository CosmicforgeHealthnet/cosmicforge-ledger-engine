package main

import (
	"context"
	"errors"
	"github.com/cosmicforge-fintech/cufs/internal/config"
	"github.com/cosmicforge-fintech/cufs/internal/jobs"
	"github.com/cosmicforge-fintech/cufs/internal/mail"
	"github.com/cosmicforge-fintech/cufs/internal/secondstep"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if e := run(log); e != nil {
		log.Error("worker failed", "reason", e.Error())
		os.Exit(1)
	}
}
func run(log *slog.Logger) error {
	c, e := config.LoadRuntime("worker")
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
	if e = store.CheckRuntime(start, p, "cufs_worker", c.Environment); e != nil {
		return e
	}
	sender, e := mail.New(c.EmailFrom, c.EmailKey, c.LocalMail, c.Environment)
	if e != nil {
		return e
	}
	steps, e := secondstep.New(c.StepKey, c.OtherKeys...)
	if e != nil {
		return e
	}
	if steps, e = store.KeyInUse(start, p, steps); e != nil {
		return e
	}
	jc, e := jobs.Runner(p, jobs.Options{Workers: c.Workers, Mail: sender, WebURL: c.Origin, Log: log, Steps: steps, AlertTo: c.AlertEmail, BackupAge: c.BackupAge})
	if e != nil {
		return errors.New("River initialization failed")
	}
	if e = jc.Start(ctx); e != nil {
		return errors.New("River start failed")
	}
	log.Info("worker started", "environment", c.Environment, "workers", c.Workers)
	<-ctx.Done()
	fin, done := context.WithTimeout(context.Background(), 25*time.Second)
	defer done()
	if e = jc.Stop(fin); e != nil {
		return errors.New("River shutdown failed")
	}
	return nil
}
