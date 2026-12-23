// Package schematest proves, in an application's tests, that a request's JSON
// Schema and its Rules() agree where both can say the same thing: required,
// type, length, bounds, enum and format.
//
// Import it only from tests. For each case the helper changes one field of a
// body both accept, sends the result through the schema and through
// r.Validate[T] on a test application, and fails when one accepts what the
// other refuses:
//
//	func TestStoreOrderParity(t *testing.T) {
//		schematest.Check[StoreOrder](t, registry, "https://example.com/schema/order/1.json",
//			`{"email":"ann@example.com","quantity":2,"status":"placed"}`,
//			schematest.Required("email"),
//			schematest.Format("email", "email"),
//			schematest.Bounds("quantity", 1, 10),
//			schematest.Enum("status", "draft", "placed"),
//			schematest.Length("name", 0, 5).Expect("null", "the schema says string; Rules() lets null through"),
//		)
//	}
//
// Rules() cannot be read back, so nothing is derived from it: each case states
// the constraint it checks (the bounds, the length, the enum's values, the
// format's name), and the helper makes the inputs. A constraint outside the six
// is refused: parity says nothing about Unique, authorization or any rule that
// needs the server.
package schematest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	jsonschema "github.com/schemastud/go-json-schema"

	schemas "github.com/schemastud/laravel-go-data-schemas"
)

// Kind is a constraint both a schema and Rules() can say.
type Kind string

// The six kinds parity covers.
const (
	KindRequired Kind = "required"
	KindType     Kind = "type"
	KindLength   Kind = "length"
	KindBounds   Kind = "bounds"
	KindEnum     Kind = "enum"
	KindFormat   Kind = "format"
)

// Kinds lists the kinds parity covers, in order.
var Kinds = []Kind{KindRequired, KindType, KindLength, KindBounds, KindEnum, KindFormat}

// Input is one value a case puts at its field. Missing leaves the field out.
type Input struct {
	Name    string
	Value   any
	Missing bool
}

// Case is one constraint on one field. Build it with Required, Type, Length,
// Bounds, Enum or Format.
type Case struct {
	// Field is the field's dot path in the body (items.0.sku).
	Field string
	Kind  Kind
	// Inputs are the kind's own inputs; missing, null and blank are added to
	// every case.
	Inputs []Input
	// Expected maps an input's name to the reason the schema and Rules() are
	// meant to differ on it.
	Expected map[string]string

	err error
}

// With adds an input of the caller's to the case.
func (c Case) With(name string, value any) Case {
	c.Inputs = append(slices.Clone(c.Inputs), Input{Name: name, Value: value})
	return c
}

// Expect declares that the schema and Rules() differ by design on the named
// input, with the reason. The difference is shown, not failed; a declared
// difference that does not happen fails, so a declaration can't outlive it.
func (c Case) Expect(input, reason string) Case {
	m := make(map[string]string, len(c.Expected)+1)
	for k, v := range c.Expected {
		m[k] = v
	}
	m[input] = reason
	c.Expected = m
	return c
}

// Required checks a required field: missing, null and blank.
func Required(field string) Case {
	return Case{Field: field, Kind: KindRequired}
}

// Type checks a field's JSON type: one value of each JSON type.
func Type(field string) Case {
	return Case{Field: field, Kind: KindType, Inputs: []Input{
		{Name: "string", Value: "x"},
		{Name: "integer", Value: 1},
		{Name: "number", Value: 1.5},
		{Name: "boolean", Value: true},
		{Name: "object", Value: map[string]any{}},
		{Name: "array", Value: []any{}},
	}}
}

// Length checks a string's length: each side of min and of max, in
// characters. A negative min or max is not checked.
func Length(field string, min, max int) Case {
	c := Case{Field: field, Kind: KindLength}
	add := func(n int, side string) {
		if n >= 0 {
			c.Inputs = append(c.Inputs, Input{Name: fmt.Sprintf("length %d (%s)", n, side), Value: strings.Repeat("a", n)})
		}
	}
	if min >= 0 {
		add(min-1, "under min")
		add(min, "min")
	}
	if max >= 0 {
		add(max, "max")
		add(max+1, "over max")
	}
	if min < 0 && max < 0 {
		c.err = errors.New("a length case needs a min or a max")
	}
	return c
}

