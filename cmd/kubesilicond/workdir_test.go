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

// A process of an earlier job with this name can outlive it (setsid) and may still write its work
// dir, so what is there when the runner starts is not to be trusted.
func TestExecJobDoesNotFollowAPlantedWorkDir(t *testing.T) {
	bin, dir, outside := t.TempDir(), t.TempDir(), t.TempDir()
	uv := "#!/bin/sh\nmkdir -p \"$5/bin\" && ln -s /bin/sh \"$5/bin/python\"\n"
	if err := os.WriteFile(filepath.Join(bin, "uv"), []byte(uv), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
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
