package schemas_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"

	schemas "github.com/schemastud/laravel-go-data-schemas"
)

const (
	profile1 = "https://example.test/schema/profile/1.json"
	profile2 = "https://example.test/schema/profile/2.json"
	profile3 = "https://example.test/schema/profile/3.json"
	// Version 1 has a name; 2 renames it full_name; 3 adds a role with a
	// default. Each fixes its own version in schema, as whiffletree's
	// readings do.
	profile1Doc = `{
	"$id": "https://example.test/schema/profile/1.json",
	"type": "object",
	"required": ["schema", "name"],
	"additionalProperties": false,
	"properties": {
		"schema": {"const": "https://example.test/schema/profile/1.json"},
		"name": {"type": "string"}
	}
}`
	profile2Doc = `{
	"$id": "https://example.test/schema/profile/2.json",
	"type": "object",
	"required": ["schema", "full_name"],
	"additionalProperties": false,
	"properties": {
		"schema": {"const": "https://example.test/schema/profile/2.json"},
		"full_name": {"type": "string", "x-migrate-from": "name"}
	}
}`
	profile3Doc = `{
	"$id": "https://example.test/schema/profile/3.json",
	"type": "object",
	"required": ["schema", "full_name", "role"],
	"additionalProperties": false,
	"properties": {
		"schema": {"const": "https://example.test/schema/profile/3.json"},
		"full_name": {"type": "string", "minLength": 1},
		"role": {"enum": ["member", "admin"], "default": "member"}
	}
}`

	note1 = "https://example.test/schema/note/1.json"
	note2 = "https://example.test/schema/note/2.json"
	// Version 2 requires a title that version 1 never had and gives no
	// default: no rung reaches it.
	note1Doc = `{
	"$id": "https://example.test/schema/note/1.json",
	"type": "object",
	"required": ["schema", "text"],
	"properties": {
		"schema": {"const": "https://example.test/schema/note/1.json"},
		"text": {"type": "string"}
	}
}`
	note2Doc = `{
	"$id": "https://example.test/schema/note/2.json",
	"type": "object",
	"required": ["schema", "text", "title"],
	"properties": {
		"schema": {"const": "https://example.test/schema/note/2.json"},
		"text": {"type": "string"},
		"title": {"type": "string"}
	}
}`

	searchID  = "https://example.test/schema/search/1.json"
	searchDoc = `{
	"$id": "https://example.test/schema/search/1.json",
	"type": "object",
	"required": ["q"],
	"additionalProperties": false,
	"properties": {
		"q": {"type": "string", "minLength": 2},
		"page": {"type": "string", "pattern": "^[1-9][0-9]*$"},
		"tags": {"type": "array", "items": {"enum": ["new", "old"]}}
	}
}`

	cardID  = "https://example.test/schema/card/1.json"
	cardDoc = `{
	"$id": "https://example.test/schema/card/1.json",
	"type": "object",
	"required": ["title"],
	"properties": {"title": {"type": "string"}}
}`
)

// Profile is version 3, the one the door binds at.
type Profile struct {
	Schema   string `json:"schema"`
	FullName string `json:"full_name"`
	Role     string `json:"role"`
}

// Authorize refuses a request that says so, to prove a climbed body runs it.
func (Profile) Authorize(r *web.Request) error {
	if r.Header.Get("X-Deny") != "" {
		return &web.Error{Status: http.StatusForbidden, Message: "Denied."}
	}
	return nil
}

// Rules holds a check the schema can't say: nobody is called Mallory.
func (p *Profile) Rules() validation.Rules {
	return validation.For(p, rule.Field(&p.FullName, rule.NotIn("Mallory")))
}

// Guard and OtherGuard authorize; a form that embeds one is refused at a
// ladder door, since a climbed body could not run the embedded Authorize.
type Guard struct{}

func (Guard) Authorize(*web.Request) error { return nil }

type OtherGuard struct{}

func (*OtherGuard) Authorize(*web.Request) error { return nil }

type GuardedProfile struct {
	Guard
	Profile
}

// TwoGuards' embedded Authorize methods cancel out of its method set.
type TwoGuards struct {
	Guard
	*OtherGuard
	FullName string `json:"full_name"`
}

type Wrapper struct{ Guard }

type DeepGuard struct {
	Wrapper
	FullName string `json:"full_name"`
}

