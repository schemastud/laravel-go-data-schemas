package schemas_test

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"
	"go.laravel.com/webtest"

	jsonschema "github.com/schemastud/go-json-schema"

	schemas "github.com/schemastud/laravel-go-data-schemas"
)

const (
	orderID  = "https://example.test/schema/order/1.json"
	itemID   = orderID + "#/$defs/Item"
	unnamed  = "https://example.test/schema/unnamed/1.json"
	orderDoc = `{
	"$id": "https://example.test/schema/order/1.json",
	"type": "object",
	"required": ["email", "quantity", "status"],
	"additionalProperties": false,
	"properties": {
		"email": {"type": "string", "format": "email"},
		"name": {"type": "string", "maxLength": 5},
		"quantity": {"type": "integer", "minimum": 1, "maximum": 10},
		"status": {"enum": ["draft", "placed"]},
		"items": {"type": "array", "items": {"$ref": "#/$defs/Item"}},
		"meta": {"type": "object", "properties": {"a/b": {"type": "string"}, "c~d": {"type": "string"}}}
	},
	"$defs": {
		"Item": {
			"type": "object",
			"required": ["sku"],
			"additionalProperties": false,
			"properties": {"sku": {"type": "string", "minLength": 3}}
		}
	}
}`
	unnamedDoc = `{"$id": "https://example.test/schema/unnamed/1.json", "type": "object"}`
	inboundID  = "https://example.test/schema/inbound/1.json"
	inboundDoc = `{
	"$id": "https://example.test/schema/inbound/1.json",
	"type": "object",
	"required": ["kind"],
	"properties": {
		"kind": {"enum": ["snapshot", "alert"]},
		"size": {"type": "integer"},
		"message": {"type": "string"}
	}
}`
)

type Item struct {
	SKU string `json:"sku"`
}

// Order is checked by the schema first, then by its own Authorize and Rules.
type Order struct {
	Email    string            `json:"email"`
	Name     string            `json:"name"`
	Quantity int               `json:"quantity"`
	Status   string            `json:"status"`
	Items    []Item            `json:"items"`
	Meta     map[string]string `json:"meta"`
}

// Authorize refuses a request that says so, to prove it still runs.
func (Order) Authorize(r *web.Request) error {
	if r.Header.Get("X-Deny") != "" {
		return &web.Error{Status: http.StatusForbidden, Message: "Denied."}
	}
	return nil
}

// Rules holds a check the schema can't say: seven are sold out today.
func (o *Order) Rules() validation.Rules {
	return validation.For(o,
		rule.Field(&o.Quantity, rule.NotIn(7)),
	)
}

// Bare has no Rules and no Authorize: Validate binds it alone.
type Bare struct {
	SKU string `json:"sku"`
}

type Snapshot struct {
	Size int `json:"size"`
}

type Alert struct {
	Message string `json:"message"`
}

// Inbound decides its own shape: its UnmarshalJSON fills Snapshot or Alert by
// the body's kind. The framework's binder never calls it.
type Inbound struct {
	Snapshot *Snapshot
	Alert    *Alert
}

func (in *Inbound) UnmarshalJSON(data []byte) error {
	var head struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return err
	}
	switch head.Kind {
	case "snapshot":
		in.Snapshot = &Snapshot{}
		return json.Unmarshal(data, in.Snapshot)
	case "alert":
		in.Alert = &Alert{}
		return json.Unmarshal(data, in.Alert)
	}
	return fmt.Errorf("unknown kind %q", head.Kind)
}

// workaround is what the refusal names: the schema check alone, then the
// body, still readable, decoded by T's own UnmarshalJSON.
func workaround(r *web.Request) *web.Response {
	if _, err := schemas.ValidateSchema[struct{}](r, inboundID); err != nil {
		return web.Fail(err)
	}
	var in Inbound
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		return web.Fail(err)
	}
	return web.JSON(in)
}

func registry(t testing.TB, docs ...string) *jsonschema.Registry {
	t.Helper()
	reg := jsonschema.NewRegistry()
	for _, doc := range docs {
		if err := reg.Add([]byte(doc)); err != nil {
			t.Fatal(err)
		}
	}
	return reg
}

