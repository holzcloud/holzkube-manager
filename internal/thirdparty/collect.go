// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package thirdparty

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// File is one licence, copying, notice or patents file, verbatim.
type File struct {
	Name string
	Text string
}

// Component is one third-party thing the release contains.
type Component struct {
	Kind    string // "Go module", "Go toolchain" or "npm package"
	Name    string
	Version string

	// Licenses holds the files that grant the licence; Notices the NOTICE and
	// PATENTS files that must travel beside them.
	Licenses []File
	Notices  []File

	// Granted is what the licence texts classify as, all files together.
	Granted []License

	// Supplied is set when the component ships no licence file of its own and
	// the text comes from overrides/ -- see there.
	Supplied string
}

var (
	licenseName = regexp.MustCompile(`(?i)^(licen[cs]e|copying)`)
	noticeName  = regexp.MustCompile(`(?i)^(notice|patents)`)

	// docsLicense matches licence files for a module's documentation, such as
	// go-digest's LICENSE.docs (CC-BY-SA-4.0). Documentation is not compiled
	// into anything, so its licence has nothing to say about the binary.
	docsLicense = regexp.MustCompile(`(?i)[._-]docs?(\.|$)`)
)

// sortFiles keeps the output stable: a directory listing is in an order no
// licence cares about, and the notices file should not change when nothing did.
func sortFiles(files []File) {
	slices.SortFunc(files, func(a, b File) int { return strings.Compare(a.Name, b.Name) })
}

// split sorts a component's files into licences and notices.
func split(files []File) (lic, notice []File) {
	for _, f := range files {
		base := path.Base(f.Name)
		switch {
		case docsLicense.MatchString(base):
			continue
		case licenseName.MatchString(base):
			lic = append(lic, f)
		case noticeName.MatchString(base):
			notice = append(notice, f)
		}
	}
	sortFiles(lic)
	sortFiles(notice)
	return lic, notice
}

// overrides holds licence texts for components that ship none of their own.
//
// A text goes in here only when it was read at the component's upstream source
// and that source is named in the file's first lines, so the claim can be
// checked again. A component that starts shipping its own licence file makes
// its override an error (see finish), so a stale text cannot outlive the reason
// it was added.
//
//go:embed overrides
var embedded embed.FS

// overrides is what finish reads; a test puts its own entries in its place,
// so the mechanism stays tested while no component needs one.
var overrides fs.FS = embedded

func override(name string) (File, bool) {
	file := strings.ReplaceAll(name, "/", "__") + ".txt"
	raw, err := fs.ReadFile(overrides, "overrides/"+file)
	if err != nil {
		return File{}, false
	}
	return File{Name: "LICENSE (supplied, see source below)", Text: string(raw)}, true
}

// finish classifies a component's licence files and fails on anything that is
// not provably a licence this project may ship.
func finish(c *Component) error {
	id := c.Name + "@" + c.Version
	if o, ok := override(c.Name); ok {
		if len(c.Licenses) > 0 {
			return fmt.Errorf("%s: ships its own licence file now; remove internal/thirdparty/overrides for it", id)
		}
		c.Licenses = []File{o}
		c.Supplied = "the package ships no licence file; the text was taken from its upstream repository"
	}
	if len(c.Licenses) == 0 {
		return fmt.Errorf("%s: no licence file. Without the text there is no notice to reproduce "+
			"and no proof the component may ship; find the upstream licence and add it to "+
			"internal/thirdparty/overrides, or do without the component", id)
	}
	for _, f := range c.Licenses {
		got, err := Classify(f.Text)
		if err != nil {
			return fmt.Errorf("%s: %s: %w", id, f.Name, err)
		}
		c.Granted = append(c.Granted, got...)
	}
	slices.Sort(c.Granted)
	c.Granted = slices.Compact(c.Granted)
	return nil
}

