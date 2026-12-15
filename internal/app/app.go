// Package app builds Beacon for one runtime mode: it validates the
// environment, wires the adapters to the use cases, and owns startup order
// and graceful shutdown. A configuration it cannot prove safe never starts.
package app

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Jaws-Platform/beacon/internal/canonical"
	"github.com/Jaws-Platform/beacon/internal/control"
	"github.com/Jaws-Platform/beacon/internal/scheduler"
)

// Environment is the process environment. A variable set to the empty string
// is present, which some settings treat differently from unset.
type Environment map[string]string

// ParseEnvironment splits os.Environ-style entries.
func ParseEnvironment(entries []string) Environment {
	env := Environment{}
	for _, entry := range entries {
		if name, value, found := strings.Cut(entry, "="); found {
			env[name] = value
		}
	}
	return env
}

func (e Environment) or(name, fallback string) string {
	if value, set := e[name]; set {
		return value
	}
	return fallback
}

func (e Environment) required(name string) (string, error) {
	if e[name] == "" {
		return "", fmt.Errorf("%s is required", name)
	}
	return e[name], nil
}

func (e Environment) flag(name, fallback string) (bool, error) {
	switch e.or(name, fallback) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, fmt.Errorf("%s must be true or false", name)
}

func port(text string) (int, bool) {
	value, err := strconv.Atoi(strings.TrimSpace(text))
	return value, err == nil && value >= 1 && value <= 65535
}

// removedSettings are the settings of retired release paths, with what
// retired them. Pipeline releases (BEACON_RELEASES) replace all of them.
var removedSettings = []struct{ name, path string }{
	{"BEACON_SSM_ROUTES", "the private SSM qualification routes"},
	{"BEACON_HELD_PROMOTIONS", "held promotions"},
	{"BEACON_PROMOTION_EXECUTIONS", "promotion executions"},
	{"BEACON_CANARY_CONFIG", "the one-operation canary"},
}

// refuseRemoved fails on any setting of a retired path, even an empty one, so
// that a stale configuration is noticed instead of ignored.
func refuseRemoved(env Environment) error {
	for _, removed := range removedSettings {
		if _, set := env[removed.name]; set {
			return fmt.Errorf("%s was removed with %s. Unset it: pipeline releases (BEACON_RELEASES) replace them", removed.name, removed.path)
		}
	}
	return nil
}

// Run starts the mode BEACON_MODE selects and blocks until the context is
// cancelled or the mode fails. A nil error is a clean stop.
func Run(ctx context.Context, env Environment, log *slog.Logger) error {
	if err := refuseRemoved(env); err != nil {
		return err
	}
	switch mode := env.or("BEACON_MODE", "dynamodb"); mode {
	case "dynamodb":
		return runDynamoDB(ctx, env, log)
	case "local-api":
		return runLocal(ctx, env, log)
	case "private-gpu":
		return runPrivateGPU(ctx, env, log)
	case "private-api-paused":
		return runPrivate(ctx, env, log)
	}
	return errors.New("BEACON_MODE must be dynamodb, local-api, private-api-paused, or private-gpu")
}

// runtime is the production source of time and identity.
func runtime() control.Runtime {
	return control.Runtime{Now: func() time.Time { return canonical.Now(time.Now()) }, NewID: newID, NewToken: func() string { return randomHex(32) }}
}

func randomHex(bytes int) string {
	buffer := make([]byte, bytes)
	if _, err := rand.Read(buffer); err != nil {
		panic(err) // the platform's random source is unavailable
	}
	return hex.EncodeToString(buffer)
}

// newID returns a random version 4 UUID.
func newID() string {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		panic(err)
	}
	id[6], id[8] = id[6]&0x0f|0x40, id[8]&0x3f|0x80
	text := hex.EncodeToString(id[:])
	return text[:8] + "-" + text[8:12] + "-" + text[12:16] + "-" + text[16:20] + "-" + text[20:]
}

// listener is one HTTP server and the scheduler that runs beside it.
type listener struct {
	address   string
	handler   http.Handler
	tls       *tls.Config
	scheduler *scheduler.Scheduler // nil when nothing is dispatched
	log       *slog.Logger
}

const (
	headerTimeout = 5 * time.Second
	// readTimeout bounds a whole request, whose body is at most 16 KiB.
	readTimeout = 10 * time.Second
	// writeTimeout bounds a response, with room for the AWS calls that a
	// route of the GPU mode makes before it answers.
	writeTimeout  = 45 * time.Second
	shutdownGrace = 10 * time.Second
)

// serve runs until the context is cancelled, then stops the scheduler and
// lets in-flight requests finish. Committed transitions never depend on the
// response reaching the caller.
func (l listener) serve(ctx context.Context) error {
	socket, err := net.Listen("tcp4", l.address)
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler: l.handler, TLSConfig: l.tls, ReadHeaderTimeout: headerTimeout, ReadTimeout: readTimeout, WriteTimeout: writeTimeout,
		IdleTimeout: 30 * time.Second, MaxHeaderBytes: 1 << 16,
		// Connection-level noise, such as the health probe's bare TCP
		// connection to the TLS port, is not an application error.
		ErrorLog: slog.NewLogLogger(l.log.Handler(), slog.LevelDebug),
		// HTTP/1.1 only, as the proxy has always spoken.
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){},
	}
	background, stop := context.WithCancel(ctx)
	defer stop()
	var work sync.WaitGroup
	if l.scheduler != nil {
		work.Go(func() { l.scheduler.Run(background) })
	}
	failed := make(chan error, 1)
	go func() {
		if l.tls != nil {
			failed <- server.ServeTLS(socket, "", "")
		} else {
			failed <- server.Serve(socket)
		}
	}()
	l.log.Info("listening", "address", l.address)
	select {
	case err = <-failed:
	case <-ctx.Done():
		grace, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownGrace)
		defer cancel()
		if err = server.Shutdown(grace); err != nil {
			_ = server.Close()
		}
	}
	stop()
	work.Wait()
	l.log.Info("stopped")
	if errors.Is(err, http.ErrServerClosed) || errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return err
}
