// Package internal_test checks the dependency direction of the controller.
package internal_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const module = "github.com/Jaws-Platform/beacon/internal/"

// transports are the packages that speak HTTP, SQL or AWS.
var transports = []string{
	"net/http", "database/sql", "github.com/go-chi/", "github.com/danielgtaylor/huma", "github.com/jackc/", "github.com/aws/",
	module + "httpapi", module + "postgres", module + "awsadapter", module + "scheduler", module + "legacy", module + "app",
}

// layers lists what each inner package may never import. The decision
// packages are pure; the use cases see storage and AWS only through their
// own interfaces.
var layers = map[string][]string{
	"canonical": append([]string{module}, transports...),
	"operation": append([]string{module + "control", module + "promotion", "context", "os", "math/rand", "crypto/rand"}, transports...),
	"release":   append([]string{module + "control", module + "promotion", "context", "os", "math/rand", "crypto/rand"}, transports...),
	"promotion": append([]string{module + "control", "context", "os", "math/rand", "crypto/rand"}, transports...),
	"control":   transports,
}

// only names the single package allowed to import each driver.
var only = map[string]string{
	"github.com/jackc/": "postgres", "github.com/go-chi/": "httpapi", "github.com/danielgtaylor/huma": "httpapi",
}

func imports(t *testing.T, directory string) map[string]string {
	t.Helper()
	found := map[string]string{}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(directory, entry.Name()), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range file.Imports {
			found[strings.Trim(spec.Path.Value, `"`)] = entry.Name()
		}
	}
	return found
}

func TestDecisionsStayFreeOfTransports(t *testing.T) {
	for layer, forbidden := range layers {
		used := imports(t, layer)
		if len(used) == 0 {
			t.Fatalf("package %s has no source files", layer)
		}
		for path, file := range used {
			for _, prefix := range forbidden {
				if strings.HasPrefix(path, prefix) {
					t.Errorf("%s/%s imports %s", layer, file, path)
				}
			}
		}
	}
}

func TestEachDriverHasOneAdapter(t *testing.T) {
	packages, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range packages {
		if !entry.IsDir() || entry.Name() == "testkit" {
			continue
		}
		for path, file := range imports(t, entry.Name()) {
			for driver, owner := range only {
				if strings.HasPrefix(path, driver) && entry.Name() != owner {
					t.Errorf("%s/%s imports %s, which belongs to %s", entry.Name(), file, path, owner)
				}
			}
			if strings.HasPrefix(path, "github.com/aws/") && entry.Name() != "awsadapter" && entry.Name() != "legacy" && entry.Name() != "app" {
				t.Errorf("%s/%s imports %s", entry.Name(), file, path)
			}
			if strings.HasPrefix(path, module+"testkit") {
				t.Errorf("%s/%s imports the test fixtures", entry.Name(), file)
			}
		}
	}
}

// The production controller starts no other program.
func TestNoSubprocesses(t *testing.T) {
	directories := []string{filepath.Join("..", "cmd", "beacon")}
	packages, _ := os.ReadDir(".")
	for _, entry := range packages {
		if entry.IsDir() && entry.Name() != "testkit" {
			directories = append(directories, entry.Name())
		}
	}
	for _, directory := range directories {
		for path, file := range imports(t, directory) {
			if path == "os/exec" || path == "plugin" || path == "syscall" && directory != filepath.Join("..", "cmd", "beacon") {
				t.Errorf("%s/%s imports %s", directory, file, path)
			}
		}
	}
}
