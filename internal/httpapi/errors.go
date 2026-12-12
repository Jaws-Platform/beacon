package httpapi

import (
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Jaws-Platform/beacon/internal/operation"
)

// Error is the v1 error body: a status and {"error":"code"}. Clients match
// on the code, so every failure, including the framework's own, takes this shape.
type Error struct {
	status int
	Code   string `json:"error"`
}

func (e *Error) Error() string  { return e.Code }
func (e *Error) GetStatus() int { return e.status }

// ContentType keeps error bodies plain JSON instead of problem+json.
func (e *Error) ContentType(string) string { return "application/json" }

var statusOf = map[operation.Kind]int{
	operation.Invalid: http.StatusBadRequest, operation.Forbidden: http.StatusForbidden,
	operation.NotFound: http.StatusNotFound,
	operation.Conflict: http.StatusConflict, operation.Unavailable: http.StatusServiceUnavailable,
}

var (
	errRoute = &Error{http.StatusNotFound, "route_not_found"}
	errBody  = &Error{http.StatusBadRequest, "invalid_json_body"}
)

func invalid(code string) error { return &Error{http.StatusBadRequest, code} }

// toAPIError maps a use case failure. Anything that is not a deliberate
// refusal is reported as a database error, as it always has been, and is
// returned separately so that it can be logged.
func toAPIError(err error) (*Error, error) {
	var api *Error
	if errors.As(err, &api) {
		return api, nil
	}
	var refusal *operation.Error
	if errors.As(err, &refusal) {
		return &Error{statusOf[refusal.Kind], refusal.Code}, nil
	}
	return &Error{http.StatusInternalServerError, "database_error"}, err
}

func init() {
	// Huma reports its own failures (unreadable or oversized bodies, internal
	// errors) through this hook. Keep them in the v1 shape.
	huma.NewError = func(status int, _ string, _ ...error) huma.StatusError {
		if status >= 500 {
			return &Error{http.StatusInternalServerError, "internal_error"}
		}
		if status == http.StatusNotFound {
			return errRoute
		}
		return errBody
	}
}
