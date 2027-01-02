package schemadoor_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/laraveltest"
	"go.laravel.com/web"
	"go.laravel.com/webtest"

	jsonschema "github.com/schemastud/go-json-schema"

	"github.com/schemastud/laravel-go-data-schemas/schemadoor"
)

const base = "https://app.example.test/schemas"

// store freezes each document into a directory of its own and returns the
// read-only store over it.
func store(t *testing.T, docs ...string) *jsonschema.FrozenStore {
	t.Helper()
	dir := t.TempDir()
	w, err := jsonschema.NewFrozenDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range docs {
		if _, err := w.Register([]byte(doc)); err != nil {
			t.Fatal(err)
		}
	}
	return jsonschema.OpenFrozen(os.DirFS(dir))
}

func doc(id, title string) string {
	return `{"$schema":"https://json-schema.org/draft/2020-12/schema","$id":"` + id + `","title":"` + title +
		`","type":"object","properties":{"name":{"type":"string"}}}`
}

func door(t *testing.T, d *schemadoor.Door) *laraveltest.Client {
	t.Helper()
	return laraveltest.New(t, laravel.Options{Packages: []laravel.Package{d}},
		laraveltest.Env(map[string]string{"APP_URL": "https://app.example.test"}))
}

// served is what the chain holds under id, the bytes the door must answer.
func served(t *testing.T, s jsonschema.SchemaSource, id string) []byte {
	t.Helper()
	b, ok, err := s.Get(id)
	if err != nil || !ok {
		t.Fatalf("the store does not hold %s: %v", id, err)
	}
	return b
}

