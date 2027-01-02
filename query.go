package schemas

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"go.laravel.com/web"

	jsonschema "github.com/schemastud/go-json-schema"
)

// ValidateQuery validates the request's query string against the schema
// whose $id is id, one named at [New], then binds it into T through
// r.Query[T], as PHP's QueryFromData names an endpoint's query.
//
// The query is read as a JSON object of strings: a key's last value, or, for
// a key written name[], an array of every value under name. Other bracketed
// keys stay as written. So a query schema types its properties as strings
// (with pattern or enum), as a query string carries them.
//
// It answers a 400 *web.Error wrapping a *web.InputError, as r.Query does
// for a required field, when the query fails the schema, one field per
// failing location; and an error that renders as 500 for an id not named at
// [New].
func ValidateQuery[T any](r *web.Request, id string) (T, error) {
	var zero T

	schema, err := From(r).Schema(id)
	if err != nil {
		return zero, err
	}
	doc, err := json.Marshal(QueryDocument(r.URL.Query()))
	if err != nil {
		return zero, fmt.Errorf("schemas: encoding the query: %w", err)
	}
	if err := schema.Validate(doc); err != nil {
		verr, ok := errors.AsType[*jsonschema.ValidationError](err)
		if !ok {
			return zero, fmt.Errorf("schemas: %s: %w", schema.Ref(), err)
		}
		invalid := &web.InputError{Fields: Fields(verr)}

		return zero, &web.Error{Status: http.StatusBadRequest, Message: invalid.Error(), Err: invalid}
	}

	return r.Query[T]()
}

// QueryDocument is the JSON object [ValidateQuery] validates for values.
func QueryDocument(values url.Values) map[string]any {
	doc := make(map[string]any, len(values))
	for key, vals := range values {
		if len(vals) == 0 || key == "" {
			continue
		}
		if name, ok := strings.CutSuffix(key, "[]"); ok && name != "" {
			list := make([]any, len(vals))
			for i, v := range vals {
				list[i] = v
			}
			doc[name] = list
			continue
		}
		doc[key] = vals[len(vals)-1]
	}

	return doc
}
