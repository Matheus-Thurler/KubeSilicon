// kubesilicond: reconciles SiliconVM objects (kubesilicon.io/v1) into local VMs via Virtualization.framework.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/workqueue"

	"github.com/Matheus-Thurler/kubesilicon/internal/image"
	"github.com/Matheus-Thurler/kubesilicon/internal/lease"
	"github.com/Matheus-Thurler/kubesilicon/internal/mem"
	"github.com/Matheus-Thurler/kubesilicon/internal/vm"
)

var gvr = schema.GroupVersionResource{Group: "kubesilicon.io", Version: "v1", Resource: "siliconvms"}

const finalizer = "kubesilicon.io/vm"

type daemon struct {
	c    dynamic.Interface
	root string // ~/.kubesilicon
	q    workqueue.TypedRateLimitingInterface[string]

	mu   sync.Mutex
	vms  map[string]*proc // launcher per VM; adopted from <dir>/pid after a daemon restart
	jobs map[string]*proc // runner per SiliconJob, same model
	hold map[string]hold  // VMs that could not be provisioned
	jq   workqueue.TypedRateLimitingInterface[string]

	jstore  cache.Store // SiliconJobs, for the queue order
	reserve uint64      // memory the job queue never hands out

	lastAvail uint64                          // previous memory reading; only the job worker touches it
	runner    func(dir string) (*proc, error) // starts the job runner; nil: the real one (a seam for tests)
	leases    string                          // DHCP lease file; a test points it at a fixture
}

// hold is when a VM that failed to provision is tried again. A change to its spec does not wait.
type hold struct {
	version string // UID and generation of the object that failed
	until   time.Time
}

func specVersion(u *unstructured.Unstructured) string {
	return fmt.Sprintf("%s/%d", u.GetUID(), u.GetGeneration())
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "launch" {
		launch(os.Args[2:])
		return
	}
	if len(os.Args) > 2 && os.Args[1] == "runjob" {
		runjob(os.Args[2])
		return
	}
	kubeconfig := flag.String("kubeconfig", "", "path to kubeconfig (default: ~/.kube/config)")
	kctx := flag.String("context", "", "kubeconfig context (required, avoids acting on the wrong cluster)")
	root := flag.String("root", filepath.Join(os.Getenv("HOME"), ".kubesilicon"), "state directory")
	reserve := flag.String("memory-reserve", "", "memory the job queue leaves for everything else, e.g. 4Gi (default: 10% of the RAM, at least 2Gi)")
	version := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	build, _ := debug.ReadBuildInfo() // go build stamps the git tag or commit
	if *version {
		fmt.Println(build.Main.Version)
		return
	}
	if *kctx == "" {
		log.Fatal("-context is required")
	}
	abs, err := filepath.Abs(*root) // the runner of a job works in another directory
	if err != nil {
		log.Fatal(err)
	}
	_, total := mem.Available()
	keep := max(total/10, 2<<30)
	if *reserve != "" {
		q, err := resource.ParseQuantity(*reserve)
		if err != nil || q.Value() < 0 {
			log.Fatalf("-memory-reserve %q: not a quantity", *reserve)
		}
		keep = uint64(q.Value())
	}

	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = *kubeconfig
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{CurrentContext: *kctx}).ClientConfig()
	if err != nil {
		log.Fatal(err)
	}
	cfg.QPS, cfg.Burst = 50, 100 // a pass takes several requests, and the default of 5/s is for all VMs and jobs
	c, err := dynamic.NewForConfig(cfg)
	if err != nil {
		log.Fatal(err)
	}
	newQ := func() workqueue.TypedRateLimitingInterface[string] {
		return workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
	}
	d := &daemon{c: c, root: abs, vms: map[string]*proc{}, jobs: map[string]*proc{}, hold: map[string]hold{}, q: newQ(), jq: newQ(), reserve: keep, leases: lease.File}
	if err := prepareRoot(d.root); err != nil {
		log.Fatal(err)
	}
	release, err := singleton(d.root)
	if err != nil {
		log.Fatal(err)
	}
	defer release()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	watch := func(r schema.GroupVersionResource, q workqueue.TypedRateLimitingInterface[string]) cache.SharedIndexInformer {
		inf := dynamicinformer.NewFilteredDynamicSharedInformerFactory(c, 30*time.Second, metav1.NamespaceAll, nil).ForResource(r).Informer()
		enqueue := func(o any) {
			if k, err := cache.DeletionHandlingMetaNamespaceKeyFunc(o); err == nil {
				q.Add(k)
			}
		}
		inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc: enqueue, UpdateFunc: func(_, n any) { enqueue(n) }, DeleteFunc: enqueue,
		})
		inf.SetWatchErrorHandlerWithContext(func(ctx context.Context, rf *cache.Reflector, err error) {
			if err := missingCRD(r, err); err != nil {
				log.Fatal(err)
			}
			cache.DefaultWatchErrorHandler(ctx, rf, err)
		})
		go inf.Run(ctx.Done())
		return inf
	}
	inf, jinf := watch(gvr, d.q), watch(jobGVR, d.jq)
	if !cache.WaitForCacheSync(ctx.Done(), inf.HasSynced, jinf.HasSynced) {
		log.Fatal("stopped before the first list of SiliconVMs and SiliconJobs")
	}
	d.jstore = jinf.GetStore()
	system, err := c.Resource(nsGVR).Get(ctx, "kube-system", metav1.GetOptions{})
	if err != nil {
		log.Fatalf("cannot identify the cluster (apply config/rbac/daemon.yaml again after an upgrade): %v", err)
	}
	if err := d.claim(string(system.GetUID()), inf.GetStore(), d.jstore); err != nil {
		log.Fatal(err)
	}
	d.cleanup(inf.GetStore())
	d.cleanupJobs(d.jstore)
	go d.runJobs()
	log.Printf("kubesilicond ready (context %s, version %s)", *kctx, build.Main.Version)

	go func() { <-ctx.Done(); d.q.ShutDown(); d.jq.ShutDown() }()
	// Several workers, so a long image download does not hold up the other VMs. The queue never
	// hands the same VM to two of them.
	var wg sync.WaitGroup
	for range vmWorkers {
		wg.Add(1)
		go func() { defer wg.Done(); d.runVMs(ctx) }()
	}
	wg.Wait()
	log.Print("kubesilicond stopped; running VMs keep running")
}

