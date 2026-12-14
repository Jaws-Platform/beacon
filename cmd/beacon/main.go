// Command beacon is the JAWS release controller. With no arguments it runs
// the mode BEACON_MODE selects until it receives SIGINT or SIGTERM.
//
//	beacon                     run the controller
//	beacon healthcheck         exit 0 if the API port accepts connections
//	beacon openapi <profile>   print the OpenAPI document of local or private
//	beacon retry-id            derive a promotion retry identity from stdin
//	beacon storage ...         claim the writer fence or archive a WAL file
//	                           (the PostgreSQL image's helper)
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"github.com/Jaws-Platform/beacon/internal/app"
	"github.com/Jaws-Platform/beacon/internal/httpapi"
)

func main() {
	os.Exit(run(os.Args, os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	env := app.ParseEnvironment(os.Environ())
	if name := filepath.Base(args[0]); name == "python" || name == "python3" {
		return probeAsPython(args[1:], stderr)
	}
	switch {
	case len(args) == 1:
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
		if err := app.Run(ctx, env, log); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	case len(args) == 2 && args[1] == "healthcheck":
		port := env["BEACON_PORT"]
		if port == "" {
			port = "8443"
		}
		return dial(net.JoinHostPort("127.0.0.1", port), 2*time.Second, stderr)
	case len(args) == 3 && args[1] == "openapi":
		document, err := httpapi.Document(args[2])
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		_, _ = stdout.Write(document)
		return 0
	case len(args) == 2 && args[1] == "retry-id":
		return retryID(stdin, stdout, stderr)
	case len(args) >= 2 && args[1] == "storage":
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		if err := app.RunStorage(ctx, args[2:], env); err != nil {
			fmt.Fprintln(stderr, "storage:", err)
			return 1
		}
		return 0
	}
	fmt.Fprintln(stderr, "usage: beacon [healthcheck | openapi <local|private|gpu> | retry-id | storage claim | storage archive PATH WALFILE]")
	return 2
}

func dial(address string, timeout time.Duration, stderr io.Writer) int {
	connection, err := net.DialTimeout("tcp4", address, timeout)
	if err != nil {
		fmt.Fprintln(stderr, "unhealthy:", err)
		return 1
	}
	_ = connection.Close()
	return 0
}

// tcpProbe is the container health check that Release Tooling's task
// definition runs inside this image.
var tcpProbe = regexp.MustCompile(`^import socket; socket\.create_connection\(\('127\.0\.0\.1', ([0-9]{1,5})\), ([0-9]{1,2})\)\.close\(\)$`)

// probeAsPython answers that one health check when the binary is invoked
// through its python link. The image contains no Python interpreter, and
// nothing else is emulated.
func probeAsPython(args []string, stderr io.Writer) int {
	if len(args) == 2 && args[0] == "-c" {
		if probe := tcpProbe.FindStringSubmatch(args[1]); probe != nil {
			seconds, _ := time.ParseDuration(probe[2] + "s")
			return dial(net.JoinHostPort("127.0.0.1", probe[1]), seconds, stderr)
		}
	}
	fmt.Fprintln(stderr, "this image has no Python interpreter; only the Release Tooling TCP health probe is supported")
	return 127
}
