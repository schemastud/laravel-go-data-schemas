package schemas

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"go.laravel.com/validation"
	"go.laravel.com/web"

	jsonschema "github.com/schemastud/go-json-schema"
	"github.com/schemastud/go-json-schema/ladder"
)

// VersionField is the body property a request names its schema version in
// when [Versions.Field] is empty: the $id of the version the body was
// written against, as whiffletree's readings carry it.
const VersionField = "schema"

// Versions is a ladder door: the older versions of one schema that
// [ValidateSchema] reads by climbing go-json-schema's migration ladder to
// the current one before binding. Declare it with [Schemas.Reads].
type Versions struct {
	// Current is the $id the door binds at, one of the ids named at [New].
	// It names a whole document: no JSON-pointer fragment.
	Current string
	// Older are the earlier versions of the same schema (same base and
	// name, lower version) that the door climbs from. Each must be in the
	// registry; none need be named at [New].
	Older []string
	// Field is the body property that names the version a request was
	// written against. Empty means [VersionField].
	Field string
	// Transforms are the custom transforms the ladder's custom-transform rung
	// runs, or nil for none.
	Transforms *ladder.Transforms
	// Rungs are tried after the default three (structural, declared
	// mapping, custom transform), such as ladder.LLMRung.
	Rungs []ladder.Rung
	// TypedEmpty lets the structural rung fill an added required field
	// with no default with its type's empty value.
	TypedEmpty bool
}

// door is a declared Versions, resolved at Register.
type door struct {
	current  string
	field    string
	accepted []string
	docs     map[string][]byte
	schemas  map[string]*jsonschema.Schema
	ladder   *ladder.Ladder
}

// Reads declares a ladder door for v.Current and returns s. Call it before
// the application starts; Register refuses a door whose versions are not
// one schema's, not older than Current, or not in the registry.
func (s *Schemas) Reads(v Versions) *Schemas {
	s.versions = append(s.versions, v)
	return s
}

// resolveDoors checks and compiles each declared Versions.
func (s *Schemas) resolveDoors() error {
	doors := make(map[string]*door, len(s.versions))
	var problems []error
	for _, v := range s.versions {
		d, err := s.resolveDoor(v)
		if err != nil {
			problems = append(problems, err)
			continue
		}
		if _, dup := doors[d.current]; dup {
			problems = append(problems, fmt.Errorf("schemas: %s has two ladder doors: declare each schema's versions once", d.current))
			continue
		}
		doors[d.current] = d
	}
	if len(problems) > 0 {
		return errors.Join(problems...)
	}
	s.doors = doors

	return nil
}

func (s *Schemas) resolveDoor(v Versions) (*door, error) {
	if !slices.Contains(s.ids, v.Current) {
		return nil, fmt.Errorf("schemas: the ladder door's current version %q is not one of the schemas named at schemas.New", v.Current)
	}
	if len(v.Older) == 0 {
		return nil, fmt.Errorf("schemas: the ladder door for %s names no older version", v.Current)
	}
	current, err := wholeID(v.Current)
	if err != nil {
		return nil, err
	}
	d := &door{
		current: v.Current,
		field:   v.Field,
		docs:    map[string][]byte{},
		schemas: map[string]*jsonschema.Schema{},
	}
	if d.field == "" {
		d.field = VersionField
	}
	ids := []jsonschema.ID{current}
	for _, older := range v.Older {
		id, err := wholeID(older)
		if err != nil {
			return nil, err
		}
		if !id.SameSchema(current) || id.Version >= current.Version {
			return nil, fmt.Errorf("schemas: the ladder door for %s names %s, which is not an older version of the same schema", v.Current, older)
		}
		if slices.Contains(ids, id) {
			return nil, fmt.Errorf("schemas: the ladder door for %s names %s twice", v.Current, older)
		}
		ids = append(ids, id)
	}
	for _, id := range ids {
		ref := id.String()
		doc, ok := s.registry.Document(ref)
		if !ok {
			return nil, fmt.Errorf("schemas: the ladder door for %s: the registry does not hold %s", v.Current, ref)
		}
		schema, err := s.registry.Schema(ref)
		if err != nil {
			return nil, fmt.Errorf("schemas: %w", err)
		}
		d.docs[ref] = doc
		d.schemas[ref] = schema
	}
	slices.SortFunc(ids, jsonschema.ID.Compare)
	for _, id := range ids {
		d.accepted = append(d.accepted, id.String())
	}

	var opts []ladder.Option
	if v.Transforms != nil {
		opts = append(opts, ladder.WithTransforms(v.Transforms))
	}
	if v.TypedEmpty {
		opts = append(opts, ladder.WithTypedEmpty())
	}
	rungs := append([]ladder.Rung{ladder.Structural(), ladder.DeclaredMapping(), ladder.CustomTransform(v.Transforms)}, v.Rungs...)
	for i, r := range rungs {
		rungs[i] = markedRung{Rung: r, field: d.field}
	}
	d.ladder = ladder.New(rungs, opts...)

	return d, nil
}

