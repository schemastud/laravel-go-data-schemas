# laravel-go-data-schemas

The Laravel for Go binding of [`schemastud/go-json-schema`](https://github.com/schemastud/go-json-schema): it
validates a request body against a JSON Schema by its `$id`, answers a failure as the framework's 422, and then binds
the body into a Go type whose own `Authorize` and `Rules()` still run.

It is framework glue only. Loading schemas, resolving `$id`s and validating are `go-json-schema`'s.

## Install

```shell
go get github.com/schemastud/laravel-go-data-schemas@v0.1.0
```

While the version is `v0.x`, its API may change between minor versions.

It is written against `go.laravel.com` v0.4.0 and `github.com/schemastud/go-json-schema` v0.1.0.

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
  - A `T` with its own `UnmarshalJSON` is refused as the application's mistake too, an error that renders as 500 for
    any body: the framework binds `T` field by field and never calls `UnmarshalJSON`, and go.laravel.com v0.4.0 has no
    call that runs `Authorize` and `Rules` on a value already filled in, so it would come back empty. Call
    `ValidateSchema[struct{}]` for the schema check, then `json.Unmarshal` the body (still readable) into `T`.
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

## Older versions: the ladder door

A schema's older versions are read by climbing go-json-schema's migration ladder (`ladder`) to the current one before
binding. Declare the versions a door reads on the package:

```go
schemas.New(registry, "https://example.com/schema/profile/3.json").
	Reads(schemas.Versions{
		Current: "https://example.com/schema/profile/3.json",
		Older:   []string{"https://example.com/schema/profile/1.json", "https://example.com/schema/profile/2.json"},
	})
```

- **How a request names its version.** The body carries the `$id` it was written against in `schema`
  (`schemas.VersionField`; `Versions.Field` names another property), as whiffletree's readings do. A body that names
  no version, or the current one, is validated as above.
- **The climb.** A body naming an older version is validated against that version (a failure is the same 422 keyed by
  field), then climbed one version at a time, oldest first, each hop through the default ladder (structural, declared
  mapping, custom transform; `Versions.Transforms`, `Versions.Rungs` and `Versions.TypedEmpty` extend it). Each hop's
  candidate has its `schema` set to the version it climbs to, so a schema that fixes its version with a `const`
  accepts it. The climbed document is bound into `T`, and the body reads afterwards as the climbed document.
- **What a climbed body runs.** The framework binds only the body it parsed, the version the client sent, so a climbed
  body cannot go through `r.Validate[T]()`. `T`'s own `Authorize(*web.Request)` runs first, on the zero value, as the
  framework authorizes before binding; then the climbed document is decoded with `encoding/json` and checked with `T`'s
  `Rules()` or `Rules(*web.Request)` through the validation package. Input transforms (`TrimStrings`) and precognition
  do not apply to it, and `T` must be a struct.
- **No embedded `Authorize` behind a door.** The framework also runs the `Authorize` of every exported embedded struct,
  pointer and interface; the climbed path could not. So that no version authorizes less than another, a `T` with an
  exported anonymous field at any depth that has `Authorize` is refused, as a 500, for every body against an id with
  a door, whatever version it names and before the body is read (go.laravel.com v0.4.0 has no call that runs
  `Authorize` and `Rules` on a value already filled in). Hold such an authorizer in a named field and call it from an
  `Authorize` of `T`'s own.
- **The 422 with `accepted`.** A body naming a version the door does not read, or one whose climb no rung completes,
  answers `*schemas.VersionError`, the same shape as whiffletree-web's version 422:
  `{"error": "this host does not read schema …", "accepted": [oldest, …, current]}`. `Schemas.Accepted(current)` is
  that list.
- **Refused at startup:** a current version not named at `schemas.New`, no older version, a version of another schema
  or not older than the current one, one the registry does not hold, and an `$id` with a fragment (the ladder reads
  whole documents).

## Validate a query

`schemas.ValidateQuery[T](r, id)` validates the query string against a schema named at `schemas.New`, then binds it with
`r.Query[T]()`, as PHP's `QueryFromData` names an endpoint's query. The query is read as a JSON object of strings: a
key's last value, or for `name[]` an array of every value under `name`; other bracketed keys stay as written. So a
query schema types its properties as strings, with `pattern` or `enum`. A failure is a 400 `*web.Error` wrapping the
`*web.InputError`, one field per failing location, as `r.Query` answers a failed required field.

## Check a response in tests

`schemas.Responds(status, id)` is route middleware, and `schemas.ValidateResponse(r, res, status, id)` the same check
in a handler, as PHP's `ResponseFromData` names a response for a status (stack one per status). While `APP_ENV` is
`testing`, a response with that status whose body fails the schema becomes a 500 `*schemas.ResponseError`:
`{"error": "the 200 response fails …", "fields": {"title": [...]}}`, so a test that calls the route sees it. Anywhere
else, for another status, or for a streamed body, the response passes untouched. An `$id` not named at
`schemas.New` is a 500 in every environment.

## A key a registry must hold

`ExistsInRegistry` is a rule that passes when the field holds a key a registry claims under a prefix. The registry
is found through the program's go-popcorn `RegistryIndex`, and asked with the request's actor:

```go
func (f *StoreOverlay) Rules() validation.Rules {
	return validation.For(f, rule.Field(&f.Realm, rule.Required, schemas.ExistsInRegistry(index, "beam.realm")))
}
```

- **Hidden is missing.** An entry the actor may not see fails with the same message as one that is not there
  ("The realm is not a registered key under `beam.realm`."), so a failure tells nothing about what is hidden.
- **The actor** is the one the request's context carries (`registry.WithActor`, put there by the program's
  middleware). `schemas.ActorFrom(func(ctx) any)` reads it some other way, such as from the signed-in user.
