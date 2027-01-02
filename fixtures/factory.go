package fixtures

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	jsonschema "github.com/schemastud/go-json-schema"
)

// Factory builds documents of one shape for one schema. Every method returns a
// new Factory and leaves its receiver as it was, so a base factory can be kept
// and branched:
//
//	placed := factory.State("placed")
//	doc, err := placed.Make(fixtures.Attributes{"quantity": 3})
//
// A document is built from the defaults, then each state in the order it was
// chained, then the sequence's set, then the overrides, then the shape's hooks
// in the order the shape registered them. Hooks run last so a shape can stamp
// something no state has to remember.
//
// A mistake in the chain (a state the index does not hold, say) is kept and
// returned by [Factory.Raw], [Factory.Make] and [Factory.MakeMany], so the
// chain reads on one line and never builds a document with a state left out.
type Factory struct {
	index    *Index
	shape    string
	schema   *jsonschema.Schema
	examples Attributes

	states    []any // StateFunc or PayloadState, in call order
	overrides Attributes
	count     int
	sequence  []Attributes
	validate  bool
	err       error
}

// For returns the factory for shape in index, building documents the schema
// at ref in reg (an $id, with a JSON-pointer fragment for a subschema) must
// accept. When the shape registers no defaults, each document starts from the
// schema's own examples: each property's first "examples" value.
func For(index *Index, shape string, reg *jsonschema.Registry, ref string) (*Factory, error) {
	if index == nil {
		return nil, errors.New("fixtures: the index is nil")
	}
	if _, err := shapeKey(shape); err != nil {
		return nil, err
	}
	if reg == nil {
		return nil, errors.New("fixtures: the schema registry is nil")
	}
	schema, err := reg.Schema(ref)
	if err != nil {
		return nil, fmt.Errorf("fixtures: %w", err)
	}
	examples, err := schemaExamples(reg, ref)
	if err != nil {
		return nil, err
	}

	return &Factory{index: index, shape: shape, schema: schema, examples: examples, count: 1, validate: true}, nil
}

// Shape is the shape the factory builds.
func (f *Factory) Shape() string { return f.shape }

// Schema is the compiled schema each document is validated against.
func (f *Factory) Schema() *jsonschema.Schema { return f.schema }

// State applies the named state of the shape, with attributes merged after it
// as overrides. The name may be camelCase or snake_case: budgetCapped and
// budget_capped both read the registered budget-capped. An unknown name is an
// error naming the states the shape has.
func (f *Factory) State(name string, attributes ...Attributes) *Factory {
	g := f.clone()
	if g.err != nil {
		return g
	}
	state := kebab(name)
	entry, ok := g.index.StateFor(g.shape, state)
	if !ok {
		known, _ := g.index.StatesOf(g.shape)
		list := strings.Join(known, ", ")
		if list == "" {
			list = "(none)"
		}
		g.err = fmt.Errorf("fixtures: no state %q for shape %s; known states: %s", name, g.shape, list)

		return g
	}
	g.states = append(g.states, entry)
	for _, a := range attributes {
		maps.Copy(g.overrides, a)
	}

	return g
}

// With applies an inline state, in chain order with the named ones.
func (f *Factory) With(fn StateFunc) *Factory {
	g := f.clone()
	if fn == nil {
		g.err = cmpErr(g.err, errors.New("fixtures: With was given a nil state"))
		return g
	}
	g.states = append(g.states, fn)

	return g
}

// Count sets how many documents [Factory.MakeMany] builds.
func (f *Factory) Count(n int) *Factory {
	g := f.clone()
	if n < 1 {
		g.err = cmpErr(g.err, fmt.Errorf("fixtures: count %d is less than 1", n))
		return g
	}
	g.count = n

	return g
}

// Sequence cycles sets across the documents [Factory.MakeMany] builds: the
// i-th document takes sets[i % len(sets)], after the states.
func (f *Factory) Sequence(sets ...Attributes) *Factory {
	g := f.clone()
	g.sequence = make([]Attributes, len(sets))
	for i, s := range sets {
		g.sequence[i] = cloneAttributes(s)
	}

	return g
}

// WithoutValidation builds documents without validating them against the
// schema, for a test that needs a document the schema refuses.
func (f *Factory) WithoutValidation() *Factory {
	g := f.clone()
	g.validate = false

	return g
}

// Validating validates each document against the schema again, the default.
func (f *Factory) Validating() *Factory {
	g := f.clone()
	g.validate = true

	return g
}

