package fixtures_test

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stephenr85/go-popcorn/registry"

	jsonschema "github.com/schemastud/go-json-schema"

	"github.com/schemastud/laravel-go-data-schemas/fixtures"
)

const (
	orderID  = "https://example.test/schema/order/1.json"
	itemID   = orderID + "#/$defs/Item"
	orderDoc = `{
	"$id": "https://example.test/schema/order/1.json",
	"type": "object",
	"required": ["email", "quantity", "status"],
	"additionalProperties": false,
	"properties": {
		"email": {"type": "string", "format": "email", "examples": ["ann@example.test"]},
		"quantity": {"type": "integer", "minimum": 1, "maximum": 10, "examples": [2, 3]},
		"status": {"enum": ["draft", "placed", "refunded", "budget-capped"], "examples": ["draft"]},
		"cap": {"type": "integer"},
		"reference": {"type": "string"}
	},
	"$defs": {
		"Item": {
			"type": "object",
			"required": ["sku"],
			"additionalProperties": false,
			"properties": {"sku": {"type": "string", "minLength": 3, "examples": ["abc"]}}
		}
	}
}`
)

// Order is the document decoded by Build.
type Order struct {
	Email     string `json:"email"`
	Quantity  int    `json:"quantity"`
	Status    string `json:"status"`
	Cap       int    `json:"cap"`
	Reference string `json:"reference"`
}

func schemaRegistry(t *testing.T) *jsonschema.Registry {
	t.Helper()
	reg := jsonschema.NewRegistry()
	if err := reg.Add([]byte(orderDoc)); err != nil {
		t.Fatal(err)
	}
	return reg
}

// orderIndex holds the shape "order" with a closure state, a payload state, a
// camelCase-reachable state and a hook.
func orderIndex(t *testing.T) *fixtures.Index {
	t.Helper()
	index := fixtures.NewIndex()
	must(t, index.DefineShape("order",
		func() fixtures.Attributes {
			return fixtures.Attributes{"email": "bo@example.test", "quantity": 1, "status": "draft"}
		},
		func(built fixtures.Attributes) fixtures.Attributes {
			return fixtures.Attributes{"reference": "ord-" + built["status"].(string)}
		},
	))
	must(t, index.DefineState("order", "placed", func(fixtures.Attributes) fixtures.Attributes {
		return fixtures.Attributes{"status": "placed"}
	}))
	must(t, index.DefineState("order", "budget-capped", func(built fixtures.Attributes) fixtures.Attributes {
		return fixtures.Attributes{"status": "budget-capped", "cap": built["quantity"]}
	}))
	must(t, index.DefinePayloadState("order", "refunded", fixtures.Attributes{
		"email": "cy@example.test", "quantity": 4, "status": "refunded",
	}, "testdata/refunded.json"))
	return index
}