// wholeID parses ref as a versioned $id that names a whole document.
func wholeID(ref string) (jsonschema.ID, error) {
	if strings.Contains(ref, "#") {
		return jsonschema.ID{}, fmt.Errorf("schemas: a ladder door reads whole documents, and %s names a fragment", ref)
	}
	id, err := jsonschema.ParseID(ref)
	if err != nil {
		return jsonschema.ID{}, fmt.Errorf("schemas: a ladder door's versions are versioned $ids: %w", err)
	}
	if id.String() != ref {
		return jsonschema.ID{}, fmt.Errorf("schemas: a ladder door's version %s does not read back as itself (%s)", ref, id)
	}

	return id, nil
}

// markedRung sets the version field of its rung's candidate to the target
// $id, so a schema that fixes its own version with a const accepts the
// climbed document.
type markedRung struct {
	ladder.Rung
	field string
}

func (m markedRung) Propose(ctx context.Context, req *ladder.Request) (map[string]any, bool, error) {
	candidate, ok, err := m.Rung.Propose(ctx, req)
	if err != nil || !ok || candidate == nil {
		return candidate, ok, err
	}
	if _, named := req.Payload()[m.field]; named {
		candidate[m.field] = req.ToID()
	}

	return candidate, true, nil
}

func (m markedRung) Confidence() float64 {
	if c, ok := m.Rung.(interface{ Confidence() float64 }); ok {
		return c.Confidence()
	}

	return 1
}

// Accepted returns the versions the ladder door for current reads, oldest
// first and current last, or nil when current has no door.
func (s *Schemas) Accepted(current string) []string {
	if d := s.doors[current]; d != nil {
		return slices.Clone(d.accepted)
	}

	return nil
}

// VersionError is the answer to a body that names a version the ladder door
// cannot bring to its current one: a version it does not read, or one whose
// climb no rung completed. It renders as whiffletree-web's version 422:
// {"error": "...", "accepted": [...]}, where accepted lists the versions
// the door reads, oldest first.
type VersionError struct {
	Named    string
	Current  string
	Accepted []string
	// Reason is the ladder's quarantine reason for a climb that failed, or
	// empty for a version the door does not read.
	Reason ladder.Quarantine
}

func (e *VersionError) Error() string {
	if e.Reason != "" {
		return "this host cannot read schema " + e.Named + " as " + e.Current
	}

	return "this host does not read schema " + e.Named
}

// StatusCode is 422.
func (e *VersionError) StatusCode() int { return http.StatusUnprocessableEntity }

// Respond renders the 422 with accepted.
func (e *VersionError) Respond(*web.Request) *web.Response {
	return web.JSON(map[string]any{
		"error":    e.Error(),
		"accepted": e.Accepted,
	}).WithStatus(http.StatusUnprocessableEntity)
}

// named returns the version raw names in d's field: ok is false for a body
// that is not a JSON object or has no string there.
func (d *door) named(raw []byte) (string, bool) {
	var head map[string]json.RawMessage
	if json.Unmarshal(raw, &head) != nil {
		return "", false
	}
	var id string
	if json.Unmarshal(head[d.field], &id) != nil || id == "" {
		return "", false
	}

	return id, true
}