type Authorizer interface{ Authorize(*web.Request) error }

type InterfaceGuard struct {
	Authorizer
	FullName string `json:"full_name"`
}

// GuardedOrder embeds an authorizer too, against a schema with no door: the
// framework's own binding runs it, so it is not refused.
type GuardedOrder struct {
	Guard
	Order
}

// RequestRulesProfile's rules take the request: nobody is called Eve.
type RequestRulesProfile struct {
	FullName string `json:"full_name"`
	Role     string `json:"role"`
}

func (p *RequestRulesProfile) Rules(*web.Request) (validation.Rules, error) {
	return validation.For(p, rule.Field(&p.FullName, rule.NotIn("Eve"))), nil
}

type Note struct {
	Text  string `json:"text"`
	Title string `json:"title"`
}

type Search struct {
	Q    string   `json:"q"`
	Page string   `json:"page"`
	Tags []string `json:"tags"`
}

func ladderPackage(t testing.TB) *schemas.Schemas {
	t.Helper()
	reg := registry(t, profile1Doc, profile2Doc, profile3Doc, note1Doc, note2Doc, searchDoc, cardDoc, orderDoc)

	return schemas.New(reg, profile3, note2, searchID, cardID, orderID).
		Reads(schemas.Versions{Current: profile3, Older: []string{profile2, profile1}}).
		Reads(schemas.Versions{Current: note2, Older: []string{note1}})
}

func ladderRoutes(route *routing.Router, _ *config.Config) {
	route.Post("/profiles", answer[Profile](profile3))
	route.Post("/notes", answer[Note](note2))
	route.Post("/profiles/embedded", answer[GuardedProfile](profile3))
	route.Post("/profiles/two", answer[TwoGuards](profile3))
	route.Post("/profiles/deep", answer[DeepGuard](profile3))
	route.Post("/profiles/interface", answer[InterfaceGuard](profile3))
	route.Post("/profiles/request-rules", answer[RequestRulesProfile](profile3))
	route.Post("/orders", answer[GuardedOrder](orderID))
	route.Get("/search", func(r *web.Request) *web.Response {
		s, err := schemas.ValidateQuery[Search](r, searchID)
		if err != nil {
			return web.Fail(err)
		}
		return web.JSON(s)
	})
	card := func(r *web.Request) *web.Response {
		if r.URL.Query().Get("bad") != "" {
			return web.JSON(map[string]any{"title": 7})
		}
		return web.JSON(map[string]any{"title": "ok"})
	}
	route.Get("/card", card).Middleware(schemas.Responds(http.StatusOK, cardID))
	route.Get("/card/created", card).Middleware(schemas.Responds(http.StatusCreated, cardID))
}

func ladderApp(t testing.TB, opts ...laraveltest.Option) *laraveltest.Client {
	t.Helper()
	return laraveltest.New(t, laravel.Options{
		Packages: []laravel.Package{ladderPackage(t)},
		Routes:   laravel.Routes{API: ladderRoutes},
	}, opts...)
}

type bound[T any] struct {
	Value T      `json:"value"`
	Raw   string `json:"raw"`
}