const vmWorkers = 4

// prepareRoot creates the state directory. It is private to the user: it holds the disks and the
// cloud-init user data, which may carry a password. The chmod fixes one made by an older version.
func prepareRoot(root string) error {
	for _, sub := range []string{"cache", "images", "vms", "jobs"} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0o755); err != nil {
			return err
		}
	}
	return os.Chmod(root, 0o700)
}

// missingCRD is the error to stop with when a list or watch failed because r is not installed; nil
// for any other failure, which the informer retries.
func missingCRD(r schema.GroupVersionResource, err error) error {
	if !errors.IsNotFound(err) {
		return nil
	}
	return fmt.Errorf("CRD %s.%s not found: apply config/crd first", r.Resource, r.Group)
}

func (d *daemon) runVMs(ctx context.Context) {
	for {
		k, shutdown := d.q.Get()
		if shutdown {
			return
		}
		after, err := d.reconcile(ctx, k)
		switch {
		case err == errOtherCluster:
			log.Fatal(err) // the VMs and jobs keep running; the next start says what to do (claim)
		case err != nil:
			log.Printf("%s: %v", k, err)
			d.q.AddRateLimited(k)
		case after > 0:
			d.q.Forget(k)
			d.q.AddAfter(k, after)
		default:
			d.q.Forget(k)
		}
		d.q.Done(k)
	}
}

// runJobs is its own worker: a job runs for a long time and must not block VM reconciles.
func (d *daemon) runJobs() {
	for {
		k, shutdown := d.jq.Get()
		if shutdown {
			return
		}
		after, err := d.reconcileJob(context.Background(), k)
		switch {
		case err == errOtherCluster:
			log.Fatal(err)
		case err != nil:
			log.Printf("job %s: %v", k, err)
			d.jq.AddRateLimited(k)
		case after > 0:
			d.jq.AddAfter(k, after)
		default:
			d.jq.Forget(k)
		}
		d.jq.Done(k)
	}
}

func (d *daemon) dir(key string) string {
	return filepath.Join(d.root, "vms", strings.ReplaceAll(key, "/", "_"))
}

