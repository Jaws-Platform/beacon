package app

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/Jaws-Platform/beacon/internal/httpapi"
	"github.com/Jaws-Platform/beacon/internal/postgres"
	"github.com/Jaws-Platform/beacon/internal/scheduler"
)

// GPUController wires a single API and scheduler to the same fenced writer.
// Private and loopback authentication are mutually exclusive.
// Bootstrap is an explicit installation operation. Restarts require the
// existing database and a separately reconciled dispatch decision.
type GPUController struct {
	Handler   http.Handler
	Scheduler scheduler.Scheduler
	Close     func()
}

func OpenGPU(ctx context.Context, url string, bootstrap bool, options httpapi.GPUOptions, wake func(context.Context, scheduler.Wake) error, log *slog.Logger) (*GPUController, error) {
	service := options.Service
	if service.Journal == nil || service.Now == nil || service.Archive == nil || service.Enrollment == nil || len(service.Root) != 32 ||
		(options.Authenticate == nil) == (options.Peer == nil) || options.Open == nil || wake == nil || log == nil {
		return nil, errors.New("incomplete managed GPU installation")
	}
	dsn, err := postgres.DSN(url)
	if err != nil {
		return nil, err
	}
	db, err := postgres.Open(ctx, dsn)
	if err != nil {
		return nil, err
	}
	store, release, err := db.OpenGPU(ctx, bootstrap)
	if err != nil {
		db.Close()
		return nil, err
	}
	current, err := store.CheckGPUHistory(ctx, service.Journal)
	if err != nil {
		release()
		db.Close()
		return nil, err
	}
	options.Service.HistoryMismatch = !current
	options.Service.DispatchEnabled = service.DispatchEnabled && current
	options.Service.Store = store
	job := scheduler.Job{Name: "gpu", Send: wake, Due: func(ctx context.Context) ([]scheduler.Wake, error) {
		if !current {
			return nil, nil
		}
		return store.DueGPU(ctx, service.Now(), service.Archive)
	}}
	return &GPUController{
		Handler:   httpapi.NewGPU(options),
		Scheduler: scheduler.Scheduler{Jobs: []scheduler.Job{job}, Log: log, Interval: 5 * time.Second},
		Close:     func() { release(); db.Close() },
	}, nil
}
