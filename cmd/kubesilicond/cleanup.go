package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/cache"
)

var nsGVR = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}

// claim ties the state directory to one cluster, named by the UID of its kube-system namespace. The
// VMs of another cluster (or of this one before it was recreated) all look like orphans here, and
// cleanup deletes the disk of an orphan. State from a version that did not record the cluster is
// taken only if one of its objects is in this one.
func (d *daemon) claim(cluster string, vms, jobs cache.Store) error {
	if was := readString(d.root, "cluster"); was != cluster {
		kept, ours := 0, false
		for sub, store := range map[string]cache.Store{"vms": vms, "jobs": jobs} {
			entries, _ := os.ReadDir(filepath.Join(d.root, sub))
			for _, e := range entries {
				if !e.IsDir() {
					continue // .DS_Store
				}
				kept++
				obj, ok, _ := store.GetByKey(strings.Replace(e.Name(), "_", "/", 1))
				ours = ours || ok && readString(filepath.Join(d.root, sub, e.Name()), "uid") == string(obj.(*unstructured.Unstructured).GetUID())
			}
		}
		if kept > 0 && (was != "" || !ours) {
			return fmt.Errorf("%s holds VMs or jobs of another cluster: start with another -root, or, to DELETE their disks and results and use it for this cluster, run: echo %s > %s",
				d.root, cluster, filepath.Join(d.root, "cluster"))
		}
	}
	return os.WriteFile(filepath.Join(d.root, "cluster"), []byte(cluster), 0o644)
}

var errOtherCluster = errors.New("the API server now answers for another cluster")

// checkCluster is asked before the state of a missing object is removed: claim only looks at start,
// and a cluster recreated behind the same address has none of the objects either.
func (d *daemon) checkCluster(ctx context.Context) error {
	system, err := d.c.Resource(nsGVR).Get(ctx, "kube-system", metav1.GetOptions{})
	if err != nil {
		return err
	}
	if string(system.GetUID()) != readString(d.root, "cluster") {
		return errOtherCluster
	}
	return nil
}

// cleanup removes the state (and stops the launcher) of VMs whose object was deleted, or deleted
// and recreated with another UID, while the daemon was down. A directory with no uid file
// (created by an older version) is kept and stamped.
func (d *daemon) cleanup(store cache.Store) {
	entries, _ := os.ReadDir(filepath.Join(d.root, "vms"))
	for _, e := range entries {
		dir := d.dir(strings.Replace(e.Name(), "_", "/", 1))
		uidFile := filepath.Join(dir, "uid")
		uid, _ := os.ReadFile(uidFile)
		if obj, ok, _ := store.GetByKey(strings.Replace(e.Name(), "_", "/", 1)); ok {
			cur := string(obj.(*unstructured.Unstructured).GetUID())
			if len(uid) == 0 {
				os.WriteFile(uidFile, []byte(cur), 0o644)
				continue
			}
			if string(uid) == cur {
				continue
			}
		}
		log.Printf("removing orphan VM state %s", e.Name())
		if p := adopt(dir, "launch"); p != nil {
			p.stop()
		}
		os.RemoveAll(dir)
	}
}

// cleanupJobs is cleanup for jobs/: state whose SiliconJob is gone (or has another UID) is removed.
func (d *daemon) cleanupJobs(store cache.Store) {
	entries, _ := os.ReadDir(filepath.Join(d.root, "jobs"))
	for _, e := range entries {
		key := strings.Replace(e.Name(), "_", "/", 1)
		dir := d.jobDir(key)
		uid, _ := os.ReadFile(filepath.Join(dir, "uid"))
		if obj, ok, _ := store.GetByKey(key); ok && string(uid) == string(obj.(*unstructured.Unstructured).GetUID()) {
			continue
		}
		log.Printf("removing orphan job state %s", e.Name())
		if p := adopt(dir, "runjob"); p != nil {
			p.stop()
		}
		removeJob(dir)
	}
}
