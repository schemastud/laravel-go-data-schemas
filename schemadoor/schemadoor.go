// Package schemadoor serves frozen schemas over HTTP, each at its own $id:
// PHP's SchemaDocumentController, SchemaDoorMount, ServedTier and
// SchemaDoorClaimsTheSite, as one Laravel for Go package.
//
// List it with the authority the schemas' $ids are minted on and the served
// chain:
//
//	served := jsonschema.NewServedChain(jsonschema.OpenFrozen(os.DirFS("schemas/frozen")))
//	schemadoor.New("https://example.com/schemas", served)
//
// A request for https://example.com/schemas/order/1.json answers the document
// the chain holds under that $id, with a strong ETag over the bytes served
// and the matched tier's Cache-Control. A miss is a 404 that no cache keeps.
package schemadoor

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	jsonschema "github.com/schemastud/go-json-schema"
)

// PublicCache is the default tier's Cache-Control. immutable is simply true
// here: a frozen $id can never legally change shape, so any cache, a CDN
// included, may keep the document forever without invalidation.
const PublicCache = "public, max-age=31536000, immutable"

// PrivateCache is the Cache-Control for a tier behind authentication: the
// same promise, but no shared cache may store the response and hand it to
// the next caller.
const PrivateCache = "private, max-age=31536000, immutable"

// DefaultTier is the key of the tier a door has when it is given none.
const DefaultTier = "host"

// A Tier is one mount of the door, chosen by the program, as PHP's
// data-schemas.served_tiers entries are.
type Tier struct {
	// Key names the tier; its route is data-schemas.document.<Key>, or
	// data-schemas.document for DefaultTier.
	Key string
	// Source is the chain this tier serves; nil serves the door's own. A
	// tenant's tier serves its own artifacts, never the host's.
	Source jsonschema.SchemaSource
	// Middleware runs before the door, such as authentication.
	Middleware []web.Middleware
	// Cache is the response's Cache-Control: PublicCache when empty. A tier
	// behind authentication says PrivateCache, or public would let a shared
	// cache disclose one caller's document to the next.
	Cache string
	// Domain constrains the tier to a host pattern, such as
	// "{tenant}.example.com". Empty, the tier takes the door's own host when
	// its authority has no path, and answers every host when it has one.
	Domain string
}

// Door is the package.
type Door struct {
	base   string
	served jsonschema.SchemaSource
	tiers  []Tier
}

// New returns the door for the absolute authority base (such as
// "https://example.com/schemas") serving served, with the given tiers, or the
// one public DefaultTier when none is given.
func New(base string, served jsonschema.ServedChain, tiers ...Tier) *Door {
	d := &Door{base: base, tiers: tiers}
	if served.Chain != nil {
		d.served = served
	}
	return d
}

// ClaimsTheSiteError is the refusal to start a door whose mount would catch
// every request to the site: PHP's SchemaDoorClaimsTheSite.
type ClaimsTheSiteError struct {
	// Origin is the authority's scheme and host (with any port), without
	// userinfo, path or query.
	Origin string
	// Tier is the key of the tier that would claim the site.
	Tier string
	// Domain is the host it would mount on, empty for every host.
	Domain string
}

func (e *ClaimsTheSiteError) Error() string {
	where := "EVERY host (the tier has no domain)"
	if e.Domain != "" {
		where = fmt.Sprintf("the app's own host [%s]", e.Domain)
	}
	return fmt.Sprintf("schemadoor: the authority is the path-less origin %s, so the schema door is a root catch-all, "+
		"and its %q tier would mount it on %s: a catch-all over the whole site. Give the door a path, "+
		"e.g. schemadoor.New(%q, ...). (A bare origin is only for a host that serves nothing but schemas, "+
		"constrained to that host.)", e.Origin, e.Tier, where, e.Origin+"/schemas")
}

// mount is where the door's routes go: the path pattern, and the domain a
// path-less authority is constrained to.
type mount struct {
	origin  string // scheme://host[:port], for messages
	path    string // "" for a path-less authority
	host    string // the authority's host, without port
	pattern string
}

func mountFor(base string) (mount, error) {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return mount{}, fmt.Errorf("schemadoor: the authority %q is not an absolute http(s) URL: "+
			"pass the origin and path the served $ids are minted on, such as https://example.com/schemas",
			redact(base))
	}
	path := strings.Trim(u.Path, "/")
	m := mount{origin: u.Scheme + "://" + u.Host, path: path, host: u.Hostname()}
	if path == "" {
		m.pattern = "/{path...}"
	} else {
		m.pattern = "/" + path + "/{path...}"
	}
	return m, nil
}

// redact leaves only what a message may show of a URL that did not parse as
// wanted: no userinfo, no query.
func redact(base string) string {
	if u, err := url.Parse(strings.TrimSpace(base)); err == nil {
		u.User, u.RawQuery, u.Fragment = nil, "", ""
		return u.String()
	}
	return "(unparsable)"
}

