package schematest_test

import (
	"slices"
	"strings"
	"testing"

	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"

	jsonschema "github.com/schemastud/go-json-schema"

	"github.com/schemastud/laravel-go-data-schemas/schematest"
)

const (
	orderID  = "https://example.test/schema/order/1.json"
	orderDoc = `{
	"$id": "https://example.test/schema/order/1.json",
	"type": "object",
	"required": ["email", "quantity", "status"],
	"properties": {
		"email": {"type": "string", "format": "email"},
		"name": {"type": ["string", "null"], "minLength": 2, "maxLength": 5},
		"quantity": {"type": "integer", "minimum": 1, "maximum": 10},
		"status": {"enum": ["draft", "placed"]}
	}
}`
	valid = `{"email":"ann@example.test","name":"Ann","quantity":2,"status":"placed"}`

	listID  = "https://example.test/schema/list/1.json"
	listDoc = `{
	"$id": "https://example.test/schema/list/1.json",
	"type": "object",
	"properties": {
		"items": {"type": "array", "items": {"type": "object", "required": ["sku"], "properties": {"sku": {"type": "string"}}}}
	}
}`
)

// blankName is the one difference by design on Agree: ConvertEmptyStrings
// turns "" into null before Rules() run, and Rules() skip null.
const blankName = "ConvertEmptyStrings makes \"\" null, which Rules() skip; the schema sees \"\" under minLength 2"

// Disagree differs from the schema on a bound, an enum and a format.
type Disagree struct {
	Email    string  `json:"email"`
	Name     *string `json:"name"`
	Quantity int     `json:"quantity"`
	Status   string  `json:"status"`
}

func (f *Disagree) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Email, rule.Required), // no rule.Email
		rule.Field(&f.Name, rule.Min(2), rule.Max(5)),
		rule.Field(&f.Quantity, rule.Required, rule.Integer, rule.Between(1, 20)),
		rule.Field(&f.Status, rule.Required, rule.In("draft")),
	)
}

// List has no Rules: Validate[T] binds it alone.
type List struct {
	Items []struct {
		SKU string `json:"sku"`
	} `json:"items"`
}

// Agree says in Rules() what the schema says.
type Agree struct {
	Email    string  `json:"email"`
	Name     *string `json:"name"`
	Quantity int     `json:"quantity"`
	Status   string  `json:"status"`
}

func (f *Agree) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Email, rule.Required, rule.Email),
		rule.Field(&f.Name, rule.Min(2), rule.Max(5)),
		rule.Field(&f.Quantity, rule.Required, rule.Integer, rule.Between(1, 10)),
		rule.Field(&f.Status, rule.Required, rule.In("draft", "placed")),
	)
}

func registry(t *testing.T) *jsonschema.Registry {
	t.Helper()
	reg := jsonschema.NewRegistry()
	for _, doc := range []string{orderDoc, listDoc} {
		if err := reg.Add([]byte(doc)); err != nil {
			t.Fatal(err)
		}
	}
	return reg
}

func sixKinds() []schematest.Case {
	return []schematest.Case{
		schematest.Required("email"),
		schematest.Type("quantity"),
		schematest.Length("name", 2, 5).Expect("blank", blankName),
		schematest.Bounds("quantity", 1, 10),
		schematest.Enum("status", "draft", "placed"),
		schematest.Format("email", "email"),
	}
}

func TestAgreeingRulesPassForAllSixKinds(t *testing.T) {
	schematest.Check[Agree](t, registry(t), orderID, valid, sixKinds()...)

	rep, err := schematest.Run[Agree](t, registry(t), orderID, valid, sixKinds()...)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[schematest.Kind]bool{}
	inputs := map[string]bool{}
	for _, r := range rep.Results {
		kinds[r.Kind] = true
		inputs[r.Input] = true
	}
	for _, k := range schematest.Kinds {
		if !kinds[k] {
			t.Errorf("no result of kind %s", k)
		}
	}
	for _, in := range []string{"missing", "null", "blank", "0 (under min)", "1 (min)", "10 (max)", "11 (over max)", "length 1 (under min)", "length 6 (over max)"} {
		if !inputs[in] {
			t.Errorf("no input %q was made", in)
		}
	}
	if d := rep.Disagreements(); len(d) != 0 {
		t.Fatalf("disagreements: %v", d)
	}
}

