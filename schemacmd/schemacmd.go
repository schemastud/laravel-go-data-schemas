// Package schemacmd puts go-json-schema's two generators on the application's
// console: schemas:types writes Go types from the schemas the application
// installed, and schemas:generate writes schemas from the application's Go
// types. It is a package of its own so that an application that only
// validates, importing package schemas, never compiles schemagen.
//
// List it in laravel.Options.Packages beside schemas.New, with the Go types to
// write schemas for (Go cannot find types at run time, so the application
// names them):
//
//	laravel.Options{
//		Packages: []laravel.Package{
//			schemas.New(registry, "https://example.com/schema/order/1.json"),
//			schemacmd.New(
//				schemagen.Entry{File: "order/1.json", ID: "https://example.com/schema/order/1.json", Value: StoreOrder{}},
//			),
//		},
//	}
//
// Then:
//
//	laravel schemas:types --package orders --out orders/types.go https://example.com/schema/order/1.json
//	laravel schemas:generate schemas
//	laravel schemas:generate --check schemas
//
// The entries are also the versioned schemas the lifecycle commands compare
// with a directory of frozen schemas, which the application names with
// [Commands.WithFrozen]:
//
//	schemacmd.New(entries...).WithFrozen("schemas/frozen")
//
//	laravel schema:check
//	laravel schema:freeze --dry-run
//	laravel schema:freeze-version schemas/order/2.json
//
// Neither generator writes over a file that exists and differs unless --force is
// given: it names each such file and writes none. A file that already holds
// what would be written is left alone. A schema or type the generator cannot
// handle fails the command with the generator's message, and nothing is
// written.
package schemacmd

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	laravel "go.laravel.com"
	"go.laravel.com/console"

	jsonschema "github.com/schemastud/go-json-schema"
	"github.com/schemastud/go-json-schema/schemagen"
	"github.com/schemastud/go-json-schema/typegen"

	schemas "github.com/schemastud/laravel-go-data-schemas"
)

// Commands is the package: it registers schemas:types, schemas:generate and
// the frozen schemas' schema:check, schema:freeze and schema:freeze-version.
// Make it with [New] and list it in laravel.Options.Packages.
type Commands struct {
	entries    []schemagen.Entry
	frozenDir  string
	frozenOpts []jsonschema.FrozenOption
}

// New returns the package, with the entries schemas:generate writes: each a
// file, relative to the directory the command is given, the schema's $id and
// a value of the Go type. schemas:types needs no entries; schemas:generate
// with none fails, saying so.
func New(entries ...schemagen.Entry) *Commands {
	return &Commands{entries: slices.Clone(entries)}
}

// Register adds the commands to the application's console.
func (c *Commands) Register(app *laravel.Registrar) error {
	life := frozen{entries: c.entries, dir: c.frozenDir, opts: c.frozenOpts}
	app.Commands(
		&typesCommand{},
		&generateCommand{entries: c.entries},
		&checkCommand{frozen: life},
		&freezeCommand{frozen: life},
		&freezeVersionCommand{frozen: life},
	)

	return nil
}

// typesCommand is schemas:types.
type typesCommand struct {
	pkg   string
	out   string
	force bool
}

func (*typesCommand) Name() string { return "schemas:types" }
func (*typesCommand) Description() string {
	return "Write Go types for schemas in the installed registry"
}

func (t *typesCommand) Flags(flags *flag.FlagSet) {
	flags.StringVar(&t.pkg, "package", "", "The Go `name` of the package the file declares")
	flags.StringVar(&t.out, "out", "", "The `file` to write")
	flags.BoolVar(&t.force, "force", false, "Write over the file when it exists and differs")
}

func (*typesCommand) Arguments() []laravel.Argument {
	return []laravel.Argument{{
		Name:        "REF",
		Description: "A schema's $id in the registry, with an optional JSON-pointer fragment",
		Required:    true,
		Many:        true,
	}}
}

