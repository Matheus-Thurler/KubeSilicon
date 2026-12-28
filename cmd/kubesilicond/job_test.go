package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestAdmission(t *testing.T) {
	const gi = uint64(1) << 30
	total, reserve := 24*gi, 2*gi
	for _, c := range []struct {
		name   string
		req    uint64
		others []running
		avail  uint64
		want   string // "" starts, "fail" is an error, anything else must be in the wait reason
	}{
		{"no memory, idle: starts as before", 0, nil, 1 * gi, ""},
		{"no memory, something running: waits", 0, []running{{4 * gi, 1 * gi}}, 20 * gi, "runs alone"},
		{"behind a job that runs alone: waits", 4 * gi, []running{{0, 3 * gi}}, 20 * gi, "runs alone"},
		{"fits next to a running job", 4 * gi, []running{{4 * gi, 4 * gi}}, 8 * gi, ""},
		{"exactly fits", 6 * gi, nil, 8 * gi, ""},
		{"the Mac is busy: waits even when idle", 8 * gi, nil, 9 * gi, "needs 8.0Gi, 7.0Gi free"},
		{"a running job has not grown yet: its share is kept", 4 * gi, []running{{8 * gi, 1 * gi}}, 12 * gi, "needs 4.0Gi, 3.0Gi free"},
		{"a job over its request takes nothing extra", 4 * gi, []running{{2 * gi, 3 * gi}}, 6 * gi, ""},
		{"less available than the reserve", 1 * gi, nil, 1 * gi, "0.0Gi free"},
		{"bigger than the Mac: fails", 23 * gi, nil, 20 * gi, "fail"},
	} {
		got, err := admission(c.req, c.others, c.avail, total, reserve)
		switch {
		case c.want == "fail":
			if err == nil {
				t.Errorf("%s: no error (%q)", c.name, got)
			}
		case err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.want == "" && got != "":
			t.Errorf("%s: waits: %s", c.name, got)
		case c.want != "" && !strings.Contains(got, c.want):
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestJobSpecMemory(t *testing.T) {
	if got := (jobSpec{Memory: "4Gi"}).memBytes(); got != 4<<30 {
		t.Fatalf("4Gi is %d bytes", got)
	}
	if (jobSpec{}).memBytes() != 0 {
		t.Fatal("no memory must be 0")
	}
	for _, m := range []string{"lots", "-1Gi", "0"} {
		if (jobSpec{Python: "3.12", Memory: m}).validate() == nil {
			t.Errorf("accepted memory %q", m)
		}
	}
}

func TestKillStaleKillsTheScriptGroup(t *testing.T) {
	dir := t.TempDir()
	c := exec.Command("sleep", "60")
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "pgid"), []byte(strconv.Itoa(c.Process.Pid)), 0o644)
	killStale(dir)
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("sleep exited normally")
		}
	case <-time.After(5 * time.Second):
		c.Process.Kill()
		t.Fatal("the group survived")
	}
	killStale(t.TempDir()) // no pgid file: nothing happens
}

func TestExitPhase(t *testing.T) {
	for _, c := range []struct {
		code int
		msg  string
		want string
	}{
		{0, "done", "Succeeded"},
		{1, "command exited with 1", "Failed"},
		{130, "command exited with 130", "Failed"},
		{130, cancelMsg, "Cancelled"},
	} {
		if got := exitPhase(c.code, c.msg); got != c.want {
			t.Errorf("%d %q: got %s, want %s", c.code, c.msg, got, c.want)
		}
	}
}

func TestJobStatusTimes(t *testing.T) {
	run := jobStatus(nil, "Running", "", "", 0, -1, "t1")
	if run["startTime"] != "t1" || run["completionTime"] != nil {
		t.Fatalf("running: %v", run)
	}
	run = jobStatus(run, "Running", "", "log", 0, -1, "t2")
	if run["startTime"] != "t1" {
		t.Fatalf("startTime moved: %v", run)
	}
	fail := jobStatus(run, "Failed", "x", "", 0, 3, "t3")
	if fail["startTime"] != "t1" || fail["completionTime"] != "t3" || fail["exitCode"] != int64(3) {
		t.Fatalf("failed: %v", fail)
	}
	if again := jobStatus(fail, "Failed", "x", "", 0, 3, "t4"); again["completionTime"] != "t3" {
		t.Fatalf("completionTime moved: %v", again)
	}
	if c := jobStatus(run, "Cancelled", "x", "", 0, 130, "t3"); c["exitCode"] != nil {
		t.Fatalf("cancel has no script exit code: %v", c)
	}
	if p := jobStatus(run, "Pending", "retry", "", 1, -1, "t5"); p["startTime"] != nil {
		t.Fatalf("pending keeps startTime: %v", p)
	}
}

func TestKillStaleIgnoresPgidFromBeforeBoot(t *testing.T) {
	c := exec.Command("sleep", "30")
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { c.Wait(); close(done) }()
	defer c.Process.Kill()
	dir := t.TempDir()
	f := filepath.Join(dir, "pgid")
	os.WriteFile(f, []byte(strconv.Itoa(c.Process.Pid)), 0o644)
	old := time.Unix(1, 0)
	os.Chtimes(f, old, old)
	killStale(dir)
	select {
	case <-done:
		t.Fatal("killed a group recorded before the boot")
	case <-time.After(200 * time.Millisecond):
	}
	now := time.Now()
	os.Chtimes(f, now, now)
	killStale(dir)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("group of this boot not killed")
	}
}

// scriptGroup starts a process group and records it as the script of the job in dir. The channel
// closes when it ends.
func scriptGroup(t *testing.T, dir string) <-chan struct{} {
	t.Helper()
	c := exec.Command("sleep", "60")
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Process.Kill() })
	os.MkdirAll(dir, 0o755)
	if err := os.WriteFile(filepath.Join(dir, "pgid"), []byte(strconv.Itoa(c.Process.Pid)), 0o644); err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() { c.Wait(); close(ended) }()
	return ended
}

// The file of a job that ended days ago holds a number that another program may have by now.
func TestKillStaleIgnoresAReusedPid(t *testing.T) {
	dir := t.TempDir()
	ended := scriptGroup(t, dir)
	before := time.Now().Add(-time.Minute) // written before this process started, after the boot
	os.Chtimes(filepath.Join(dir, "pgid"), before, before)
	killStale(dir)
	select {
	case <-ended:
		t.Fatal("killed a group that started after the file was written")
	case <-time.After(200 * time.Millisecond):
	}
}