func etagOf(b []byte) string {
	sum := sha256.Sum256(b)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

func wantStatus(t *testing.T, res *webtest.Response, status int) {
	t.Helper()
	if res.Status != status {
		t.Fatalf("status %d, want %d; body %q", res.Status, status, res.Body)
	}
}

func TestItServesTheDocumentAtItsOwnID(t *testing.T) {
	id := base + "/thing/1.json"
	s := store(t, doc(id, "Thing"))
	res := door(t, schemadoor.New(base, jsonschema.NewServedChain(s))).Get(id)

	wantStatus(t, res, http.StatusOK)
	if got := res.Header.Get("Content-Type"); got != "application/schema+json" {
		t.Fatalf("Content-Type %q", got)
	}
	want := served(t, s, id)
	if res.Body != string(want) {
		t.Fatalf("body %s, want the frozen bytes %s", res.Body, want)
	}
	etag := res.Header.Get("ETag")
	if etag != etagOf(want) {
		t.Fatalf("ETag %s, want the sha256 of the served bytes %s", etag, etagOf(want))
	}
	if strings.HasPrefix(etag, "W/") {
		t.Fatalf("ETag %s is weak", etag)
	}
	cache := res.Header.Get("Cache-Control")
	for _, part := range []string{"public", "max-age=31536000", "immutable"} {
		if !strings.Contains(cache, part) {
			t.Fatalf("Cache-Control %q has no %s", cache, part)
		}
	}
}

func TestItIgnoresTheQueryAndOffersNoAlias(t *testing.T) {
	id := base + "/thing/1.json"
	c := door(t, schemadoor.New(base, jsonschema.NewServedChain(store(t, doc(id, "Thing")))))
	wantStatus(t, c.Get(id+"?resolve=inline"), http.StatusOK)
	wantStatus(t, c.Get(base+"/thing/latest"), http.StatusNotFound)
	wantStatus(t, c.Get(base+"/thing/versions"), http.StatusNotFound)
}

func TestAMissIsABareUncached404(t *testing.T) {
	c := door(t, schemadoor.New(base, jsonschema.NewServedChain(store(t))))
	res := c.Get(base + "/nope/1.json")
	wantStatus(t, res, http.StatusNotFound)
	if got := res.Header.Get("Cache-Control"); !strings.Contains(got, "no-store") {
		t.Fatalf("a miss says Cache-Control %q", got)
	}
	if res.Body != "" {
		t.Fatalf("a miss has a body: %q", res.Body)
	}
}

// The $id is the request's own URL, not the authority the door was given.
func TestTheIDIsTheRequestsOwnURL(t *testing.T) {
	id := base + "/thing/1.json"
	c := door(t, schemadoor.New(base, jsonschema.NewServedChain(store(t, doc(id, "Thing")))))
	wantStatus(t, c.Get("http://app.example.test/schemas/thing/1.json"), http.StatusNotFound)
}

func TestAConditionalGETIsNotModified(t *testing.T) {
	id := base + "/thing/1.json"
	s := store(t, doc(id, "Thing"))
	c := door(t, schemadoor.New(base, jsonschema.NewServedChain(s)))
	etag := c.Get(id).Header.Get("ETag")

	res := c.WithHeader("If-None-Match", etag).Get(id)
	wantStatus(t, res, http.StatusNotModified)
	if res.Body != "" {
		t.Fatalf("a 304 has a body: %q", res.Body)
	}
	if got := res.Header.Get("ETag"); got != etag {
		t.Fatalf("the 304's ETag %s, want %s", got, etag)
	}

	wantStatus(t, c.WithHeader("If-None-Match", `"other", `+etag).Get(id), http.StatusNotModified)
	wantStatus(t, c.WithHeader("If-None-Match", "*").Get(id), http.StatusNotModified)
	wantStatus(t, c.WithHeader("If-None-Match", `"other"`).Get(id), http.StatusOK)
	wantStatus(t, c.WithHeader("If-None-Match", "W/"+etag).Get(id), http.StatusOK)
}

// The ticket's case: the fingerprint leaves out $id, title and description,
// so two documents can share it; their ETags must still differ.
func TestEqualFingerprintsWithDifferentBytesGetDifferentETags(t *testing.T) {
	a, b := base+"/a/1.json", base+"/b/1.json"
	s := store(t, doc(a, "A"), doc(b, "B"))
	fa, err := jsonschema.Fingerprint(served(t, s, a))
	if err != nil {
		t.Fatal(err)
	}
	fb, err := jsonschema.Fingerprint(served(t, s, b))
	if err != nil {
		t.Fatal(err)
	}
	if fa != fb {
		t.Fatalf("the fixtures' fingerprints differ (%s, %s): the test proves nothing", fa, fb)
	}

	c := door(t, schemadoor.New(base, jsonschema.NewServedChain(s)))
	ea, eb := c.Get(a).Header.Get("ETag"), c.Get(b).Header.Get("ETag")
	if ea == "" || ea == eb {
		t.Fatalf("ETags %s and %s, want two different ones", ea, eb)
	}
	if strings.Contains(ea, fa) {
		t.Fatalf("the ETag %s carries the fingerprint", ea)
	}
}

type requireToken struct{}

func (requireToken) Handle(r *web.Request, next web.Next) *web.Response {
	if r.Header.Get("Authorization") != "Bearer secret" {
		return &web.Response{Status: http.StatusUnauthorized, Header: http.Header{}}
	}
	return next(r)
}

// Each tier's Cache-Control, and the disclosure case: a tenant's tier never
// answers public, and the host tier is unchanged beside it.
func TestEachTierAnswersItsOwnCacheControl(t *testing.T) {
	hostID := base + "/host-thing/1.json"
	tenantID := "https://acme.example.test/schemas/acme-thing/1.json"
	d := schemadoor.New(base, jsonschema.NewServedChain(store(t, doc(hostID, "Host"))),
		schemadoor.Tier{Key: schemadoor.DefaultTier, Domain: "app.example.test"},
		schemadoor.Tier{
			Key:        "tenant",
			Domain:     "acme.example.test",
			Source:     store(t, doc(tenantID, "Acme")),
			Middleware: []web.Middleware{requireToken{}},
			Cache:      schemadoor.PrivateCache,
		},
	)
	c := door(t, d)

	host := c.Get(hostID)
	wantStatus(t, host, http.StatusOK)
	if got := host.Header.Get("Cache-Control"); got != schemadoor.PublicCache {
		t.Fatalf("host tier Cache-Control %q", got)
	}

	wantStatus(t, c.Get(tenantID), http.StatusUnauthorized)
	tenant := c.WithHeader("Authorization", "Bearer secret").Get(tenantID)
	wantStatus(t, tenant, http.StatusOK)
	got := tenant.Header.Get("Cache-Control")
	if !strings.Contains(got, "private") || strings.Contains(got, "public") {
		t.Fatalf("tenant tier Cache-Control %q", got)
	}
	if tenant.Request == nil || tenant.Request.Route().Name != "data-schemas.document.tenant" {
		t.Fatal("the tenant host was not answered by the tenant tier's route")
	}
}

// A tenant's authority is never answered from another tier's chain, and its
// miss is not cached.
func TestOneTiersAuthorityIsNeverAnsweredFromAnother(t *testing.T) {
	d := schemadoor.New(base, jsonschema.NewServedChain(store(t)),
		schemadoor.Tier{Key: "alpha", Domain: "alpha.example.test", Source: store(t), Cache: schemadoor.PrivateCache},
		schemadoor.Tier{Key: "beta", Domain: "beta.example.test", Source: store(t, doc("https://alpha.example.test/schemas/shared/1.json", "BETA ONLY")), Cache: schemadoor.PrivateCache},
	)
	res := door(t, d).Get("https://alpha.example.test/schemas/shared/1.json")
	wantStatus(t, res, http.StatusNotFound)
	if strings.Contains(res.Body, "BETA ONLY") || !strings.Contains(res.Header.Get("Cache-Control"), "no-store") {
		t.Fatalf("alpha's miss: %q, Cache-Control %q", res.Body, res.Header.Get("Cache-Control"))
	}
}

// A tenant subdomain matches the tenant tier even when an undomained tier is
// declared first: the failure PHP's ServedTierDoorTest exists for.
func TestADomainedTierWinsOverAnUndomainedOneDeclaredFirst(t *testing.T) {
	id := "https://acme.app.example.test/schemas/thing/1.json"
	d := schemadoor.New(base, jsonschema.NewServedChain(store(t)),
		schemadoor.Tier{Key: schemadoor.DefaultTier},
		schemadoor.Tier{Key: "tenant", Domain: "{tenant}.app.example.test", Source: store(t, doc(id, "Acme")), Cache: schemadoor.PrivateCache},
	)
	res := door(t, d).Get(id)
	wantStatus(t, res, http.StatusOK)
	if name := res.Request.Route().Name; name != "data-schemas.document.tenant" {
		t.Fatalf("matched %s", name)
	}
}

// boot builds the application without laraveltest, so a refusal is an error
// to read rather than a failed test.
func boot(appURL string, d *schemadoor.Door) error {
	app, err := laravel.New(laravel.Options{
		Config:   &config.Config{App: config.App{URL: appURL}},
		Packages: []laravel.Package{d},
	})
	if err == nil {
		_ = app.Close()
	}
	return err
}

func TestARootDoorThatWouldClaimTheSiteIsRefused(t *testing.T) {
	empty := jsonschema.NewServedChain(jsonschema.NewChain())
	cases := map[string]struct {
		base, appURL string
		tiers        []schemadoor.Tier
	}{
		"the authority is the app's own origin":        {"https://app.example.test", "https://app.example.test", nil},
		"a trailing slash is still path-less":          {"https://app.example.test/", "https://app.example.test", nil},
		"the port does not separate them":              {"http://localhost:9000", "http://localhost:8000", nil},
		"a tier constrained to the app host":           {"https://schemas.example.test", "https://app.example.test", []schemadoor.Tier{{Key: "public", Domain: "app.example.test"}}},
		"a tier constrained to the app host, any case": {"https://schemas.example.test", "https://app.example.test", []schemadoor.Tier{{Key: "public", Domain: "APP.example.test."}}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := boot(tc.appURL, schemadoor.New(tc.base, empty, tc.tiers...))
			var refused *schemadoor.ClaimsTheSiteError
			if !errors.As(err, &refused) {
				t.Fatalf("booted, or refused otherwise: %v", err)
			}
			if !strings.Contains(err.Error(), "/schemas") {
				t.Fatalf("the refusal does not say how to fix it: %v", err)
			}
		})
	}
}

