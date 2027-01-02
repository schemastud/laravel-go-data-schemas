// Package schemas is the Laravel for Go binding of
// github.com/schemastud/go-json-schema: it installs an application's schema
// registry as a service and validates a request body against a schema by its
// $id before binding it.
//
// Install it in bootstrap/app.go with a registry the application builds:
//
//	registry := jsonschema.NewRegistry()
//	if err := registry.AddFS(schemaFiles, "schemas/*.json"); err != nil {
//		return err
//	}
//	laravel.Options{
//		Packages: []laravel.Package{schemas.New(registry, "https://example.com/schema/order/1.json")},
//	}
//
// Then validate in a handler:
//
//	order, err := schemas.ValidateSchema[StoreOrder](r, "https://example.com/schema/order/1.json")
//	if err != nil {
//		return web.Fail(err)
//	}
package schemas

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	laravel "go.laravel.com"
	"go.laravel.com/validation"
	"go.laravel.com/web"

	jsonschema "github.com/schemastud/go-json-schema"
)

// RootField is the field key a failure of the body's root carries in the 422
// answer, such as a body that is an array where the schema wants an object.
// A property's failure is keyed by its dot path instead.
const RootField = "_body"

// Schemas is the package: it holds the application's schema registry. Make it
// with [New] and list it in laravel.Options.Packages.
type Schemas struct {
	registry *jsonschema.Registry
	ids      []string
	schemas  map[string]*jsonschema.Schema
	versions []Versions
	doors    map[string]*door
}

// New returns the package for registry, which the application builds from
// files or go:embed with jsonschema.NewRegistry and AddFS or Add, and the
// schemas the application validates against, each by its $id, with a
// JSON-pointer fragment where it names a subschema. [ValidateSchema] answers
// only to the ids named here.
func New(registry *jsonschema.Registry, ids ...string) *Schemas {
	return &Schemas{registry: registry, ids: slices.Clone(ids)}
}

// Register compiles each named schema and installs the package as the
// application's service. It refuses to start the application when the
// registry is nil, when no $id is named, or when one does not resolve (an
// $id the registry does not hold, or a $ref to one, which is never fetched).
func (s *Schemas) Register(app *laravel.Registrar) error {
	if s.registry == nil {
		return errors.New("schemas: the registry is nil: pass schemas.New the registry the application built with jsonschema.NewRegistry")
	}
	if len(s.ids) == 0 {
		return errors.New("schemas: no schema is named: pass schemas.New the $id of each schema the application validates against")
	}
	compiled := make(map[string]*jsonschema.Schema, len(s.ids))
	var problems []error
	for _, id := range s.ids {
		schema, err := s.registry.Schema(id)
		if err != nil {
			problems = append(problems, fmt.Errorf("schemas: %w", err))
			continue
		}
		compiled[id] = schema
	}
	if len(problems) > 0 {
		return errors.Join(problems...)
	}
	s.schemas = compiled
	if err := s.resolveDoors(); err != nil {
		return err
	}
	app.Services(s)

	return nil
}

// Schema returns the compiled schema named id at [New], or an error when id
// was not named there.
func (s *Schemas) Schema(id string) (*jsonschema.Schema, error) {
	schema, ok := s.schemas[id]
	if !ok {
		return nil, fmt.Errorf("schemas: %q is not one of the schemas named at schemas.New", id)
	}

	return schema, nil
}

// Registry returns the registry the package was made with.
func (s *Schemas) Registry() *jsonschema.Registry {
	return s.registry
}

// From returns the package that ctx's application installed. Like the
// framework's own From helpers, it panics when the application did not list
// the package in laravel.Options.Packages: that is a mistake in the
// application's setup, not in one request.
func From(ctx context.Context) *Schemas {
	return laravel.ServicesOf[*Schemas](ctx)
}

