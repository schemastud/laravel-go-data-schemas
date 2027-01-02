// Package fixtures builds valid JSON documents for a schema, with named
// states: the Go counterpart of the PHP package's FixtureFactory, FixtureIndex
// and PayloadState.
//
// An [Index] holds each shape's defaults, its hooks and its named states in one
// go-popcorn registry keyspace, two levels deep:
//
//	schemas.fixtures.{shape}          the shape: defaults and the ordered hooks
//	schemas.fixtures.{shape}.{state}  one named state
//
// A [Factory] reads one shape of an index and builds documents for a schema:
//
//	index := fixtures.NewIndex()
//	index.DefineShape("order", func() fixtures.Attributes {
//		return fixtures.Attributes{"email": "ann@example.test", "quantity": 1, "status": "draft"}
//	})
//	index.DefineState("order", "placed", func(fixtures.Attributes) fixtures.Attributes {
//		return fixtures.Attributes{"status": "placed"}
//	})
//
//	factory, err := fixtures.For(index, "order", registry, "https://example.com/schema/order/1.json")
//	doc, err := factory.State("placed").Make(nil) // JSON bytes the schema accepts
//
// It buys shape coverage, not persistence: nothing is stored anywhere.
package fixtures

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/stephenr85/go-popcorn/registry"

	jsonschema "github.com/schemastud/go-json-schema"
)

// Root is the registry key every fixture entry sits under.
const Root = "schemas.fixtures"

// Attributes is a document's top-level properties as they are built.
type Attributes = map[string]any

// Defaults makes a shape's starting attributes.
type Defaults func() Attributes

// StateFunc is a named or inline state: given the attributes built so far, it
// returns the attributes to merge over them.
type StateFunc func(built Attributes) Attributes

// Hook runs after every state and override, in the order the shape registered
// it, and returns the attributes to merge over the built ones.
type Hook func(built Attributes) Attributes

// Shape is the entry at schemas.fixtures.{shape}: the shape's registered
// defaults (nil for none) and its hooks, in order. Hooks are positional, not
// addressable, so they live on the shape and not as keys of their own.
type Shape struct {
	Defaults Defaults
	Hooks    []Hook
}

// PayloadState is a named state registered as fixed attributes (a JSON file,
// say) with the place they came from.
type PayloadState struct {
	Attributes Attributes
	Source     string
}

// Apply returns a copy of the payload's attributes, whatever was built.
func (p PayloadState) Apply(Attributes) Attributes { return cloneAttributes(p.Attributes) }

// Verify validates the payload alone against schema: no defaults, other
// states, overrides or hooks can repair a payload that has drifted from it.
func (p PayloadState) Verify(schema *jsonschema.Schema) error {
	doc, err := json.Marshal(p.Attributes)
	if err == nil {
		err = schema.Validate(doc)
	}
	if err != nil {
		return fmt.Errorf("fixtures: payload %s no longer validates against %s: %w", p.Source, schema.Ref(), err)
	}

	return nil
}

// Index holds named fixture states per shape, with each shape's defaults and
// hooks. It is a go-popcorn registry (Registry, Index and Nested, through the
// embedded BasicRegistry) keyed under [Root], and a later registration at a key
// supersedes the earlier one, which stays readable through Superseded: a
// program registers its own states after its packages', and last wins.
//
// It is not gated. Fixtures are read in tests and tooling, where there is no
// actor, so the index reads its own entries unfiltered and an authorizer put on
// it would decide nothing.
type Index struct {
	*registry.BasicRegistry[any]
}

// NewIndex returns an empty fixture index.
func NewIndex() *Index {
	return &Index{registry.NewBasicRegistry[any](registry.Supersede, registry.WithName(Root))}
}

// DefineShape registers shape's defaults (nil to fall back to the schema's
// examples) and its hooks, run in the order given.
func (x *Index) DefineShape(shape string, defaults Defaults, hooks ...Hook) error {
	key, err := shapeKey(shape)
	if err != nil {
		return err
	}

	return x.Register(context.Background(), key, Shape{Defaults: defaults, Hooks: slices.Clone(hooks)})
}

// DefineState registers the named state of shape as a function of the
// attributes built before it.
func (x *Index) DefineState(shape, state string, fn StateFunc) error {
	if fn == nil {
		return fmt.Errorf("fixtures: state %s of %s has no function", state, shape)
	}
	key, err := stateKey(shape, state)
	if err != nil {
		return err
	}

	return x.Register(context.Background(), key, fn)
}

// DefinePayloadState registers the named state of shape as fixed attributes,
// in the same keyspace and under the same supersession as [Index.DefineState].
// source names where they came from; empty, it is the state's key.
func (x *Index) DefinePayloadState(shape, state string, attributes Attributes, source string) error {
	key, err := stateKey(shape, state)
	if err != nil {
		return err
	}
	if source == "" {
		source = key.String()
	}

	return x.Register(context.Background(), key, PayloadState{Attributes: cloneAttributes(attributes), Source: source})
}