// Bounds checks a number's bounds, inclusive: each side of min and of max. An
// integral bound steps by 1, any other by the next representable number. A NaN
// min or max is not checked.
func Bounds(field string, min, max float64) Case {
	c := Case{Field: field, Kind: KindBounds}
	add := func(v float64, side string) {
		c.Inputs = append(c.Inputs, Input{Name: fmt.Sprintf("%s (%s)", number(v), side), Value: json.Number(number(v))})
	}
	step := func(v, dir float64) float64 {
		if v == math.Trunc(v) {
			return v + dir
		}
		return math.Nextafter(v, v+dir)
	}
	if !math.IsNaN(min) {
		add(step(min, -1), "under min")
		add(min, "min")
	}
	if !math.IsNaN(max) {
		add(max, "max")
		add(step(max, 1), "over max")
	}
	if math.IsNaN(min) && math.IsNaN(max) {
		c.err = errors.New("a bounds case needs a min or a max")
	}
	return c
}

// Enum checks a field limited to values: each value, and one that is none of
// them.
func Enum[V string | int | float64 | bool](field string, values ...V) Case {
	c := Case{Field: field, Kind: KindEnum}
	if len(values) == 0 {
		c.err = errors.New("an enum case needs its values")
		return c
	}
	for _, v := range values {
		c.Inputs = append(c.Inputs, Input{Name: fmt.Sprintf("%v (in the enum)", v), Value: v})
	}
	in := func(x any) bool { return slices.ContainsFunc(values, func(v V) bool { return any(v) == x }) }
	var out any
	switch first := any(values[0]).(type) {
	case string:
		s := first + "-not-in-the-enum"
		for in(s) {
			s += "-"
		}
		out = s
	case int:
		m := first
		for _, v := range values {
			m = max(m, any(v).(int))
		}
		out = m + 1
	case float64:
		m := first
		for _, v := range values {
			m = max(m, any(v).(float64))
		}
		out = m + 1
	case bool:
		switch {
		case in(true) && in(false):
			out = "true"
		case in(true):
			out = false
		default:
			out = true
		}
	}
	c.Inputs = append(c.Inputs, Input{Name: fmt.Sprintf("%v (not in the enum)", out), Value: out})
	return c
}

// formats holds a valid and an invalid sample of each format the helper knows.
var formats = map[string][2]string{
	"email":     {"ann@example.com", "not an email"},
	"date-time": {"2026-01-02T03:04:05Z", "not a date-time"},
	"date":      {"2026-01-02", "2026-13-45"},
	"uri":       {"https://example.com/a", "not a uri"},
	"uuid":      {"123e4567-e89b-12d3-a456-426614174000", "not-a-uuid"},
	"ipv4":      {"192.0.2.1", "999.0.0.1"},
}

// Format checks a string format: a valid sample and an invalid one. It knows
// email, date-time, date, uri, uuid and ipv4; for another, add inputs With.
func Format(field, format string) Case {
	c := Case{Field: field, Kind: KindFormat}
	samples, ok := formats[format]
	if !ok {
		known := make([]string, 0, len(formats))
		for k := range formats {
			known = append(known, k)
		}
		sort.Strings(known)
		c.err = fmt.Errorf("format %q has no samples here (known: %s); add inputs with Case.With", format, strings.Join(known, ", "))
		return c
	}
	c.Inputs = []Input{
		{Name: fmt.Sprintf("%q (valid %s)", samples[0], format), Value: samples[0]},
		{Name: fmt.Sprintf("%q (invalid %s)", samples[1], format), Value: samples[1]},
	}
	return c
}

// Verdict is one side's answer to an input.
type Verdict struct {
	Accepted bool
	// Errors are "field: message" lines, in order.
	Errors []string
}

func (v Verdict) String() string {
	if v.Accepted {
		return "accepts"
	}
	return "refuses (" + strings.Join(v.Errors, "; ") + ")"
}

// Result is one input of one case, through both sides.
type Result struct {
	Field  string
	Kind   Kind
	Input  string
	Body   string
	Schema Verdict
	Rules  Verdict
	// Reason is the declared reason when this difference was expected.
	Reason string
}

// Differ reports whether the two sides disagree.
func (r Result) Differ() bool { return r.Schema.Accepted != r.Rules.Accepted }

func (r Result) String() string {
	return fmt.Sprintf("%s, %s, input %s: the schema %s, Rules() %s (body %s)", r.Field, r.Kind, r.Input, r.Schema, r.Rules, r.Body)
}

