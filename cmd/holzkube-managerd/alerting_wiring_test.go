// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/alerting"
)

// TestTheDaemonWiresAlerting holds the pieces of main.go that alerting needs
// and no compiler asks for, each with what a daemon without it does. Like the
// drift watch's guard it reads the syntax tree, so a comment counts for
// nothing.
func TestTheDaemonWiresAlerting(t *testing.T) {
	t.Parallel()

	const (
		file   = "main.go"
		module = "github.com/holzcloud/holzkube-manager/internal/"
	)
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parsing %s: %v", file, err)
	}
	alertPkg := importName(t, f, module+"alerting", file)
	api := importName(t, f, module+"httpapi", file)
	handlerPkg := importName(t, f, module+"httpapi/handlers", file)
	histPkg := importName(t, f, module+"history", file)
	storePkg := importName(t, f, module+"store/fsstore", file)
	ctxPkg := importName(t, f, "context", file)
	metricsPkg := importName(t, f, module+"metrics", file)

	var news []*ast.CallExpr
	svc := ""
	ast.Inspect(f, func(n ast.Node) bool {
		if as, ok := n.(*ast.AssignStmt); ok && len(as.Rhs) == 1 {
			if call, ok := as.Rhs[0].(*ast.CallExpr); ok && isSelectorCall(call, alertPkg, "New") {
				if id, ok := as.Lhs[0].(*ast.Ident); ok {
					svc = id.Name
				}
			}
		}
		if call, ok := n.(*ast.CallExpr); ok && isSelectorCall(call, alertPkg, "New") {
			news = append(news, call)
		}
		return true
	})

	// Piece 1: the service is built, with everything it reads and writes.
	if len(news) != 1 || svc == "" || len(news[0].Args) != 1 {
		t.Fatalf("%s does not call %s.New exactly once with one argument and keep the result (%d calls): "+
			"a daemon without the service tells nobody anything", file, alertPkg, len(news))
	}
	lit, ok := news[0].Args[0].(*ast.CompositeLit)
	if !ok {
		t.Fatalf("the argument of %s.New at %s is not a literal: the guard reads the fields it sets",
			alertPkg, fset.Position(news[0].Pos()))
	}
	for _, key := range []string{"Machines", "Clusters", "Records", "Jobs", "Host", "Config", "StatePath", "Sender"} {
		if field(lit, key) == nil {
			t.Errorf("%s.New does not set %s: the service would fail, or stay blind to it", alertPkg, key)
		}
	}
	if v := field(lit, "Read"); v == nil || !isSelectorOn(v, storePkg, "ReadFile") {
		t.Errorf("%s.New does not set Read to %s.ReadFile: the data directory is read through the store", alertPkg, storePkg)
	}
	if v := field(lit, "Write"); v == nil || !isSelectorOn(v, storePkg, "WriteFileAtomic") {
		t.Errorf("%s.New does not set Write to %s.WriteFileAtomic: a state half written after a power cut "+
			"reports everything again", alertPkg, storePkg)
	}
	if v := field(lit, "DryRun"); v == nil || !isSelectorName(v, "DryRun") {
		t.Errorf("%s.New does not set DryRun from the configuration: a dry run would send to the receiver", alertPkg)
	}

	// Piece 2: the loop runs, on a context with no deadline and no request
	// behind it.
	var runs []*ast.GoStmt
	ast.Inspect(f, func(n ast.Node) bool {
		if g, ok := n.(*ast.GoStmt); ok && isMethodCall(g.Call, svc, "Run") {
			runs = append(runs, g)
		}
		return true
	})
	switch {
	case len(runs) != 1:
		t.Errorf("%s starts %s.Run in a goroutine %d times, want exactly once: without it nothing is ever told",
			file, svc, len(runs))
	case len(runs[0].Call.Args) == 0:
		t.Errorf("%s.Run at %s is given no context", svc, fset.Position(runs[0].Pos()))
	default:
		id, ok := runs[0].Call.Args[0].(*ast.Ident)
		if !ok || !derivedFromBackground(f, id.Name, ctxPkg) {
			t.Errorf("the context of %s.Run at %s is not made by %s.WithCancel(%s.Background()): "+
				"a context with a deadline ends the alerts without a word", svc, fset.Position(runs[0].Pos()), ctxPkg, ctxPkg)
		}
	}

	// Piece 3: the routes get the service, inside the literal.
	if got := literalFields(f, api, "Deps", "Alerting"); len(got) != 1 {
		t.Errorf("the %s.Deps literal sets Alerting %d times, want once: "+
			"a field set after the literal is nil in every handler, and the routes answer 502", api, len(got))
	} else if id, ok := got[0].(*ast.Ident); !ok || id.Name != svc {
		t.Errorf("Alerting in the %s.Deps literal is not the service %s that is run: the routes would set up another one", api, svc)
	}

	// Piece 4: temperatures and disks reach the service from the sampler's
	// reading. There is one reader of a node's hardware, and alerting listens.
	if got := literalFields(f, histPkg, "SamplerDeps", "Hardware"); len(got) != 1 {
		t.Errorf("the %s.SamplerDeps literal sets Hardware %d times, want once", histPkg, len(got))
	} else if fn, ok := got[0].(*ast.FuncLit); !ok || !handsTheReadingOn(fn, svc) {
		t.Errorf("Hardware in the %s.SamplerDeps literal does not read the hardware, give node, reading and error "+
			"to %s.ObserveHardware and return the same two: without it no temperature and no disk of a node is "+
			"ever reported, or the charts get something else than was read", histPkg, svc)
	}

	// Piece 5: the routes are in the table.
	found := false
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "routeTable" {
			continue
		}
		ast.Inspect(fn, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok && isSelectorCall(call, handlerPkg, "AlertingRoutes") {
				found = true
			}
			return true
		})
	}
	if !found {
		t.Errorf("routeTable does not call %s.AlertingRoutes: the setting could not be reached, 404", handlerPkg)
	}

	// Piece 6: the exporter is told how the channel stands.
	if got := literalFields(f, metricsPkg, "Deps", "Alerting"); len(got) != 1 {
		t.Errorf("the %s.Deps literal sets Alerting %d times, want once: "+
			"without it /metrics never says whether anybody would be told", metricsPkg, len(got))
	} else if fn, ok := got[0].(*ast.FuncLit); !ok || !slices.ContainsFunc(callsIn(fn), func(c *ast.CallExpr) bool {
		return isSelectorCall(c, svc, "ChannelStat")
	}) {
		t.Errorf("Alerting in the %s.Deps literal is not a function that asks %s.ChannelStat", metricsPkg, svc)
	}
}

