package schemacmd_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/laraveltest"

	jsonschema "github.com/schemastud/go-json-schema"
	"github.com/schemastud/go-json-schema/schemagen"

	schemas "github.com/schemastud/laravel-go-data-schemas"
	"github.com/schemastud/laravel-go-data-schemas/schemacmd"
)

// lifecycle is an application whose schemacmd package has the given entries
// and frozen directory ("" for none).
func lifecycle(t *testing.T, dir string, list []schemagen.Entry, opts ...jsonschema.FrozenOption) *laraveltest.Client {
	t.Helper()
	cmds := schemacmd.New(list...)
	if dir != "" {
		cmds = cmds.WithFrozen(dir, opts...)
	}
	return laraveltest.New(t, laravel.Options{
		Packages: []laravel.Package{schemas.New(registry(t), orderID), cmds},
	})
}

// liveOf is the schema an entry projects now, decoded for editing.
func liveOf(t *testing.T, e schemagen.Entry) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(wantSchema(t, e), &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

// freezeDoc writes doc into dir's store as another program would have.
func freezeDoc(t *testing.T, dir string, doc map[string]any) {
	t.Helper()
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	store, err := jsonschema.NewFrozenDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Register(b); err != nil {
		t.Fatal(err)
	}
}

func frozenIDs(t *testing.T, dir string) []string {
	t.Helper()
	ids, err := jsonschema.OpenFrozen(os.DirFS(dir)).IDs()
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// hashes is each file in dir by name, as PHP's test reads the store.
func hashes(t *testing.T, dir string) map[string]string {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range files {
		sum := sha256.Sum256(read(t, filepath.Join(dir, f.Name())))
		out[f.Name()] = hex.EncodeToString(sum[:])
	}
	return out
}

func sameHashes(a, b map[string]string) bool {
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

// withOptional marks the frozen copy's property with the retired x-optional
// keyword: the live schema has removed it, an inert change.
func withOptional(t *testing.T, e schemagen.Entry, property string) map[string]any {
	t.Helper()
	doc := liveOf(t, e)
	doc["properties"].(map[string]any)[property].(map[string]any)["x-optional"] = true
	return doc
}

// retyped is the entry's schema with one property's type changed: drift.
func retyped(t *testing.T, e schemagen.Entry, property, typ string) map[string]any {
	t.Helper()
	doc := liveOf(t, e)
	doc["properties"].(map[string]any)[property].(map[string]any)["type"] = typ
	return doc
}

func TestCheckReportsEveryLiveSchemaAndWritesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "frozen")
	lifecycle(t, dir, entries).Command("schema:check").
		AssertSuccessful().
		AssertErrorOutputContains("Checked 2 versioned schema(s); 2 new/unfrozen.").
		AssertErrorOutputContains("schemacmd_test.Account").
		AssertErrorOutputContains("No schema drift detected.")
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("schema:check made the frozen directory: %v", err)
	}
}

// PHP's SchemaCheckRetiredOptionalTest, first case.
func TestCheckReportsAnInertRetirementBeforeSuccessWithoutRewritingFrozenBytes(t *testing.T) {
	dir := t.TempDir()
	freezeDoc(t, dir, withOptional(t, entries[0], "email"))
	freezeDoc(t, dir, liveOf(t, entries[1]))
	before := hashes(t, dir)

	lifecycle(t, dir, entries).Command("schema:check").
		AssertSuccessful().
		AssertErrorOutputContains("Inert changes in 1 schema(s) - NOT drift:").
		AssertErrorOutputContains("removed x-optional keyword(s) only").
		AssertErrorOutputContains("No schema drift detected.")
	if !sameHashes(before, hashes(t, dir)) {
		t.Fatal("schema:check changed the frozen files")
	}
}

// PHP's SchemaCheckRetiredOptionalTest, second case.
func TestCheckReportsRealDriftAndRetirementTogether(t *testing.T) {
	dir := t.TempDir()
	freezeDoc(t, dir, withOptional(t, entries[0], "email"))
	freezeDoc(t, dir, retyped(t, entries[1], "note", "integer"))
	before := hashes(t, dir)

	lifecycle(t, dir, entries).Command("schema:check").
		AssertExitCode(1).
		AssertErrorOutputContains("Inert changes in 1 schema(s) - NOT drift:").
		AssertErrorOutputContains("removed x-optional keyword(s) only").
		AssertErrorOutputContains("Schema drift detected in 1 schema(s):").
		AssertErrorOutputContains("schemacmd_test.Invoice diverged from its frozen schema (" + invoiceID + ")").
		AssertErrorOutputMissing("No schema drift detected.")
	if !sameHashes(before, hashes(t, dir)) {
		t.Fatal("schema:check changed the frozen files")
	}
}

func TestCheckWithNoEntriesSaysItCheckedNothing(t *testing.T) {
	lifecycle(t, t.TempDir(), nil).Command("schema:check").
		AssertSuccessful().
		AssertErrorOutputContains("Checked 0 versioned schema(s)").
		AssertErrorOutputContains("Discovered NOTHING")
}

