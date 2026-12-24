package schemacmd_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/laraveltest"

	jsonschema "github.com/schemastud/go-json-schema"
	"github.com/schemastud/go-json-schema/schemagen"
	"github.com/schemastud/go-json-schema/typegen"

	schemas "github.com/schemastud/laravel-go-data-schemas"
	"github.com/schemastud/laravel-go-data-schemas/schemacmd"
)

const (
	orderID  = "https://example.test/schema/order/1.json"
	orderDoc = `{
	"$schema": "https://json-schema.org/draft/2020-12/schema",
	"$id": "https://example.test/schema/order/1.json",
	"title": "Order",
	"type": "object",
	"required": ["email", "quantity"],
	"additionalProperties": false,
	"properties": {
		"email": {"type": "string", "format": "email"},
		"quantity": {"type": "integer", "minimum": 1}
	},
	"$defs": {
		"Loose": {
			"type": "object",
			"properties": {"v": {"anyOf": [{"type": "string"}, {"type": "integer"}]}}
		}
	}
}`
	looseRef  = orderID + "#/$defs/Loose"
	accountID = "https://example.test/schema/account/1.json"
	invoiceID = "https://example.test/schema/invoice/1.json"
)

// Account and Invoice are the application's Go types schemas:generate writes.
type Account struct {
	ID    string `json:"id"`
	Email string `json:"email" jsonschema:"format=email"`
}

type Invoice struct {
	Number int       `json:"number" jsonschema:"minimum=1"`
	Issued time.Time `json:"issued"`
	Note   string    `json:"note,omitempty"`
}

// Line, by its alias, is one of two types named Line in one schema.
type Line struct {
	B int `json:"b"`
}

type packageLine = Line

var entries = []schemagen.Entry{
	{File: "account/1.json", ID: accountID, Value: Account{}},
	{File: "invoice/1.json", ID: invoiceID, Value: Invoice{}},
}

func registry(t *testing.T) *jsonschema.Registry {
	t.Helper()
	reg := jsonschema.NewRegistry()
	if err := reg.Add([]byte(orderDoc)); err != nil {
		t.Fatal(err)
	}
	return reg
}

func client(t *testing.T, list ...schemagen.Entry) *laraveltest.Client {
	t.Helper()
	return laraveltest.New(t, laravel.Options{
		Packages: []laravel.Package{schemas.New(registry(t), orderID), schemacmd.New(list...)},
	})
}

