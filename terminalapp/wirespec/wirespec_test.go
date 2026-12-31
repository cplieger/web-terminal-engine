package wirespec_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/cplieger/go/wiregen/v3"
	"github.com/cplieger/web-terminal-engine/terminalapp"
	"github.com/cplieger/web-terminal-engine/terminalapp/wirespec"
)

// Every call of the module can be written down and called from TypeScript.
func TestTheDocumentsAndTheClientCanBeWritten(t *testing.T) {
	r, err := wirespec.Registry(t.Context(), &terminalapp.Config{Program: "example-terminal", ID: "example", Title: "Example", Metrics: http.NotFoundHandler()}, wirespec.Own{Description: "Terminals in the browser."})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	document := filepath.Join(dir, "openapi.json")
	if err := r.Generate(t.Context(), wiregen.WithOpenAPIFiles(document), wiregen.WithReferenceFiles(filepath.Join(dir, "reference.html"), filepath.Join(dir, "reference.md")), wiregen.WithTSDir(filepath.Join(dir, "web"))); err != nil {
		t.Fatal(err)
	}
	var said struct {
		Paths map[string]any `json:"paths"`
	}
	b, err := os.ReadFile(document)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &said); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/terminals/{id}/open", "/api/auth/setup/password", "/api/settings/terminals", "/api/signin/reach", "/api/backups/make", "/api/openapi.json"} {
		if said.Paths[path] == nil {
			t.Errorf("the document does not know %s", path)
		}
	}
	if keep := os.Getenv("KEEP_CLIENT"); keep != "" {
		if err := os.CopyFS(keep, os.DirFS(dir)); err != nil {
			t.Fatal(err)
		}
	}
}
