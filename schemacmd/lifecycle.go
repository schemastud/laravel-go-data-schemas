package schemacmd

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	laravel "go.laravel.com"
	"go.laravel.com/console"

	jsonschema "github.com/schemastud/go-json-schema"
	"github.com/schemastud/go-json-schema/schemagen"
)

// WithFrozen returns the package with the directory of frozen schemas that
// schema:check, schema:freeze and schema:freeze-version read and write, and
// the options of its store (such as [jsonschema.WithStrict]). The program
// names it, typically from its own configuration; each command's --dir
// overrides it for one run. Without either, the three commands fail saying so.
//
// The directory holds one file per $id, named and written as
// schemastud/laravel-data-schemas' FilesystemSchemaRegistry writes it, so a
// PHP application and a Go one can share it.
func (c *Commands) WithFrozen(dir string, opts ...jsonschema.FrozenOption) *Commands {
	next := *c
	next.frozenDir = dir
	next.frozenOpts = append([]jsonschema.FrozenOption(nil), opts...)

	return &next
}

// frozen is what the three lifecycle commands share: the configured store,
// the --dir that overrides it and the live schemas.
type frozen struct {
	entries []schemagen.Entry
	dir     string
	opts    []jsonschema.FrozenOption
	flagDir string
}

func (f *frozen) dirFlag(flags *flag.FlagSet) {
	flags.StringVar(&f.flagDir, "dir", "", "The `directory` of frozen schemas, over the one the application configured")
}

func (f *frozen) directory(c *console.Console, name string) (string, bool) {
	dir := f.flagDir
	if dir == "" {
		dir = f.dir
	}
	if dir == "" {
		c.Errorf("%s has no frozen directory: pass schemacmd.New(...).WithFrozen(dir), or --dir.", name)

		return "", false
	}

	return dir, true
}

// readStore opens the directory read-only: checking never makes it.
func (f *frozen) readStore(dir string) *jsonschema.FrozenStore {
	return jsonschema.OpenFrozen(os.DirFS(dir), f.opts...)
}

// live projects each entry's schema now, named by its Go type.
func (f *frozen) live() ([]jsonschema.LiveSchema, error) {
	out := make([]jsonschema.LiveSchema, 0, len(f.entries))
	for _, e := range f.entries {
		b, err := schemagen.Generate(e.Value, e.ID)
		if err != nil {
			return nil, fmt.Errorf("%T: %w", e.Value, err)
		}
		out = append(out, jsonschema.LiveSchema{Name: fmt.Sprintf("%T", e.Value), Schema: b})
	}

	return out, nil
}

// report prints what PHP's schema:check and schema:freeze both print before
// they decide: the counts, a loud line when nothing was checked, the unfrozen
// schemas and the inert changes.
func report(c *console.Console, r jsonschema.DriftResult, unfrozenLabel string) {
	c.Infof("Checked %d versioned schema(s); %d %s.", len(r.Checked), len(r.Unfrozen), unfrozenLabel)
	if len(r.Checked) == 0 {
		c.Warn("Discovered NOTHING. Pass schemacmd.New a schemagen.Entry for each versioned schema: a green " +
			"check that checked nothing reports the same thing as an application with no versioned schemas.")
	}
	if len(r.Unfrozen) > 0 {
		c.Info("Unfrozen:")
		for _, name := range r.Unfrozen {
			c.Infof("  - %s", name)
		}
	}
	// Reported, never silent: an inert delta is not drift, but a reader told
	// nothing cannot tell "no delta" from "a delta not counted".
	if len(r.Refreezable) > 0 {
		c.Infof("Inert changes in %d schema(s) - NOT drift:", len(r.Refreezable))
		for _, e := range r.Refreezable {
			c.Infof("  - %s", e.Reason)
		}
	}
}

func drifted(c *console.Console, r jsonschema.DriftResult, heading string) error {
	c.Errorf(heading, len(r.Drifted))
	for _, e := range r.Drifted {
		c.Errorf("  - %s", e.Reason)
	}

	return console.Exit(1)
}

// checkCommand is schema:check, PHP's SchemaCheckCommand: it compares each
// live schema with its frozen version, writes nothing, and fails on drift.
type checkCommand struct{ frozen }

func (*checkCommand) Name() string { return "schema:check" }
func (*checkCommand) Description() string {
	return "Fail when a versioned schema drifts from its frozen version without a version bump"
}

func (k *checkCommand) Flags(flags *flag.FlagSet) { k.dirFlag(flags) }

func (*checkCommand) Arguments() []laravel.Argument { return nil }

func (k *checkCommand) Run(_ context.Context, c *console.Console) error {
	dir, ok := k.directory(c, "schema:check")
	if !ok {
		return console.Exit(2)
	}
	live, err := k.live()
	if err != nil {
		return failed(c, err)
	}
	r, err := jsonschema.CheckDrift(k.readStore(dir), live)
	if err != nil {
		return failed(c, err)
	}
	report(c, r, "new/unfrozen")
	if r.HasDrift() {
		return drifted(c, r, "Schema drift detected in %d schema(s):")
	}
	c.Success("No schema drift detected.")

	return nil
}

// freezeCommand is schema:freeze, PHP's SchemaFreezeCommand: it reports as
// schema:check does, refuses on drift, and writes each live schema whose $id
// is not frozen. Each write is a permanent promise to serve that $id, so it
// confirms first, and refuses without --force when it cannot ask.
type freezeCommand struct {
	frozen
	dryRun bool
	force  bool
}