func (d *daemon) reconcile(ctx context.Context, key string) (time.Duration, error) {
	ns, name, _ := strings.Cut(key, "/")
	api := d.c.Resource(gvr).Namespace(ns)
	u, err := api.Get(ctx, name, metav1.GetOptions{})
	if errors.IsNotFound(err) {
		if err := d.checkCluster(ctx); err != nil {
			return 0, err
		}
		d.stop(key)
		return 0, os.RemoveAll(d.dir(key))
	}
	if err != nil {
		return 0, err
	}

	if u.GetDeletionTimestamp() != nil {
		d.stop(key)
		if err := os.RemoveAll(d.dir(key)); err != nil {
			return 0, err
		}
		return 0, patchFinalizers(ctx, api, u, remove(u.GetFinalizers(), finalizer))
	}
	if !has(u.GetFinalizers(), finalizer) {
		if u, err = patchFinalizersGet(ctx, api, u, append(u.GetFinalizers(), finalizer)); err != nil {
			return 0, err
		}
	}

	running, _, _ := unstructured.NestedBool(u.Object, "spec", "running")
	v := d.lookup(key)
	alive := v != nil && v.alive()

	switch {
	case !running:
		d.stop(key)
		forget(d.dir(key), exitFile, deadFile, restartsFile)
		return 0, d.setStatus(ctx, api, u, "Stopped", "", "", false)
	case v != nil && !alive, v == nil && readString(d.dir(key), exitFile) != "":
		// The second form: after a daemon restart a guest that ended by itself is not booted again,
		// and restartPolicy gets the same say as when the launcher died in view.
		return d.exited(ctx, api, u, key)
	case v == nil:
		// The status writes below come back as events, which would start the next attempt at once.
		d.mu.Lock()
		h := d.hold[key]
		d.mu.Unlock()
		if wait := time.Until(h.until); wait > 0 && h.version == specVersion(u) {
			return wait, nil
		}
		if err := d.setStatus(ctx, api, u, "Provisioning", "", "", false); err != nil {
			return 0, err
		}
		wanted, cancel := whileWanted(ctx, api, name)
		defer cancel()
		nr, err := d.provision(wanted, key, u)
		if err != nil {
			if wanted.Err() != nil { // deleted or stopped meanwhile: the next pass sees it
				return time.Millisecond, nil
			}
			if err := d.setStatus(ctx, api, u, "Failed", "", err.Error(), false); err != nil {
				return 0, err
			}
			d.mu.Lock()
			d.hold[key] = hold{specVersion(u), time.Now().Add(30 * time.Second)}
			d.mu.Unlock()
			return 30 * time.Second, nil
		}
		d.mu.Lock()
		d.vms[key] = nr
		d.mu.Unlock()
		return time.Second, nil
	}
	ip := lease.IP(d.leases, hostname(u))
	if ip == "" {
		return 3 * time.Second, d.setStatus(ctx, api, u, "Starting", "", "", false)
	}
	port, _, _ := unstructured.NestedInt64(u.Object, "spec", "readinessPort")
	if port == 0 {
		port = 22
	}
	ready := probe(ip, port)
	next := 10 * time.Second // also how soon a dead VM is noticed
	if !ready {
		next = 3 * time.Second
	}
	return next, d.setStatus(ctx, api, u, "Running", ip, "", ready)
}

// whileWanted returns a context that ends when the VM is deleted or stopped, so that a long image
// download does not go on for nothing. The queue holds back the VM's events during the pass, hence
// the polling.
func whileWanted(ctx context.Context, api dynamic.ResourceInterface, name string) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
			}
			u, err := api.Get(ctx, name, metav1.GetOptions{})
			if errors.IsNotFound(err) {
				return
			}
			if err != nil {
				continue
			}
			if running, _, _ := unstructured.NestedBool(u.Object, "spec", "running"); !running || u.GetDeletionTimestamp() != nil {
				return
			}
		}
	}()
	return ctx, cancel
}

func (d *daemon) provision(ctx context.Context, key string, u *unstructured.Unstructured) (*proc, error) {
	spec, _ := u.Object["spec"].(map[string]any)
	src, _, _ := unstructured.NestedString(spec, "disk", "source")
	if src == "" {
		return nil, fmt.Errorf("spec.disk.source is empty")
	}
	size, err := quantity(spec, 0, "disk", "size")
	if err != nil {
		return nil, err
	}
	mem, err := memory(spec)
	if err != nil {
		return nil, err
	}
	cpu, _, _ := unstructured.NestedInt64(spec, "cpu")
	if cpu == 0 {
		cpu = 2
	}
	userData, _, _ := unstructured.NestedString(spec, "cloudInit", "userData")
	nested, _, _ := unstructured.NestedBool(spec, "nestedVirtualization")
	if nested && !vm.NestedSupported() {
		return nil, fmt.Errorf("spec.nestedVirtualization needs an M3 or newer Mac and macOS 15")
	}

	dir := d.dir(key)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "uid"), []byte(u.GetUID()), 0o644); err != nil {
		return nil, err
	}
	disk := filepath.Join(dir, "disk.raw")
	if _, err := os.Stat(disk); err != nil { // the disk persists across stop/start
		sum, _, _ := unstructured.NestedString(spec, "disk", "sha256")
		if err := image.Disk(ctx, src, sum, filepath.Join(d.root, "cache"), filepath.Join(d.root, "images"), disk, size); err != nil {
			os.Remove(disk)
			return nil, err
		}
	}
	iso := filepath.Join(dir, "seed.iso")
	if err := image.Seed(filepath.Join(dir, "seed"), iso, hostname(u), string(u.GetUID()), userData); err != nil {
		return nil, err
	}
	forget(dir, exitFile, deadFile)
	return spawnVM(dir, vm.Config{
		Disk: disk, Seed: iso, EFIVars: filepath.Join(dir, "efivars"), Console: filepath.Join(dir, "console.log"), Sock: filepath.Join(dir, "console.sock"),
		CPUs: uint(cpu), MemBytes: mem, Nested: nested,
	})
}