func TestTheFrozenDirectoryIsTheApplicationsOrDir(t *testing.T) {
	for _, name := range []string{"schema:check", "schema:freeze --force", "schema:freeze-version x.json"} {
		lifecycle(t, "", entries).Command(name).
			AssertExitCode(2).
			AssertErrorOutputContains("has no frozen directory").
			AssertErrorOutputContains("WithFrozen")
	}

	configured, other := t.TempDir(), t.TempDir()
	freezeDoc(t, other, retyped(t, entries[0], "email", "integer"))
	c := lifecycle(t, configured, entries)
	c.Command("schema:check").AssertSuccessful()
	c.CommandArgs([]string{"schema:check", "--dir", other}).
		AssertExitCode(1).
		AssertErrorOutputContains(accountID)
}

func TestFreezeWritesEachUnfrozenSchema(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "frozen")
	lifecycle(t, dir, entries).Command("schema:freeze --force").
		AssertSuccessful().
		AssertErrorOutputContains("WOULD FREEZE 2 schema(s)").
		AssertErrorOutputContains("Froze 2 schema(s):").
		AssertErrorOutputContains(accountID).
		AssertErrorOutputContains(invoiceID)

	if got, want := frozenIDs(t, dir), []string{accountID, invoiceID}; !slices.Equal(got, want) {
		t.Fatalf("frozen %q, want %q", got, want)
	}
	for _, e := range entries {
		if _, err := os.Stat(filepath.Join(dir, jsonschema.FrozenFileName(e.ID))); err != nil {
			t.Fatalf("no file under PHP's name for %s: %v", e.ID, err)
		}
	}
	before := hashes(t, dir)

	// PHP's "a scope that freezes nothing still says so": nothing is left.
	lifecycle(t, dir, entries).Command("schema:freeze --force").
		AssertSuccessful().
		AssertErrorOutputContains("Checked 2 versioned schema(s); 0 unfrozen.").
		AssertErrorOutputContains("Froze 0 schema(s).")
	if !sameHashes(before, hashes(t, dir)) {
		t.Fatal("a second freeze changed the frozen files")
	}
	lifecycle(t, dir, entries).Command("schema:check").
		AssertSuccessful().
		AssertErrorOutputContains("0 new/unfrozen")
}

func TestFreezeWritesOnlyWhatIsNotFrozen(t *testing.T) {
	dir := t.TempDir()
	freezeDoc(t, dir, withOptional(t, entries[0], "email"))
	before := hashes(t, dir)

	lifecycle(t, dir, entries).Command("schema:freeze --force").
		AssertSuccessful().
		AssertErrorOutputContains("Froze 1 schema(s):").
		AssertErrorOutputContains(invoiceID)
	after := hashes(t, dir)
	for name, sum := range before {
		if after[name] != sum {
			t.Fatalf("freeze rewrote %s, frozen before it ran", name)
		}
	}
}

func TestFreezeDryRunWritesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "frozen")
	lifecycle(t, dir, entries).Command("schema:freeze --dry-run").
		AssertSuccessful().
		AssertErrorOutputContains("WOULD FREEZE 2 schema(s)").
		AssertErrorOutputContains("Dry run - nothing written.")
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("a dry run made the frozen directory: %v", err)
	}
}

func TestFreezeRefusesOnDrift(t *testing.T) {
	dir := t.TempDir()
	freezeDoc(t, dir, retyped(t, entries[0], "email", "integer"))
	before := hashes(t, dir)

	lifecycle(t, dir, entries).Command("schema:freeze --force").
		AssertExitCode(1).
		AssertErrorOutputContains("Schema drift in 1 schema(s): freeze refused. Bump the version first:").
		AssertErrorOutputContains(accountID)
	if !sameHashes(before, hashes(t, dir)) {
		t.Fatal("a refused freeze wrote the unfrozen schema anyway")
	}
}

func TestFreezeConfirmsWithoutForce(t *testing.T) {
	question := "Freeze 2 write-once schema(s)? This cannot be undone."

	// A console that cannot ask refuses, as PHP's does non-interactively.
	dir := t.TempDir()
	lifecycle(t, dir, entries).Command("schema:freeze").
		AssertExitCode(1).
		AssertErrorOutputContains("Refusing to freeze non-interactively without --force")
	if ids := frozenIDs(t, dir); len(ids) != 0 {
		t.Fatalf("a refused freeze wrote %q", ids)
	}

	lifecycle(t, dir, entries).Command("schema:freeze", laraveltest.Answer(question, "no")).
		AssertSuccessful().
		AssertErrorOutputContains("Aborted - nothing written.")
	if ids := frozenIDs(t, dir); len(ids) != 0 {
		t.Fatalf("an unconfirmed freeze wrote %q", ids)
	}

	lifecycle(t, dir, entries).Command("schema:freeze", laraveltest.Answer(question, "yes")).
		AssertSuccessful().
		AssertErrorOutputContains("Froze 2 schema(s):")
	if got := frozenIDs(t, dir); !slices.Equal(got, []string{accountID, invoiceID}) {
		t.Fatalf("frozen %q", got)
	}
}

