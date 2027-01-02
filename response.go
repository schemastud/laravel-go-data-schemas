package schemas

import (
	"errors"
	"fmt"
	"net/http"

	"go.laravel.com/config"
	"go.laravel.com/validation"
	"go.laravel.com/web"

	jsonschema "github.com/schemastud/go-json-schema"
)

// ValidateResponse checks res against the schema whose $id is id, one named
// at [New], when res answers with status (zero is 200), as PHP's
// ResponseFromData names an endpoint's response for a status. The check runs
// only while the application's environment is testing (APP_ENV=testing):
// there a response whose body fails its schema is replaced by a
// [*ResponseError], a 500 that names each failing location, so a test that
// calls the route sees it. Anywhere else, and for another status or a body
// that is streamed, res is returned untouched.
//
// An id not named at [New] answers 500 in every environment: a wrong $id is
// a mistake in code.
func ValidateResponse(r *web.Request, res *web.Response, status int, id string) *web.Response {
	schema, err := From(r).Schema(id)
	if err != nil {
		return web.Fail(err)
	}
	if res == nil || res.Body == nil || config.From(r.Context()).App.Env != config.Testing {
		return res
	}
	if statusOf(res.Status) != statusOf(status) {
		return res
	}
	if err := schema.Validate(res.Body); err != nil {
		rerr := &ResponseError{ID: schema.Ref(), Status: statusOf(status), Err: err}
		if verr, ok := errors.AsType[*jsonschema.ValidationError](err); ok {
			rerr.Fields = Fields(verr)
		}

		return web.Fail(rerr)
	}

	return res
}

// Responds is [ValidateResponse] as route middleware: it checks the route's
// response for status against id. Stack it once per status a route declares.
func Responds(status int, id string) web.Middleware {
	return responds{status: status, id: id}
}

type responds struct {
	status int
	id     string
}

func (m responds) Handle(r *web.Request, next web.Next) *web.Response {
	return ValidateResponse(r, next(r), m.status, m.id)
}

func statusOf(status int) int {
	if status == 0 {
		return http.StatusOK
	}

	return status
}

// ResponseError is a response that failed its schema in test mode. It
// renders as a 500: {"error": "...", "fields": {location: [messages]}}.
type ResponseError struct {
	ID     string
	Status int
	Fields validation.Errors
	Err    error
}

func (e *ResponseError) Error() string {
	return fmt.Sprintf("schemas: the %d response fails %s: %v", e.Status, e.ID, e.Err)
}

func (e *ResponseError) Unwrap() error { return e.Err }

// StatusCode is 500.
func (e *ResponseError) StatusCode() int { return http.StatusInternalServerError }

// Respond renders the 500 with the failing fields.
func (e *ResponseError) Respond(*web.Request) *web.Response {
	return web.JSON(map[string]any{
		"error":  fmt.Sprintf("the %d response fails %s", e.Status, e.ID),
		"fields": e.Fields,
	}).WithStatus(http.StatusInternalServerError)
}
