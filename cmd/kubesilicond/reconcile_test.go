package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"
	ktest "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

// jobFixture is a daemon on a fake cluster holding one job "default/j"; run is the runner it starts.
func jobFixture(t *testing.T, spec map[string]any, run *proc) (*daemon, dynamic.ResourceInterface, string) {
	t.Helper()
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubesilicon.io/v1", "kind": "SiliconJob",
		"metadata": map[string]any{"name": "j", "namespace": "default", "uid": "u1"},
		"spec":     spec,
	}}
	c := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{jobGVR: "SiliconJobList"}, u, kubeSystem("here"))
	d := &daemon{c: c, root: t.TempDir(), jobs: map[string]*proc{}, jstore: cache.NewStore(cache.MetaNamespaceKeyFunc),
		runner: func(string) (*proc, error) { return run, nil }}
	os.WriteFile(filepath.Join(d.root, "cluster"), []byte("here"), 0o644)
	return d, c.Resource(jobGVR).Namespace("default"), d.jobDir("default/j")
}

func kubeSystem(uid string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace",
		"metadata": map[string]any{"name": "kube-system", "uid": uid}}}
}

func status(t *testing.T, api dynamic.ResourceInterface) map[string]any {
	t.Helper()
	u, err := api.Get(context.Background(), "j", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	st, _, _ := unstructured.NestedMap(u.Object, "status")
	return st
}

func reconcile(t *testing.T, d *daemon) {
	t.Helper()
	if _, err := d.reconcileJob(context.Background(), "default/j"); err != nil {
		t.Fatal(err)
	}
}

func deadProc(t *testing.T) *proc {
	c := exec.Command("true")
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	return &proc{c.Process.Pid}
}

func TestReconcileJobStartsAndSucceeds(t *testing.T) {
	d, api, dir := jobFixture(t, map[string]any{"script": "print(1)"}, &proc{os.Getpid()})
	reconcile(t, d)
	if st := status(t, api); st["phase"] != "Running" || st["startTime"] == nil {
		t.Fatalf("after start: %v", st)
	}
	if _, err := os.Stat(filepath.Join(dir, "spec.json")); err != nil {
		t.Fatal("runner not given a spec:", err)
	}
	reconcile(t, d) // runner alive: still Running
	if st := status(t, api); st["phase"] != "Running" {
		t.Fatalf("alive runner: %v", st)
	}
	os.WriteFile(filepath.Join(dir, "exit"), []byte("0 done"), 0o644)
	reconcile(t, d)
	if st := status(t, api); st["phase"] != "Succeeded" || st["exitCode"] != int64(0) || st["completionTime"] == nil {
		t.Fatalf("after exit 0: %v", st)
	}
}

func TestReconcileJobFailsOnNonZeroExit(t *testing.T) {
	d, api, dir := jobFixture(t, map[string]any{"script": "x"}, &proc{os.Getpid()})
	reconcile(t, d)
	os.WriteFile(filepath.Join(dir, "exit"), []byte("130 command exited with 130"), 0o644)
	reconcile(t, d)
	if st := status(t, api); st["phase"] != "Failed" || st["exitCode"] != int64(130) {
		t.Fatalf("script exit 130: %v", st)
	}
}

func TestReconcileJobRetriesThenFails(t *testing.T) {
	d, api, _ := jobFixture(t, map[string]any{"script": "x", "backoffLimit": int64(1)}, deadProc(t))
	reconcile(t, d) // starts; the runner is already gone
	reconcile(t, d) // no exit file: retry 1
	if st := status(t, api); st["phase"] != "Pending" || st["attempts"] != int64(1) {
		t.Fatalf("after interruption: %v", st)
	}
	reconcile(t, d) // restarts
	reconcile(t, d) // gone again: backoffLimit reached
	if st := status(t, api); st["phase"] != "Failed" || st["exitCode"] != nil {
		t.Fatalf("after giving up: %v", st)
	}
}

func TestReconcileJobCancelled(t *testing.T) {
	d, api, _ := jobFixture(t, map[string]any{"script": "x", "running": false}, &proc{os.Getpid()})
	reconcile(t, d)
	if st := status(t, api); st["phase"] != "Cancelled" || st["exitCode"] != nil {
		t.Fatalf("running=false: %v", st)
	}
	reconcile(t, d) // the exit file the cancel left must not turn it into Failed
	if st := status(t, api); st["phase"] != "Cancelled" {
		t.Fatalf("second pass: %v", st)
	}
}

// The runner writes its result and exits between the two looks the daemon takes. Read as an
// interruption, a job that succeeded would run again.
func TestReconcileJobFinishesDuringThePass(t *testing.T) {
	c := exec.Command("sleep", "60")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	d, api, dir := jobFixture(t, map[string]any{"script": "x"}, &proc{c.Process.Pid})
	reconcile(t, d)
	d.mu.Lock() // parks the pass in lookupJob, after it looked for the exit file
	done := make(chan error)
	go func() { _, err := d.reconcileJob(context.Background(), "default/j"); done <- err }()
	time.Sleep(200 * time.Millisecond)
	os.WriteFile(filepath.Join(dir, "exit"), []byte("0 done"), 0o644)
	c.Process.Kill()
	c.Wait()
	d.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	reconcile(t, d)
	if st := status(t, api); st["phase"] != "Succeeded" || st["attempts"] != int64(0) {
		t.Fatalf("a job that succeeded: %v", st)
	}
}

// A finished job keeps its log, its result and its work dir (it may hold files no output sent),
// not the gigabytes of its environment.
func TestReconcileJobDropsEnvironmentWhenDone(t *testing.T) {
	d, api, dir := jobFixture(t, map[string]any{"script": "x"}, &proc{os.Getpid()})
	reconcile(t, d)
	for _, sub := range []string{"venv", "work"} {
		os.MkdirAll(filepath.Join(dir, sub), 0o755)
	}
	os.WriteFile(filepath.Join(dir, "job.log"), []byte("hello"), 0o644)
	os.WriteFile(filepath.Join(dir, "exit"), []byte("0 done"), 0o644)
	reconcile(t, d)
	if _, err := os.Stat(filepath.Join(dir, "venv")); err == nil {
		t.Error("venv kept after the job ended")
	}
	if _, err := os.Stat(filepath.Join(dir, "work")); err != nil {
		t.Error("work dir removed:", err)
	}
	if st := status(t, api); st["phase"] != "Succeeded" || st["logTail"] != "hello" {
		t.Fatalf("after exit 0: %v", st)
	}
}

// vmFixture is a daemon on a fake cluster holding one SiliconVM "default/v", with its VM directory.
func vmFixture(t *testing.T, spec map[string]any) (*daemon, dynamic.ResourceInterface, string) {
	t.Helper()
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubesilicon.io/v1", "kind": "SiliconVM",
		"metadata": map[string]any{"name": "v", "namespace": "default", "uid": "6f3a1c2e-1f00-4c00-9a00-000000000000"},
		"spec":     spec,
	}}
	c := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "SiliconVMList"}, u, kubeSystem("here"))
	d := &daemon{c: c, root: t.TempDir(), vms: map[string]*proc{}, hold: map[string]hold{}}
	os.WriteFile(filepath.Join(d.root, "cluster"), []byte("here"), 0o644)
	return d, c.Resource(gvr).Namespace("default"), d.dir("default/v")
}