func (*freezeCommand) Name() string { return "schema:freeze" }
func (*freezeCommand) Description() string {
	return "Freeze each versioned schema not yet frozen into the write-once frozen directory"
}

func (z *freezeCommand) Flags(flags *flag.FlagSet) {
	z.dirFlag(flags)
	flags.BoolVar(&z.dryRun, "dry-run", false, "Report what would be frozen, and write nothing")
	flags.BoolVar(&z.force, "force", false, "Freeze without confirming (required when the console cannot ask)")
}

func (*freezeCommand) Arguments() []laravel.Argument { return nil }

func (z *freezeCommand) Run(ctx context.Context, c *console.Console) error {
	dir, ok := z.directory(c, "schema:freeze")
	if !ok {
		return console.Exit(2)
	}
	live, err := z.live()
	if err != nil {
		return failed(c, err)
	}
	// Report before writing: the check reads, and makes no directory.
	r, err := jsonschema.CheckDrift(z.readStore(dir), live)
	if err != nil {
		return failed(c, err)
	}
	report(c, r, "unfrozen")
	if r.HasDrift() {
		return drifted(c, r, "Schema drift in %d schema(s): freeze refused. Bump the version first:")
	}
	unfrozen := make(map[string]bool, len(r.Unfrozen))
	for _, name := range r.Unfrozen {
		unfrozen[name] = true
	}
	var todo []jsonschema.LiveSchema
	for _, l := range live {
		if unfrozen[l.Name] {
			todo = append(todo, l)
		}
	}
	if len(todo) > 0 {
		c.Infof("WOULD FREEZE %d schema(s), each one a permanent promise to serve its $id:", len(todo))
		for _, l := range todo {
			c.Infof("  - %s", l.Name)
		}
	}
	if z.dryRun {
		c.Info("Dry run - nothing written.")

		return nil
	}
	if len(todo) == 0 {
		c.Info("Froze 0 schema(s).")

		return nil
	}
	if !z.force {
		if c.Input == nil {
			c.Error("Refusing to freeze non-interactively without --force: frozen schemas are write-once.")

			return console.Exit(1)
		}
		yes, err := c.Confirm(ctx, fmt.Sprintf("Freeze %d write-once schema(s)? This cannot be undone.", len(todo)), false)
		if err != nil {
			return err
		}
		if !yes {
			c.Info("Aborted - nothing written.")

			return nil
		}
	}
	store, err := jsonschema.NewFrozenDir(dir, z.opts...)
	if err != nil {
		return failed(c, err)
	}
	written, err := jsonschema.Freeze(store, todo)
	if err != nil {
		if errors.Is(err, jsonschema.ErrFrozenConflict) {
			c.Error("Cannot freeze: a schema changed shape without a version bump.")
		}
		return failed(c, err)
	}
	c.Successf("Froze %d schema(s):", len(written))
	for _, id := range written {
		c.Infof("  - %s", id)
	}

	return nil
}

// freezeVersionCommand is schema:freeze-version, PHP's
// SchemaFreezeVersionCommand: it reads one complete schema file and freezes it
// under the $id the file carries. A different schema under that $id is a
// conflict, and fails.
//
// Unlike PHP, it writes into the same frozen directory as schema:check and
// schema:freeze: PHP's writes into another store (data-schemas.
// registry_directory), so a $id it froze could still read as unfrozen.
type freezeVersionCommand struct{ frozen }

func (*freezeVersionCommand) Name() string { return "schema:freeze-version" }
func (*freezeVersionCommand) Description() string {
	return "Freeze one schema version, read from a JSON file, into the write-once frozen directory"
}

func (v *freezeVersionCommand) Flags(flags *flag.FlagSet) { v.dirFlag(flags) }

func (*freezeVersionCommand) Arguments() []laravel.Argument {
	return []laravel.Argument{{
		Name:        "FILE",
		Description: "A JSON schema document carrying an absolute versioned $id",
		Required:    true,
	}}
}

func (v *freezeVersionCommand) Run(_ context.Context, c *console.Console) error {
	dir, ok := v.directory(c, "schema:freeze-version")
	if !ok {
		return console.Exit(2)
	}
	file := c.Args[0]
	data, err := os.ReadFile(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			c.Errorf("Schema file not found: %s", file)

			return console.Exit(1)
		}
		return failed(c, err)
	}
	var doc map[string]any
	if json.Unmarshal(data, &doc) != nil || doc == nil {
		c.Error("Schema file does not contain a valid JSON object.")

		return console.Exit(1)
	}
	id, _ := doc["$id"].(string)
	if strings.TrimSpace(id) == "" {
		c.Errorf("Cannot freeze %s: it carries no $id.", file)

		return console.Exit(1)
	}
	store, err := jsonschema.NewFrozenDir(dir, v.opts...)
	if err != nil {
		return failed(c, err)
	}
	wrote, err := store.Register(data)
	if err != nil {
		if errors.Is(err, jsonschema.ErrFrozenConflict) {
			c.Error("Cannot freeze: a schema changed shape without a version bump.")
		}
		return failed(c, err)
	}
	if !wrote {
		c.Infof("Already frozen: %s", id)

		return nil
	}
	c.Successf("Froze schema version: %s", id)

	return nil
}
