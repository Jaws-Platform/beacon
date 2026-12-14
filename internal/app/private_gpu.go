package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/Jaws-Platform/beacon/internal/awsadapter"
	"github.com/Jaws-Platform/beacon/internal/control"
	"github.com/Jaws-Platform/beacon/internal/httpapi"
	"github.com/Jaws-Platform/beacon/internal/scheduler"
	"github.com/Jaws-Platform/contract/gpu"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// GPUInstallation is mounted by the installation owner. The client directory
// and signed enrollments are read on every request to honor revocations.
type GPUInstallation struct {
	Region, ToolingAccount, JournalBucket, Certificate, Key, ClientCA, Directory string
	Root                                                                         []byte
	Projects                                                                     map[string]GPUProject
}

type GPUProject struct {
	Enrollment, Worker, Bucket, Account string
}

type GPUPeer struct {
	Project, Actor string
	Worker         bool
}

func (i GPUInstallation) Peer(project, action, fingerprint string) (string, error) {
	var directory map[string]GPUPeer
	raw, err := os.ReadFile(i.Directory)
	if err != nil || gpu.Decode(raw, &directory) != nil {
		return "", errors.New("GPU directory unavailable")
	}
	p, ok := directory[fingerprint]
	worker := action == "claim" || action == "confirm" || action == "report"
	if !ok || p.Project != project || p.Actor == "" || p.Worker != worker {
		return "", errors.New("private identity denied")
	}
	return p.Actor, nil
}

func (i GPUInstallation) enrollment(project string) (gpu.Enrollment, error) {
	var signed gpu.Enrollment
	p, ok := i.Projects[project]
	if !ok {
		return signed, errors.New("project not installed")
	}
	raw, err := os.ReadFile(p.Enrollment)
	if err != nil || gpu.Decode(raw, &signed) != nil || signed.Verify(i.Root) != nil {
		return gpu.Enrollment{}, errors.New("untrusted GPU policy")
	}
	b := signed.Policy.Binding
	if b.Project != project || b.Region != i.Region || b.Bucket != p.Bucket || b.AccountID != p.Account {
		return gpu.Enrollment{}, errors.New("GPU placement changed")
	}
	return signed, nil
}

func (i GPUInstallation) TLS() (*tls.Config, error) {
	ca, err := os.ReadFile(i.ClientCA)
	pool := x509.NewCertPool()
	if err != nil || !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("invalid GPU client CA")
	}
	pair, err := tls.LoadX509KeyPair(i.Certificate, i.Key)
	if err != nil {
		return nil, errors.New("invalid GPU server certificate")
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool, Certificates: []tls.Certificate{pair}, SessionTicketsDisabled: true}, nil
}

func (i GPUInstallation) validate() error {
	account := regexp.MustCompile("^[0-9]{12}$")
	version := regexp.MustCompile("^[a-zA-Z0-9_-]+:[1-9][0-9]*$")
	prefix := "arn:aws:lambda:" + i.Region + ":" + i.ToolingAccount + ":function:"
	used := map[string]bool{i.JournalBucket: true}
	if !account.MatchString(i.ToolingAccount) || !gpu.Label.MatchString(i.Region) || !gpu.Label.MatchString(i.JournalBucket) || len(i.Root) != 32 || len(i.Projects) == 0 || i.Directory == "" {
		return errors.New("incomplete GPU installation")
	}
	for project, p := range i.Projects {
		suffix, ok := strings.CutPrefix(p.Worker, prefix)
		if !ok || p.Account == i.ToolingAccount || !version.MatchString(suffix) || used[p.Worker] || used[p.Bucket] || !gpu.Label.MatchString(p.Bucket) || !gpu.Label.MatchString(project) || !account.MatchString(p.Account) {
			return errors.New("invalid GPU project binding")
		}
		used[p.Worker], used[p.Bucket] = true, true
		if _, err := i.enrollment(project); err != nil {
			return err
		}
	}
	return nil
}

func runPrivateGPU(ctx context.Context, env Environment, log *slog.Logger) error {
	var i GPUInstallation
	raw, err := os.ReadFile(env["BEACON_GPU_CONFIG"])
	if err != nil || gpu.Decode(raw, &i) != nil {
		return errors.New("invalid BEACON_GPU_CONFIG")
	}
	if err = i.validate(); err != nil {
		return err
	}
	secure, err := i.TLS()
	if err != nil {
		return err
	}
	bootstrap, err := env.flag("BEACON_GPU_BOOTSTRAP", "false")
	if err != nil {
		return err
	}
	dispatch, err := env.flag("BEACON_GPU_DISPATCH", "false")
	if err != nil || bootstrap && dispatch {
		return errors.New("invalid GPU dispatch setting")
	}
	cfg, err := awsadapter.Load(ctx, i.Region, awsadapter.Limits{Attempts: 1, Connect: 2 * time.Second, Read: 5 * time.Second, PinEndpoints: true})
	if err != nil {
		return err
	}
	options, wake := i.Adapters(ctx, cfg)
	options.Service.DispatchEnabled = dispatch
	controller, err := OpenGPU(ctx, env["BEACON_DATABASE_URL"], bootstrap, options, wake, log)
	if err != nil {
		return err
	}
	defer controller.Close()
	return (listener{address: ":8443", tls: secure, handler: controller.Handler, scheduler: &controller.Scheduler, log: log}).serve(ctx)
}

// Adapters supplies the private listener and its bounded wake transport.
// Dispatch remains disabled unless explicitly selected by the application.
func (i GPUInstallation) Adapters(ctx context.Context, cfg aws.Config) (httpapi.GPUOptions, func(context.Context, scheduler.Wake) error) {
	client := s3.NewFromConfig(cfg)
	journal := awsadapter.GPUJournal{Store: awsadapter.GPUStore{Client: client, Bucket: i.JournalBucket, Owner: i.ToolingAccount}, Context: ctx}
	service := control.GPU{Root: i.Root, Journal: journal, Now: time.Now, Enrollment: i.enrollment,
		Archive: func(ctx context.Context, id string, version int64, raw []byte) error {
			j := journal
			j.Context = ctx
			return gpu.Preserve(j, gpu.ArchiveKey(id, version), raw)
		}}
	open := func(ctx context.Context, bucket string, obj gpu.Object) (io.ReadCloser, error) {
		for _, p := range i.Projects {
			if p.Bucket == bucket {
				return (awsadapter.GPUStore{Client: client, Bucket: bucket, Owner: p.Account}).OpenVersion(ctx, obj.Key, obj.Version)
			}
		}
		return nil, errors.New("unbound result store")
	}
	functions := awsadapter.NewFunctions(cfg)
	wake := func(ctx context.Context, w scheduler.Wake) error {
		p, ok := i.Projects[w.Project]
		if !ok {
			return errors.New("unknown Worker")
		}
		return functions.Notify(ctx, p.Worker, gpu.Bytes(w))
	}
	return httpapi.GPUOptions{Service: service, Peer: i.Peer, Open: open}, wake
}