// vmPhase reads the status of the single SiliconVM in the fake cluster.
func vmPhase(t *testing.T, api dynamic.ResourceInterface) (phase, ip string) {
	t.Helper()
	u, err := api.Get(context.Background(), "v", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	phase, _, _ = unstructured.NestedString(u.Object, "status", "phase")
	ip, _, _ = unstructured.NestedString(u.Object, "status", "ip")
	return phase, ip
}

// A VM whose launcher ended by itself must not be booted again after a daemon restart: exited()
// applies spec.restartPolicy to it, the same as when the launcher dies with the daemon looking.
func TestReconcileVMDownAfterRestart(t *testing.T) {
	for _, c := range []struct{ exit, policy, want string }{
		{exitError, "Never", "Stopped"},
		{exitError, "OnFailure", "Restarting"},
		{exitShutdown, "OnFailure", "Stopped"},
		{exitShutdown, "Always", "Restarting"},
	} {
		d, api, dir := vmFixture(t, map[string]any{"running": true, "restartPolicy": c.policy})
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, exitFile), []byte(c.exit), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := d.reconcile(context.Background(), "default/v"); err != nil {
			t.Fatalf("%s with %s: %v", c.exit, c.policy, err)
		}
		if phase, _ := vmPhase(t, api); phase != c.want {
			t.Errorf("%s with %s: %s, want %s", c.exit, c.policy, phase, c.want)
		}
		if _, err := os.Stat(filepath.Join(dir, "pid")); err == nil {
			t.Errorf("%s with %s: a launcher was started", c.exit, c.policy)
		}
	}
}

