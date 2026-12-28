package main

import (
	"os"
	"path/filepath"
	"testing"

	"k8s.io/apimachinery/pkg/api/errors"
)

// Only a missing CRD stops the daemon: an API server that is down is retried.
func TestMissingCRD(t *testing.T) {
	if missingCRD(gvr, errors.NewNotFound(gvr.GroupResource(), "")) == nil {
		t.Error("a missing CRD is not reported")
	}
	if err := missingCRD(gvr, errors.NewServiceUnavailable("down")); err != nil {
		t.Error(err)
	}
}

// The state holds disks and cloud-init user data, which may carry a password.
func TestPrepareRootIsPrivate(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(root, 0o755); err != nil { // as an older version left it
		t.Fatal(err)
	}
	if err := prepareRoot(root); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o700 {
		t.Errorf("mode %o", st.Mode().Perm())
	}
	for _, sub := range []string{"cache", "images", "vms", "jobs"} {
		if _, err := os.Stat(filepath.Join(root, sub)); err != nil {
			t.Error(err)
		}
	}
}
