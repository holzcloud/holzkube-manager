// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

// Command notices writes THIRD_PARTY_NOTICES.txt into the web bundle
// directory, where go:embed takes it into holzkube-managerd (served at
// /THIRD_PARTY_NOTICES.txt) and .goreleaser.yaml takes it into both release
// archives.
//
// It runs after the web build, which leaves the list of bundled npm packages
// (third-party-web.json) in the same directory, and before the Go build. It
// removes that list once it is read: the list is an input, not something the
// daemon should serve.
//
// It exits non-zero, and writes nothing, when any component's licence is
// missing, unrecognised or one this project may not ship. That is the gate: a
// release cannot be built with a dependency whose licence nobody looked at.
//
//	go run ./internal/thirdparty/cmd/notices
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/holzcloud/holzkube-manager/internal/thirdparty"
)

func main() {
	dist := flag.String("dist", "internal/httpapi/dist", "the web bundle directory")
	goos := flag.String("goos", "linux", "the release GOOS")
	goarch := flag.String("goarch", "arm64", "the release GOARCH")
	flag.Parse()

	if err := run(*dist, *goos, *goarch); err != nil {
		fmt.Fprintln(os.Stderr, "notices:", err)
		os.Exit(1)
	}
}

func run(dist, goos, goarch string) error {
	manifestPath := filepath.Join(dist, thirdparty.WebManifest)
	manifest, err := os.ReadFile(manifestPath) //nolint:gosec // a build tool reading the bundle directory it was pointed at
	if err != nil {
		return fmt.Errorf("%w (build the web bundle first: npm --prefix web run build)", err)
	}
	web, err := thirdparty.WebComponents(manifest)
	if err != nil {
		return err
	}

	goc, err := thirdparty.GoComponents(context.Background(), thirdparty.GoOptions{
		GOOS:     goos,
		GOARCH:   goarch,
		Packages: []string{"./cmd/holzkube-managerd", "./cmd/holzkubectl"},
	})
	if err != nil {
		return err
	}

	out := thirdparty.Render(append(goc, web...))
	if err := os.WriteFile(filepath.Join(dist, thirdparty.FileName), []byte(out), 0o644); err != nil { //nolint:gosec // a public notices file
		return err
	}
	if err := os.Remove(manifestPath); err != nil {
		return err
	}
	fmt.Printf("notices: %d Go and %d npm components, %d bytes in %s\n",
		len(goc), len(web), len(out), filepath.Join(dist, thirdparty.FileName))
	return nil
}