// A pass can write twice (Provisioning, then Failed). The second write compares against the object
// the pass started with, so without keeping that object current the Failed is dropped and the VM
// shows Provisioning for as long as it keeps failing.
func TestReconcileFailedProvisionKeepsItsStatus(t *testing.T) {
	d, api, _ := vmFixture(t, map[string]any{"running": true})
	for i := 1; i <= 2; i++ {
		if _, err := d.reconcile(context.Background(), "default/v"); err != nil {
			t.Fatal(err)
		}
		if phase, _ := vmPhase(t, api); phase != "Failed" {
			t.Fatalf("pass %d: %s after a provision that cannot work, want Failed", i, phase)
		}
	}
}

// The Service and EndpointSlice carry the VM's name, so they are published on every pass: with the
// status (and so the IP) unchanged, a Service deleted by hand would never come back. A failed
// publish cannot keep the VM out of Running either, because DNS is not what makes it ready.
func TestReconcileVMRepublishesDNS(t *testing.T) {
	d, api, _ := vmFixture(t, map[string]any{"running": true, "readinessPort": int64(1)})
	u, err := api.Get(context.Background(), "v", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	d.leases = filepath.Join(d.root, "leases")
	lease := fmt.Sprintf("{\n\tname=%s\n\tip_address=127.0.0.1\n\tlease=0x1\n}\n", hostname(u))
	if err := os.WriteFile(d.leases, []byte(lease), 0o644); err != nil {
		t.Fatal(err)
	}
	d.vms["default/v"] = &proc{os.Getpid()} // a launcher that is alive: the VM is up
	for i := 1; i <= 2; i++ {
		if _, err := d.reconcile(context.Background(), "default/v"); err != nil {
			t.Fatalf("pass %d: %v", i, err)
		}
	}
	if phase, ip := vmPhase(t, api); phase != "Running" || ip != "127.0.0.1" {
		t.Fatalf("%s at %q", phase, ip)
	}
	for _, r := range []string{"services", "endpointslices"} {
		if n := patches(d.c, r); n != 2 {
			t.Errorf("%d patches on %s, want one per pass", n, r)
		}
	}
}

// strictVersions makes the fake cluster refuse a status update with a stale resourceVersion, as a
// real API server does.
func strictVersions(c dynamic.Interface) {
	version := 1
	f := c.(*fake.FakeDynamicClient)
	f.PrependReactor("update", "siliconvms", func(a ktest.Action) (bool, runtime.Object, error) {
		u := a.(ktest.UpdateAction).GetObject().(*unstructured.Unstructured)
		if v := u.GetResourceVersion(); v != strconv.Itoa(version) {
			return true, nil, errors.NewConflict(gvr.GroupResource(), u.GetName(), fmt.Errorf("stale version %s", v))
		}
		version++
		u = u.DeepCopy()
		u.SetResourceVersion(strconv.Itoa(version))
		return true, u, f.Tracker().Update(gvr, u, u.GetNamespace())
	})
}

// The second write of a pass has to go out with the version the first one returned.
func TestReconcileWritesTwiceInOnePass(t *testing.T) {
	d, api, _ := vmFixture(t, map[string]any{"running": true})
	u, _ := api.Get(context.Background(), "v", metav1.GetOptions{})
	u.SetResourceVersion("1")
	if err := d.c.(*fake.FakeDynamicClient).Tracker().Update(gvr, u, "default"); err != nil {
		t.Fatal(err)
	}
	strictVersions(d.c)
	if _, err := d.reconcile(context.Background(), "default/v"); err != nil {
		t.Fatal(err)
	}
	if phase, _ := vmPhase(t, api); phase != "Failed" {
		t.Fatalf("%s after a provision that cannot work, want Failed", phase)
	}
}

// Deleting the VM is how a user stops a download that is stuck or was a mistake.
func TestReconcileStopsDownloadOfDeletedVM(t *testing.T) {
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-r.Context().Done()
	}))
	defer srv.Close()
	defer srv.CloseClientConnections()
	d, api, _ := vmFixture(t, map[string]any{"running": true, "disk": map[string]any{"source": srv.URL}})
	os.Mkdir(filepath.Join(d.root, "cache"), 0o755)
	done := make(chan error, 1)
	go func() { _, err := d.reconcile(context.Background(), "default/v"); done <- err }()
	<-started
	if err := api.Delete(context.Background(), "v", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("still downloading for a VM that is gone")
	}
}

