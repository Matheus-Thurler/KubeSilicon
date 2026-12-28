package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/Matheus-Thurler/kubesilicon/internal/artifact"
	"github.com/Matheus-Thurler/kubesilicon/internal/mem"
	"github.com/Matheus-Thurler/kubesilicon/internal/sandbox"
)

type fileRef struct {
	URL  string `json:"url"`
	Path string `json:"path"`
}

// jobSpec is written to <dir>/spec.json by the daemon, so the runner needs no cluster access.
type jobSpec struct {
	Python  string    `json:"python"`
	Deps    []string  `json:"dependencies"`
	Script  string    `json:"script"`
	Command []string  `json:"command"`
	Timeout int       `json:"timeoutSeconds"`
	Memory  string    `json:"memory"`
	Inputs  []fileRef `json:"inputs"`
	Outputs []fileRef `json:"outputs"`
}

var (
	pyVersion   = regexp.MustCompile(`^3\.\d+(\.\d+)?$`)
	requirement = regexp.MustCompile(`^[A-Za-z0-9]`)
)

// validate rejects values that uv, which runs outside the sandbox, would treat as something
// other than a version or a requirement: a python path is executed, a "-flag" changes the install.
func (s jobSpec) validate() error {
	if !pyVersion.MatchString(s.Python) {
		return fmt.Errorf("spec.python %q must be a version like 3.12", s.Python)
	}
	for _, d := range s.Deps {
		if !requirement.MatchString(d) {
			return fmt.Errorf("spec.dependencies: %q must start with a package name", d)
		}
	}
	if s.Memory != "" {
		if q, err := resource.ParseQuantity(s.Memory); err != nil || q.Value() <= 0 {
			return fmt.Errorf("spec.memory %q must be a positive quantity like 4Gi", s.Memory)
		}
	}
	return nil
}

// memBytes is spec.memory in bytes; 0 means not declared (the job runs alone, with no limit).
func (s jobSpec) memBytes() uint64 {
	if q, err := resource.ParseQuantity(s.Memory); err == nil && q.Value() > 0 {
		return uint64(q.Value())
	}
	return 0
}

// gib prints bytes the way spec.memory is written.
func gib(b uint64) string { return strconv.FormatFloat(float64(b)/(1<<30), 'f', 1, 64) + "Gi" }

// runjob is the per-job process ("kubesilicond runjob DIR"). Like launch, it survives the daemon.
// It always ends by writing <dir>/exit as "<code> <message>"; the daemon turns that into status.
func runjob(dir string) {
	code, msg := execJob(dir)
	// Renamed into place: the daemon may read it at any moment.
	exit := filepath.Join(dir, "exit")
	os.WriteFile(exit+".part", []byte(fmt.Sprintf("%d %s", code, msg)), 0o644)
	os.Rename(exit+".part", exit)
}

func execJob(dir string) (int, string) {
	var s jobSpec
	if b, err := os.ReadFile(filepath.Join(dir, "spec.json")); err != nil || json.Unmarshal(b, &s) != nil {
		return 1, "cannot read spec.json"
	}
	if err := s.validate(); err != nil {
		return 1, err.Error()
	}
	logf, err := os.OpenFile(filepath.Join(dir, "job.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return 1, err.Error()
	}
	defer logf.Close()
	say := func(f string, a ...any) { fmt.Fprintf(logf, "[kubesilicon] "+f+"\n", a...) }

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(s.Timeout)*time.Second)
	defer cancel()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	signal.Ignore(syscall.SIGHUP)
	var terminated atomic.Bool
	go func() { <-sig; terminated.Store(true); cancel() }()

	// The script owns its work dir and can replace it with a link, and so can a process of an earlier
	// job of this name that outlived it (setsid leaves the process group). So the directory is made
	// anew and opened now, inside the job dir, and its path is never resolved again.
	job, err := os.OpenRoot(dir)
	if err != nil {
		return 1, err.Error()
	}
	defer job.Close()
	if err := removeTree(filepath.Join(dir, "work")); err != nil {
		return 1, err.Error()
	}
	if err := job.Mkdir("work", 0o755); err != nil {
		return 1, err.Error()
	}
	root, err := job.OpenRoot("work")
	if err != nil {
		return 1, err.Error()
	}
	defer root.Close()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return 1, err.Error()
	}
	work := filepath.Join(resolved, "work")
	// TMPDIR is short on purpose: multiprocessing puts unix sockets there, and their path
	// cannot exceed 104 bytes, which a directory under the job dir easily does.
	tmp := tmpDir(dir)
	removeTree(tmp)
	if err := os.Mkdir(tmp, 0o700); err != nil {
		return 1, err.Error()
	}
	defer removeTree(tmp)
	for _, in := range s.Inputs {
		say("input %s", in.Path)
		if err := artifact.Download(ctx, in.URL, root, in.Path); err != nil {
			return end(ctx, terminated.Load(), 1, "input: "+err.Error())
		}
	}

	venv := filepath.Join(dir, "venv")
	uv := tool("uv")
	steps := [][]string{{uv, "venv", "--quiet", "--python", s.Python, venv}}
	if len(s.Deps) > 0 { // binary wheels only: installing must not run build scripts outside the sandbox
		steps = append(steps, append([]string{uv, "pip", "install", "--quiet", "--python", filepath.Join(venv, "bin", "python"), "--only-binary", ":all:"}, s.Deps...))
	}
	for _, a := range steps {
		say("%v", a[1:3])
		c := exec.CommandContext(ctx, a[0], a[1:]...)
		c.Stdout, c.Stderr = logf, logf
		if err := c.Run(); err != nil {
			return end(ctx, terminated.Load(), 1, "environment setup failed: "+err.Error())
		}
	}

	argv := s.Command
	if s.Script != "" {
		if err := root.WriteFile("script.py", []byte(s.Script), 0o644); err != nil {
			return 1, err.Error()
		}
		argv = []string{"python", "script.py"}
	}
	if len(argv) == 0 {
		return 1, "spec needs script or command"
	}
	if argv[0] == "python" {
		argv = append([]string{filepath.Join(venv, "bin", "python")}, argv[1:]...)
	}

	home, _ := os.UserHomeDir()
	ro := []string{venv}
	if py, err := filepath.EvalSymlinks(filepath.Join(venv, "bin", "python")); err == nil {
		ro = append(ro, filepath.Dir(filepath.Dir(py))) // the interpreter's install prefix
	}
	prof := filepath.Join(dir, "profile.sb")
	if err := os.WriteFile(prof, []byte(sandbox.Profile(home, []string{work, tmp}, ro)), 0o600); err != nil {
		return 1, err.Error()
	}
	cmd := exec.Command("/usr/bin/nice", append([]string{"-n", "10"}, sandbox.Argv(prof, argv)...)...)
	cmd.Dir = work
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Minimal environment: nothing from the daemon (tokens, keys) reaches user code.
	cmd.Env = []string{
		"PATH=" + filepath.Join(venv, "bin") + ":/usr/bin:/bin", "HOME=" + work, "TMPDIR=" + tmp,
		"VIRTUAL_ENV=" + venv, "PYTHONDONTWRITEBYTECODE=1", "PYTORCH_ENABLE_MPS_FALLBACK=1", "PYTHONUNBUFFERED=1",
	}
	say("run %v", argv)
	if err := cmd.Start(); err != nil {
		return 1, err.Error()
	}
	os.WriteFile(filepath.Join(dir, "pgid"), []byte(strconv.Itoa(cmd.Process.Pid)), 0o644) // Setpgid: group id = pid
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	// The watchdog is the memory limit macOS does not have (no cgroups): it measures the job's
	// process group and kills it once it uses more than it declared. It also publishes the
	// current use in <dir>/mem, which the daemon reads to decide whether another job fits.
	limit := s.memBytes()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	var werr error
	var peak uint64
	over := false