// Report holds every result of a run.
type Report struct {
	Results []Result
}

// Disagreements are the results whose sides differ with no declared reason.
func (rep Report) Disagreements() []Result {
	return rep.filter(func(r Result) bool { return r.Differ() && r.Reason == "" })
}

// Expected are the results whose sides differ as declared.
func (rep Report) Expected() []Result {
	return rep.filter(func(r Result) bool { return r.Differ() && r.Reason != "" })
}

// Unmet are the results declared to differ whose sides agree.
func (rep Report) Unmet() []Result {
	return rep.filter(func(r Result) bool { return !r.Differ() && r.Reason != "" })
}

func (rep Report) filter(keep func(Result) bool) []Result {
	var out []Result
	for _, r := range rep.Results {
		if keep(r) {
			out = append(out, r)
		}
	}
	return out
}

// Check runs the cases and fails t on each disagreement, naming the field, the
// input and both verdicts. An expected difference is logged with its reason; a
// declared one that does not happen fails. A case outside the six kinds, or a
// valid body either side refuses, stops the test.
func Check[T any](t *testing.T, registry *jsonschema.Registry, id, valid string, cases ...Case) {
	t.Helper()
	rep, err := Run[T](t, registry, id, valid, cases...)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rep.Disagreements() {
		t.Errorf("parity: %s", r)
	}
	for _, r := range rep.Expected() {
		t.Logf("parity: expected difference: %s; reason: %s", r, r.Reason)
	}
	for _, r := range rep.Unmet() {
		t.Errorf("parity: a declared difference did not happen: %s; declared reason: %s", r, r.Reason)
	}
}

// Run runs the cases and returns every result; Check is Run that fails the
// test. It returns an error, and no report, for a case outside the six kinds,
// a malformed case, an input declared expected that the case does not make,
// or a valid body that either side refuses.
func Run[T any](tb testing.TB, registry *jsonschema.Registry, id, valid string, cases ...Case) (Report, error) {
	tb.Helper()
	if err := checkCases(cases); err != nil {
		return Report{}, err
	}
	if registry == nil {
		return Report{}, errors.New("schematest: the registry is nil")
	}
	schema, err := registry.Schema(id)
	if err != nil {
		return Report{}, fmt.Errorf("schematest: %w", err)
	}
	base, err := decode([]byte(valid))
	if err != nil {
		return Report{}, fmt.Errorf("schematest: the valid body: %w", err)
	}

	client := laraveltest.New(tb, laravel.Options{
		Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Post("/schematest/parity", func(r *web.Request) *web.Response {
				if _, err := r.Validate[T](); err != nil {
					return web.Fail(err)
				}
				return web.NoContent()
			})
		}},
	})
	sides := func(body []byte) (Verdict, Verdict, error) {
		rules, err := rulesVerdict(client, body)
		return schemaVerdict(schema, body), rules, err
	}

	if s, r, err := sides([]byte(valid)); err != nil {
		return Report{}, err
	} else if !s.Accepted || !r.Accepted {
		return Report{}, fmt.Errorf("schematest: both sides must accept the valid body %s: the schema %s, Rules() %s", valid, s, r)
	}

	var rep Report
	seen := map[string]bool{}
	for _, c := range cases {
		inputs := append([]Input{
			{Name: "missing", Missing: true},
			{Name: "null", Value: nil},
			{Name: "blank", Value: ""},
		}, c.Inputs...)
		for _, in := range inputs {
			key := c.Field + "\x00" + in.Name
			reason := c.Expected[in.Name]
			if seen[key] && reason == "" {
				continue
			}
			seen[key] = true
			body, err := with(base, c.Field, in)
			if err != nil {
				return Report{}, err
			}
			s, r, err := sides(body)
			if err != nil {
				return Report{}, fmt.Errorf("schematest: %s, input %s: %w", c.Field, in.Name, err)
			}
			rep.Results = append(rep.Results, Result{
				Field: c.Field, Kind: c.Kind, Input: in.Name, Body: string(body),
				Schema: s, Rules: r, Reason: reason,
			})
		}
	}
	return rep, nil
}