// A Service of the user that happens to have the VM's name keeps its selector, and gets no slice:
// one would send part of its traffic to the VM.
func TestSyncDNSLeavesServiceOfSomeoneElse(t *testing.T) {
	d, api, _ := vmFixture(t, map[string]any{"running": true})
	svc := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]any{"name": "v", "namespace": "default"},
		"spec":     map[string]any{"selector": map[string]any{"app": "db"}}}}
	if err := d.c.(*fake.FakeDynamicClient).Tracker().Create(svcGVR, svc, "default"); err != nil {
		t.Fatal(err)
	}
	u, _ := api.Get(context.Background(), "v", metav1.GetOptions{})
	if err := d.syncDNS(context.Background(), u, "192.168.64.9", true); err == nil {
		t.Error("no error for a Service of someone else")
	}
	if n := patches(d.c, "services") + patches(d.c, "endpointslices"); n != 0 {
		t.Errorf("%d patches", n)
	}
	svc.SetOwnerReferences([]metav1.OwnerReference{{Kind: "SiliconVM", Name: "v", UID: "older"}}) // the VM was recreated
	if err := d.c.(*fake.FakeDynamicClient).Tracker().Update(svcGVR, svc, "default"); err != nil {
		t.Fatal(err)
	}
	d.syncDNS(context.Background(), u, "192.168.64.9", true)
	if n := patches(d.c, "services"); n != 1 {
		t.Errorf("own Service: %d patches, want 1", n)
	}
}

// Kubernetes sends traffic to ready endpoints only, so the slice has to say what the VM's Ready says.
func TestSyncDNSFollowsReady(t *testing.T) {
	for _, ready := range []bool{true, false} {
		d, api, _ := vmFixture(t, map[string]any{"running": true})
		u, _ := api.Get(context.Background(), "v", metav1.GetOptions{})
		d.syncDNS(context.Background(), u, "192.168.64.9", ready)
		for _, a := range d.c.(*fake.FakeDynamicClient).Actions() {
			if p, ok := a.(ktest.PatchAction); ok && a.GetResource() == sliceGVR {
				if want := fmt.Sprintf(`"ready":%t`, ready); !strings.Contains(string(p.GetPatch()), want) {
					t.Errorf("want %s in %s", want, p.GetPatch())
				}
			}
		}
	}
}

// The reason a VM does not start used to be only in a file on the Mac.
func TestLauncherErrorReachesStatus(t *testing.T) {
	if dir := os.Getenv("KUBESILICON_TEST_LAUNCH"); dir != "" { // the launcher, in its own process
		launch([]string{"-disk", filepath.Join(dir, "disk.raw"), "-efi", filepath.Join(dir, "missing", "efivars")})
		return
	}
	d, api, dir := vmFixture(t, map[string]any{"running": true})
	os.MkdirAll(dir, 0o755)
	c := exec.Command(os.Args[0], "-test.run=TestLauncherErrorReachesStatus")
	c.Env = append(os.Environ(), "KUBESILICON_TEST_LAUNCH="+dir)
	out, err := c.CombinedOutput()
	if err == nil {
		t.Fatalf("control: the launcher started a VM: %s", out)
	}
	if _, err := d.reconcile(context.Background(), "default/v"); err != nil {
		t.Fatal(err)
	}
	u, _ := api.Get(context.Background(), "v", metav1.GetOptions{})
	phase, _, _ := unstructured.NestedString(u.Object, "status", "phase")
	msg, _, _ := unstructured.NestedString(u.Object, "status", "message")
	reason := strings.Join(strings.Fields(string(out))[2:], " ") // what log.Fatal printed after the time, on one line
	if phase != "Stopped" || !strings.Contains(msg, reason) {
		t.Errorf("%s %q, want the reason %q", phase, msg, reason)
	}
}

