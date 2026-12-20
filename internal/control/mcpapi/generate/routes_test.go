package main

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/selfdrivingjazz/cuelight/internal/control/mcpapi/internal/inventory"
)

// Walk production registrations independently of OpenAPI. New methodless
// mounts need explicit review too: one may expose a whole new credential class.
func TestRouteInventory(t *testing.T) {
	var ops map[string]entry
	if err := json.Unmarshal(manifest(), &ops); err != nil {
		t.Fatal(err)
	}
	wanted := map[string]bool{}
	for _, e := range ops {
		wanted[e.route()] = true
	}
	for route := range inventory.ProtocolRoutes {
		wanted[route] = true
	}
	mounts := map[string]bool{}
	for _, mount := range strings.Fields(`
		app:mux:/ composition:root:/api/v1/ composition:root:/updates/
		composition:api:/ composition:api:/player/ composition:api:/player/remote-sessions composition:api:/player/remote-sessions/
		composition:api:/player/app-tokens composition:api:/player/screenshots/ composition:api:/player/software/ composition:api:/remote/
		composition:api:/media composition:api:/media/ composition:api:/screenshots composition:api:/screenshots/ composition:api:/usage/
		composition:api:/software composition:api:/software/ composition:api:/browser-node/ composition:api:/app/
		composition:api:/browser-nodes composition:api:/browser-nodes/ webnode:mux:/player/
		composition:browserPlayer:/player/remote-sessions composition:browserPlayer:/player/remote-sessions/ composition:browserPlayer:/player/app-tokens composition:browserPlayer:/player/
	`) {
		mounts[mount] = true
	}
	found := map[string]bool{}
	add := func(method, path string) {
		key := method + " " + path
		if !wanted[key] || found[key] {
			t.Errorf("unreviewed or duplicate route %s", key)
		}
		found[key] = true
	}
	editorSubset := false
	fset := token.NewFileSet()
	err := filepath.WalkDir("../..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		pkg := file.Name.Name
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || (sel.Sel.Name != "Handle" && sel.Sel.Name != "HandleFunc") {
				return true
			}
			receiver, ok := sel.X.(*ast.Ident)
			lit, literal := call.Args[0].(*ast.BasicLit)
			// The editor binds a closed subset of the generated operation
			// inventory. TestEditorRouteInventory reviews every method and path.
			if ok && pkg == "mcpapi" && receiver.Name == "editor" && filepath.Base(path) == "editor.go" && !literal && sel.Sel.Name == "HandleFunc" && !editorSubset {
				editorSubset = true
				return true
			}
			if !ok || !literal || lit.Kind != token.STRING {
				t.Fatalf("review dynamic registration at %s", fset.Position(call.Pos()))
			}
			pattern, _ := strconv.Unquote(lit.Value)
			method, route, hasMethod := strings.Cut(pattern, " ")
			if !hasMethod {
				key := pkg + ":" + receiver.Name + ":" + pattern
				if mounts[key] {
					delete(mounts, key)
					return true
				}
				if pkg != "composition" || receiver.Name != "root" {
					t.Errorf("unreviewed mount: %s", key)
					return true
				}
				add("*", pattern)
				return true
			}
			route = strings.ReplaceAll(route, "{releaseID}", "{releaseId}")
			if pkg == "mcpapi" && receiver.Name == "editor" {
				add(method, "/control/api/v1"+route)
				return true
			}
			if pkg == "app" || strings.HasPrefix(route, "/updates/") {
				add(method, route)
				return true
			}
			if pkg == "composition" && receiver.Name == "browserPlayer" || pkg == "webnode" && !strings.HasPrefix(route, "/browser-nodes") {
				route = "/browser-node" + route
			}
			add(method, "/api/v1"+route)
			if pkg == "playerapi" || (pkg == "remote" || pkg == "appaccess") && strings.HasPrefix(route, "/player/") {
				add(method, "/api/v1/browser-node"+route)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for mount := range mounts {
		t.Errorf("missing mount %s", mount)
	}
	for route := range wanted {
		if !found[route] && !(strings.HasPrefix(route, "HEAD ") && found["GET "+route[5:]]) {
			t.Errorf("missing route %s", route)
		}
	}
}