func read(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func put(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mtime(t *testing.T, path string) time.Time {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.ModTime()
}

// past sets a file's time back, so a later write is seen as a change of it.
func past(t *testing.T, path string) time.Time {
	t.Helper()
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	return old
}

func wantTypes(t *testing.T) []byte {
	t.Helper()
	src, err := typegen.Generate(registry(t), "orders", orderID)
	if err != nil {
		t.Fatal(err)
	}
	return src
}

func wantSchema(t *testing.T, e schemagen.Entry) []byte {
	t.Helper()
	b, err := schemagen.Generate(e.Value, e.ID)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTypesWritesTheGeneratorsSource(t *testing.T) {
	out := filepath.Join(t.TempDir(), "orders", "types.go")

	client(t).CommandArgs([]string{"schemas:types", "--package", "orders", "--out", out, orderID}).
		AssertSuccessful().
		AssertErrorOutputContains("Wrote " + out)

	got := read(t, out)
	if !bytes.Equal(got, wantTypes(t)) {
		t.Fatalf("schemas:types wrote\n%s\nwant typegen.Generate's\n%s", got, wantTypes(t))
	}
	if !bytes.Contains(got, []byte("package orders")) || !bytes.Contains(got, []byte("type Order struct")) {
		t.Fatalf("schemas:types wrote no Order type in package orders:\n%s", got)
	}
}

func TestTypesRefusesADifferingFileWithoutForce(t *testing.T) {
	out := filepath.Join(t.TempDir(), "types.go")
	put(t, out, "package orders // edited by hand\n")

	client(t).CommandArgs([]string{"schemas:types", "--package", "orders", "--out", out, orderID}).
		AssertExitCode(1).
		AssertErrorOutputContains("Nothing written: " + out + " differs").
		AssertErrorOutputContains("--force")
	if got := string(read(t, out)); got != "package orders // edited by hand\n" {
		t.Fatalf("the refused file was changed:\n%s", got)
	}

	client(t).CommandArgs([]string{"schemas:types", "--force", "--package", "orders", "--out", out, orderID}).
		AssertSuccessful()
	if !bytes.Equal(read(t, out), wantTypes(t)) {
		t.Fatal("--force did not write the generator's source")
	}
}

func TestTypesLeavesAnIdenticalFileAlone(t *testing.T) {
	out := filepath.Join(t.TempDir(), "types.go")
	put(t, out, string(wantTypes(t)))
	old := past(t, out)

	client(t).CommandArgs([]string{"schemas:types", "--package", "orders", "--out", out, orderID}).
		AssertSuccessful().
		AssertErrorOutputContains(out + " is unchanged")
	if !mtime(t, out).Equal(old) {
		t.Fatal("an identical file was written again")
	}
}

func TestTypesFailsOnASchemaTheGeneratorRefusesWritingNothing(t *testing.T) {
	for name, args := range map[string][]string{
		"refused schema": {"--package", "orders", looseRef},
		"unknown $id":    {"--package", "orders", "https://example.test/schema/nowhere.json"},
		"bad package":    {"--package", "not a name", orderID},
	} {
		t.Run(name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "types.go")
			line := append([]string{"schemas:types", "--out", out}, args...)

			client(t).CommandArgs(line).AssertExitCode(1).AssertErrorOutputContains("typegen:")
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Fatalf("a failed run left %s (%v)", out, err)
			}
		})
	}
}

func TestTypesNeedsItsOptionsAndARef(t *testing.T) {
	out := filepath.Join(t.TempDir(), "types.go")
	client(t).CommandArgs([]string{"schemas:types", "--out", out, orderID}).
		AssertExitCode(2).
		AssertErrorOutputContains("--package and --out")
	client(t).CommandArgs([]string{"schemas:types", "--package", "orders", "--out", out}).
		AssertExitCode(2)
}

func TestGenerateWritesEachEntry(t *testing.T) {
	dir := t.TempDir()

	client(t, entries...).CommandArgs([]string{"schemas:generate", dir}).AssertSuccessful()

	for _, e := range entries {
		if got := read(t, filepath.Join(dir, e.File)); !bytes.Equal(got, wantSchema(t, e)) {
			t.Errorf("%s holds\n%s\nwant schemagen.Generate's\n%s", e.File, got, wantSchema(t, e))
		}
	}
}

func TestGenerateRefusesADifferingFileWritingNone(t *testing.T) {
	dir := t.TempDir()
	account := filepath.Join(dir, "account", "1.json")
	invoice := filepath.Join(dir, "invoice", "1.json")
	put(t, account, `{"edited": true}`+"\n")

	client(t, entries...).CommandArgs([]string{"schemas:generate", dir}).
		AssertExitCode(1).
		AssertErrorOutputContains("Nothing written: " + account + " differs")
	if _, err := os.Stat(invoice); !os.IsNotExist(err) {
		t.Fatalf("a refused run wrote the missing %s (%v)", invoice, err)
	}
	if got := string(read(t, account)); got != `{"edited": true}`+"\n" {
		t.Fatalf("the refused file was changed:\n%s", got)
	}

	client(t, entries...).CommandArgs([]string{"schemas:generate", "--force", dir}).AssertSuccessful()
	if !bytes.Equal(read(t, account), wantSchema(t, entries[0])) || !bytes.Equal(read(t, invoice), wantSchema(t, entries[1])) {
		t.Fatal("--force did not write every entry")
	}
}