// answer validates against id and answers with the bound value and the body
// as it is still readable afterwards.
func answer[T any](id string) web.Handler {
	return func(r *web.Request) *web.Response {
		value, err := schemas.ValidateSchema[T](r, id)
		if err != nil {
			return web.Fail(err)
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return web.Fail(err)
		}
		return web.JSON(map[string]any{"value": value, "raw": string(raw)})
	}
}

func newApp(t testing.TB) *laraveltest.Client {
	t.Helper()
	reg := registry(t, orderDoc, unnamedDoc, inboundDoc)

	return laraveltest.New(t, laravel.Options{
		Packages: []laravel.Package{schemas.New(reg, orderID, itemID, inboundID)},
		Routes: laravel.Routes{
			API: func(route *routing.Router, _ *config.Config) {
				route.Post("/orders", answer[Order](orderID))
				route.Post("/items", answer[Bare](itemID))
				route.Post("/unnamed", answer[Bare](unnamed))
				route.Post("/small", answer[Order](orderID)).Limits(web.Limits{Body: 64})
				route.Post("/inbound", answer[Inbound](inboundID))
				route.Post("/inbound/workaround", workaround)
			},
			Web: func(route *routing.Router, _ *config.Config) {
				route.Get("/form", func(r *web.Request) *web.Response { return web.Text("form") })
				route.Post("/orders", answer[Order](orderID))
			},
		},
	})
}

const valid = `{"email":"ann@example.test","name":"Ann","quantity":2,"status":"placed","items":[{"sku":"abc"}],"meta":{"a/b":"x"}}`

func post(c *laraveltest.Client, path, body string) *webtest.Response {
	return c.WithHeader("Accept", "application/json").PostBody(path, "application/json", []byte(body))
}

// errorKeys fails the test unless the 422's errors are keyed by exactly want.
func errorKeys(t *testing.T, res *webtest.Response, want ...string) {
	t.Helper()
	got := slices.Sorted(maps.Keys(res.JSON[struct {
		Errors map[string][]string `json:"errors"`
	}]().Errors))
	want = slices.Sorted(slices.Values(want))
	if !slices.Equal(got, want) {
		t.Fatalf("error keys %q, want %q; body %s", got, want, res.Body)
	}
}

func TestAValidBodyBindsIntoT(t *testing.T) {
	post(newApp(t), "/api/orders", valid).
		AssertOK().
		AssertJSONPath("value.email", "ann@example.test").
		AssertJSONPath("value.quantity", float64(2)).
		AssertJSONPath("value.items.0.sku", "abc").
		AssertJSONPath("value.meta.a/b", "x").
		AssertJSONPath("raw", valid)
}

func TestRulesStillRefuseAValueTheSchemaAllowed(t *testing.T) {
	body := strings.Replace(valid, `"quantity":2`, `"quantity":7`, 1)
	post(newApp(t), "/api/orders", body).
		AssertUnprocessable().
		AssertInvalid("quantity")
}

func TestAuthorizeStillRuns(t *testing.T) {
	newApp(t).WithHeader("Accept", "application/json").WithHeader("X-Deny", "1").
		PostBody("/api/orders", "application/json", []byte(valid)).
		AssertForbidden()
}

func TestATypeWithoutRulesBindsAlone(t *testing.T) {
	post(newApp(t), "/api/items", `{"sku":"abcd"}`).
		AssertOK().
		AssertJSONPath("value.sku", "abcd")
	// The fragment's schema still refuses what it should.
	errorKeys(t, post(newApp(t), "/api/items", `{"sku":"ab"}`).AssertUnprocessable(), "sku")
}