// Raw returns the attributes of the index-th document, with attributes
// merged as the last overrides, before any validation.
func (f *Factory) Raw(attributes Attributes, index int) (Attributes, error) {
	if f.err != nil {
		return nil, f.err
	}

	var built Attributes
	shape, hasShape := f.index.ShapeFor(f.shape)
	switch {
	case hasShape && shape.Defaults != nil:
		built = cloneAttributes(shape.Defaults())
	default:
		built = cloneAttributes(f.examples)
	}

	for _, state := range f.states {
		switch s := state.(type) {
		case StateFunc:
			maps.Copy(built, s(cloneAttributes(built)))
		case PayloadState:
			maps.Copy(built, s.Apply(built))
		}
	}
	if len(f.sequence) > 0 {
		maps.Copy(built, f.sequence[index%len(f.sequence)])
	}
	maps.Copy(built, f.overrides)
	maps.Copy(built, attributes)
	if hasShape {
		for _, hook := range shape.Hooks {
			maps.Copy(built, hook(cloneAttributes(built)))
		}
	}

	return built, nil
}

// Make builds one document as JSON, with attributes merged as the last
// overrides, and validates it against the schema unless validation is off.
func (f *Factory) Make(attributes Attributes) ([]byte, error) {
	return f.build(attributes, 0)
}

// MakeMany builds [Factory.Count] documents, each as [Factory.Make] does.
func (f *Factory) MakeMany(attributes Attributes) ([][]byte, error) {
	if f.err != nil {
		return nil, f.err
	}
	docs := make([][]byte, 0, f.count)
	for i := range f.count {
		doc, err := f.build(attributes, i)
		if err != nil {
			return nil, fmt.Errorf("fixtures: document %d: %w", i, err)
		}
		docs = append(docs, doc)
	}

	return docs, nil
}

// Build builds one document as [Factory.Make] does and decodes it into T.
func Build[T any](f *Factory, attributes Attributes) (T, error) {
	var value T
	doc, err := f.Make(attributes)
	if err != nil {
		return value, err
	}
	if err := json.Unmarshal(doc, &value); err != nil {
		return value, fmt.Errorf("fixtures: decoding %s into %T: %w", f.shape, value, err)
	}

	return value, nil
}

func (f *Factory) build(attributes Attributes, index int) ([]byte, error) {
	built, err := f.Raw(attributes, index)
	if err != nil {
		return nil, err
	}
	doc, err := json.Marshal(built)
	if err != nil {
		return nil, fmt.Errorf("fixtures: encoding %s: %w", f.shape, err)
	}
	if !f.validate {
		return doc, nil
	}
	if err := f.schema.Validate(doc); err != nil {
		var sources []string
		for _, state := range f.states {
			if p, ok := state.(PayloadState); ok {
				sources = append(sources, p.Source)
			}
		}
		if len(sources) > 0 {
			return nil, fmt.Errorf("fixtures: payload %s no longer builds a document %s accepts: %w", strings.Join(sources, ", "), f.schema.Ref(), err)
		}

		return nil, fmt.Errorf("fixtures: %s does not build a document %s accepts: %w", f.shape, f.schema.Ref(), err)
	}

	return doc, nil
}

func (f *Factory) clone() *Factory {
	g := *f
	g.states = slices.Clone(f.states)
	g.overrides = cloneAttributes(f.overrides)

	return &g
}

func cmpErr(kept, next error) error {
	if kept != nil {
		return kept
	}

	return next
}

var camelBoundary = regexp.MustCompile(`([a-z0-9])([A-Z])`)

// kebab spells a camelCase or snake_case name the way a registration does.
func kebab(name string) string {
	return strings.ToLower(camelBoundary.ReplaceAllString(strings.ReplaceAll(name, "_", "-"), "$1-$2"))
}

// schemaExamples reads the first "examples" value of each property of the
// schema at ref: the document's root, or the subschema its fragment names.
func schemaExamples(reg *jsonschema.Registry, ref string) (Attributes, error) {
	id, fragment, _ := strings.Cut(ref, "#")
	b, ok := reg.Document(id)
	if !ok {
		return nil, fmt.Errorf("fixtures: the registry holds no document %s", id)
	}
	var node any
	if err := json.Unmarshal(b, &node); err != nil {
		return nil, fmt.Errorf("fixtures: document %s: %w", id, err)
	}
	if fragment != "" {
		var err error
		if node, err = pointer(node, fragment); err != nil {
			return nil, fmt.Errorf("fixtures: %s: %w", ref, err)
		}
	}

	examples := Attributes{}
	object, _ := node.(map[string]any)
	properties, _ := object["properties"].(map[string]any)
	for name, p := range properties {
		property, _ := p.(map[string]any)
		if list, ok := property["examples"].([]any); ok && len(list) > 0 {
			examples[name] = list[0]
		}
	}

	return examples, nil
}

func pointer(node any, fragment string) (any, error) {
	if !strings.HasPrefix(fragment, "/") {
		return nil, fmt.Errorf("fragment %q is not a JSON pointer", fragment)
	}
	for _, token := range strings.Split(fragment[1:], "/") {
		token = strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
		object, ok := node.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("fragment %q names nothing", fragment)
		}
		if node, ok = object[token]; !ok {
			return nil, fmt.Errorf("fragment %q names nothing", fragment)
		}
	}

	return node, nil
}
