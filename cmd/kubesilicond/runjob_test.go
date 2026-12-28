package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestJobSpecValidate(t *testing.T) {
	ok := jobSpec{Python: "3.12", Deps: []string{"torch", "numpy==2.1.0", "mlx>=0.30"}}
	if err := ok.validate(); err != nil {
		t.Fatal(err)
	}
	for _, s := range []jobSpec{
		{Python: "/tmp/evil"},
		{Python: "python3.12"},
		{Python: ""},
		{Python: "3.12", Deps: []string{"--target=/somewhere"}},
		{Python: "3.12", Deps: []string{"torch", "-r/etc/passwd"}},
		{Python: "3.12", Deps: []string{"./local"}},
		{Python: "3.12", Deps: []string{" --index-url=http://x"}},
		{Python: "3.12", Deps: []string{""}},
	} {
		if s.validate() == nil {
			t.Errorf("accepted %+v", s)
		}
	}
}

// A python path would be executed by uv outside the sandbox: the runner must stop before that.
func TestExecJobDoesNotRunAPythonPath(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker")
	evil := filepath.Join(dir, "evil")
	os.WriteFile(evil, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755)
	os.WriteFile(filepath.Join(dir, "spec.json"), []byte(`{"python":"`+evil+`","script":"print(1)","timeoutSeconds":30}`), 0o600)
	if code, msg := execJob(dir); code == 0 {
		t.Fatalf("job accepted: %s", msg)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the python path was executed")
	}
}

// The daemon reads the exit file at any moment: half written, it would be a final Failed.
func TestRunjobWritesTheResultAtOnce(t *testing.T) {
	dir := t.TempDir() // no spec.json: every run ends at once with an error
	stop := make(chan struct{})
	bad := make(chan string, 1)
	go func() {
		defer close(bad)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, msg, done := readExit(dir); done && msg != "cannot read spec.json" {
				bad <- msg
				return
			}
		}
	}()
	for range 2000 {
		runjob(dir)
	}
	close(stop)
	if msg, ok := <-bad; ok {
		t.Fatalf("read %q", msg)
	}
}

// What a script leaves running would hold memory the queue counts as free, with nothing to stop it.
func TestExecJobLeavesNoProcessBehind(t *testing.T) {
	bin, dir := t.TempDir(), t.TempDir()
	// A uv whose "python" is a shell: the test needs neither uv nor the network.
	uv := "#!/bin/sh\nmkdir -p \"$5/bin\" && ln -s /bin/sh \"$5/bin/python\"\n"
	if err := os.WriteFile(filepath.Join(bin, "uv"), []byte(uv), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	os.WriteFile(filepath.Join(dir, "spec.json"), []byte(`{"python":"3.12","script":"sleep 60 & echo $! >child","timeoutSeconds":30}`), 0o600)
	if code, msg := execJob(dir); code != 0 {
		log, _ := os.ReadFile(filepath.Join(dir, "job.log"))
		t.Fatalf("%d %s\n%s", code, msg, log)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "work", "child"))
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	for range 50 {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	syscall.Kill(pid, syscall.SIGKILL)
	t.Fatal("the child of a finished job is still running")
}
