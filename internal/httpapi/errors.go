package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Jaws-Platform/beacon/internal/operation"
	"github.com/Jaws-Platform/beacon/internal/release"
)

// Error is the v1 error body: a status and {"error":"code"}. Clients match
// on the code, so every failure, including the framework's own, takes this shape.
type Error struct {
	status int
	Code   string         `json:"error"`
	detail map[string]any // members that a few refusals add
}

// MarshalJSON writes the code first, and then any added members.
func (e *Error) MarshalJSON() ([]byte, error) {
	body, err := json.Marshal(map[string]string{"error": e.Code})
	if err != nil || len(e.detail) == 0 {
		return body, err
	}
	more, err := json.Marshal(e.detail)
	if err != nil {
		return nil, err
	}
	return append(append(body[:len(body)-1], ','), more[1:]...), nil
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
	errRoute = &Error{status: http.StatusNotFound, Code: "route_not_found"}
	errBody  = &Error{status: http.StatusBadRequest, Code: "invalid_json_body"}
)

func invalid(code string) error { return &Error{status: http.StatusBadRequest, Code: code} }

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
		var detailed *release.Refusal
		refused := &Error{status: statusOf[refusal.Kind], Code: refusal.Code}
		if errors.As(err, &detailed) {
			refused.detail = detailed.Detail
		}
		return refused, nil
	}
	return &Error{status: http.StatusInternalServerError, Code: "database_error"}, err
}

func init() {
	// Huma reports its own failures (unreadable or oversized bodies, internal
	// errors) through this hook. Keep them in the v1 shape.
	huma.NewError = func(status int, _ string, _ ...error) huma.StatusError {
		if status >= 500 {
			return &Error{status: http.StatusInternalServerError, Code: "internal_error"}
		}
		if status == http.StatusNotFound {
			return errRoute
		}
		return errBody
	}
}
