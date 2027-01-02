package schemas_test

import (
	"context"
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
	"go.laravel.com/webtest"

	popcorn "github.com/stephenr85/go-popcorn/registry"

	schemas "github.com/schemastud/laravel-go-data-schemas"
)

// realms is the program's index: one registry at beam.realm, whose entry
// beam.realm.vault only the actor "admin" may see.
func realms(t *testing.T) *popcorn.RegistryIndex {
	t.Helper()
	ctx := t.Context()
	realm := popcorn.NewBasicRegistry[string](popcorn.Reject,
		popcorn.WithName("realms"),
		popcorn.WithAuthorizer(popcorn.AuthorizerFunc(func(ctx context.Context, key popcorn.Key) bool {
			if key.String() != "beam.realm.vault" {
				return true
			}
			actor, _ := popcorn.ActorFrom(ctx)
			return actor == "admin"
		})),
	)
	for _, key := range []string{"beam.realm.overlays", "beam.realm.vault"} {
		if err := realm.Register(ctx, popcorn.MustParseKey(key), key); err != nil {
			t.Fatal(err)
		}
	}
	index := popcorn.NewRegistryIndex()
	if err := index.Register(ctx, popcorn.MustParseKey("beam.realm"), realm); err != nil {
		t.Fatal(err)
	}
	return index
}

// RealmForm names a realm the program's registries must hold.
type RealmForm struct {
	Realm string `json:"realm"`
}

var realmIndex *popcorn.RegistryIndex

func (f *RealmForm) Rules() validation.Rules {
	return validation.For(f, rule.Field(&f.Realm, rule.Required, schemas.ExistsInRegistry(realmIndex, "beam.realm")))
}

// realmApp serves POST /realms, whose middleware puts the request's actor,
// read from X-Actor, into its context, as a program's authentication would.
func realmApp(t *testing.T) *laraveltest.Client {
	t.Helper()
	realmIndex = realms(t)
	actor := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		if name := r.Header.Get("X-Actor"); name != "" {
			r = r.WithContext(popcorn.WithActor(r.Context(), name))
		}
		return next(r)
	})
	return laraveltest.New(t, laravel.Options{
		Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Post("/realms", func(r *web.Request) *web.Response {
				form, err := r.Validate[RealmForm]()
				if err != nil {
					return web.Fail(err)
				}
				return web.JSON(form)
			}).Middleware(actor)
		}},
	})
}

func postRealm(c *laraveltest.Client, actor, body string) *webtest.Response {
	req := c.WithHeader("Accept", "application/json")
	if actor != "" {
		req = req.WithHeader("X-Actor", actor)
	}
	return req.PostBody("/api/realms", "application/json", []byte(body))
}

func realmErrors(t *testing.T, res *webtest.Response) []string {
	t.Helper()
	if res.Status != http.StatusUnprocessableEntity {
		t.Fatalf("status %d, want 422; body %s", res.Status, res.Body)
	}
	return res.JSON[struct {
		Errors map[string][]string `json:"errors"`
	}]().Errors["realm"]
}

