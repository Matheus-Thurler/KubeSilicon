package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// shellAsPython puts a uv first in PATH that makes an environment whose python is /bin/sh.
func shellAsPython(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	uv := "#!/bin/sh\nmkdir -p \"$5/bin\" && ln -s /bin/sh \"$5/bin/python\"\n"
	if err := os.WriteFile(filepath.Join(bin, "uv"), []byte(uv), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
}

// A process of an earlier job with this name can outlive it (setsid) and may still write its work
// dir, so what is there when the runner starts is not to be trusted.
func TestExecJobDoesNotFollowAPlantedWorkDir(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	shellAsPython(t)
	os.WriteFile(filepath.Join(outside, "secret"), []byte("PRIVATE"), 0o600)
	var sent []byte
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { sent, _ = io.ReadAll(r.Body) }))
	defer srv.Close()
	if err := os.Symlink(outside, filepath.Join(dir, "work")); err != nil {
		t.Fatal(err)
	}
	spec := `{"python":"3.12","script":"echo x >ok","timeoutSeconds":30,"outputs":[{"path":"secret","url":"` + srv.URL + `"}]}`
	os.WriteFile(filepath.Join(dir, "spec.json"), []byte(spec), 0o600)
	code, msg := execJob(dir)
	if len(sent) > 0 {
		t.Errorf("sent %q: %d %s", sent, code, msg)
	}
	if left, _ := os.ReadDir(outside); len(left) != 1 {
		t.Errorf("the job wrote outside its work dir: %v", left)
	}
	if prof, _ := os.ReadFile(filepath.Join(dir, "profile.sb")); strings.Contains(string(prof), filepath.Base(filepath.Dir(outside))+"/"+filepath.Base(outside)) {
		t.Error("the sandbox opens the directory the link points at")
	}
}

// Training code links "last" to its newest checkpoint by absolute path. os.Root refuses such a link
// even when it stays inside.
func TestExecJobSendsAnOutputBehindAnAbsoluteLink(t *testing.T) {
	dir := t.TempDir()
	shellAsPython(t)
	var sent []byte
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { sent, _ = io.ReadAll(r.Body) }))
	defer srv.Close()
	spec := `{"python":"3.12","script":"mkdir step1 && echo weights >step1/m && ln -s \"$PWD/step1\" last","timeoutSeconds":30,"outputs":[{"path":"last/m","url":"` + srv.URL + `"}]}`
	os.WriteFile(filepath.Join(dir, "spec.json"), []byte(spec), 0o600)
	if code, msg := execJob(dir); code != 0 || string(sent) != "weights\n" {
		t.Errorf("%d %s, sent %q", code, msg, sent)
	}
}

// readOnlyDir leaves a directory in dir/work that RemoveAll cannot empty, and a link out of it.
func readOnlyDir(t *testing.T, dir string) (outside string) {
	t.Helper()
	outside = t.TempDir()
	d := filepath.Join(dir, "work", "a", "b")
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(d, "f"), nil, 0o444)
	if err := os.Symlink(outside, filepath.Join(d, "link")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{outside, d, filepath.Dir(d)} {
		os.Chmod(p, 0o555)
		t.Cleanup(func() { os.Chmod(p, 0o755) })
	}
	return outside
}

// A script may leave read-only directories: they block neither the deletion of the job, whose
// finalizer waits for it, nor its next attempt.
func TestReadOnlyWorkDirIsRemoved(t *testing.T) {
	t.Run("deleted", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "default_j")
		outside := readOnlyDir(t, dir)
		if err := removeJob(dir); err != nil {
			t.Error(err)
		}
		if _, err := os.Stat(dir); err == nil {
			t.Error("job dir still there")
		}
		if st, err := os.Stat(outside); err != nil || st.Mode().Perm() != 0o555 {
			t.Errorf("the directory a link points at was changed: %v %v", st.Mode(), err)
		}
	})
	t.Run("retried", func(t *testing.T) {
		dir := t.TempDir()
		shellAsPython(t)
		readOnlyDir(t, dir)
		os.WriteFile(filepath.Join(dir, "spec.json"), []byte(`{"python":"3.12","script":"mkdir $TMPDIR/d && touch $TMPDIR/d/f && chmod 555 $TMPDIR/d","timeoutSeconds":30}`), 0o600)
		if code, msg := execJob(dir); code != 0 {
			t.Errorf("%d %s", code, msg)
		}
		if _, err := os.Stat(tmpDir(dir)); err == nil {
			t.Error("temporary directory left behind")
		}
	})
}
