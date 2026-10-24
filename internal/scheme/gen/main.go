// Command gen writes the file named by its argument: crew's own packages,
// what each imports of them, and the files each joins onto Crew's data
// directory, as the scheme's «Устройство Crew» draws them. go generate runs
// it in internal/scheme; a test there fails when the file is out of date.
package main

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type pkg struct {
	Path    string   `json:"path"`
	Imports []string `json:"imports,omitempty"`
	Opens   []string `json:"opens,omitempty"` // names joined onto a dir: filepath.Join(dir, "peers.json")
	Users   []string `json:"users,omitempty"` // a base's importers
}

var nameRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: gen FILE")
	}
	// One platform's files, whatever the host: the output is the same everywhere.
	cmd := exec.Command("go", "list", "-json", "-deps", "../../cmd/crew")
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=amd64")
	out, err := cmd.Output()
	if err != nil {
		log.Fatal(err)
	}
	var pkgs []pkg
	mod := ""
	for d := json.NewDecoder(bytes.NewReader(out)); d.More(); {
		var p struct {
			ImportPath, Dir  string
			GoFiles, Imports []string
			Module           *struct {
				Path string
				Main bool
			}
		}
		if err := d.Decode(&p); err != nil {
			log.Fatal(err)
		}
		if p.Module == nil || !p.Module.Main {
			continue
		}
		mod = p.Module.Path
		q := pkg{Path: p.ImportPath}
		for _, i := range p.Imports {
			if strings.HasPrefix(i, mod+"/") {
				q.Imports = append(q.Imports, i)
			}
		}
		for _, f := range p.GoFiles {
			q.Opens = append(q.Opens, opens(filepath.Join(p.Dir, f))...)
		}
		slices.Sort(q.Opens)
		q.Opens = slices.Compact(q.Opens)
		pkgs = append(pkgs, q)
	}
	for i := range pkgs { // paths within the module: internal/api, cmd/crew
		pkgs[i].Path = strings.TrimPrefix(pkgs[i].Path, mod+"/")
		for j, x := range pkgs[i].Imports {
			pkgs[i].Imports[j] = strings.TrimPrefix(x, mod+"/")
		}
	}
	slices.SortFunc(pkgs, func(a, b pkg) int { return strings.Compare(a.Path, b.Path) })
	reduce(pkgs)
	b, _ := json.MarshalIndent(pkgs, "", "\t")
	if err := os.WriteFile(os.Args[1], append(b, '\n'), 0o644); err != nil {
		log.Fatal(err)
	}
}

// reduce keeps the imports a reader follows. A base, imported directly by
// at least half the other packages (platform), stands apart: no edges, its
// importers its users. Of the rest an import goes when the package reaches
// it through another of its imports anyway.
func reduce(pkgs []pkg) {
	users := map[string][]string{}
	for _, p := range pkgs {
		for _, i := range p.Imports {
			users[i] = append(users[i], p.Path)
		}
	}
	base := func(x string) bool { return 2*len(users[x]) >= len(pkgs)-1 }
	imports := map[string][]string{}
	for i, p := range pkgs {
		if base(p.Path) {
			pkgs[i].Imports, pkgs[i].Users = nil, users[p.Path]
		}
		pkgs[i].Imports = slices.DeleteFunc(pkgs[i].Imports, base)
		imports[p.Path] = pkgs[i].Imports
	}
	var reaches func(from, to string) bool
	reaches = func(from, to string) bool {
		return slices.ContainsFunc(imports[from], func(x string) bool { return x == to || reaches(x, to) })
	}
	for i, p := range pkgs {
		pkgs[i].Imports = slices.DeleteFunc(slices.Clone(p.Imports), func(c string) bool {
			return slices.ContainsFunc(p.Imports, func(d string) bool { return d != c && reaches(d, c) })
		})
	}
}

// opens: the names a file joins onto a directory it calls dir:
// filepath.Join(dir, "peers.json"), filepath.Join(s.dir, "rooms").
func opens(file string) []string {
	f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
	if err != nil {
		log.Fatal(err)
	}
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok || len(c.Args) < 2 {
			return true
		}
		if fn, ok := c.Fun.(*ast.SelectorExpr); !ok || fn.Sel.Name != "Join" || ident(fn.X) != "filepath" {
			return true
		}
		lit, ok := c.Args[1].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING || !strings.EqualFold(ident(c.Args[0]), "dir") {
			return true
		}
		if s, err := strconv.Unquote(lit.Value); err == nil && nameRe.MatchString(s) {
			out = append(out, s)
		}
		return true
	})
	return out
}

// ident: the name an expression ends in: x, or s.x.
func ident(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	}
	return ""
}
