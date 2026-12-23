# laravel-go-data-schemas

The Laravel for Go binding of [`schemastud/go-json-schema`](https://github.com/schemastud/go-json-schema): it
validates a request body against a JSON Schema by its `$id`, answers a failure as the framework's 422, and then binds
the body into a Go type whose own `Authorize` and `Rules()` still run.

It is framework glue only. Loading schemas, resolving `$id`s and validating are `go-json-schema`'s.

## Install

No release is tagged yet; require a commit:

```shell
go get github.com/schemastud/laravel-go-data-schemas@<commit>
```

It is written against `go.laravel.com` v0.4.0.

Build a registry from files or `go:embed`, and name each schema the application validates against, by its `$id`
(with a JSON-pointer fragment for a subschema):

```go
//go:embed schemas
var schemaFiles embed.FS

func Options() laravel.Options {
	registry := jsonschema.NewRegistry()
	if err := registry.AddFS(schemaFiles, "schemas/*.json"); err != nil {
		panic(err)
	}

	return laravel.Options{
		Packages: []laravel.Package{
			schemas.New(registry,
				"https://example.com/schema/order/1.json",
				"https://example.com/schema/emit/1.json#/$defs/Inbound",
			),
		},
	}
}
```

At startup the package compiles each named schema. The application refuses to start when the registry is nil, when
no `$id` is named, or when one does not resolve (an `$id` the registry does not hold, a fragment that names nothing,
or a `$ref` to an `$id` outside the registry). `schemas.From(ctx)` returns the installed package.

## Validate a request

```go
func Store(r *web.Request) *web.Response {
	order, err := schemas.ValidateSchema[StoreOrder](r, "https://example.com/schema/order/1.json")
	if err != nil {
		return web.Fail(err)
	}
	// ...
}
```

## The rules

- **The schema is the wire contract; `Rules()` is the application's.** The body is checked against its schema first
  (shape, types, required, bounds, enums, formats, with format assertions on). On success `ValidateSchema` calls
  `r.Validate[T]()`, so `T`'s `Authorize` and `Rules()` run exactly as without the schema: a schema that passed never
  skips them. A `T` with no `Rules` is bound alone.
- **The body as sent.** The schema reads the raw bytes, before any input transform. Under `TrimStrings` (on by
  default), `{"name":"  Ann  "}` is seven characters to the schema's `maxLength`, while the value bound into `T`
  holds `"Ann"`, trimmed as `r.Validate[T]` always trims. The body is still readable afterwards.
- **What it answers.**
  - A schema failure is a `*web.InputError`: a JSON request gets the framework's 422, and a browser request on a route
    with a session (one that does not ask for JSON) is redirected back with the errors flashed.
  - An empty body, or one that is not valid JSON, is 400; a body over the route's limits is 413.
  - A body whose `Content-Type` is not JSON (a urlencoded or multipart form) is 415: the schema reads JSON bytes.
  - An `$id` not named at `schemas.New` is the application's mistake, not the client's: an error that renders as 500.
- **Field keys.** Each failing location is one field, keyed by the framework's dot path (`/items/0/sku` is
  `items.0.sku`; `~1` and `~0` in a pointer are unescaped to `/` and `~`). A missing required property, a missing
  `dependentRequired` property and a forbidden additional property are keyed at that property's own path
  (`items.0.sku`), not at the object's, read from the validator's `Properties`. A failure of the body's root itself
  (an array where an object is wanted) is keyed under **`_body`** (`schemas.RootField`). Messages are the validator's,
  in its order.
- **Nothing is fetched over the network.** Schemas come from the registry only; a `$ref` to anything outside it fails
  at startup.
- **Precognition** is not special-cased: a precognitive request's body is checked against the whole schema first, so
  a partial form fails the schema's `required` before `r.Validate[T]` filters to the fields it was asked about.

## Test

```shell
go vet ./...
go test -count=1 ./...
```