// LoadPayloadStates registers each *.json file directly in dir of fsys as a
// payload state of shape, in file-name order, each named by its file name
// without the extension. Every file is read and parsed before any is
// registered, so a malformed file registers nothing.
func (x *Index) LoadPayloadStates(shape string, fsys fs.FS, dir string) error {
	files, err := fs.Glob(fsys, path.Join(dir, "*.json"))
	if err != nil {
		return fmt.Errorf("fixtures: cannot list %s: %w", dir, err)
	}
	slices.Sort(files)

	type payload struct {
		file, state string
		attributes  Attributes
	}
	var payloads []payload
	for _, file := range files {
		info, err := fs.Stat(fsys, file)
		if err != nil {
			return fmt.Errorf("fixtures: cannot read %s: %w", file, err)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		b, err := fs.ReadFile(fsys, file)
		if err != nil {
			return fmt.Errorf("fixtures: cannot read %s: %w", file, err)
		}
		var attributes Attributes
		if err := json.Unmarshal(b, &attributes); err != nil || attributes == nil {
			return fmt.Errorf("fixtures: payload %s must be a JSON object", file)
		}
		state := strings.TrimSuffix(path.Base(file), ".json")
		if _, err := stateKey(shape, state); err != nil {
			return err
		}
		payloads = append(payloads, payload{file: file, state: state, attributes: attributes})
	}
	for _, p := range payloads {
		if err := x.DefinePayloadState(shape, p.state, p.attributes, p.file); err != nil {
			return err
		}
	}

	return nil
}

// VerifyPayloads verifies each payload state shape holds now against schema,
// each alone (see [PayloadState.Verify]), and joins every failure.
func (x *Index) VerifyPayloads(shape string, schema *jsonschema.Schema) error {
	states, err := x.StatesOf(shape)
	if err != nil {
		return err
	}
	var problems []error
	for _, state := range states {
		entry, _ := x.StateFor(shape, state)
		if p, ok := entry.(PayloadState); ok {
			if err := p.Verify(schema); err != nil {
				problems = append(problems, err)
			}
		}
	}

	return errors.Join(problems...)
}

// ShapeFor returns the shape's own entry, read at its exact key, and whether
// one is registered. A shape that registers only states has none.
func (x *Index) ShapeFor(shape string) (Shape, bool) {
	key, err := shapeKey(shape)
	if err != nil {
		return Shape{}, false
	}
	reader := x.Unfiltered()
	if !reader.Has(context.Background(), key) {
		return Shape{}, false
	}
	entry, err := reader.Resolve(context.Background(), key)
	if err != nil {
		return Shape{}, false
	}
	s, ok := entry.(Shape)

	return s, ok
}

// StateFor returns the named state of shape, a [StateFunc] or a
// [PayloadState], and whether one is registered. The name is read as written
// here; a [Factory] spells camelCase and snake_case names in kebab-case first.
func (x *Index) StateFor(shape, state string) (any, bool) {
	key, err := stateKey(shape, state)
	if err != nil {
		return nil, false
	}
	entry, ok, err := x.Unfiltered().TryResolve(context.Background(), key)
	if err != nil || !ok {
		return nil, false
	}
	switch entry.(type) {
	case StateFunc, PayloadState:
		return entry, true
	default:
		return nil, false
	}
}

// StatesOf lists the names of shape's states, read from the registry's tree in
// registration order: schemas.fixtures.plan is not a child of
// schemas.fixtures.plans.
func (x *Index) StatesOf(shape string) ([]string, error) {
	key, err := shapeKey(shape)
	if err != nil {
		return nil, err
	}
	nested, ok := x.Unfiltered().(registry.Nested)
	if !ok {
		return nil, errors.New("fixtures: the unfiltered index cannot list children")
	}
	var states []string
	for _, child := range nested.Children(context.Background(), key) {
		segments := child.Segments()
		states = append(states, segments[len(segments)-1])
	}

	return states, nil
}

func shapeKey(shape string) (registry.Key, error) {
	key, err := registry.ParseKey(Root + registry.Separator + shape)
	if err != nil {
		return registry.Key{}, fmt.Errorf("fixtures: shape %q: %w", shape, err)
	}

	return key, nil
}

func stateKey(shape, state string) (registry.Key, error) {
	if strings.Contains(state, registry.Separator) {
		return registry.Key{}, fmt.Errorf("fixtures: state %q of %s is one segment, with no %q", state, shape, registry.Separator)
	}
	key, err := registry.ParseKey(Root + registry.Separator + shape + registry.Separator + state)
	if err != nil {
		return registry.Key{}, fmt.Errorf("fixtures: state %q of %s: %w", state, shape, err)
	}

	return key, nil
}

func cloneAttributes(a Attributes) Attributes {
	if a == nil {
		return Attributes{}
	}

	return maps.Clone(a)
}