func TestEachSchemaFailureIsA422KeyedByItsDotPath(t *testing.T) {
	cases := []struct {
		name string
		body string
		keys []string
	}{
		{"a missing required property", `{"quantity":2,"status":"placed"}`, []string{"email"}},
		{"two missing required properties", `{"email":"ann@example.test"}`, []string{"quantity", "status"}},
		{"a wrong type", `{"email":"ann@example.test","quantity":"two","status":"placed"}`, []string{"quantity"}},
		{"a bound", `{"email":"ann@example.test","quantity":11,"status":"placed"}`, []string{"quantity"}},
		{"an enum", `{"email":"ann@example.test","quantity":2,"status":"gone"}`, []string{"status"}},
		{"a format", `{"email":"not an email","quantity":2,"status":"placed"}`, []string{"email"}},
		{"a forbidden additional property", `{"email":"ann@example.test","quantity":2,"status":"placed","coupon":"x"}`, []string{"coupon"}},
		{"a nested list path", `{"email":"ann@example.test","quantity":2,"status":"placed","items":[{"sku":"abc"},{"sku":"ab"}]}`, []string{"items.1.sku"}},
		{"a required property in a list item", `{"email":"ann@example.test","quantity":2,"status":"placed","items":[{}]}`, []string{"items.0.sku"}},
		{"an additional property in a list item", `{"email":"ann@example.test","quantity":2,"status":"placed","items":[{"sku":"abc","x":1}]}`, []string{"items.0.x"}},
		{"escaped pointer tokens", `{"email":"ann@example.test","quantity":2,"status":"placed","meta":{"a/b":1,"c~d":2}}`, []string{"meta.a/b", "meta.c~d"}},
		{"the root", `[1,2]`, []string{schemas.RootField}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			errorKeys(t, post(newApp(t), "/api/orders", tc.body).AssertUnprocessable(), tc.keys...)
		})
	}
}

func TestMessagesAreTheValidatorsInOrder(t *testing.T) {
	res := post(newApp(t), "/api/orders", `{"email":"ann@example.test","quantity":2,"status":"placed","items":[{"sku":"ab","x":1}]}`).
		AssertUnprocessable()
	res.AssertJSONPath("errors", map[string]any{
		"items.0.sku": []any{"minLength: got 2, want 3"},
		"items.0.x":   []any{"additional properties 'x' not allowed"},
	})
}

func TestAFailureFromABrowserFormRedirectsWithFlashedErrors(t *testing.T) {
	newApp(t).
		From("/form").
		WithHeader("Accept", "text/html").
		PostBody("/orders", "application/json", []byte(`{"quantity":11,"status":"placed","items":[{}]}`)).
		AssertRedirect("/form").
		AssertInvalid("email", "quantity", "items.0.sku")
}

func TestAUrlencodedFormIs415(t *testing.T) {
	newApp(t).
		WithHeader("Accept", "application/json").
		Post("/api/orders", url.Values{"email": {"ann@example.test"}}).
		AssertUnsupportedMediaType()
}

func TestMalformedOrEmptyJSONIs400(t *testing.T) {
	post(newApp(t), "/api/orders", `{"email":`).AssertBadRequest()
	post(newApp(t), "/api/orders", ``).AssertBadRequest()
	post(newApp(t), "/api/orders", `   `).AssertBadRequest()
}

func TestABodyOverTheLimitIs413(t *testing.T) {
	post(newApp(t), "/api/small", valid).AssertStatus(http.StatusRequestEntityTooLarge)
}

func TestAnIDNotNamedAtNewIs500(t *testing.T) {
	post(newApp(t), "/api/unnamed", `{}`).AssertStatus(http.StatusInternalServerError)
}

// A T with its own UnmarshalJSON would bind empty with no error, so it is
// refused as a mistake in code: 500 for a body the schema allows and for one
// it refuses alike.
func TestATypeWithItsOwnUnmarshalJSONIs500(t *testing.T) {
	c := newApp(t)
	post(c, "/api/inbound", `{"kind":"alert","message":"hot"}`).AssertStatus(http.StatusInternalServerError)
	post(c, "/api/inbound", `{"kind":"other"}`).AssertStatus(http.StatusInternalServerError)
}

// The refusal's error names the workaround.
func TestTheRefusalNamesTheWorkaround(t *testing.T) {
	var got error
	c := laraveltest.New(t, laravel.Options{
		Packages: []laravel.Package{schemas.New(registry(t, inboundDoc), inboundID)},
		Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Post("/inbound", func(r *web.Request) *web.Response {
				_, got = schemas.ValidateSchema[Inbound](r, inboundID)
				return web.Text("ok")
			})
		}},
	})
	post(c, "/api/inbound", `{"kind":"alert","message":"hot"}`).AssertOK()
	if got == nil {
		t.Fatal("ValidateSchema[Inbound] returned no error")
	}
	for _, want := range []string{"UnmarshalJSON", "ValidateSchema[struct{}]", "json.Unmarshal", inboundID} {
		if !strings.Contains(got.Error(), want) {
			t.Errorf("error %q does not name %q", got, want)
		}
	}
	if _, ok := got.(*web.Error); ok {
		t.Errorf("error is a *web.Error %v; want a plain error that renders as 500", got)
	}
}