// readDir returns the licence and notice files at the top of dir.
func readDir(dir string) ([]File, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []File
	for _, e := range entries {
		if e.IsDir() || (!licenseName.MatchString(e.Name()) && !noticeName.MatchString(e.Name())) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name())) //nolint:gosec // a build tool reading the module cache go list named
		if err != nil {
			return nil, err
		}
		out = append(out, File{Name: e.Name(), Text: string(raw)})
	}
	return out, nil
}

// mplCheck fails when any file of an MPL-2.0 component other than its licence
// carries the Exhibit B notice.
func mplCheck(c *Component, dir string) error {
	if !slices.Contains(c.Granted, MPL2) {
		return nil
	}
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || licenseName.MatchString(d.Name()) {
			return nil
		}
		raw, err := os.ReadFile(p) //nolint:gosec // a build tool reading the module cache go list named
		if err != nil {
			return err
		}
		if MPLIncompatible(string(raw)) {
			return fmt.Errorf("%s@%s: %s is MPL-2.0 \"Incompatible With Secondary Licenses\" "+
				"and may not be combined with an AGPL program", c.Name, c.Version, p)
		}
		return nil
	})
}

// GoOptions selects the build the Go components are listed for.
type GoOptions struct {
	GOOS, GOARCH string
	Packages     []string // the main packages, e.g. ./cmd/holzkube-managerd
	Dir          string   // the module root; "" for the working directory
}

type listed struct {
	Standard bool
	Dir      string
	Module   *struct {
		Path    string
		Version string
		Dir     string
		Main    bool
		Replace *struct {
			Path    string
			Version string
			Dir     string
		}
	}
}

func goCmd(ctx context.Context, o GoOptions, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "go", args...) //nolint:gosec // the go command, with arguments from this package
	cmd.Dir = o.Dir
	cmd.Env = append(os.Environ(), "GOOS="+o.GOOS, "GOARCH="+o.GOARCH, "CGO_ENABLED=0", "GOFLAGS=-mod=readonly")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go %s: %w: %s", strings.Join(args, " "), err, stderr.String())
	}
	return out, nil
}