// Virtualization.framework takes whole MiB only; Kubernetes quantities such as 1G are not.
func TestMemory(t *testing.T) {
	for in, want := range map[string]uint64{"": 2 << 30, "1Gi": 1 << 30, "1G": 953 << 20, "1500M": 1430 << 20} {
		if got, err := memory(map[string]any{"memory": in}); err != nil || got != want {
			t.Errorf("%q: %d, %v; want %d", in, got, err, want)
		}
	}
	if _, err := memory(map[string]any{"memory": "lots"}); err == nil {
		t.Error("not a quantity: accepted")
	}
}

// patches counts the server-side applies the daemon sent for a resource.
func patches(c dynamic.Interface, resource string) int {
	n := 0
	for _, a := range c.(*fake.FakeDynamicClient).Actions() {
		if a.GetVerb() == "patch" && a.GetResource().Resource == resource {
			n++
		}
	}
	return n
}

// The status writes of a failed pass come back as events, and the informer resyncs. Neither may start
// the next attempt early: with a wrong sha256 each one downloads the whole image again.
func TestReconcileFailedProvisionWaitsForItsRetry(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits++; w.WriteHeader(404) }))
	defer srv.Close()
	d, api, _ := vmFixture(t, map[string]any{"running": true, "disk": map[string]any{"source": srv.URL}})
	os.Mkdir(filepath.Join(d.root, "cache"), 0o755)
	for range 3 {
		if after, err := d.reconcile(context.Background(), "default/v"); err != nil || after <= 0 || after > 30*time.Second {
			t.Fatalf("next pass in %s, %v", after, err)
		}
	}
	if hits != 1 {
		t.Errorf("%d downloads before the retry was due, want 1", hits)
	}
	u, _ := api.Get(context.Background(), "v", metav1.GetOptions{}) // the user fixes the spec
	u.SetGeneration(2)
	if err := d.c.(*fake.FakeDynamicClient).Tracker().Update(gvr, u, "default"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.reconcile(context.Background(), "default/v"); err != nil {
		t.Fatal(err)
	}
	if hits != 2 {
		t.Errorf("%d downloads after a change to the spec, want 2: it does not wait", hits)
	}
}

// A cluster recreated behind the same address, with the daemon running, has none of the objects. That
// is not the user deleting them, and the disk of a VM goes with its object.
func TestReconcileKeepsStateWhenTheClusterChanged(t *testing.T) {
	vms, _, vmDir := vmFixture(t, map[string]any{"running": true})
	jobs, _, jobDir := jobFixture(t, map[string]any{"script": "x"}, nil)
	for _, c := range []struct {
		d    *daemon
		gvr  schema.GroupVersionResource
		name string
		dir  string
		pass func(context.Context, string) (time.Duration, error)
	}{{vms, gvr, "v", vmDir, vms.reconcile}, {jobs, jobGVR, "j", jobDir, jobs.reconcileJob}} {
		ctx, tracker := context.Background(), c.d.c.(*fake.FakeDynamicClient).Tracker()
		os.MkdirAll(c.dir, 0o755)
		if err := tracker.Delete(c.gvr, "default", c.name); err != nil {
			t.Fatal(err)
		}
		tracker.Update(nsGVR, kubeSystem("another"), "")
		if _, err := c.pass(ctx, "default/"+c.name); err != errOtherCluster {
			t.Errorf("%s: %v", c.gvr.Resource, err)
		}
		if _, err := os.Stat(c.dir); err != nil {
			t.Errorf("%s: state removed: %v", c.gvr.Resource, err)
		}
		tracker.Update(nsGVR, kubeSystem("here"), "")
		if _, err := c.pass(ctx, "default/"+c.name); err != nil {
			t.Errorf("%s: %v", c.gvr.Resource, err)
		}
		if _, err := os.Stat(c.dir); err == nil {
			t.Errorf("%s: state kept after the object was deleted", c.gvr.Resource)
		}
	}
}