// ValidateSchema validates the request body, as sent, against the schema
// whose $id (optionally with a JSON-pointer fragment, such as
// "https://example.com/schema/emit/1.json#/$defs/Inbound") is id, then binds
// it into T and runs T's Authorize and Rules through r.Validate[T]. A schema
// that passed never skips Rules.
//
// It answers:
//   - a *web.InputError when the body fails the schema, one field per failing
//     location keyed by its dot path (items.0.sku), so a JSON request gets the
//     framework's 422 and a browser form its redirect with flashed errors. A
//     missing required property and a forbidden additional property are keyed
//     at the property's own path; a failure of the root at [RootField];
//   - a 400 *web.Error for an empty body or one that is not valid JSON;
//   - a 413 *web.Error for a body over the route's limits;
//   - a 415 *web.Error for a body whose Content-Type is not JSON;
//   - an error that renders as 500 for an id not named at [New]: a wrong $id
//     is a mistake in code, not the client's;
//   - an error that renders as 500, whatever the body, for a T whose pointer
//     implements [json.Unmarshaler] (its own UnmarshalJSON, or one an embedded
//     field promotes). The framework binds T field by field and never calls
//     UnmarshalJSON, and go.laravel.com v0.4.0 has no call that runs Authorize
//     and Rules on a value already filled in, so such a T would come back
//     empty with no error. Call ValidateSchema[struct{}] for the schema check
//     instead, then json.Unmarshal the body, which stays readable, into T.
//
// When id has a ladder door ([Schemas.Reads]) and the body names an older
// version in the door's field, the body is validated against that version,
// climbed to id through go-json-schema's ladder, and then bound. It answers
// besides:
//   - a *web.InputError when the body fails the version it names;
//   - a [*VersionError], a 422 with accepted, when the body names a version
//     the door does not read or the climb reaches no rung's candidate.
//
// A climbed body cannot go through r.Validate[T], which binds only the body
// the client sent: T's own Authorize(*web.Request) runs on the zero value,
// then the climbed document is bound with encoding/json and checked with T's
// Rules() or Rules(*web.Request). Input transforms (TrimStrings) and
// precognition do not apply to it, and T must be a struct. So that no
// version authorizes less than another, a T with an embedded Authorize (an
// exported anonymous struct, pointer or interface at any depth) is refused
// for every body against an id with a door, an error that renders as 500,
// before the body is read. A body that names no version, or the current
// one, takes the path above.
//
// The body stays readable afterwards: on a climb, as the climbed document.
func ValidateSchema[T any](r *web.Request, id string) (T, error) {
	var zero T

	schema, err := From(r).Schema(id)
	if err != nil {
		return zero, err
	}
	if err := refuseOwnUnmarshaler[T](schema.Ref()); err != nil {
		return zero, err
	}
	d := From(r).doors[id]
	if d != nil {
		if err := refuseEmbeddedAuthorizer[T](id); err != nil {
			return zero, err
		}
	}

	raw, err := rawBody(r)
	if err != nil {
		return zero, err
	}

	if d != nil {
		if named, ok := d.named(raw); ok && named != id {
			climbed, err := d.climb(r.Context(), raw, named)
			if err != nil {
				return zero, err
			}
			r.Body = io.NopCloser(bytes.NewReader(climbed))

			return bindClimbed[T](r, climbed)
		}
	}

	if err := schema.Validate(raw); err != nil {
		verr, ok := errors.AsType[*jsonschema.ValidationError](err)
		if !ok {
			return zero, fmt.Errorf("schemas: %s: %w", schema.Ref(), err)
		}
		if len(verr.Errors) == 1 && verr.Errors[0].Keyword == "json" {
			return zero, &web.Error{Status: http.StatusBadRequest, Message: "The request body must be valid JSON.", Err: err}
		}

		return zero, &web.InputError{Fields: Fields(verr)}
	}

	return r.Validate[T]()
}

// refuseOwnUnmarshaler returns the 500 error for a T that decodes itself
// with UnmarshalJSON, which the framework's binder never calls: a mistake in
// code, refused before the body is read so no request can pass it.
func refuseOwnUnmarshaler[T any](ref string) error {
	var value T
	if _, ok := any(&value).(json.Unmarshaler); !ok {
		return nil
	}

	return fmt.Errorf("schemas: ValidateSchema[%T] against %s: %T has its own UnmarshalJSON, which the framework's binder never calls, so it would bind empty; call ValidateSchema[struct{}] for the schema check, then json.Unmarshal the body, which stays readable, into %T", value, ref, value, value)
}

// rawBody returns the body as the client sent it, before any input
// transform, and leaves it readable again. It reads the body through the
// request's input parsing first, so the route's limits answer 413 and a body
// that is not JSON answers 400 exactly as r.JSON does.
func rawBody(r *web.Request) ([]byte, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return nil, &web.Error{Status: http.StatusBadRequest, Message: "The request body is empty."}
	}
	if !r.IsJSON() {
		return nil, &web.Error{Status: http.StatusUnsupportedMediaType, Message: "The request body must be JSON."}
	}
	if err := r.ParseInput(); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		if _, ok := errors.AsType[*web.Error](err); ok {
			return nil, err
		}
		return nil, &web.Error{Status: http.StatusBadRequest, Message: "The request body could not be read.", Err: err}
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, &web.Error{Status: http.StatusBadRequest, Message: "The request body is empty."}
	}

	return raw, nil
}

// Fields converts a validation failure into the framework's field errors:
// one entry per failing location, keyed by its dot path, with the
// validator's messages in the validator's order. A failure that names
// properties (required, dependentRequired, additionalProperties) is keyed at
// each named property's path rather than at the object's. A failure of the
// root is keyed at [RootField].
func Fields(verr *jsonschema.ValidationError) validation.Errors {
	var fields validation.Errors
	for _, e := range verr.Errors {
		if len(e.Properties) == 0 {
			fields.Add(DotPath(e.Pointer), e.Message)
			continue
		}
		for _, name := range e.Properties {
			fields.Add(DotPath(e.Pointer+"/"+escapeToken(name)), e.Message)
		}
	}

	return fields
}

// DotPath converts an RFC 6901 JSON pointer (/items/0/sku, with ~1 and ~0
// unescaped) into the framework's dot path (items.0.sku). The root, "", is
// [RootField].
func DotPath(pointer string) string {
	if pointer == "" {
		return RootField
	}
	tokens := strings.Split(strings.TrimPrefix(pointer, "/"), "/")
	for i, token := range tokens {
		tokens[i] = strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
	}

	return strings.Join(tokens, ".")
}

func escapeToken(name string) string {
	return strings.ReplaceAll(strings.ReplaceAll(name, "~", "~0"), "/", "~1")
}