// The workaround fills each shape, and the schema still refuses first.
func TestTheWorkaroundFillsEachShape(t *testing.T) {
	c := newApp(t)
	post(c, "/api/inbound/workaround", `{"kind":"snapshot","size":3}`).
		AssertOK().
		AssertJSONPath("Snapshot.size", float64(3)).
		AssertJSONPath("Alert", nil)
	post(c, "/api/inbound/workaround", `{"kind":"alert","message":"hot"}`).
		AssertOK().
		AssertJSONPath("Alert.message", "hot").
		AssertJSONPath("Snapshot", nil)
	errorKeys(t, post(c, "/api/inbound/workaround", `{"kind":"other"}`).AssertUnprocessable(), "kind")
}

// The schema reads the bytes as sent; TrimStrings changes only what binds.
func TestTheSchemaSeesTheBodyAsSentUnderTrimStrings(t *testing.T) {
	// "  Ann  " is seven characters as sent: over the schema's maxLength of
	// five, although trimmed it would be three.
	errorKeys(t, post(newApp(t), "/api/orders", `{"email":"ann@example.test","name":"  Ann  ","quantity":2,"status":"placed"}`).
		AssertUnprocessable(), "name")

	// " Ann " passes as sent, and binds trimmed.
	body := `{"email":"ann@example.test","name":" Ann ","quantity":2,"status":"placed"}`
	post(newApp(t), "/api/orders", body).
		AssertOK().
		AssertJSONPath("value.name", "Ann").
		AssertJSONPath("raw", body)
}

func start(packages ...laravel.Package) error {
	_, err := laravel.New(laravel.Options{
		Config:   laraveltest.Config(),
		Env:      config.NewEnv(nil),
		Packages: packages,
	})
	return err
}

func TestStartupRefusals(t *testing.T) {
	var fetched atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetched.Add(1)
		w.Header().Set("Content-Type", "application/schema+json")
		_, _ = io.WriteString(w, `{"type":"string"}`)
	}))
	defer server.Close()
	remote := `{"$id": "https://example.test/schema/remote/1.json", "$ref": "` + server.URL + `/s.json"}`

	cases := []struct {
		name string
		pkg  *schemas.Schemas
		want string
	}{
		{"a nil registry", schemas.New(nil, orderID), "the registry is nil"},
		{"no $id named", schemas.New(registry(t, orderDoc)), "no schema is named"},
		{"an $id the registry does not hold", schemas.New(registry(t, orderDoc), unnamed), "no schema with $id"},
		{"a fragment that does not resolve", schemas.New(registry(t, orderDoc), orderID+"#/$defs/Nothing"), "Nothing"},
		{"a $ref to an unregistered $id, never fetched", schemas.New(registry(t, remote), "https://example.test/schema/remote/1.json"), "nothing is fetched"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := start(tc.pkg)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error containing %q", err, tc.want)
			}
		})
	}
	if n := fetched.Load(); n != 0 {
		t.Fatalf("the server was fetched %d times; nothing may be fetched", n)
	}
}

func TestTheNamedSchemasStartAndFromReturnsThePackage(t *testing.T) {
	pkg := schemas.New(registry(t, orderDoc), orderID, itemID)
	app := laraveltest.New(t, laravel.Options{Packages: []laravel.Package{pkg}})
	if got := schemas.From(app.Context()); got != pkg {
		t.Fatalf("From returned %p, want the installed package %p", got, pkg)
	}
}

func TestDotPath(t *testing.T) {
	for pointer, want := range map[string]string{
		"":             schemas.RootField,
		"/items/0/sku": "items.0.sku",
		"/a~1b":        "a/b",
		"/c~0d":        "c~d",
		"/~01":         "~1",
	} {
		if got := schemas.DotPath(pointer); got != want {
			t.Errorf("DotPath(%q) = %q, want %q", pointer, got, want)
		}
	}
}