// claimsTheSite is PHP's SchemaDoorMount::claimsTheSite: a root catch-all
// claims the site when it answers every host, or the application's own.
func claimsTheSite(m mount, tierDomain, appURL string) bool {
	if m.path != "" {
		return false
	}
	if tierDomain == "" {
		return true
	}
	app, err := url.Parse(strings.TrimSpace(appURL))
	if err != nil || app.Hostname() == "" {
		return false
	}
	return strings.EqualFold(bareHost(tierDomain), bareHost(app.Hostname()))
}

func bareHost(host string) string {
	host = strings.TrimSpace(host)
	if !strings.HasPrefix(host, "[") {
		if i := strings.LastIndex(host, ":"); i >= 0 && !strings.Contains(host[i+1:], ":") {
			host = host[:i]
		}
	}
	return strings.TrimSuffix(host, ".")
}

// resolved is a tier with its defaults filled in.
type resolved struct {
	Tier
	source jsonschema.SchemaSource
}

// Register mounts each tier's route, and refuses to start the application
// when the authority is not absolute, no chain is served, or a tier's mount
// would claim the whole site.
func (d *Door) Register(app *laravel.Registrar) error {
	m, err := mountFor(d.base)
	if err != nil {
		return err
	}
	tiers := d.tiers
	if len(tiers) == 0 {
		tiers = []Tier{{Key: DefaultTier}}
	}
	var out []resolved
	seen := map[string]bool{}
	for _, t := range tiers {
		if t.Key == "" {
			return errors.New("schemadoor: a tier has no Key")
		}
		if seen[t.Key] {
			return fmt.Errorf("schemadoor: the tier %q is declared twice", t.Key)
		}
		seen[t.Key] = true
		if t.Cache == "" {
			t.Cache = PublicCache
		}
		if t.Domain == "" && m.path == "" {
			t.Domain = m.host
		}
		source := t.Source
		if source == nil {
			source = d.served
		}
		if source == nil {
			return fmt.Errorf("schemadoor: the tier %q serves nothing: pass schemadoor.New a served chain, or the tier a Source", t.Key)
		}
		if claimsTheSite(m, t.Domain, app.Config().App.URL) {
			return &ClaimsTheSiteError{Origin: m.origin, Tier: t.Key, Domain: t.Domain}
		}
		out = append(out, resolved{Tier: t, source: source})
	}

	app.Bare(func(route *routing.Router, _ *config.Config) {
		for _, t := range out {
			r := route
			if t.Domain != "" {
				r = r.Domain(t.Domain)
			}
			if len(t.Middleware) > 0 {
				r = r.Middleware(t.Middleware...)
			}
			r.Get(m.pattern, serve(t.source, t.Cache)).Name(RouteName(t.Key))
		}
	})
	return nil
}

// RouteName is the name of a tier's route.
func RouteName(key string) string {
	if key == DefaultTier {
		return "data-schemas.document"
	}
	return "data-schemas.document." + key
}

// serve answers the document under the request's own URL (scheme, host and
// path; the query is ignored), never under the configured authority, so a
// tier answers only the $ids minted on the host it was asked on.
func serve(source jsonschema.SchemaSource, cache string) web.Handler {
	return func(r *web.Request) *web.Response {
		id := r.Root() + r.URL.Path
		body, ok, err := source.Get(id)
		if err != nil {
			return bare(http.StatusInternalServerError)
		}
		if !ok {
			// An artifact may be registered later, so a miss is never cached.
			return bare(http.StatusNotFound)
		}
		// A strong ETag over the served bytes: not jsonschema.Fingerprint,
		// which leaves out $id, title and description, right for drift and
		// wrong for byte identity.
		sum := sha256.Sum256(body)
		etag := `"` + hex.EncodeToString(sum[:]) + `"`
		header := http.Header{}
		header.Set("Content-Type", "application/schema+json")
		header.Set("Cache-Control", cache)
		header.Set("ETag", etag)
		if matches(r.Header.Get("If-None-Match"), etag) {
			return &web.Response{Status: http.StatusNotModified, Header: header}
		}
		return &web.Response{Status: http.StatusOK, Header: header, Body: body}
	}
}

func bare(status int) *web.Response {
	header := http.Header{}
	header.Set("Cache-Control", "no-store")
	return &web.Response{Status: status, Header: header}
}

// matches reports whether an If-None-Match header names etag, or is "*".
func matches(ifNoneMatch, etag string) bool {
	if strings.TrimSpace(ifNoneMatch) == "*" {
		return true
	}
	for tag := range strings.SplitSeq(ifNoneMatch, ",") {
		if strings.TrimSpace(tag) == etag {
			return true
		}
	}
	return false
}