- **Legality first.** A value that is not a legal key fails with its own message, and no registry is asked.
- **Segment-wise.** `beam.realms` is not under `beam.realm`, and the prefix itself is not a value.
- `schemas.Relative()` takes a suffix (`vault` for `beam.realm.vault`). `schemas.Where(func(registry.Key) bool)`
  narrows the keys further, and is asked only about keys the actor may see.
- `Contains(ctx, value)` asks without a request, and `Values(ctx)` lists what the actor may pick, sorted.
- **Program mistakes are errors, not failures.** A prefix that no registry in the index claims, or a nil index, is an
  error, which is a 500. An illegal prefix panics when the rule is built.

## Fixtures

Package `fixtures` builds test documents that are valid for a schema. Shapes, their defaults and hooks, and their
named states are kept in a go-popcorn registry at `schemas.fixtures.<shape>.<state>`:

```go
index := fixtures.NewIndex()
index.DefineShape("order", func() fixtures.Attributes {
	return fixtures.Attributes{"email": "ann@example.com", "quantity": 1, "status": "draft"}
})
index.DefineState("order", "placed", func(fixtures.Attributes) fixtures.Attributes {
	return fixtures.Attributes{"status": "placed"}
})
index.LoadPayloadStates("order", os.DirFS("testdata"), "orders") // testdata/orders/refunded.json is "refunded"

f, _ := fixtures.For(index, "order", jsonSchemas, "https://example.com/schema/order/1.json")
doc, err := f.State("placed").Make(fixtures.Attributes{"quantity": 3})
order, err := fixtures.Build[StoreOrder](f.State("refunded"), nil)
```

- **Order.** The shape's defaults (or, with no shape defined, each property's first `examples` value), then states in
  the order they are called, then the sequence, then the overrides, then the hooks in the order they were defined.
- **Every document is validated** against the schema. `WithoutValidation()` turns that off, for a test of an invalid
  body. A failure from a payload state names its file.