// hostname is unique per object instance, so DHCP leases of deleted or other
// VMs never match: <name truncated to 54>-<first 8 chars of the UID>.
func hostname(u *unstructured.Unstructured) string {
	n := u.GetName()
	if len(n) > 54 {
		n = n[:54]
	}
	return n + "-" + string(u.GetUID())[:8]
}

// lookup returns the launcher for key, adopting a surviving one after a daemon restart.
func (d *daemon) lookup(key string) *proc {
	d.mu.Lock()
	defer d.mu.Unlock()
	if p := d.vms[key]; p != nil {
		return p
	}
	if p := adopt(d.dir(key), "launch"); p != nil {
		d.vms[key] = p
		return p
	}
	return nil
}

func (d *daemon) stop(key string) {
	p := d.lookup(key)
	d.mu.Lock()
	delete(d.vms, key)
	delete(d.hold, key)
	d.mu.Unlock()
	if p != nil {
		p.stop()
	}
}

func (d *daemon) setStatus(ctx context.Context, api dynamic.ResourceInterface, u *unstructured.Unstructured, phase, ip, msg string, ready bool) error {
	cur, _, _ := unstructured.NestedMap(u.Object, "status")
	count := restarts(d.dir(u.GetNamespace() + "/" + u.GetName()))
	st := vmStatus(cur, phase, ip, msg, ready, count, time.Now().UTC().Format(time.RFC3339))
	// The Service and EndpointSlice are published on every pass, not only when the IP moves: with
	// the status unchanged, a Service deleted by hand would never come back. A failure is logged and
	// does not stop the status, because DNS is not what makes the VM Ready.
	// ponytail: two applies per pass, one Mac and a few VMs. A fleet would watch the Service
	// instead, or remember the last applied IP and re-check on a timer.
	if err := d.syncDNS(ctx, u, ip, ready); err != nil {
		log.Printf("%s/%s: publish DNS: %v", u.GetNamespace(), u.GetName(), err)
	}
	if reflect.DeepEqual(st, cur) {
		return nil
	}
	obj := u // the caller's object, kept current: it may write again in the same pass
	u = u.DeepCopy()
	if err := unstructured.SetNestedField(u.Object, st, "status"); err != nil {
		return err
	}
	if u, err := api.UpdateStatus(ctx, u, metav1.UpdateOptions{}); err != nil {
		return err
	} else {
		obj.SetResourceVersion(u.GetResourceVersion())
	}
	obj.Object["status"] = st
	return nil
}

func quantity(spec map[string]any, def int64, path ...string) (int64, error) {
	s, ok, _ := unstructured.NestedString(spec, path...)
	if !ok || s == "" {
		return def, nil
	}
	q, err := resource.ParseQuantity(s)
	if err != nil {
		return 0, fmt.Errorf("spec.%s: %v", strings.Join(path, "."), err)
	}
	return q.Value(), nil
}

func patchFinalizers(ctx context.Context, api dynamic.ResourceInterface, u *unstructured.Unstructured, f []string) error {
	_, err := patchFinalizersGet(ctx, api, u, f)
	return err
}

func patchFinalizersGet(ctx context.Context, api dynamic.ResourceInterface, u *unstructured.Unstructured, f []string) (*unstructured.Unstructured, error) {
	if f == nil {
		f = []string{}
	}
	body := fmt.Sprintf(`{"metadata":{"finalizers":%s}}`, jsonStrings(f))
	return api.Patch(ctx, u.GetName(), types.MergePatchType, []byte(body), metav1.PatchOptions{})
}

func jsonStrings(s []string) string {
	q := make([]string, len(s))
	for i, v := range s {
		q[i] = fmt.Sprintf("%q", v)
	}
	return "[" + strings.Join(q, ",") + "]"
}

func has(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func remove(s []string, v string) []string {
	var out []string
	for _, x := range s {
		if x != v {
			out = append(out, x)
		}
	}
	return out
}

// memory is spec.memory rounded down to a whole MiB, the unit Virtualization.framework takes: 1G is
// a valid quantity and is not one.
func memory(spec map[string]any) (uint64, error) {
	q, err := quantity(spec, 2<<30, "memory")
	return uint64(q) >> 20 << 20, err
}