func TestGenerateLeavesAnIdenticalFileAloneAndWritesTheRest(t *testing.T) {
	dir := t.TempDir()
	account := filepath.Join(dir, "account", "1.json")
	put(t, account, string(wantSchema(t, entries[0])))
	old := past(t, account)

	client(t, entries...).CommandArgs([]string{"schemas:generate", dir}).
		AssertSuccessful().
		AssertErrorOutputContains(account + " is unchanged")
	if !mtime(t, account).Equal(old) {
		t.Fatal("an identical file was written again")
	}
	if !bytes.Equal(read(t, filepath.Join(dir, "invoice", "1.json")), wantSchema(t, entries[1])) {
		t.Fatal("the missing file was not written")
	}
}

func TestGenerateFailsOnATypeTheGeneratorRefusesWritingNothing(t *testing.T) {
	// Two types both named Line: schemagen refuses them as one $defs entry.
	type Line struct {
		A string `json:"a"`
	}
	type Clash struct {
		Mine   Line        `json:"mine"`
		Theirs packageLine `json:"theirs"`
	}
	dir := t.TempDir()
	list := []schemagen.Entry{entries[0], {File: "clash.json", ID: "https://example.test/schema/clash.json", Value: Clash{}}}

	client(t, list...).CommandArgs([]string{"schemas:generate", dir}).
		AssertExitCode(1).
		AssertErrorOutputContains("clash.json: schemagen: two types are both $defs/Line")
	if names, _ := os.ReadDir(dir); len(names) != 0 {
		t.Fatalf("a failed run wrote %v", names)
	}
}

func TestGenerateRefusesAnEntryOutsideTheDirectory(t *testing.T) {
	dir := t.TempDir()
	list := []schemagen.Entry{{File: "../out.json", ID: accountID, Value: Account{}}}

	client(t, list...).CommandArgs([]string{"schemas:generate", dir}).
		AssertExitCode(1).
		AssertErrorOutputContains("not a file inside the directory")
}

func TestGenerateWithNoEntriesSaysSo(t *testing.T) {
	client(t).CommandArgs([]string{"schemas:generate", t.TempDir()}).
		AssertExitCode(1).
		AssertErrorOutputContains("pass schemacmd.New a schemagen.Entry")
}

func TestGenerateCheck(t *testing.T) {
	dir := t.TempDir()
	client(t, entries...).CommandArgs([]string{"schemas:generate", dir}).AssertSuccessful()

	client(t, entries...).CommandArgs([]string{"schemas:generate", "--check", dir}).
		AssertSuccessful().
		AssertErrorOutputContains("2 schema file(s) match")

	invoice := filepath.Join(dir, "invoice", "1.json")
	put(t, invoice, `{}`+"\n")
	old := past(t, invoice)
	client(t, entries...).CommandArgs([]string{"schemas:generate", "--check", dir}).
		AssertExitCode(1).
		AssertErrorOutputContains("invoice/1.json: differs").
		AssertErrorOutputMissing("account/1.json")
	if got := string(read(t, invoice)); got != "{}\n" || !mtime(t, invoice).Equal(old) {
		t.Fatal("--check wrote a file")
	}

	if err := os.Remove(filepath.Join(dir, "account", "1.json")); err != nil {
		t.Fatal(err)
	}
	client(t, entries...).CommandArgs([]string{"schemas:generate", "--check", dir}).
		AssertExitCode(1).
		AssertErrorOutputContains("account/1.json: missing")
}

// TestSchemasDoesNotCompileSchemagen holds the promise that an application
// that only validates, importing package schemas, never compiles schemagen
// or the reflector it pulls in.
func TestSchemasDoesNotCompileSchemagen(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "github.com/schemastud/laravel-go-data-schemas").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	deps := strings.Fields(string(out))
	for _, dep := range deps {
		if strings.HasSuffix(dep, "/schemagen") || strings.HasPrefix(dep, "github.com/invopop/") {
			t.Errorf("package schemas depends on %s", dep)
		}
	}
	if len(deps) == 0 {
		t.Fatal("go list named no dependencies")
	}
}