// GoComponents lists every module the given main packages link, plus the Go
// toolchain whose standard library and runtime every binary contains.
//
// It asks `go list -deps` for exactly the build the release makes
// (CGO_ENABLED=0, the release GOOS and GOARCH), so a module that only a test or
// another platform pulls in is not listed, and one the binary links always is.
func GoComponents(ctx context.Context, o GoOptions) ([]Component, error) {
	args := append([]string{"list", "-deps", "-json=Standard,Dir,Module"}, o.Packages...)
	raw, err := goCmd(ctx, o, args...)
	if err != nil {
		return nil, err
	}

	// A module's licence is at its root, but a module may carry code under a
	// licence file of its own further down -- kube-openapi vendors a copy of
	// go-json-experiment under pkg/internal/third_party with the Go Authors'
	// BSD text beside it. So every linked package's directory is walked up to
	// its module root, and each licence or notice file on the way is kept,
	// named by its path inside the module.
	type mod struct {
		c    *Component
		root string
		dirs map[string]bool
	}
	mods := map[string]*mod{}
	var order []string
	dec := json.NewDecoder(bytes.NewReader(raw))
	for {
		var p listed
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, err
		}
		if p.Standard || p.Module == nil || p.Module.Main {
			continue
		}
		m := p.Module
		name, version, dir := m.Path, m.Version, m.Dir
		if m.Replace != nil {
			name, version, dir = m.Replace.Path, m.Replace.Version, m.Replace.Dir
		}
		key := name + "@" + version
		if dir == "" {
			return nil, fmt.Errorf("%s: not in the module cache; run `go mod download`", key)
		}
		md, ok := mods[key]
		if !ok {
			md = &mod{c: &Component{Kind: "Go module", Name: name, Version: version}, root: dir, dirs: map[string]bool{}}
			mods[key] = md
			order = append(order, key)
		}
		for d := p.Dir; d != "" && d != dir && strings.HasPrefix(d, dir+string(filepath.Separator)); d = filepath.Dir(d) {
			md.dirs[d] = true
		}
	}

	var out []Component
	for _, key := range order {
		md := mods[key]
		files, err := readDir(md.root)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		nested := slices.Sorted(maps.Keys(md.dirs))
		for _, d := range nested {
			more, err := readDir(d)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", key, err)
			}
			rel, err := filepath.Rel(md.root, d)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", key, err)
			}
			for _, f := range more {
				f.Name = filepath.ToSlash(filepath.Join(rel, f.Name))
				files = append(files, f)
			}
		}
		c := md.c
		c.Licenses, c.Notices = split(files)
		if err := finish(c); err != nil {
			return nil, err
		}
		if err := mplCheck(c, md.root); err != nil {
			return nil, err
		}
		out = append(out, *c)
	}

	env, err := goCmd(ctx, o, "env", "GOROOT", "GOVERSION")
	if err != nil {
		return nil, err
	}
	lines := strings.Fields(string(env))
	if len(lines) != 2 {
		return nil, fmt.Errorf("go env GOROOT GOVERSION: unexpected %q", env)
	}
	files, err := readDir(lines[0])
	if err != nil {
		return nil, fmt.Errorf("the Go toolchain: %w", err)
	}
	tc := Component{Kind: "Go toolchain", Name: "Go standard library and runtime", Version: lines[1]}
	tc.Licenses, tc.Notices = split(files)
	if len(tc.Licenses) == 0 {
		// Homebrew installs Go with GOROOT in libexec/ and moves LICENSE one
		// level up, beside it (compared byte for byte with golang/go's on
		// 2026-11-30). The official archives the release builds with keep it
		// in GOROOT. The text found there is classified like any other.
		parent, err := readDir(filepath.Dir(lines[0]))
		if err != nil {
			return nil, fmt.Errorf("the Go toolchain: %w", err)
		}
		tc.Licenses, _ = split(parent)
	}
	if err := finish(&tc); err != nil {
		return nil, err
	}
	out = append(out, tc)

	slices.SortFunc(out, func(a, b Component) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// WebManifest is the file web/vite.config.ts writes into the bundle directory:
// every npm package whose code or assets ended up in the bundle, with the
// licence and notice files it ships.
const WebManifest = "third-party-web.json"

type webPackage struct {
	Dir      string `json:"dir"`
	Name     string `json:"name"`
	Version  string `json:"version"`
	Declared string `json:"declared"`
	Files    []struct {
		Name string `json:"name"`
		Text string `json:"text"`
	} `json:"files"`
}

// WebComponents reads the bundler's manifest.
//
// The MPL Exhibit B check is not repeated for npm packages: none in the bundle
// is MPL-2.0, and one that becomes so is refused here until somebody looks.
func WebComponents(manifest []byte) ([]Component, error) {
	var pkgs []webPackage
	if err := json.Unmarshal(manifest, &pkgs); err != nil {
		return nil, fmt.Errorf("%s: %w", WebManifest, err)
	}
	if len(pkgs) == 0 {
		return nil, fmt.Errorf("%s lists no packages; the bundle cannot be built without React", WebManifest)
	}
	out := make([]Component, 0, len(pkgs))
	for _, p := range pkgs {
		if p.Name == "" || p.Version == "" {
			return nil, fmt.Errorf("%s: package.json has no name or version", p.Dir)
		}
		files := make([]File, 0, len(p.Files))
		for _, f := range p.Files {
			files = append(files, File{Name: path.Base(f.Name), Text: f.Text})
		}
		c := Component{Kind: "npm package", Name: p.Name, Version: p.Version}
		c.Licenses, c.Notices = split(files)
		if err := finish(&c); err != nil {
			return nil, err
		}
		if slices.Contains(c.Granted, MPL2) {
			return nil, fmt.Errorf("%s@%s: MPL-2.0 in the web bundle has not been reviewed "+
				"(Exhibit B check, file-level copyleft of the bundled code)", p.Name, p.Version)
		}
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b Component) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}