func writeJSON(t *testing.T, doc map[string]any) string {
	t.Helper()
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "schema.json")
	put(t, path, string(b))
	return path
}

func TestFreezeVersionFreezesTheFileUnderItsOwnID(t *testing.T) {
	dir := t.TempDir()
	doc := liveOf(t, entries[0])
	doc["$id"] = "https://example.test/schema/account/2.json"
	file := writeJSON(t, doc)

	// The entries play no part: the file is frozen under the $id it carries.
	c := lifecycle(t, dir, nil)
	c.CommandArgs([]string{"schema:freeze-version", file}).
		AssertSuccessful().
		AssertErrorOutputContains("Froze schema version: https://example.test/schema/account/2.json")
	if got := frozenIDs(t, dir); !slices.Equal(got, []string{"https://example.test/schema/account/2.json"}) {
		t.Fatalf("frozen %q", got)
	}

	c.CommandArgs([]string{"schema:freeze-version", file}).
		AssertSuccessful().
		AssertErrorOutputContains("Already frozen: https://example.test/schema/account/2.json")
}

// The ticket's case: a different schema under the same $id is a conflict.
func TestFreezeVersionRefusesADifferentSchemaUnderTheSameID(t *testing.T) {
	dir := t.TempDir()
	c := lifecycle(t, dir, nil)
	c.CommandArgs([]string{"schema:freeze-version", writeJSON(t, liveOf(t, entries[0]))}).AssertSuccessful()
	before := hashes(t, dir)

	c.CommandArgs([]string{"schema:freeze-version", writeJSON(t, retyped(t, entries[0], "email", "integer"))}).
		AssertExitCode(1).
		AssertErrorOutputContains("Cannot freeze: a schema changed shape without a version bump.").
		AssertErrorOutputContains(`Refusing to overwrite frozen schema "` + accountID + `"`)
	if !sameHashes(before, hashes(t, dir)) {
		t.Fatal("a refused freeze-version changed the frozen file")
	}
}

// PHP's default, and the strict mode that is not: a reworded description is
// the same schema, unless the application made its store strict.
func TestFreezeVersionTakesARewordedDescriptionUnlessStrict(t *testing.T) {
	reworded := liveOf(t, entries[0])
	reworded["description"] = "An account, in other words."

	dir := t.TempDir()
	c := lifecycle(t, dir, nil)
	c.CommandArgs([]string{"schema:freeze-version", writeJSON(t, liveOf(t, entries[0]))}).AssertSuccessful()
	c.CommandArgs([]string{"schema:freeze-version", writeJSON(t, reworded)}).
		AssertSuccessful().
		AssertErrorOutputContains("Already frozen: " + accountID)

	strict := t.TempDir()
	s := lifecycle(t, strict, nil, jsonschema.WithStrict())
	s.CommandArgs([]string{"schema:freeze-version", writeJSON(t, liveOf(t, entries[0]))}).AssertSuccessful()
	s.CommandArgs([]string{"schema:freeze-version", writeJSON(t, reworded)}).
		AssertExitCode(1).
		AssertErrorOutputContains("the store is strict")
}

func TestFreezeVersionRefusesAFileItCannotFreeze(t *testing.T) {
	dir := t.TempDir()
	c := lifecycle(t, dir, nil)
	missing := filepath.Join(t.TempDir(), "none.json")
	c.CommandArgs([]string{"schema:freeze-version", missing}).
		AssertExitCode(1).
		AssertErrorOutputContains("Schema file not found: " + missing)

	array := filepath.Join(t.TempDir(), "array.json")
	put(t, array, `[1, 2]`)
	c.CommandArgs([]string{"schema:freeze-version", array}).
		AssertExitCode(1).
		AssertErrorOutputContains("Schema file does not contain a valid JSON object.")

	noID := liveOf(t, entries[0])
	delete(noID, "$id")
	c.CommandArgs([]string{"schema:freeze-version", writeJSON(t, noID)}).
		AssertExitCode(1).
		AssertErrorOutputContains("carries no $id")

	if ids := frozenIDs(t, dir); len(ids) != 0 {
		t.Fatalf("frozen %q", ids)
	}
}

// One store: what freeze-version froze, schema:check reads as frozen (PHP's
// writes into a store of its own, so its check would still say unfrozen).
func TestFreezeVersionAndCheckShareTheStore(t *testing.T) {
	dir := t.TempDir()
	c := lifecycle(t, dir, entries)
	c.CommandArgs([]string{"schema:freeze-version", writeJSON(t, liveOf(t, entries[0]))}).AssertSuccessful()
	c.Command("schema:check").
		AssertSuccessful().
		AssertErrorOutputContains("Checked 2 versioned schema(s); 1 new/unfrozen.")
}
