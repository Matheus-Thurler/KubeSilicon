package main

import (
	"os"
	"path/filepath"
	"testing"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"
)

// Every VM of another cluster looks like an orphan here, and removing an orphan deletes its disk.
func TestClaimRefusesStateOfAnotherCluster(t *testing.T) {
	for _, c := range []struct {
		name, cluster, vm, job string // <root>/cluster, and the uid files of default_v and default_j
		ok                     bool
	}{
		{name: "new root", ok: true},
		{name: "same cluster, all objects gone", cluster: "here", vm: "gone", ok: true},
		{name: "another cluster", cluster: "there", vm: "gone"},
		{name: "another cluster, nothing kept", cluster: "there", ok: true},
		{name: "older version, its VM is here", vm: "v1", ok: true},
		{name: "older version, its job is here", vm: "gone", job: "j1", ok: true},
		{name: "older version, nothing is here", vm: "gone", job: "gone"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := &daemon{root: t.TempDir()}
			for f, s := range map[string]string{"cluster": c.cluster, "vms/default_v/uid": c.vm, "jobs/default_j/uid": c.job} {
				if s == "" {
					continue
				}
				f = filepath.Join(d.root, f)
				os.MkdirAll(filepath.Dir(f), 0o755)
				if err := os.WriteFile(f, []byte(s+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := d.claim("here", storeOf(t, "v", "v1"), storeOf(t, "j", "j1")); (err == nil) != c.ok {
				t.Fatalf("claim: %v", err)
			}
			want := c.cluster + "\n"
			if c.ok {
				want = "here"
			}
			if got := readString(d.root, "cluster"); c.ok && got != want {
				t.Fatalf("cluster file %q, want %q", got, want)
			}
		})
	}
}

func storeOf(t *testing.T, name, uid string) cache.Store {
	t.Helper()
	s := cache.NewStore(cache.MetaNamespaceKeyFunc)
	if err := s.Add(&unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": name, "namespace": "default", "uid": uid}}}); err != nil {
		t.Fatal(err)
	}
	return s
}

// The Finder leaves files of its own in a directory it shows.
func TestClaimIgnoresFiles(t *testing.T) {
	d := &daemon{root: t.TempDir()}
	os.Mkdir(filepath.Join(d.root, "vms"), 0o755)
	os.WriteFile(filepath.Join(d.root, "vms", ".DS_Store"), nil, 0o644)
	os.WriteFile(filepath.Join(d.root, "cluster"), []byte("there"), 0o644)
	if err := d.claim("here", storeOf(t, "v", "v1"), storeOf(t, "j", "j1")); err != nil {
		t.Error(err)
	}
}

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
