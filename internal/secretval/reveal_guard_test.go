// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package secretval_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// revealers names every source file that may take a secret out of its type,
// with the reason it has to. Paths are relative to the module root and use "/".
//
// The file that will still have to enter itself is known: the place the
// alerting setting is written into its record and read back from it.
//
// Adding a line is meant to be an argument: every file here holds a plain
// string that a log call or an error text could pick up.
var revealers = map[string]string{
	"internal/alerting/sender.go": "the address goes on the wire here",
	"internal/alerting/target.go": "the address is checked for its shape here",
}

// revealUses returns the lines on which file gets hold of a method named
// Reveal: a call without arguments, the method taken as a value, or the method
// expression on Secret.
//
// It goes by name and not by type. A second type with a Reveal that hands out a
// secret should be noticed just as much.
func revealUses(fset *token.FileSet, file *ast.File) []int {
	// A call with arguments is some other method that happens to share the
	// name. Inspect reaches the call before the selector inside it.
	otherMethod := map[*ast.SelectorExpr]bool{}
	var lines []int
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if sel, ok := ast.Unparen(n.Fun).(*ast.SelectorExpr); ok && len(n.Args) > 0 && !namesSecret(sel.X) {
				otherMethod[sel] = true
			}
		case *ast.SelectorExpr:
			if n.Sel.Name == "Reveal" && !otherMethod[n] {
				lines = append(lines, fset.Position(n.Sel.Pos()).Line)
			}
		}
		return true
	})
	return lines
}

// namesSecret says whether x is written as the type Secret, which makes a
// selector on it a method expression: the receiver then arrives as an argument.
func namesSecret(x ast.Expr) bool {
	x = ast.Unparen(x)
	if star, ok := x.(*ast.StarExpr); ok {
		x = star.X
	}
	switch x := x.(type) {
	case *ast.Ident:
		return x.Name == "Secret"
	case *ast.SelectorExpr:
		return x.Sel.Name == "Secret"
	}
	return false
}

func TestRevealIsCalledOnlyWhereItIsMeant(t *testing.T) {
	root := filepath.Join("..", "..")

	found := map[string][]int{}
	scanned := 0
	for _, top := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			// A test may read a value; it is not a way into the daemon's log.
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			scanned++
			if lines := revealUses(fset, file); len(lines) > 0 {
				found[filepath.ToSlash(rel)] = lines
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", top, err)
		}
	}

	// A guard that reads nothing passes for the wrong reason.
	if scanned < 100 {
		t.Fatalf("read only %d source files; the guard is not reaching the tree", scanned)
	}

	var unknown []string
	for path, lines := range found {
		if _, listed := revealers[path]; listed {
			continue
		}
		for _, line := range lines {
			unknown = append(unknown, path+":"+strconv.Itoa(line))
		}
	}
	slices.Sort(unknown)
	if len(unknown) > 0 {
		t.Errorf("these lines take a secret out of its type and their files are not on the list:\n  %s\n\n"+
			"Either add the file to revealers in internal/secretval/reveal_guard_test.go, with a sentence "+
			"saying why it needs the value in the clear, or remove the call.",
			strings.Join(unknown, "\n  "))
	}

	var stale []string
	for path := range revealers {
		if len(found[path]) == 0 {
			stale = append(stale, path)
		}
	}
	slices.Sort(stale)
	if len(stale) > 0 {
		t.Errorf("these entries in revealers are stale, their files no longer call Reveal:\n  %s\n\n"+
			"An entry for a call that does not exist reads as a permission. Remove it.",
			strings.Join(stale, "\n  "))
	}
}

// A search that finds nothing would show up above only as stale entries, and
// with an empty list not at all. This shows that it does find what it is for.
func TestTheGuardSeesACall(t *testing.T) {
	for name, c := range map[string]struct {
		body string
		want int
	}{
		"a call":                    {`_ = s.Reveal()`, 1},
		"a call on a field":         {`_ = a.b.secret.Reveal()`, 1},
		"a call on a result":        {`_ = load().Reveal()`, 1},
		"the method as a value":     {`f := s.Reveal; _ = f()`, 1},
		"handed on as a function":   {`use(s.Reveal)`, 1},
		"the method expression":     {`_ = secretval.Secret.Reveal(s)`, 1},
		"the expression on pointer": {`_ = (*secretval.Secret).Reveal(&s)`, 1},
		"with an argument":          {`_ = x.Reveal(1)`, 0},
		"without a receiver":        {`_ = Reveal()`, 0},
		"another method":            {`_ = s.IsSet()`, 0},
	} {
		fset := token.NewFileSet()
		src := "package p\n\nfunc _() {\n\t" + c.body + "\n}\n"
		file, err := parser.ParseFile(fset, "probe.go", src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got := revealUses(fset, file)
		if len(got) != c.want {
			t.Errorf("%s (%s): found %d, want %d", name, c.body, len(got), c.want)
			continue
		}
		if c.want == 1 && got[0] != 4 {
			t.Errorf("%s: reported line %d, want 4", name, got[0])
		}
	}
}
