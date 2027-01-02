package schemas

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"go.laravel.com/validation"

	"github.com/stephenr85/go-popcorn/registry"
)

// RegistryRule is the validation rule [ExistsInRegistry] returns: the value
// must be a key at or under its prefix that some registry of the program's
// go-popcorn RegistryIndex holds, and that the request's actor may see.
type RegistryRule struct {
	index    *registry.RegistryIndex
	prefix   registry.Key
	relative bool
	where    func(registry.Key) bool
	actor    func(context.Context) any
}

// RegistryRuleOption changes what an [ExistsInRegistry] rule accepts.
type RegistryRuleOption func(*RegistryRule)

// Relative reads the value as the key's suffix under the prefix: under
// "beam.realm", the value "overlays" is the key "beam.realm.overlays", and the
// prefix itself is not accepted.
func Relative() RegistryRuleOption {
	return func(r *RegistryRule) { r.relative = true }
}

// Where narrows the accepted keys to those fn accepts. fn is asked only about
// a key the actor can see.
func Where(fn func(registry.Key) bool) RegistryRuleOption {
	return func(r *RegistryRule) { r.where = fn }
}

// ActorFrom derives the actor the registries' authorizers are asked about from
// the request's context, such as the signed-in user:
//
//	schemas.ActorFrom(func(ctx context.Context) any { return auth.User[models.User](ctx) })
//
// Without it the rule asks with the actor the context already carries
// (registry.WithActor, set by the program's middleware), or with none.
func ActorFrom(fn func(context.Context) any) RegistryRuleOption {
	return func(r *RegistryRule) { r.actor = fn }
}

// ExistsInRegistry returns a rule that the field's value is a key at or under
// prefix held by a registry in index, the program's go-popcorn RegistryIndex:
//
//	rule.Field(&f.Realm, schemas.ExistsInRegistry(index, "beam.realm"))
//
// The value is routed through index.RouteTo to the registry that claims it
// and checked with that registry's Has under the request's actor (see
// [ActorFrom]). It is never read unfiltered: a gated entry the actor cannot
// see fails with the same message as a key no registry holds, so the answer
// tells nobody it exists. Prefix scope is segment-wise: "beam.realms" is not
// under "beam.realm".
//
// A value that is not a legal key (or not a string) fails with a message
// saying so, before any registry is asked. Two mistakes are the program's,
// not the client's, and are errors that render as 500: an index that is nil,
// and a prefix no registry in the index claims. ExistsInRegistry panics when
// prefix is not a legal key, a mistake in code.
func ExistsInRegistry(index *registry.RegistryIndex, prefix string, options ...RegistryRuleOption) *RegistryRule {
	r := &RegistryRule{index: index, prefix: registry.MustParseKey(prefix)}
	for _, option := range options {
		option(r)
	}

	return r
}

// Validate implements validation.Rule.
func (r *RegistryRule) Validate(ctx context.Context, field validation.Field) error {
	key, legal := r.Key(field.Value)
	if !legal {
		return field.Fail("The :attribute is not a legal registry key: expected dot-separated lowercase " +
			"segments, e.g. `beam.realm.overlays`. Segments may join groups with `-`, `_` or `:`, " +
			"but never lead, trail or double one.")
	}

	ctx = r.withActor(ctx)
	if err := r.usable(ctx); err != nil {
		return err
	}
	if !r.accepts(ctx, key) {
		return field.Fail(fmt.Sprintf("The :attribute is not a registered key under `%s`.", r.prefix))
	}

	return nil
}

// Key returns the registry key value names, with the prefix put before it
// when the rule is [Relative], and whether value is a legal key at all. It
// asks no registry.
func (r *RegistryRule) Key(value any) (registry.Key, bool) {
	s, ok := value.(string)
	if !ok {
		return registry.Key{}, false
	}
	key, ok := registry.TryParseKey(s)
	if !ok || !r.relative {
		return key, ok
	}
	key, err := registry.KeyFromSegments(append(r.prefix.Segments(), key.Segments()...)...)

	return key, err == nil
}

// Contains reports whether the rule accepts value for ctx's actor. The error
// is the program's mistake [ExistsInRegistry] names, not a refusal.
func (r *RegistryRule) Contains(ctx context.Context, value any) (bool, error) {
	key, legal := r.Key(value)
	if !legal {
		return false, nil
	}
	ctx = r.withActor(ctx)
	if err := r.usable(ctx); err != nil {
		return false, err
	}

	return r.accepts(ctx, key), nil
}

// Values lists the values the rule accepts for ctx's actor, sorted, in the
// spelling the client sends (suffixes when [Relative]): the vocabulary for a
// schema's enum or a route's documentation. It is one actor's: work it out
// again for each audience, and never reuse one actor's list for another. An
// empty list means nothing is accepted.
func (r *RegistryRule) Values(ctx context.Context) ([]string, error) {
	ctx = r.withActor(ctx)
	if err := r.usable(ctx); err != nil {
		return nil, err
	}

	_, owner, _ := r.index.RouteTo(ctx, r.prefix)
	registries := append([]registry.Index{owner}, r.index.Matches(ctx, r.prefix)...)
	var values []string
	for _, reg := range registries {
		if reg == nil || reg == registry.Index(r.index) {
			continue
		}
		for _, key := range reg.Keys(ctx) {
			if r.accepts(ctx, key) {
				values = append(values, r.wireValue(key))
			}
		}
	}
	slices.Sort(values)

	return slices.Compact(values), nil
}

func (r *RegistryRule) accepts(ctx context.Context, key registry.Key) bool {
	if key != r.prefix && !key.IsUnder(r.prefix) {
		return false
	}
	if r.relative && key == r.prefix {
		return false
	}
	_, reg, ok := r.index.RouteTo(ctx, key)
	if !ok || reg == registry.Index(r.index) || !reg.Has(ctx, key) {
		return false
	}

	return r.where == nil || r.where(key)
}

func (r *RegistryRule) usable(ctx context.Context) error {
	if r.index == nil {
		return fmt.Errorf("schemas: ExistsInRegistry(%q) was given a nil RegistryIndex: pass the program's go-popcorn index", r.prefix)
	}
	// The index is asked unfiltered here: whether a registry claims the prefix
	// is a question about the program, not about what this actor may see.
	for _, claimed := range r.index.Unfiltered().Keys(ctx) {
		if r.prefix == claimed || r.prefix.IsUnder(claimed) || claimed.IsUnder(r.prefix) {
			return nil
		}
	}

	return fmt.Errorf("schemas: no registry in the index claims %q, so ExistsInRegistry has nothing to validate against; "+
		"the program has not registered that registry in its RegistryIndex", r.prefix)
}

func (r *RegistryRule) withActor(ctx context.Context) context.Context {
	if r.actor == nil {
		return ctx
	}
	if actor := r.actor(ctx); actor != nil {
		return registry.WithActor(ctx, actor)
	}

	return ctx
}

func (r *RegistryRule) wireValue(key registry.Key) string {
	if !r.relative {
		return key.String()
	}

	return strings.Join(key.Segments()[r.prefix.Len():], registry.Separator)
}