func (t *typesCommand) Run(ctx context.Context, c *console.Console) error {
	if t.pkg == "" || t.out == "" {
		c.Error("schemas:types needs --package and --out.")

		return console.Exit(2)
	}
	src, err := typegen.Generate(schemas.From(ctx).Registry(), t.pkg, c.Args...)
	if err != nil {
		return failed(c, err)
	}

	return write(c, []file{{path: t.out, data: src}}, t.force)
}

// generateCommand is schemas:generate.
type generateCommand struct {
	entries []schemagen.Entry
	check   bool
	force   bool
}

func (*generateCommand) Name() string { return "schemas:generate" }
func (*generateCommand) Description() string {
	return "Write the application's schemas from its Go types"
}

func (g *generateCommand) Flags(flags *flag.FlagSet) {
	flags.BoolVar(&g.check, "check", false, "Write nothing; fail naming each file that is missing or differs")
	flags.BoolVar(&g.force, "force", false, "Write over files that exist and differ")
}

func (*generateCommand) Arguments() []laravel.Argument {
	return []laravel.Argument{{Name: "DIR", Description: "The directory the schema files are in", Required: true}}
}

func (g *generateCommand) Run(_ context.Context, c *console.Console) error {
	if len(g.entries) == 0 {
		c.Error("schemas:generate has no types: pass schemacmd.New a schemagen.Entry for each schema to write.")

		return console.Exit(1)
	}
	dir := c.Args[0]
	if g.check {
		if err := schemagen.Check(dir, g.entries...); err != nil {
			return failed(c, err)
		}
		c.Successf("%d schema file(s) match their types.", len(g.entries))

		return nil
	}
	// Every entry is generated before any file is read or written, so a type
	// the generator cannot handle leaves the directory as it was.
	files := make([]file, 0, len(g.entries))
	seen := map[string]bool{}
	for _, e := range g.entries {
		if e.File == "" || !filepath.IsLocal(e.File) {
			return failed(c, fmt.Errorf("schemas:generate: %q is not a file inside the directory", e.File))
		}
		clean := filepath.Clean(e.File)
		if seen[clean] {
			return failed(c, fmt.Errorf("schemas:generate: %s is named by two entries", e.File))
		}
		seen[clean] = true
		src, err := schemagen.Generate(e.Value, e.ID)
		if err != nil {
			return failed(c, fmt.Errorf("%s: %w", e.File, err))
		}
		files = append(files, file{path: filepath.Join(dir, e.File), data: src})
	}

	return write(c, files, g.force)
}

type file struct {
	path string
	data []byte
}

// write writes each file that is missing or differs, making directories as
// needed. Without force it first refuses, writing none, when any file exists
// and differs. A file that already holds the bytes is left alone.
func write(c *console.Console, files []file, force bool) error {
	var changed, refused []file
	for _, f := range files {
		have, err := os.ReadFile(f.path)
		switch {
		case errors.Is(err, os.ErrNotExist):
			changed = append(changed, f)
		case err != nil:
			return failed(c, err)
		case bytes.Equal(have, f.data):
			c.Infof("%s is unchanged.", f.path)
		default:
			changed = append(changed, f)
			refused = append(refused, f)
		}
	}
	if len(refused) > 0 && !force {
		names := make([]string, len(refused))
		for i, f := range refused {
			names[i] = f.path
		}
		c.Errorf("Nothing written: %s differ%s from what would be written. Run again with --force to write over %s.",
			strings.Join(names, ", "), plural(len(names), "", "s"), plural(len(names), "them", "it"))

		return console.Exit(1)
	}
	for _, f := range changed {
		if err := os.MkdirAll(filepath.Dir(f.path), 0o755); err != nil {
			return failed(c, err)
		}
		if err := os.WriteFile(f.path, f.data, 0o644); err != nil {
			return failed(c, err)
		}
		c.Successf("Wrote %s.", f.path)
	}

	return nil
}

// failed prints a generator's message and exits 1 without reporting it: a
// schema or type the generator cannot handle is a fault of the input.
func failed(c *console.Console, err error) error {
	for line := range strings.SplitSeq(err.Error(), "\n") {
		c.Error(line)
	}

	return console.Exit(1)
}

func plural(n int, many, one string) string {
	if n == 1 {
		return one
	}

	return many
}