func TestAnOldVersionIsClimbedAndBound(t *testing.T) {
	c := ladderApp(t)
	for _, tc := range []struct{ name, body string }{
		{"from 1, renamed and defaulted", `{"schema":"` + profile1 + `","name":"Ann"}`},
		{"from 2, defaulted", `{"schema":"` + profile2 + `","full_name":"Ann"}`},
		{"at 3, as sent", `{"schema":"` + profile3 + `","full_name":"Ann","role":"member"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := post(c, "/api/profiles", tc.body).AssertOK()
			got := res.JSON[bound[Profile]]()
			want := Profile{Schema: profile3, FullName: "Ann", Role: "member"}
			if got.Value != want {
				t.Fatalf("bound %+v, want %+v", got.Value, want)
			}
			if !strings.Contains(got.Raw, `"full_name":"Ann"`) || !strings.Contains(got.Raw, profile3) {
				t.Fatalf("the body reads afterwards as %s, want the climbed document", got.Raw)
			}
		})
	}
}

func TestAClimbedBodyStillRunsAuthorizeAndRules(t *testing.T) {
	c := ladderApp(t)
	c.WithHeader("X-Deny", "1").WithHeader("Accept", "application/json").
		PostBody("/api/profiles", "application/json", []byte(`{"schema":"`+profile1+`","name":"Ann"}`)).
		AssertStatus(http.StatusForbidden)
	res := post(c, "/api/profiles", `{"schema":"`+profile1+`","name":"Mallory"}`).AssertStatus(http.StatusUnprocessableEntity)
	errorKeys(t, res, "full_name")
}

func TestABodyFailingItsOwnVersionIs422KeyedByItsFields(t *testing.T) {
	res := post(ladderApp(t), "/api/profiles", `{"schema":"`+profile1+`","name":5}`).AssertStatus(http.StatusUnprocessableEntity)
	errorKeys(t, res, "name")
}

type versionAnswer struct {
	Error    string   `json:"error"`
	Accepted []string `json:"accepted"`
}

func TestAnUnreachableVersionIs422WithAccepted(t *testing.T) {
	c := ladderApp(t)
	for _, tc := range []struct{ name, path, body, named string }{
		{"a climb no rung completes", "/api/notes", `{"schema":"` + note1 + `","text":"hi"}`, note1},
		{"a version the door does not read", "/api/notes", `{"schema":"https://example.test/schema/note/9.json","text":"hi"}`, "note/9.json"},
		{"another schema's version", "/api/profiles", `{"schema":"` + note1 + `","text":"hi"}`, note1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := post(c, tc.path, tc.body).AssertStatus(http.StatusUnprocessableEntity)
			got := res.JSON[versionAnswer]()
			if !strings.Contains(got.Error, tc.named) {
				t.Fatalf("error %q does not name %s", got.Error, tc.named)
			}
			if len(got.Accepted) == 0 {
				t.Fatalf("no accepted list in %s", res.Body)
			}
		})
	}
	got := post(c, "/api/notes", `{"schema":"`+note1+`","text":"hi"}`).JSON[versionAnswer]()
	if want := []string{note1, note2}; !slices.Equal(got.Accepted, want) {
		t.Fatalf("accepted %q, want %q, oldest first", got.Accepted, want)
	}
	got = post(c, "/api/profiles", `{"schema":"nope"}`).JSON[versionAnswer]()
	if want := []string{profile1, profile2, profile3}; !slices.Equal(got.Accepted, want) {
		t.Fatalf("accepted %q, want %q", got.Accepted, want)
	}
}

func TestAccepted(t *testing.T) {
	pkg := ladderPackage(t)
	laraveltest.New(t, laravel.Options{Packages: []laravel.Package{pkg}})
	if got, want := pkg.Accepted(profile3), []string{profile1, profile2, profile3}; !slices.Equal(got, want) {
		t.Fatalf("Accepted = %q, want %q", got, want)
	}
	if got := pkg.Accepted(searchID); got != nil {
		t.Fatalf("Accepted of a schema with no door = %q, want nil", got)
	}
}

func TestLadderDoorRefusals(t *testing.T) {
	reg := func() *schemas.Schemas {
		return schemas.New(registry(t, profile1Doc, profile2Doc, profile3Doc, note1Doc, note2Doc), profile3, note2)
	}
	cases := []struct {
		name string
		v    schemas.Versions
		want string
	}{
		{"a current version not named at New", schemas.Versions{Current: profile2, Older: []string{profile1}}, "not one of the schemas named"},
		{"no older version", schemas.Versions{Current: profile3}, "names no older version"},
		{"another schema", schemas.Versions{Current: profile3, Older: []string{note1}}, "not an older version of the same schema"},
		{"a newer version", schemas.Versions{Current: note2, Older: []string{"https://example.test/schema/note/3.json"}}, "not an older version"},
		{"a version the registry lacks", schemas.Versions{Current: profile3, Older: []string{"https://example.test/schema/profile/0.json"}}, "does not hold"},
		{"a fragment", schemas.Versions{Current: profile3, Older: []string{profile1 + "#/properties/name"}}, "names a fragment"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := start(reg().Reads(tc.v))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

func TestAQueryIsValidatedThenBound(t *testing.T) {
	c := ladderApp(t)
	res := c.WithHeader("Accept", "application/json").Get("/api/search?q=go&page=2&tags[]=new&tags[]=old").AssertOK()
	got := res.JSON[Search]()
	if got.Q != "go" || got.Page != "2" || !slices.Equal(got.Tags, []string{"new", "old"}) {
		t.Fatalf("bound %+v", got)
	}

	res = c.WithHeader("Accept", "application/json").Get("/api/search?q=g&page=0&tags[]=blue&extra=1").AssertStatus(http.StatusBadRequest)
	errorKeys(t, res, "q", "page", "tags.0", "extra")
	res = c.WithHeader("Accept", "application/json").Get("/api/search").AssertStatus(http.StatusBadRequest)
	errorKeys(t, res, "q")
}

func TestQueryDocument(t *testing.T) {
	got := schemas.QueryDocument(map[string][]string{"a": {"1", "2"}, "b[]": {"x"}, "c[d]": {"y"}})
	if got["a"] != "2" {
		t.Fatalf("a = %v, want the last value", got["a"])
	}
	if list, ok := got["b"].([]any); !ok || len(list) != 1 || list[0] != "x" {
		t.Fatalf("b = %#v, want [x]", got["b"])
	}
	if got["c[d]"] != "y" {
		t.Fatalf("c[d] = %v, want the key as written", got["c[d]"])
	}
}

func TestAResponseFailingItsSchemaIs500InTestMode(t *testing.T) {
	c := ladderApp(t)
	c.WithHeader("Accept", "application/json").Get("/api/card").AssertOK()
	res := c.WithHeader("Accept", "application/json").Get("/api/card?bad=1").AssertStatus(http.StatusInternalServerError)
	got := res.JSON[struct {
		Error  string              `json:"error"`
		Fields map[string][]string `json:"fields"`
	}]()
	if !strings.Contains(got.Error, cardID) || len(got.Fields["title"]) == 0 {
		t.Fatalf("the 500 does not name the schema and the failing field: %s", res.Body)
	}
	// A route declaring only another status does not check a 200.
	c.WithHeader("Accept", "application/json").Get("/api/card/created?bad=1").AssertOK()
}

func TestAResponseIsNotCheckedOutsideTestMode(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.App.Env = config.Environment("production")
	cfg.App.URL = "http://example.com"
	c := laraveltest.New(t, laravel.Options{
		Config:   cfg,
		Packages: []laravel.Package{ladderPackage(t)},
		Routes:   laravel.Routes{API: ladderRoutes},
	})
	c.WithHeader("Accept", "application/json").Get("/api/card?bad=1").AssertOK()
}

func TestAFormEmbeddingAnAuthorizerIsRefusedAtALadderDoor(t *testing.T) {
	c := ladderApp(t)
	bodies := map[string]string{
		"a current body": `{"schema":"` + profile3 + `","full_name":"Ann","role":"member"}`,
		"an old body":    `{"schema":"` + profile1 + `","name":"Ann"}`,
	}
	for _, path := range []string{"/api/profiles/embedded", "/api/profiles/two", "/api/profiles/deep", "/api/profiles/interface"} {
		for name, body := range bodies {
			t.Run(path+" "+name, func(t *testing.T) {
				post(c, path, body).AssertStatus(http.StatusInternalServerError)
			})
		}
	}
	// No door: the framework's binding runs the embedded Authorize itself.
	post(c, "/api/orders", valid).AssertOK()
}

func TestTheEmbeddedAuthorizerRefusalNamesTheGap(t *testing.T) {
	pkg := ladderPackage(t)
	var got error
	app := laraveltest.New(t, laravel.Options{
		Packages: []laravel.Package{pkg},
		Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Post("/p", func(r *web.Request) *web.Response {
				_, got = schemas.ValidateSchema[TwoGuards](r, profile3)
				return web.Fail(got)
			})
		}},
	})
	post(app, "/api/p", `{"schema":"`+profile1+`","name":"Ann"}`).AssertStatus(http.StatusInternalServerError)
	if got == nil || !strings.Contains(got.Error(), "binding 05") || !strings.Contains(got.Error(), "TwoGuards.Guard") {
		t.Fatalf("got %v, want the refusal naming the embed and binding 05", got)
	}
}

func TestRulesTakingTheRequestRunOnAClimbedBody(t *testing.T) {
	c := ladderApp(t)
	post(c, "/api/profiles/request-rules", `{"schema":"`+profile1+`","name":"Ann"}`).AssertOK()
	res := post(c, "/api/profiles/request-rules", `{"schema":"`+profile1+`","name":"Eve"}`).AssertStatus(http.StatusUnprocessableEntity)
	errorKeys(t, res, "full_name")
}
