package operation

// Kind classifies a refusal without naming a transport status.
type Kind int

const (
	Invalid Kind = iota + 1
	Forbidden
	NotFound
	Conflict
	Unavailable
)

// Error is a refusal with the stable v1 error code clients match on.
type Error struct {
	Kind Kind
	Code string
}

func (e *Error) Error() string { return e.Code }

func ErrInvalid(code string) error     { return &Error{Invalid, code} }
func ErrForbidden(code string) error   { return &Error{Forbidden, code} }
func ErrNotFound(code string) error    { return &Error{NotFound, code} }
func ErrConflict(code string) error    { return &Error{Conflict, code} }
func ErrUnavailable(code string) error { return &Error{Unavailable, code} }