func TestTheRefusalNamesTheOriginOnly(t *testing.T) {
	err := boot("https://app.example.test", schemadoor.New("https://user:s3cret@app.example.test?token=abc", jsonschema.NewServedChain(jsonschema.NewChain())))
	var refused *schemadoor.ClaimsTheSiteError
	if !errors.As(err, &refused) {
		t.Fatalf("not refused: %v", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "https://app.example.test/schemas") || strings.Contains(msg, "s3cret") || strings.Contains(msg, "token=abc") {
		t.Fatalf("the refusal: %s", msg)
	}
}

func TestEveryOtherAuthorityMounts(t *testing.T) {
	cases := map[string]struct {
		base, appURL string
		tiers        []schemadoor.Tier
		id           string
	}{
		"a path-shaped door on the app's host": {"https://app.example.test/schemas", "https://app.example.test", nil, "https://app.example.test/schemas/x/1.json"},
		"a path-less door on its own host":     {"https://schemas.example.test", "https://app.example.test", nil, "https://schemas.example.test/x/1.json"},
		"the app's origin, a tier elsewhere":   {"http://localhost", "http://localhost", []schemadoor.Tier{{Key: "public", Domain: "schemas.localhost.test"}}, "http://schemas.localhost.test/x/1.json"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := store(t, doc(tc.id, "X"))
			c := laraveltest.New(t, laravel.Options{Packages: []laravel.Package{schemadoor.New(tc.base, jsonschema.NewServedChain(s), tc.tiers...)}},
				laraveltest.Env(map[string]string{"APP_URL": tc.appURL}))
			wantStatus(t, c.Get(tc.id), http.StatusOK)
		})
	}
}

// A path-less door is constrained to its own host, so the site's other
// routes on the app's host are untouched.
func TestAPathLessDoorAnswersOnlyItsHost(t *testing.T) {
	id := "https://schemas.example.test/x/1.json"
	c := door(t, schemadoor.New("https://schemas.example.test", jsonschema.NewServedChain(store(t, doc(id, "X")))))
	wantStatus(t, c.Get(id), http.StatusOK)
	wantStatus(t, c.Get("https://app.example.test/x/1.json"), http.StatusNotFound)
}

func TestADoorWithNothingToServeOrNowhereToMountIsRefused(t *testing.T) {
	empty := jsonschema.NewServedChain(jsonschema.NewChain())
	for name, err := range map[string]error{
		"a relative authority": boot("https://app.example.test", schemadoor.New("/schemas", empty)),
		"no chain":             boot("https://app.example.test", schemadoor.New(base, jsonschema.ServedChain{})),
		"a tier with no key":   boot("https://app.example.test", schemadoor.New(base, empty, schemadoor.Tier{})),
		"a key twice":          boot("https://app.example.test", schemadoor.New(base, empty, schemadoor.Tier{Key: "a"}, schemadoor.Tier{Key: "a"})),
	} {
		if err == nil {
			t.Errorf("%s: booted", name)
		}
	}
}
