package contabo

import (
	"errors"
	"fmt"
	"net/http"
)

// APIError is any answer from Contabo with a status of 400 or above. Every
// method of the client returns it as its error, so a caller never has to look
// at the status of a response it was handed.
type APIError struct {
	StatusCode int
	Method     string
	Path       string
	RequestID  string // what Contabo's support asks for
	Message    string
}

func (e *APIError) Error() string {
	text := fmt.Sprintf("Contabo refused %s %s with %d %s", e.Method, e.Path, e.StatusCode, http.StatusText(e.StatusCode))
	if e.Message != "" {
		text += ": " + e.Message
	}
	return text + " (request id " + e.RequestID + ")"
}

// LoginError is a login Contabo turned down, as opposed to a login server that
// failed or could not be reached.
type LoginError struct{ Reason string }

func (e *LoginError) Error() string { return "contabo: login refused: " + e.Reason }

// IsRefused reports whether Contabo turned down the login, or a call for lack of
// rights. Trying again does not help then: a person has to change something.
func IsRefused(err error) bool {
	var login *LoginError
	var apiErr *APIError
	return errors.As(err, &login) ||
		errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden)
}

// IsNotFound reports whether Contabo answered that the object does not exist,
// which is how a wrong server id in the configuration shows itself.
func IsNotFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}