// callsIn is every call inside n.
func callsIn(n ast.Node) []*ast.CallExpr {
	var out []*ast.CallExpr
	ast.Inspect(n, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			out = append(out, call)
		}
		return true
	})
	return out
}

// TestTheContractNamesEveryWordOfTheDocument: a receiver is written against
// docs/api-contract.md. A word the daemon can send and the contract does not
// have is one that script has never heard of.
func TestTheContractNamesEveryWordOfTheDocument(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "api-contract.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(raw), "\n## Alerting\n")
	if !found {
		t.Fatal("docs/api-contract.md has no section \"## Alerting\"")
	}
	section, _, _ = strings.Cut(section, "\n## ")

	golden, err := os.ReadFile(filepath.Join("..", "..", "internal", "alerting", "testdata", "document-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(golden, &document); err != nil {
		t.Fatal(err)
	}
	events, ok := document["events"].([]any)
	if !ok || len(events) == 0 {
		t.Fatal("the golden document has no events to take the keys from")
	}

	words := []string{
		"/api/v1/alerting", "/api/v1/alerting/test",
		"holzkube_alerting_enabled", "holzkube_alerting_conditions_firing",
		"holzkube_alerting_last_delivery_age_seconds", "holzkube_alerting_delivery_failing",
		"conflict.alerting-not-configured", "upstream.alerting-unavailable",
	}
	for key := range document {
		words = append(words, key)
	}
	for _, e := range events {
		event, ok := e.(map[string]any)
		if !ok {
			t.Fatal("an event of the golden document is no object")
		}
		for key := range event {
			words = append(words, key)
		}
	}
	for _, k := range alerting.Kinds() {
		words = append(words, string(k))
	}
	for _, tr := range []alerting.Transition{
		alerting.TransitionAttention, alerting.TransitionWorsened, alerting.TransitionRecovered,
	} {
		words = append(words, string(tr))
	}
	for _, s := range []alerting.Severity{alerting.SeverityWarning, alerting.SeverityCritical} {
		words = append(words, string(s))
	}
	// Without ClassCancelled, which is never stored, logged or shown.
	for _, c := range []alerting.Class{
		alerting.ClassOK, alerting.ClassTimeout, alerting.ClassUnreachable, alerting.ClassTLS,
		alerting.ClassRefused, alerting.ClassRateLimited, alerting.ClassServer, alerting.ClassRedirect,
		alerting.ClassBadAddress, alerting.ClassDryRun,
	} {
		words = append(words, string(c))
	}

	// In code marks: "ok" or "host" somewhere in a sentence is not the contract
	// naming it.
	for _, w := range words {
		if !strings.Contains(section, "`"+w+"`") {
			t.Errorf("the Alerting section of docs/api-contract.md does not name `%s`", w)
		}
	}
}

// handsTheReadingOn says fn is
//
//	view, err := x.Hardware(ctx, id)
//	svc.ObserveHardware(id, view, err)
//	return view, err
//
// whatever the names are.
func handsTheReadingOn(fn *ast.FuncLit, svc string) bool {
	if len(fn.Body.List) != 3 {
		return false
	}
	read, ok := fn.Body.List[0].(*ast.AssignStmt)
	if !ok || len(read.Lhs) != 2 || len(read.Rhs) != 1 {
		return false
	}
	call, ok := read.Rhs[0].(*ast.CallExpr)
	if !ok || !isSelectorName(call.Fun, "Hardware") || len(call.Args) != 2 {
		return false
	}
	tell, ok := fn.Body.List[1].(*ast.ExprStmt)
	if !ok {
		return false
	}
	observe, ok := tell.X.(*ast.CallExpr)
	if !ok || !isSelectorCall(observe, svc, "ObserveHardware") || len(observe.Args) != 3 {
		return false
	}
	ret, ok := fn.Body.List[2].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 2 {
		return false
	}
	name := func(e ast.Expr) string {
		if id, ok := e.(*ast.Ident); ok {
			return id.Name
		}
		return ""
	}
	view, readErr := name(read.Lhs[0]), name(read.Lhs[1])
	return view != "" && readErr != "" &&
		name(observe.Args[0]) == name(call.Args[1]) &&
		name(observe.Args[1]) == view && name(observe.Args[2]) == readErr &&
		name(ret.Results[0]) == view && name(ret.Results[1]) == readErr
}

// callsSettings says the file asks a store for the settings record.
func callsSettings(f *ast.File) bool {
	return slices.ContainsFunc(callsNamed(f, "Settings"), func(c *ast.CallExpr) bool { return len(c.Args) == 0 })
}

// settingsReaders are the files that may ask for the settings record. The
// record carries the webhook address, token and all, so each is here for a
// reason, and the list is exact in both directions.
var settingsReaders = map[string]string{
	"internal/auth/walllink.go":          "the wall links are kept on the record",
	"internal/httpapi/handlers/setup.go": "the first account creates the record",
	"cmd/holzkube-managerd/main.go":      "hands the store to the alerting setting",
}

// TestOnlyKnownFilesReadTheSettingsRecord. What must never happen is that
// something which shows or exports -- the support bundle, the wall -- grows a
// look at this record and takes the address along.
func TestOnlyKnownFilesReadTheSettingsRecord(t *testing.T) {
	t.Parallel()

	found := map[string]bool{}
	for _, root := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join("..", "..", root), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			if callsSettings(f) {
				rel, err := filepath.Rel(filepath.Join("..", ".."), path)
				if err != nil {
					return err
				}
				found[filepath.ToSlash(rel)] = true
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}

	for file := range found {
		if _, known := settingsReaders[file]; !known {
			t.Errorf("%s reads the settings record, which carries the webhook address and its token. "+
				"The support bundle and the wall must never read it. If this file has to, say why in settingsReaders "+
				"and make sure nothing it reads there is shown, logged or exported.", file)
		}
	}
	for file, why := range settingsReaders {
		if !found[file] {
			t.Errorf("settingsReaders names %s (%s), which does not call Settings(): remove the stale entry", file, why)
		}
	}
}

func TestTheGuardOfTheSettingsRecordSeesACall(t *testing.T) {
	t.Parallel()

	for source, want := range map[string]bool{
		"package p\nfunc f() { st.Settings().Get(ctx) }":      true,
		"package p\nfunc f() { d.Store.Settings() }":          true,
		"package p\nfunc f() { use(st.Settings) }":            false,
		"package p\nfunc f() { other.Settings(record) }":      false,
		"package p\n// st.Settings() in a comment\nvar x int": false,
	} {
		f, err := parser.ParseFile(token.NewFileSet(), "x.go", source, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %q: %v", source, err)
		}
		if got := callsSettings(f); got != want {
			t.Errorf("%q: found %v, want %v", source, got, want)
		}
	}
}