func factory(t *testing.T, index *fixtures.Index, shape, ref string) *fixtures.Factory {
	t.Helper()
	f, err := fixtures.For(index, shape, schemaRegistry(t), ref)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func decode(t *testing.T, doc []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(doc, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// TestEveryStateIsValid builds one document in each state the shape holds,
// and with no state, and validates each against the schema independently of
// the factory's own check.
func TestEveryStateIsValid(t *testing.T) {
	index := orderIndex(t)
	f := factory(t, index, "order", orderID)
	schema, err := schemaRegistry(t).Schema(orderID)
	must(t, err)

	states, err := index.StatesOf("order")
	must(t, err)
	if want := []string{"placed", "budget-capped", "refunded"}; !slices.Equal(states, want) {
		t.Fatalf("states %q, want %q", states, want)
	}

	cases := map[string]string{"": "draft", "placed": "placed", "budget-capped": "budget-capped", "refunded": "refunded"}
	for state, status := range cases {
		t.Run("state="+state, func(t *testing.T) {
			g := f
			if state != "" {
				g = f.State(state)
			}
			doc, err := g.Make(nil)
			must(t, err)
			if err := schema.Validate(doc); err != nil {
				t.Fatalf("document %s is not valid: %v", doc, err)
			}
			got := decode(t, doc)
			if got["status"] != status {
				t.Fatalf("status %v, want %s; document %s", got["status"], status, doc)
			}
			if got["reference"] != "ord-"+status {
				t.Fatalf("the hook did not run last: reference %v; document %s", got["reference"], doc)
			}
		})
	}
}

func TestExamplesAreTheDefaultsWithoutARegisteredShape(t *testing.T) {
	index := fixtures.NewIndex()
	must(t, index.DefineState("order", "placed", func(fixtures.Attributes) fixtures.Attributes {
		return fixtures.Attributes{"status": "placed"}
	}))
	f := factory(t, index, "order", orderID)

	doc, err := f.Make(nil)
	must(t, err)
	if got, want := decode(t, doc), map[string]any{"email": "ann@example.test", "quantity": 2.0, "status": "draft"}; !equalMaps(got, want) {
		t.Fatalf("document %v, want the schema's examples %v", got, want)
	}

	doc, err = f.State("placed").Make(nil)
	must(t, err)
	if decode(t, doc)["status"] != "placed" {
		t.Fatalf("document %s did not take the state", doc)
	}

	item := factory(t, fixtures.NewIndex(), "item", itemID)
	doc, err = item.Make(nil)
	must(t, err)
	if string(doc) != `{"sku":"abc"}` {
		t.Fatalf("subschema document %s, want its examples", doc)
	}
}

func TestOrder(t *testing.T) {
	f := factory(t, orderIndex(t), "order", orderID)

	// budget-capped reads the quantity built before it: the override comes after.
	doc, err := f.State("budget-capped").Make(fixtures.Attributes{"quantity": 5})
	must(t, err)
	got := decode(t, doc)
	if got["cap"] != 1.0 || got["quantity"] != 5.0 {
		t.Fatalf("document %s: states run before overrides, in call order", doc)
	}

	// Call order: the later state wins.
	doc, err = f.State("budget-capped").State("placed").Make(nil)
	must(t, err)
	if decode(t, doc)["status"] != "placed" {
		t.Fatalf("document %s: the later state should win", doc)
	}

	// An inline state composes with the named ones in chain order.
	doc, err = f.State("placed").With(func(built fixtures.Attributes) fixtures.Attributes {
		return fixtures.Attributes{"quantity": built["quantity"].(int) + 6}
	}).Make(nil)
	must(t, err)
	if decode(t, doc)["quantity"] != 7.0 {
		t.Fatalf("document %s: the inline state did not see the built quantity", doc)
	}

	// State attributes are overrides; the hook still runs last.
	doc, err = f.State("placed", fixtures.Attributes{"status": "draft"}).Make(nil)
	must(t, err)
	if got := decode(t, doc); got["status"] != "draft" || got["reference"] != "ord-draft" {
		t.Fatalf("document %s", doc)
	}
}

func TestStateNames(t *testing.T) {
	f := factory(t, orderIndex(t), "order", orderID)
	for _, name := range []string{"budgetCapped", "budget_capped", "budget-capped"} {
		doc, err := f.State(name).Make(nil)
		must(t, err)
		if decode(t, doc)["status"] != "budget-capped" {
			t.Fatalf("%s: document %s", name, doc)
		}
	}

	_, err := f.State("enterprise").State("placed").Make(nil)
	if err == nil || !strings.Contains(err.Error(), `no state "enterprise" for shape order; known states: placed, budget-capped, refunded`) {
		t.Fatalf("an unknown state must not build; got %v", err)
	}
}

func TestTheFactoryIsNotChangedByItsChain(t *testing.T) {
	f := factory(t, orderIndex(t), "order", orderID)
	_ = f.State("placed").Count(3)
	doc, err := f.Make(nil)
	must(t, err)
	if decode(t, doc)["status"] != "draft" {
		t.Fatalf("the base factory took a state from a branch: %s", doc)
	}
	docs, err := f.MakeMany(nil)
	must(t, err)
	if len(docs) != 1 {
		t.Fatalf("%d documents, want 1", len(docs))
	}
}

func TestCountAndSequence(t *testing.T) {
	f := factory(t, orderIndex(t), "order", orderID)
	docs, err := f.Count(5).Sequence(fixtures.Attributes{"quantity": 1}, fixtures.Attributes{"quantity": 2}).MakeMany(nil)
	must(t, err)
	var got []float64
	for _, doc := range docs {
		got = append(got, decode(t, doc)["quantity"].(float64))
	}
	if want := []float64{1, 2, 1, 2, 1}; !slices.Equal(got, want) {
		t.Fatalf("quantities %v, want %v", got, want)
	}

	if _, err := f.Count(0).MakeMany(nil); err == nil {
		t.Fatal("a count of 0 must be refused")
	}
}

func TestAnInvalidDocumentIsRefused(t *testing.T) {
	f := factory(t, orderIndex(t), "order", orderID)

	_, err := f.Make(fixtures.Attributes{"quantity": 11})
	var verr *jsonschema.ValidationError
	if !errors.As(err, &verr) {
		t.Fatalf("got %v, want the schema's failure", err)
	}

	doc, err := f.WithoutValidation().Make(fixtures.Attributes{"quantity": 11})
	must(t, err)
	if decode(t, doc)["quantity"] != 11.0 {
		t.Fatalf("document %s", doc)
	}
	if _, err := f.WithoutValidation().Validating().Make(fixtures.Attributes{"quantity": 11}); err == nil {
		t.Fatal("Validating must validate again")
	}
}

func TestADriftedPayloadNamesItsSource(t *testing.T) {
	index := orderIndex(t)
	must(t, index.DefinePayloadState("order", "refunded", fixtures.Attributes{
		"email": "cy@example.test", "quantity": 4, "status": "returned",
	}, "testdata/refunded-v2.json"))
	f := factory(t, index, "order", orderID)

	_, err := f.State("refunded").Make(nil)
	if err == nil || !strings.Contains(err.Error(), "payload testdata/refunded-v2.json no longer builds") {
		t.Fatalf("got %v", err)
	}

	schema, _ := schemaRegistry(t).Schema(orderID)
	if err := index.VerifyPayloads("order", schema); err == nil || !strings.Contains(err.Error(), "testdata/refunded-v2.json") {
		t.Fatalf("VerifyPayloads: got %v", err)
	}
}

func TestVerifyPayloadsReadsEachPayloadAlone(t *testing.T) {
	index := orderIndex(t)
	// Valid once the defaults fill in email and quantity, but not alone.
	must(t, index.DefinePayloadState("order", "partial", fixtures.Attributes{"status": "placed"}, ""))
	f := factory(t, index, "order", orderID)
	if _, err := f.State("partial").Make(nil); err != nil {
		t.Fatalf("the built document is valid: %v", err)
	}
	schema, _ := schemaRegistry(t).Schema(orderID)
	err := index.VerifyPayloads("order", schema)
	if err == nil || !strings.Contains(err.Error(), "schemas.fixtures.order.partial") {
		t.Fatalf("got %v, want the partial payload refused by its key", err)
	}
}

func TestASupersededStateIsKept(t *testing.T) {
	index := orderIndex(t)
	must(t, index.DefineState("order", "placed", func(fixtures.Attributes) fixtures.Attributes {
		return fixtures.Attributes{"status": "placed", "quantity": 9}
	}))
	doc, err := factory(t, index, "order", orderID).State("placed").Make(nil)
	must(t, err)
	if decode(t, doc)["quantity"] != 9.0 {
		t.Fatalf("the last registration should win: %s", doc)
	}
	if got := index.Superseded(registry.MustParseKey("schemas.fixtures.order.placed")); len(got) != 1 {
		t.Fatalf("%d superseded entries, want 1", len(got))
	}
}

func TestLoadPayloadStates(t *testing.T) {
	fsys := fstest.MapFS{
		"fixtures/order/refunded.json": {Data: []byte(`{"email":"di@example.test","quantity":3,"status":"refunded"}`)},
		"fixtures/order/placed.json":   {Data: []byte(`{"email":"ed@example.test","quantity":2,"status":"placed"}`)},
		"fixtures/order/notes.txt":     {Data: []byte(`not a payload`)},
	}
	index := fixtures.NewIndex()
	must(t, index.LoadPayloadStates("order", fsys, "fixtures/order"))

	states, err := index.StatesOf("order")
	must(t, err)
	if want := []string{"placed", "refunded"}; !slices.Equal(states, want) {
		t.Fatalf("states %q, want %q in file-name order", states, want)
	}
	entry, ok := index.StateFor("order", "refunded")
	if p, isPayload := entry.(fixtures.PayloadState); !ok || !isPayload || p.Source != "fixtures/order/refunded.json" {
		t.Fatalf("refunded is %#v", entry)
	}
	doc, err := factory(t, index, "order", orderID).State("refunded").Make(nil)
	must(t, err)
	if decode(t, doc)["email"] != "di@example.test" {
		t.Fatalf("document %s", doc)
	}

	bad := fstest.MapFS{
		"p/a.json": {Data: []byte(`{"status":"placed"}`)},
		"p/b.json": {Data: []byte(`[1]`)},
	}
	empty := fixtures.NewIndex()
	if err := empty.LoadPayloadStates("order", bad, "p"); err == nil || !strings.Contains(err.Error(), "p/b.json must be a JSON object") {
		t.Fatalf("got %v", err)
	}
	if keys := empty.Keys(t.Context()); len(keys) != 0 {
		t.Fatalf("a malformed directory registered %v", keys)
	}
}

func TestBuild(t *testing.T) {
	order, err := fixtures.Build[Order](factory(t, orderIndex(t), "order", orderID).State("placed"), nil)
	must(t, err)
	if order.Status != "placed" || order.Reference != "ord-placed" || order.Email != "bo@example.test" {
		t.Fatalf("order %+v", order)
	}
}

func TestTheIndexIsANestedRegistry(t *testing.T) {
	index := orderIndex(t)
	var _ registry.Registry[any] = index
	var _ registry.Nested = index
	var _ registry.Index = index

	ctx := t.Context()
	if got := index.NodeAt(ctx, registry.MustParseKey("schemas.fixtures.order")); got != registry.Entry {
		t.Fatalf("the shape node is %v", got)
	}
	// A shape that registers only states is a branch and has no shape entry.
	must(t, index.DefineState("plan", "trial", func(fixtures.Attributes) fixtures.Attributes { return nil }))
	if got := index.NodeAt(ctx, registry.MustParseKey("schemas.fixtures.plan")); got != registry.Branch {
		t.Fatalf("plan is %v", got)
	}
	if _, ok := index.ShapeFor("plan"); ok {
		t.Fatal("plan has no shape entry")
	}
	// Segment-wise: plans is not under plan.
	must(t, index.DefineState("plans", "annual", func(fixtures.Attributes) fixtures.Attributes { return nil }))
	states, err := index.StatesOf("plan")
	must(t, err)
	if !slices.Equal(states, []string{"trial"}) {
		t.Fatalf("states of plan %q", states)
	}
}

func TestIllegalNamesAreRefused(t *testing.T) {
	index := fixtures.NewIndex()
	if err := index.DefineShape("Order", nil); err == nil {
		t.Fatal("an upper-case shape must be refused")
	}
	if err := index.DefineState("order", "a.b", func(fixtures.Attributes) fixtures.Attributes { return nil }); err == nil {
		t.Fatal("a state of two segments must be refused")
	}
	if _, err := fixtures.For(index, "order", schemaRegistry(t), "https://example.test/schema/none/1.json"); err == nil {
		t.Fatal("an $id the registry does not hold must be refused")
	}
}

func equalMaps(a, b map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}