func TestADeclaredDifferencePassesAndIsShown(t *testing.T) {
	rep, err := schematest.Run[Agree](t, registry(t), orderID, valid, schematest.Length("name", 2, 5).Expect("blank", blankName))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Disagreements()) != 0 || len(rep.Unmet()) != 0 {
		t.Fatalf("disagreements %v, unmet %v", rep.Disagreements(), rep.Unmet())
	}
	got := rep.Expected()
	if len(got) != 1 || got[0].Field != "name" || got[0].Input != "blank" || got[0].Reason != blankName ||
		got[0].Schema.Accepted || !got[0].Rules.Accepted {
		t.Fatalf("expected one declared difference on name blank, got %+v", got)
	}
	// Check prints it with its reason (see -v); it does not fail.
	schematest.Check[Agree](t, registry(t), orderID, valid, schematest.Length("name", 2, 5).Expect("blank", blankName))
}

func TestADeclaredDifferenceThatDoesNotHappenIsUnmet(t *testing.T) {
	rep, err := schematest.Run[Agree](t, registry(t), orderID, valid,
		schematest.Bounds("quantity", 1, 10).Expect("11 (over max)", "said in error"))
	if err != nil {
		t.Fatal(err)
	}
	if u := rep.Unmet(); len(u) != 1 || u[0].Input != "11 (over max)" {
		t.Fatalf("unmet %v", u)
	}
}

func TestDisagreementsOnABoundAnEnumAndAFormatAreEachNamed(t *testing.T) {
	draft := strings.Replace(valid, `"placed"`, `"draft"`, 1)
	rep, err := schematest.Run[Disagree](t, registry(t), orderID, draft, sixKinds()...)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`quantity, bounds, input 11 (over max): the schema refuses (quantity: maximum: got 11, want 10), Rules() accepts`,
		`status, enum, input placed (in the enum): the schema accepts, Rules() refuses (status: The selected status is invalid.)`,
		`email, format, input "not an email" (invalid email): the schema refuses (email: 'not an email' is not valid email: missing @), Rules() accepts`,
	}
	var got []string
	for _, r := range rep.Disagreements() {
		got = append(got, r.String())
	}
	if len(got) != len(want) {
		t.Fatalf("got %d disagreements, want %d:\n%s", len(got), len(want), strings.Join(got, "\n"))
	}
	for _, w := range want {
		if !slices.ContainsFunc(got, func(g string) bool { return strings.HasPrefix(g, w) }) {
			t.Errorf("no disagreement reads %q; got:\n%s", w, strings.Join(got, "\n"))
		}
	}
}

func TestAFieldInAListItem(t *testing.T) {
	rep, err := schematest.Run[List](t, registry(t), listID, `{"items":[{"sku":"abc"}]}`, schematest.Required("items.0.sku"))
	if err != nil {
		t.Fatal(err)
	}
	d := rep.Disagreements()
	if len(d) != 2 || d[0].Input != "missing" || d[1].Input != "null" || !strings.Contains(d[0].Schema.String(), "items.0.sku") {
		t.Fatalf("got %v", d)
	}
}

func TestRefusals(t *testing.T) {
	cases := []struct {
		name  string
		valid string
		c     schematest.Case
		want  string
	}{
		{"a seventh kind", valid, schematest.Case{Field: "email", Kind: "unique"}, `parity does not cover "unique" on email`},
		{"a format with no samples", valid, schematest.Format("email", "hostname"), `format "hostname" has no samples here`},
		{"an expected input the case does not make", valid, schematest.Required("email").Expect("over max", "x"), `names input "over max"`},
		{"a field not in the valid body", valid, schematest.Required("nope.x"), "nope.x is not in the valid body"},
		{"a valid body a side refuses", `{"email":"ann@example.test","quantity":20,"status":"placed"}`, schematest.Required("email"), "both sides must accept the valid body"},
		{"an empty length", valid, schematest.Length("name", -1, -1), "needs a min or a max"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := schematest.Run[Agree](t, registry(t), orderID, tc.valid, tc.c)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error containing %q", err, tc.want)
			}
		})
	}
}
