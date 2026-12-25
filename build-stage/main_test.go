package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// Each name that the repository's stages file copies a tree from is a stage or a base image,
// once an argument resolves to its value.
func TestStagesFileReferences(t *testing.T) {
	parsed, err := readStagesFile("../stages.json")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, stage := range parsed.Stages {
		names = append(names, stage.Name)
	}
	for index, stage := range parsed.Stages {
		if stage.From != nil {
			from := *stage.From
			if argument, ok := strings.CutPrefix(from, "$"); ok {
				from = parsed.Arguments[argument]
			}
			if _, ok := parsed.BaseImages[from]; !ok && !slices.Contains(names, from) {
				t.Errorf("The stage %s starts from %s, which the file lacks as a stage and as a base image.", stage.Name, from)
			}
		}
		for _, step := range stage.Steps {
			if step.Copy != nil && step.Copy.From != nil && !slices.Contains(names[:index], *step.Copy.From) {
				t.Errorf("The stage %s copies from %s, which is missing from the earlier stages.", stage.Name, *step.Copy.From)
			}
			for _, bound := range step.Binds {
				if bound.From == nil || !slices.Contains(names[:index], *bound.From) {
					t.Errorf("The stage %s binds %s, and the bind must name an earlier stage.", stage.Name, bound.Source)
				}
			}
		}
	}
}

func TestCopyMergesAndKeepsLinks(t *testing.T) {
	source, target, outside := t.TempDir(), t.TempDir(), t.TempDir()
	// must stops the test when its setup fails, which would otherwise let an assertion pass.
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range map[string]string{"bin/tool": "new", "etc/file": "f"} {
		must(os.MkdirAll(filepath.Join(source, filepath.Dir(name)), 0o755))
		must(os.WriteFile(filepath.Join(source, name), []byte(content), 0o750))
	}
	must(os.Link(filepath.Join(source, "etc/file"), filepath.Join(source, "etc/again")))
	must(os.MkdirAll(filepath.Join(target, "usr/bin"), 0o755))
	must(os.Symlink("usr/bin", filepath.Join(target, "bin")))
	// A link that leaves the tree is replaced, so that writes stay inside the tree.
	must(os.Symlink(outside, filepath.Join(target, "etc")))
	sourceRoot, err := os.OpenRoot(source)
	must(err)
	targetRoot, err := os.OpenRoot(target)
	must(err)
	if err := (copier{sourceRoot, targetRoot, &ownerIDs{os.Getuid(), os.Getgid()}, map[uint64]string{}}).copy(".", "."); err != nil {
		t.Fatal(err)
	}
	if content, err := os.ReadFile(filepath.Join(target, "usr/bin/tool")); err != nil || string(content) != "new" {
		t.Errorf("usr/bin/tool: %q, %v", content, err)
	}
	var first, second syscall.Stat_t
	must(syscall.Stat(filepath.Join(target, "etc/file"), &first))
	must(syscall.Stat(filepath.Join(target, "etc/again"), &second))
	if first.Ino != second.Ino {
		t.Error("the hard link is two files")
	}
	entries, err := os.ReadDir(outside)
	must(err)
	if len(entries) != 0 {
		t.Error("a file landed outside the tree")
	}
}
