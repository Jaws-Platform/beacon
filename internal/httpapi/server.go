package httpapi

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"runtime"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"

	"github.com/Jaws-Platform/beacon/internal/control"
)

// Profile selects the route registry of a runtime mode.
type Profile int

const (
	// Local is the loopback API authenticated by role tokens.
	Local Profile = iota
	// Private is the paused API behind the Tooling proxy.
	Private
)

// Version is the v1 protocol revision the OpenAPI document describes.
const Version = "1"

// Options configures one listener's handler.
type Options struct {
	Profile  Profile
	Service  Service
	Canary   CanaryService  // nil unless a canary run is enrolled
	Releases ReleaseService // nil unless the profile runs releases
	// ProxyFingerprint is the lowercase hex SHA-256 of the only client
	// certificate a Private listener trusts.
	ProxyFingerprint string
	Log              *slog.Logger
}

// operationRoute is the shape of every v1 operation path. Requests that fit
// it but match no registered operation still get the checks the original
// handler applied before answering route_not_found.
var operationRoute = regexp.MustCompile(
	`^/v1/projects/([^/]+)/operations(?:/([a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}|r-[a-f0-9]{64})(?:/([^/]+))?)?$`)

var legacyID = regexp.MustCompile(`^r-[a-f0-9]{64}$`)

func apiConfig() huma.Config {
	config := huma.DefaultConfig("JAWS Beacon", Version)
	// No $schema injection or Link headers: Workers reject unknown fields.
	config.CreateHooks = nil
	// Deployed listeners serve the v1 routes and nothing else.
	config.OpenAPIPath, config.DocsPath, config.SchemasPath = "", "", ""
	// JSON in, JSON out, whatever the caller's Accept header says.
	config.Formats = map[string]huma.Format{"application/json": huma.DefaultJSONFormat}
	config.DefaultFormat = "application/json"
	config.Components.Schemas = huma.NewMapRegistry("#/components/schemas/", schemaName)
	return config
}

func newRegistry(router chi.Router, o Options) *registry {
	r := &registry{api: humachi.New(router, apiConfig()), service: o.Service, canary: o.Canary, releases: o.Releases, profile: o.Profile, log: o.Log}
	r.describeAPI()
	r.operations()
	if o.Profile == Private {
		r.retryRoute()
	}
	if o.Profile == Private && o.Canary != nil {
		r.canaryRoutes()
	}
	r.describeSchemas()
	return r
}

// New returns the handler of one API profile.
func New(o Options) http.Handler {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	router := chi.NewRouter()
	s := &server{options: o}
	router.NotFound(s.unrouted)
	router.MethodNotAllowed(s.unrouted)
	newRegistry(router, o)

	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Chi matches the decoded path and ignores the query. The protocol
		// has neither, so anything but a literal path is left unrouted.
		if r.RequestURI != r.URL.Path {
			s.unrouted(w, r)
			return
		}
		router.ServeHTTP(w, r)
	})
	if o.Profile == Private {
		handler = trustProxy(o.ProxyFingerprint, handler)
	}
	return s.envelope(handler)
}

type server struct{ options Options }

// envelope is the outermost middleware: supported methods, panic recovery,
// an access log without credentials or bodies, and bare empty responses.
func (s *server) envelope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		recorder := &statusWriter{ResponseWriter: w}
		// A request refused before its body is read still has that body in
		// flight. Reading a bounded amount lets the caller receive the answer
		// instead of a connection reset.
		defer func() { _, _ = io.CopyN(io.Discard, r.Body, 4*maxBody) }()
		defer func() {
			if failure := recover(); failure != nil {
				if failure == http.ErrAbortHandler {
					panic(failure)
				}
				s.options.Log.Error("request handler panicked", "method", r.Method, "path", r.URL.Path, "panic", describe(failure))
				if recorder.status == 0 {
					writeJSONError(recorder, &Error{status: http.StatusInternalServerError, Code: "internal_error"})
				}
			}
			s.options.Log.Debug("request", "method", r.Method, "path", r.URL.Path, "status", recorder.status,
				"duration_ms", time.Since(started).Milliseconds())
		}()
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			writeJSONError(recorder, &Error{status: http.StatusNotImplemented, Code: "method_not_supported"})
			return
		}
		next.ServeHTTP(recorder, r)
	})
}

// unrouted answers a request no operation matched. A request shaped like an
// operation path is still checked for project, legacy identifiers and, on
// reads, the caller's permission before the route is reported missing.
func (s *server) unrouted(w http.ResponseWriter, r *http.Request) {
	failure := errRoute
	if match := operationRoute.FindStringSubmatch(r.RequestURI); match != nil {
		action := control.ActionNone
		if r.Method == http.MethodGet {
			action = control.ActionLookup
		}
		if _, err := s.options.Service.Authorize(control.Access{
			Caller: caller(r), Project: match[1], OperationID: match[2], Action: action,
		}); err != nil {
			failure, _ = toAPIError(err)
		}
	}
	writeJSONError(w, failure)
}

// trustProxy admits only connections that presented the pinned proxy
// certificate. The TLS listener already requires a certificate from the proxy
// CA; this check pins the exact leaf, for every route including health.
func trustProxy(fingerprint string, next http.Handler) http.Handler {
	want, _ := hex.DecodeString(fingerprint)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
			got := sha256.Sum256(r.TLS.PeerCertificates[0].Raw)
			if len(want) == len(got) && subtle.ConstantTimeCompare(got[:], want) == 1 {
				next.ServeHTTP(w, r)
				return
			}
		}
		writeJSONError(w, &Error{status: http.StatusForbidden, Code: "untrusted_proxy"})
	})
}

func caller(r *http.Request) control.Caller {
	return control.Caller{Authorization: r.Header.Get("Authorization"), Principals: r.Header.Values("X-JAWS-Principal")}
}

func writeJSONError(w http.ResponseWriter, e *Error) {
	body, _ := json.Marshal(e)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.status)
	_, _ = w.Write(body)
}

// writeError ends a request from an operation middleware.
func writeError(ctx huma.Context, e *Error) {
	_, w := humachi.Unwrap(ctx)
	writeJSONError(w, e)
}

// statusWriter records the status and keeps empty responses free of a
// Content-Type, as clients have always received them.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	if status == http.StatusNoContent {
		w.Header().Del("Content-Type")
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(body)
}

// Unwrap lets http.ResponseController reach the connection's deadlines.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// describe names a panic without echoing arbitrary values: runtime errors
// describe the fault, anything else is reduced to its type.
func describe(failure any) string {
	if fault, ok := failure.(runtime.Error); ok {
		return fault.Error()
	}
	return fmt.Sprintf("%T", failure)
}