func checkCases(cases []Case) error {
	if len(cases) == 0 {
		return errors.New("schematest: no case is given")
	}
	for _, c := range cases {
		if !slices.Contains(Kinds, c.Kind) {
			return fmt.Errorf("schematest: parity does not cover %q on %s: only required, type, length, bounds, enum and format can be said by both a schema and Rules(), so a pass here would say nothing about it", c.Kind, c.Field)
		}
		if c.Field == "" {
			return fmt.Errorf("schematest: a %s case names no field", c.Kind)
		}
		if c.err != nil {
			return fmt.Errorf("schematest: %s: %w", c.Field, c.err)
		}
		for name := range c.Expected {
			if !makes(c, name) {
				return fmt.Errorf("schematest: %s, %s: an expected difference names input %q, which the case does not make", c.Field, c.Kind, name)
			}
		}
	}
	return nil
}

func makes(c Case, name string) bool {
	if name == "missing" || name == "null" || name == "blank" {
		return true
	}
	return slices.ContainsFunc(c.Inputs, func(in Input) bool { return in.Name == name })
}

func schemaVerdict(schema *jsonschema.Schema, body []byte) Verdict {
	err := schema.Validate(body)
	if err == nil {
		return Verdict{Accepted: true}
	}
	var verr *jsonschema.ValidationError
	if !errors.As(err, &verr) {
		return Verdict{Errors: []string{err.Error()}}
	}
	var lines []string
	for _, f := range schemas.Fields(verr) {
		for _, m := range f.Messages {
			lines = append(lines, f.Field+": "+m)
		}
	}
	return Verdict{Errors: lines}
}

func rulesVerdict(client *laraveltest.Client, body []byte) (Verdict, error) {
	res := client.WithHeader("Accept", "application/json").PostBody("/api/schematest/parity", "application/json", body)
	switch {
	case res.Status < 300:
		return Verdict{Accepted: true}, nil
	case res.Status == http.StatusUnprocessableEntity:
		var payload struct {
			Errors map[string][]string `json:"errors"`
		}
		if err := json.Unmarshal([]byte(res.Body), &payload); err != nil {
			return Verdict{}, fmt.Errorf("the 422 is not the framework's JSON: %w", err)
		}
		keys := make([]string, 0, len(payload.Errors))
		for k := range payload.Errors {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var lines []string
		for _, k := range keys {
			for _, m := range payload.Errors[k] {
				lines = append(lines, k+": "+m)
			}
		}
		return Verdict{Errors: lines}, nil
	default:
		return Verdict{}, fmt.Errorf("r.Validate[T] answered %d, neither accepting nor refusing as validation: %s", res.Status, res.Body)
	}
}

func decode(b []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// with returns the body with the input at the field's dot path.
func with(base any, field string, in Input) ([]byte, error) {
	raw, err := json.Marshal(base)
	if err != nil {
		return nil, err
	}
	root, err := decode(raw) // a deep copy
	if err != nil {
		return nil, err
	}
	tokens := strings.Split(field, ".")
	parent := root
	for i, tok := range tokens[:len(tokens)-1] {
		next, err := step(parent, tok)
		if err != nil {
			return nil, fmt.Errorf("schematest: %s is not in the valid body: %s: %w", field, strings.Join(tokens[:i+1], "."), err)
		}
		parent = next
	}
	last := tokens[len(tokens)-1]
	switch p := parent.(type) {
	case map[string]any:
		if in.Missing {
			delete(p, last)
		} else {
			p[last] = in.Value
		}
	case []any:
		i, err := strconv.Atoi(last)
		if err != nil || i < 0 || i >= len(p) {
			return nil, fmt.Errorf("schematest: %s is not in the valid body", field)
		}
		if in.Missing {
			return nil, fmt.Errorf("schematest: %s is a list item: it can't be missing", field)
		}
		p[i] = in.Value
	default:
		return nil, fmt.Errorf("schematest: %s is not in the valid body", field)
	}
	return json.Marshal(root)
}

func step(v any, tok string) (any, error) {
	switch p := v.(type) {
	case map[string]any:
		next, ok := p[tok]
		if !ok {
			return nil, errors.New("no such key")
		}
		return next, nil
	case []any:
		i, err := strconv.Atoi(tok)
		if err != nil || i < 0 || i >= len(p) {
			return nil, errors.New("no such item")
		}
		return p[i], nil
	}
	return nil, errors.New("not an object or a list")
}

func number(v float64) string {
	return strconv.FormatFloat(v, 'g', -1, 64)
}