// v0.5.1 published a slice for the VM even when the Service of that name was someone else's, and part
// of that Service's traffic went to the VM. The slice is the VM's, so it is emptied.
func TestSyncDNSEmptiesASliceOnSomeoneElsesService(t *testing.T) {
	d, api, _ := vmFixture(t, map[string]any{"running": true})
	tracker := d.c.(*fake.FakeDynamicClient).Tracker()
	for _, o := range []struct {
		gvr schema.GroupVersionResource
		obj map[string]any
	}{
		{svcGVR, map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": map[string]any{"name": "v", "namespace": "default"}}},
		{sliceGVR, map[string]any{"apiVersion": "discovery.k8s.io/v1", "kind": "EndpointSlice", "metadata": map[string]any{"name": "v", "namespace": "default",
			"ownerReferences": []any{map[string]any{"kind": "SiliconVM", "name": "v"}}}}},
	} {
		if err := tracker.Create(o.gvr, &unstructured.Unstructured{Object: o.obj}, "default"); err != nil {
			t.Fatal(err)
		}
	}
	u, _ := api.Get(context.Background(), "v", metav1.GetOptions{})
	if err := d.syncDNS(context.Background(), u, "192.168.64.9", true); err == nil {
		t.Error("no error for a Service of someone else")
	}
	if n := patches(d.c, "services"); n != 0 {
		t.Errorf("%d patches of the Service", n)
	}
	sent := ""
	for _, a := range d.c.(*fake.FakeDynamicClient).Actions() {
		if p, ok := a.(ktest.PatchAction); ok && a.GetResource() == sliceGVR {
			sent = string(p.GetPatch())
		}
	}
	if !strings.Contains(sent, `"endpoints":[]`) {
		t.Errorf("slice: %q, want no endpoints", sent)
	}
}

// Not knowing whose Service it is, is not a reason to send its traffic to the VM.
func TestSyncDNSWaitsWhenTheServiceCannotBeRead(t *testing.T) {
	d, api, _ := vmFixture(t, map[string]any{"running": true})
	d.c.(*fake.FakeDynamicClient).PrependReactor("get", "services", func(ktest.Action) (bool, runtime.Object, error) {
		return true, nil, errors.NewServiceUnavailable("down")
	})
	u, _ := api.Get(context.Background(), "v", metav1.GetOptions{})
	if err := d.syncDNS(context.Background(), u, "192.168.64.9", true); err == nil {
		t.Error("no error")
	}
	if n := patches(d.c, "services") + patches(d.c, "endpointslices"); n != 0 {
		t.Errorf("%d patches", n)
	}
}

// A runner that was killed cannot take its script along: whoever ends the job has to.
func TestReconcileJobEndsAScriptWithoutRunner(t *testing.T) {
	for _, c := range []struct {
		name string
		spec map[string]any
		end  func(dynamic.ResourceInterface) error
	}{
		{name: "gives up", spec: map[string]any{"script": "x", "backoffLimit": int64(0)}},
		{name: "cancelled", spec: map[string]any{"script": "x"}, end: func(api dynamic.ResourceInterface) error {
			_, err := api.Patch(context.Background(), "j", types.MergePatchType, []byte(`{"spec":{"running":false}}`), metav1.PatchOptions{})
			return err
		}},
		{name: "deleted", spec: map[string]any{"script": "x"}, end: func(api dynamic.ResourceInterface) error {
			return api.Delete(context.Background(), "j", metav1.DeleteOptions{})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, api, dir := jobFixture(t, c.spec, deadProc(t))
			reconcile(t, d)
			ended := scriptGroup(t, dir)
			if c.end != nil {
				if err := c.end(api); err != nil {
					t.Fatal(err)
				}
			}
			reconcile(t, d)
			select {
			case <-ended:
			case <-time.After(3 * time.Second):
				t.Error("the script is still running")
			}
		})
	}
}

// The same for a job that was deleted while the daemon was down.
func TestCleanupJobsEndsAScriptWithoutRunner(t *testing.T) {
	d, _, dir := jobFixture(t, map[string]any{"script": "x"}, nil)
	ended := scriptGroup(t, dir)
	d.cleanupJobs(d.jstore) // empty
	select {
	case <-ended:
	case <-time.After(3 * time.Second):
		t.Error("the script is still running")
	}
}