- **States.** `State` takes kebab, camel or snake case (`budgetCapped` is `budget-capped`). An unknown state fails the
  build and lists the shape's states. Defining a state again replaces it; the old one stays in `Superseded`.
- **Payload states** are fixed attributes, typically a JSON file each. `LoadPayloadStates` reads every file in the
  directory before it registers any. `VerifyPayloads(shape, schema)` checks each payload alone against the schema.
- The builder does not change: `State`, `With`, `Count`, `Sequence` and the rest each return a new one.

## Parity tests

An application that keeps both a schema and `Rules()` for one request can prove, in its tests, that they agree where
both can say the same thing. `schematest` is imported only from tests:

```go
func TestStoreOrderParity(t *testing.T) {
	schematest.Check[StoreOrder](t, registry, "https://example.com/schema/order/1.json",
		`{"email":"ann@example.com","name":"Ann","quantity":2,"status":"placed"}`, // a body both accept
		schematest.Required("email"),
		schematest.Type("quantity"),
		schematest.Length("name", 2, 5).Expect("blank", "ConvertEmptyStrings makes \"\" null, which Rules() skip"),
		schematest.Bounds("quantity", 1, 10),
		schematest.Enum("status", "draft", "placed"),
		schematest.Format("email", "email"),
	)
}
```

- **Six kinds only:** required, type, length, bounds, enum and format. Any other kind (`Unique`, authorization,
  anything that needs the server) is refused: a pass would say nothing about it.
- **Inputs.** Each case changes one field (a dot path, `items.0.sku`) of the body both accept: missing, null and blank,
  then the kind's own: one value of each JSON type; each side of a length's min and max; each side of a bound (an
  integral bound steps by 1); each enum value and one outside it; a valid and an invalid sample of the format (email,
  date-time, date, uri, uuid, ipv4). `Case.With` adds an input of yours.
- **Nothing is read from `Rules()`**, which cannot be read back, and nothing from the schema's keywords: the case states
  the constraint, and both sides are asked about the inputs it makes.
- **Verdicts.** The body goes through the schema and through `r.Validate[T]` on a test application with the framework's
  default middleware, so `TrimStrings` and `ConvertEmptyStrings` apply to the `Rules()` side as in the application. A
  disagreement fails the test naming the field, the input and both verdicts with their messages.
- **Differences by design** are declared per case and input with a reason (`.Expect(input, reason)`): they pass and are
  logged. A declared difference that does not happen fails, so a declaration cannot outlive the difference.
- `schematest.Run[T]` returns the whole report instead of failing the test.

## Console commands

Package `schemacmd` puts `go-json-schema`'s generators on the application's console. It is a package of its own so
that an application that only validates, importing `schemas`, never compiles `schemagen` or the reflector it pulls in.
List it beside `schemas.New`, with the Go types to write schemas for (Go cannot find types at run time):

```go
laravel.Options{
	Packages: []laravel.Package{
		schemas.New(registry, "https://example.com/schema/order/1.json"),
		schemacmd.New(
			schemagen.Entry{File: "order/1.json", ID: "https://example.com/schema/order/1.json", Value: StoreOrder{}},
		),
	},
}
```

```shell
laravel schemas:types --package orders --out orders/types.go https://example.com/schema/order/1.json
laravel schemas:generate schemas
laravel schemas:generate --check schemas
```

- **`schemas:types --package <name> --out <file> <ref>...`** writes `typegen.Generate`'s source for each ref (an `$id`
  in the installed registry, with an optional fragment) to the file. The registry is the one given to `schemas.New`.
- **`schemas:generate <dir>`** writes each entry's `schemagen.Generate` schema to its file under the directory.
  **`--check`** writes nothing and exits 1 naming each file that is missing or differs, for CI.
- **No silent overwrite.** A file that exists and differs is not written without **`--force`**: the command names each
  such file and writes none of the others either. A file that already holds what would be written is left alone.
