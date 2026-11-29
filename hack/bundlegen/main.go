// Command bundlegen writes the OLM bundle of the operator into bundle/ from
// hack/bundlegen/release.yaml and deploy/base/crd (make bundle). The
// generated tree is checked in and not edited by hand; a unit test fails
// when it differs from what this command writes.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/fwissem/dra-gpu-portal/internal/operator/bundle"
)

func main() {
	release := flag.String("release", filepath.Join("hack", "bundlegen", "release.yaml"), "Release file: version, channels and images.")
	crdDir := flag.String("crd-dir", filepath.Join("deploy", "base", "crd"), "Directory of the generated CRDs.")
	out := flag.String("out", "bundle", "Bundle directory to write.")
	final := flag.Bool("final", false, "Refuse placeholder digests (for a bundle to publish).")
	catalog := flag.Bool("check-catalog", false, "Only check that catalog/ is fit to publish: base image and bundle images by digest.")
	flag.Parse()

	if *catalog {
		if err := bundle.CheckCatalog("."); err != nil {
			fmt.Fprintln(os.Stderr, "bundlegen:", err)
			os.Exit(1)
		}
		fmt.Println("catalog: base image and bundle images are pinned by digest")
		return
	}
	if err := run(*release, *crdDir, *out, *final); err != nil {
		fmt.Fprintln(os.Stderr, "bundlegen:", err)
		os.Exit(1)
	}
}

func run(releasePath, crdDir, out string, final bool) error {
	r, err := bundle.ReadRelease(releasePath)
	if err != nil {
		return err
	}
	if err := r.Check(final); err != nil {
		return err
	}
	files, err := bundle.Generate(r, crdDir)
	if err != nil {
		return err
	}
	// Remove what the generator no longer writes, so the tree is exactly
	// the generated one.
	if err := os.RemoveAll(filepath.Join(out, "manifests")); err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Join(out, "metadata")); err != nil {
		return err
	}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		dst := filepath.Join(out, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, files[p], 0o644); err != nil {
			return err
		}
		fmt.Println("wrote", filepath.ToSlash(dst))
	}
	return nil
}