// climb brings raw, a body naming the older version from, to d's current
// version. It returns the climbed document's JSON.
func (d *door) climb(ctx context.Context, raw []byte, from string) ([]byte, error) {
	if !slices.Contains(d.accepted, from) {
		return nil, &VersionError{Named: from, Current: d.current, Accepted: slices.Clone(d.accepted)}
	}
	if err := d.schemas[from].Validate(raw); err != nil {
		if verr, ok := errors.AsType[*jsonschema.ValidationError](err); ok {
			return nil, &web.InputError{Fields: Fields(verr)}
		}
		return nil, fmt.Errorf("schemas: %s: %w", from, err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var payload map[string]any
	if err := dec.Decode(&payload); err != nil {
		return nil, &web.Error{Status: http.StatusBadRequest, Message: "The request body must be valid JSON.", Err: err}
	}
	// One hop per version, oldest first: each hop reads the declarations
	// (x-migrate-from, x-migrate, defaults) of the version it climbs to.
	named, at := from, slices.Index(d.accepted, from)
	for _, to := range d.accepted[at+1:] {
		result, err := d.ladder.Migrate(ctx, payload, d.docs[from], d.docs[to])
		if err != nil {
			return nil, fmt.Errorf("schemas: climbing %s to %s: %w", from, to, err)
		}
		if result.Quarantined {
			return nil, &VersionError{Named: named, Current: d.current, Accepted: slices.Clone(d.accepted), Reason: result.Reason}
		}
		payload, from = result.Migrated, to
	}
	climbed, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("schemas: encoding the document climbed from %s: %w", named, err)
	}
	// The gate accepted it against the current version; check it again
	// through the compiled schema the door binds at, so a climbed body is
	// held to the same schema as one sent at the current version.
	if err := d.schemas[d.current].Validate(climbed); err != nil {
		return nil, &VersionError{Named: named, Current: d.current, Accepted: slices.Clone(d.accepted), Reason: ladder.QuarantineNoRung}
	}

	return climbed, nil
}

// refuseEmbeddedAuthorizer returns the 500 error for a T, read through a
// ladder door, with an exported anonymous field (a struct, a pointer to a
// struct or an interface, at any depth of embedding) that has Authorize. The
// framework's r.Validate[T] runs T's own Authorize and every embedded one; a
// climbed body cannot go through r.Validate[T], and go.laravel.com v0.4.0 has
// no call that runs Authorize and Rules on a value already filled in
// (binding 05), so such a T is refused, before the body is read and whatever
// version it names, rather than authorized less on an older version.
func refuseEmbeddedAuthorizer[T any](id string) error {
	t := reflect.TypeFor[T]()
	if t.Kind() != reflect.Struct {
		return fmt.Errorf("schemas: ValidateSchema[%s] against %s, which has a ladder door: T must be a struct", t, id)
	}
	if path, ok := embeddedAuthorizer(t, t.Name(), map[reflect.Type]bool{}); ok {
		return fmt.Errorf("schemas: ValidateSchema[%s] against %s, which has a ladder door: %s embeds an Authorize, which a climbed body could not run: go.laravel.com v0.4.0 has no call that runs Authorize and Rules on a value already filled in (binding 05); hold it in a named field instead and call it from an Authorize of %s's own", t, id, path, t)
	}

	return nil
}

var authorizerType = reflect.TypeFor[interface{ Authorize(*web.Request) error }]()

// embeddedAuthorizer names the first exported anonymous field under t, at
// any depth of embedding, that has Authorize.
func embeddedAuthorizer(t reflect.Type, at string, seen map[reflect.Type]bool) (string, bool) {
	if seen[t] {
		return "", false
	}
	seen[t] = true
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.Anonymous || !f.IsExported() {
			continue
		}
		path := at + "." + f.Name
		ft := f.Type
		if ft.Kind() == reflect.Interface {
			if ft.Implements(authorizerType) {
				return path, true
			}
			continue
		}
		if ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if ft.Kind() != reflect.Struct {
			continue
		}
		if _, ok := reflect.PointerTo(ft).MethodByName("Authorize"); ok {
			return path, true
		}
		if inner, ok := embeddedAuthorizer(ft, path, seen); ok {
			return inner, true
		}
	}

	return "", false
}

// bindClimbed binds climbed, a document the ladder brought to the current
// version, into T. The framework binds only the body it parsed, which is the
// version the client sent, so T's own Authorize runs on the zero value, as
// the framework authorizes before binding; then the climbed document is
// decoded with encoding/json and checked with T's Rules through the
// validation package instead of r.Validate[T]. [refuseEmbeddedAuthorizer]
// has already refused a T with an embedded Authorize.
func bindClimbed[T any](r *web.Request, climbed []byte) (T, error) {
	var zero, value T
	if a, ok := any(&value).(interface{ Authorize(*web.Request) error }); ok {
		if err := a.Authorize(r); err != nil {
			return zero, err
		}
	}
	if err := json.Unmarshal(climbed, &value); err != nil {
		return zero, fmt.Errorf("schemas: binding the climbed document into %T: %w", value, err)
	}
	var data map[string]any
	if err := json.Unmarshal(climbed, &data); err != nil {
		return zero, fmt.Errorf("schemas: reading the climbed document: %w", err)
	}
	failed, err := validation.Validator{}.Validate(r.Context(), validation.Input{
		Data:         data,
		Target:       &value,
		RuleResolver: requestRules{r},
	})
	if err != nil {
		return zero, err
	}
	if len(failed) > 0 {
		return zero, &web.InputError{Fields: failed}
	}

	return value, nil
}

// requestRules runs a form's Rules(*web.Request) (validation.Rules, error),
// as the framework's own binding does.
type requestRules struct{ r *web.Request }

var requestRulesType = reflect.TypeFor[interface {
	Rules(*web.Request) (validation.Rules, error)
}]()

func (rr requestRules) SupportsRules(t reflect.Type) bool { return t.Implements(requestRulesType) }

func (rr requestRules) ResolveRules(target any) (validation.Rules, error) {
	return target.(interface {
		Rules(*web.Request) (validation.Rules, error)
	}).Rules(rr.r)
}