- **Bad input.** A schema or type the generator refuses (see `go-json-schema`'s README) exits 1 with the generator's
  message, and nothing is written.

### Frozen schemas

A frozen schema is a released contract: once its `$id` is frozen, the shape under it does not change. Three commands
keep the application's schemas against a directory of frozen ones, which the application names (typically from its own
configuration); `--dir` overrides it for one run:

```go
schemacmd.New(entries...).WithFrozen("schemas/frozen") // or WithFrozen(dir, jsonschema.WithStrict())
```

```shell
laravel schema:check
laravel schema:freeze --dry-run
laravel schema:freeze-version schemas/order/2.json
```

- **`schema:check`** compares each entry's schema now with the frozen one under its `$id`, and exits 1 naming each
  `$id` that changed shape without a new version. It lists what is not frozen yet, and reports the two changes proven
  inert (`default` added on version 1, `x-optional` removed) as not drift. It writes nothing, and says so loudly when
  there were no entries to check.
- **`schema:freeze`** reports as `schema:check` does, refuses while anything has drifted, and writes each schema whose
  `$id` is not frozen. **`--dry-run`** writes nothing. Each write is permanent, so it asks first, and when it cannot
  ask it refuses without **`--force`**.
- **`schema:freeze-version <file>`** freezes one complete schema file under the `$id` the file carries. A different
  shape under a frozen `$id` is a conflict and exits 1; the same shape (a reworded description, say) is already frozen,
  unless the store is strict, when only the same bytes are.
- The directory is `go-json-schema`'s `FrozenStore`: one file per `$id`, named and written as
  `schemastud/laravel-data-schemas` writes it, so a PHP application and a Go one can share it. Unlike PHP,
  `schema:freeze-version` writes into the same directory as the other two, so what it froze reads as frozen.

## The schema door

Package `schemadoor` serves frozen schemas over HTTP, each at its own `$id`, so a client following a `$ref` fetches
the document the `$id` names. List it with the authority the `$id`s are minted on and the served chain:

```go
served := jsonschema.NewServedChain(jsonschema.OpenFrozen(os.DirFS("schemas/frozen")))

laravel.Options{
	Packages: []laravel.Package{
		schemadoor.New("https://example.com/schemas", served),
	},
}
```

- **Each `$id` at its own URL.** A `GET` of `https://example.com/schemas/order/1.json` answers the bare document the
  chain holds under exactly that URL (the request's scheme, host and path; a query is ignored), as
  `application/schema+json`. There is no `latest` and no list.
- **A strong ETag** over the bytes served: their sha256, never `jsonschema.Fingerprint`, which leaves out `$id`, title
  and description. `If-None-Match` with it, or `*`, answers 304.
- **A miss** is an empty 404 with `Cache-Control: no-store`: the `$id` may be frozen later.
- **Tiers.** The program chooses each mount's tier: `schemadoor.Tier{Key, Source, Middleware, Cache, Domain}`. With
  none, the door has one public tier, `Cache-Control: public, max-age=31536000, immutable` (`schemadoor.PublicCache`),
  true because a frozen `$id` never changes shape. A tier behind authentication sets `Cache: schemadoor.PrivateCache`,
  so no shared cache hands one caller's document to the next; a tier with its own `Source` never answers from another's.
  A tier with a `Domain` (such as `{tenant}.example.com`) is matched before one without, whatever the order given.
- **It refuses to start** when a mount would claim the whole site: a path-less authority (`https://example.com`) makes
  the door a root catch-all, allowed only on a host of its own, never on every host or on the application's own
  (`APP_URL`'s host; the port does not separate them). The error, `*schemadoor.ClaimsTheSiteError`, names the origin
  only. It also refuses an authority that is not an absolute http(s) URL, and a tier with nothing to serve.

## Test

```shell
go vet ./...
go test -count=1 ./...
```
