//go:build unix

package terminal

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/cplieger/go/httpserver/v2"
)

// TestErrorCodesGolden pins web/error-codes.json, the table the npm package
// ships so a client can check its own wording covers every code: refusals
// must be exactly the codes the package writes (writtenCodeSpecs, which
// TestCodeSpecs_matchSource holds to the source), each with its status, and
// endReasons exactly the values of the EndReason* constants in the source.
func TestErrorCodesGolden(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "web", "error-codes.json"))
	if err != nil {
		t.Fatalf("read error-codes.json: %v", err)
	}
	var table struct {
		Refusals []struct {
			Code   httpserver.ErrorCode `json:"code"`
			Status int                  `json:"status"`
		} `json:"refusals"`
		EndReasons []string `json:"endReasons"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&table); err != nil {
		t.Fatalf("parse error-codes.json: %v", err)
	}

	want := map[httpserver.ErrorCode]int{}
	for code, spec := range writtenCodeSpecs(t) {
		want[code] = spec.Status
	}
	seen := map[httpserver.ErrorCode]bool{}
	for _, r := range table.Refusals {
		if seen[r.Code] {
			t.Errorf("error-codes.json lists refusal %q twice", r.Code)
		}
		seen[r.Code] = true
		status, ok := want[r.Code]
		switch {
		case !ok:
			t.Errorf("error-codes.json lists refusal %q, which the session routes never answer", r.Code)
		case status != r.Status:
			t.Errorf("error-codes.json gives %q status %d, the routes answer %d", r.Code, r.Status, status)
		}
	}
	for code := range want {
		if !seen[code] {
			t.Errorf("error-codes.json is missing refusal %q", code)
		}
	}

	wantEnd := endReasonConsts(t)
	gotEnd := slices.Sorted(slices.Values(table.EndReasons))
	if !slices.Equal(gotEnd, wantEnd) {
		t.Errorf("error-codes.json endReasons = %q, the package's EndReason* constants are %q", gotEnd, wantEnd)
	}
}

// endReasonConsts reads the value of every exported EndReason* constant in the
// package's non-test source, sorted, so a new end reason fails the golden test
// until error-codes.json lists it.
func endReasonConsts(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var out []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", f, err)
		}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, name := range vs.Names {
					if !strings.HasPrefix(name.Name, "EndReason") {
						continue
					}
					lit, ok := vs.Values[i].(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						t.Fatalf("%s: %s is not a string literal", fset.Position(name.Pos()), name.Name)
					}
					v, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatal(err)
					}
					out = append(out, v)
				}
			}
		}
	}
	if len(out) == 0 {
		t.Fatal("no EndReason* constant found in the package source")
	}
	slices.Sort(out)
	return out
}