func TestExistsInRegistry(t *testing.T) {
	c := realmApp(t)
	missing := []string{"The realm is not a registered key under `beam.realm`."}

	t.Run("a held key passes", func(t *testing.T) {
		res := postRealm(c, "", `{"realm":"beam.realm.overlays"}`)
		if res.Status != http.StatusOK {
			t.Fatalf("status %d; body %s", res.Status, res.Body)
		}
	})

	t.Run("a missing key fails", func(t *testing.T) {
		if got := realmErrors(t, postRealm(c, "", `{"realm":"beam.realm.nowhere"}`)); !slices.Equal(got, missing) {
			t.Fatalf("errors %q, want %q", got, missing)
		}
	})

	t.Run("a hidden key fails exactly as a missing one", func(t *testing.T) {
		for _, actor := range []string{"", "guest"} {
			if got := realmErrors(t, postRealm(c, actor, `{"realm":"beam.realm.vault"}`)); !slices.Equal(got, missing) {
				t.Fatalf("actor %q: errors %q, want the missing key's %q", actor, got, missing)
			}
		}
	})

	t.Run("the actor who may see it passes", func(t *testing.T) {
		res := postRealm(c, "admin", `{"realm":"beam.realm.vault"}`)
		if res.Status != http.StatusOK {
			t.Fatalf("status %d; body %s", res.Status, res.Body)
		}
	})

	t.Run("a key outside the prefix fails, segment-wise", func(t *testing.T) {
		for _, value := range []string{"beam.realms", "beam", "other.realm.overlays"} {
			if got := realmErrors(t, postRealm(c, "admin", `{"realm":"`+value+`"}`)); !slices.Equal(got, missing) {
				t.Fatalf("%s: errors %q", value, got)
			}
		}
	})

	t.Run("an illegal key fails before any registry is asked", func(t *testing.T) {
		for _, body := range []string{`{"realm":"Beam.Realm"}`, `{"realm":"beam..realm"}`} {
			got := realmErrors(t, postRealm(c, "", body))
			if len(got) != 1 || !strings.HasPrefix(got[0], "The realm is not a legal registry key") {
				t.Fatalf("%s: errors %q", body, got)
			}
		}
	})
}

func TestExistsInRegistryContainsAndValues(t *testing.T) {
	index := realms(t)
	ctx := t.Context()
	admin := popcorn.WithActor(ctx, "admin")

	rel := schemas.ExistsInRegistry(index, "beam.realm", schemas.Relative())
	for _, c := range []struct {
		ctx   context.Context
		value any
		want  bool
	}{
		{ctx, "overlays", true},
		{ctx, "vault", false},
		{admin, "vault", true},
		{ctx, "beam.realm.overlays", false}, // relative: a suffix only
		{ctx, 7, false},
	} {
		got, err := rel.Contains(c.ctx, c.value)
		if err != nil || got != c.want {
			t.Fatalf("Contains(%v) = %v, %v; want %v", c.value, got, err, c.want)
		}
	}

	for _, c := range []struct {
		ctx  context.Context
		rule *schemas.RegistryRule
		want []string
	}{
		{ctx, schemas.ExistsInRegistry(index, "beam.realm"), []string{"beam.realm.overlays"}},
		{admin, schemas.ExistsInRegistry(index, "beam.realm"), []string{"beam.realm.overlays", "beam.realm.vault"}},
		{admin, rel, []string{"overlays", "vault"}},
		{admin, schemas.ExistsInRegistry(index, "beam.realm", schemas.Where(func(k popcorn.Key) bool {
			return k.String() != "beam.realm.overlays"
		})), []string{"beam.realm.vault"}},
	} {
		got, err := c.rule.Values(c.ctx)
		if err != nil || !slices.Equal(got, c.want) {
			t.Fatalf("Values = %q, %v; want %q", got, err, c.want)
		}
	}
}

func TestExistsInRegistryActorFrom(t *testing.T) {
	index := realms(t)
	type userKey struct{}
	r := schemas.ExistsInRegistry(index, "beam.realm", schemas.ActorFrom(func(ctx context.Context) any {
		if user, ok := ctx.Value(userKey{}).(string); ok {
			return user
		}
		return nil
	}))
	ctx := t.Context()
	if ok, _ := r.Contains(ctx, "beam.realm.vault"); ok {
		t.Fatal("a guest must not see the vault")
	}
	if ok, _ := r.Contains(context.WithValue(ctx, userKey{}, "admin"), "beam.realm.vault"); !ok {
		t.Fatal("the signed-in admin must see the vault")
	}
}

func TestExistsInRegistryProgramMistakes(t *testing.T) {
	ctx := t.Context()
	if _, err := schemas.ExistsInRegistry(realms(t), "beam.other").Contains(ctx, "beam.other.x"); err == nil ||
		!strings.Contains(err.Error(), `no registry in the index claims "beam.other"`) {
		t.Fatalf("got %v", err)
	}
	if _, err := schemas.ExistsInRegistry(nil, "beam.realm").Contains(ctx, "beam.realm.x"); err == nil {
		t.Fatal("a nil index must be an error")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("an illegal prefix must panic")
		}
	}()
	schemas.ExistsInRegistry(realms(t), "Beam")
}
