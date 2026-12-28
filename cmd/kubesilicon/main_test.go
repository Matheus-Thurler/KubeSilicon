package main

import (
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
)

// Both binaries say which build they are: an old daemon keeps running under launchd after an upgrade.
func TestVersion(t *testing.T) {
	for _, pkg := range []string{"kubesilicon", "kubesilicond"} {
		bin := filepath.Join(t.TempDir(), pkg)
		if out, err := exec.Command("go", "build", "-o", bin, "../"+pkg).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		out, err := exec.Command(bin, "-version").CombinedOutput()
		if err != nil || !regexp.MustCompile(`^(v\d+\.\d+\.\d+\S*|\(devel\))\n$`).Match(out) {
			t.Errorf("%s -version: %v %q", pkg, err, out)
		}
	}
}