wait:
	for {
		select {
		case werr = <-done:
			break wait
		case <-ctx.Done():
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			werr = <-done
			break wait
		case <-tick.C:
			used := mem.Footprint(cmd.Process.Pid)
			peak = max(peak, used)
			os.WriteFile(filepath.Join(dir, "mem"), []byte(strconv.FormatUint(used, 10)), 0o644)
			if limit > 0 && used > limit {
				over = true
				syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				werr = <-done
				break wait
			}
		}
	}
	// Whatever the script left in the background.
	syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	if peak > 0 { // a job shorter than one sample has no number worth printing
		say("peak memory %s", gib(peak))
	}
	if over {
		return 137, fmt.Sprintf("memory limit exceeded: used %s, spec.memory is %s", gib(peak), s.Memory)
	}
	if ctx.Err() != nil {
		return end(ctx, terminated.Load(), 1, "")
	}
	if werr != nil {
		if ee, ok := werr.(*exec.ExitError); ok {
			return ee.ExitCode(), fmt.Sprintf("command exited with %d", ee.ExitCode())
		}
		return 1, werr.Error()
	}
	for _, o := range s.Outputs {
		say("output %s", o.Path)
		if err := artifact.Upload(ctx, root, inside(work, o.Path), o.URL); err != nil {
			return end(ctx, terminated.Load(), 1, "output: "+err.Error())
		}
	}
	return 0, "done"
}

// inside names an output by where it really is, when it is behind a link that stays in the work dir:
// os.Root refuses an absolute link wherever it points. It only picks the name. What is opened is
// still up to the os.Root, so a script that changes the link meanwhile gains nothing.
func inside(work, name string) string {
	if p, err := filepath.EvalSymlinks(filepath.Join(work, name)); err == nil {
		if rel, err := filepath.Rel(work, p); err == nil && filepath.IsLocal(rel) {
			return rel
		}
	}
	return name
}

// removeTree is os.RemoveAll that also gets rid of the read-only directories a script left. It goes
// through an os.Root, so the chmod never follows a link out of there.
func removeTree(path string) error {
	if os.RemoveAll(path) == nil {
		return nil
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer root.Close()
	name := filepath.Base(path)
	fs.WalkDir(root.FS(), name, func(p string, e fs.DirEntry, _ error) error {
		if e != nil && e.IsDir() {
			root.Chmod(p, 0o700)
		}
		return nil // RemoveAll below says what is still in the way
	})
	return root.RemoveAll(name)
}

// tmpDir is the job's temporary directory, the same for every attempt of the job.
func tmpDir(dir string) string {
	return fmt.Sprintf("/private/tmp/ks-%x", sha256.Sum256([]byte(dir)))[:32]
}

// end maps a cancelled context to the right exit: SIGTERM from the daemon, or the timeout.
func end(ctx context.Context, terminated bool, code int, msg string) (int, string) {
	switch {
	case terminated:
		return 143, "terminated"
	case ctx.Err() == context.DeadlineExceeded:
		return 124, "timed out"
	}
	return code, msg
}

// tool finds a binary even when the LaunchAgent PATH is minimal.
func tool(name string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	home, _ := os.UserHomeDir()
	for _, d := range []string{filepath.Join(home, ".local", "bin"), "/opt/homebrew/bin", "/usr/local/bin"} {
		if p := filepath.Join(d, name); fileExists(p) {
			return p
		}
	}
	log.Printf("%s not found", name)
	return name
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }
