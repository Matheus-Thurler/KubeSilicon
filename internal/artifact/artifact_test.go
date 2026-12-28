package artifact

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func openRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

// The runner is not in the sandbox, so an output that leaves the work dir would send out a file the
// script itself cannot read.
func TestUploadStaysInWorkDir(t *testing.T) {
	var got []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got, _ = io.ReadAll(r.Body) }))
	defer srv.Close()
	outside, base := t.TempDir(), t.TempDir()
	secret := filepath.Join(outside, "secret")
	os.WriteFile(secret, []byte("PRIVATE"), 0o600)
	work := filepath.Join(base, "work")
	os.Mkdir(work, 0o755)
	root := openRoot(t, work)
	os.Symlink(secret, filepath.Join(work, "link"))
	if err := syscall.Mkfifo(filepath.Join(work, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", ".", "../work/link", secret, "link", "fifo"} {
		if err := Upload(context.Background(), root, bad, srv.URL); err == nil {
			t.Errorf("%q uploaded: %q", bad, got)
		}
	}
	// The script owns the work dir, so it can also replace the directory itself.
	os.RemoveAll(work)
	os.Symlink(outside, work)
	if err := Upload(context.Background(), root, "secret", srv.URL); err == nil {
		t.Errorf("uploaded through a replaced work dir: %q", got)
	}
}

func TestDownloadStaysInWorkDir(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("x")) }))
	defer srv.Close()
	base := t.TempDir()
	os.Mkdir(filepath.Join(base, "work"), 0o755)
	root := openRoot(t, filepath.Join(base, "work"))
	for _, bad := range []string{"", "../x", filepath.Join(base, "x"), "a/../../x"} {
		if err := Download(context.Background(), srv.URL, root, bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := os.Stat(filepath.Join(base, "x")); err == nil {
		t.Error("a file was written outside the work dir")
	}
}

func TestRoundTrip(t *testing.T) {
	var got []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			got, _ = io.ReadAll(r.Body)
			return
		}
		w.Write([]byte("data"))
	}))
	defer srv.Close()
	d := t.TempDir()
	root := openRoot(t, d)
	if err := Download(context.Background(), srv.URL+"/x?sig=secret", root, "sub/in.txt"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(d, "sub", "in.txt")); string(b) != "data" {
		t.Fatalf("download got %q", b)
	}
	if err := Upload(context.Background(), root, "sub/in.txt", srv.URL+"/y"); err != nil || string(got) != "data" {
		t.Fatalf("upload: %v %q", err, got)
	}
}

func TestContextBoundsHungServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer srv.Close()
	d := t.TempDir()
	os.WriteFile(filepath.Join(d, "f"), []byte("x"), 0o644)
	root := openRoot(t, d)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if Download(ctx, srv.URL, root, "f") == nil || Upload(ctx, root, "f", srv.URL) == nil {
		t.Fatal("hung server: no error")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("did not return when the context ended")
	}
}

// Errors end up in status.message: they must not carry the signature of a presigned URL, nor a password.
func TestErrorsHideCredentials(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	d := t.TempDir()
	os.WriteFile(filepath.Join(d, "f"), []byte("x"), 0o644)
	root := openRoot(t, d)
	for _, u := range []string{
		"http://127.0.0.1:1/x?X-Amz-Signature=secret", "http://127.0.0.1:bad/x?X-Amz-Signature=secret",
		strings.Replace(srv.URL, "//", "//bob:secret@", 1) + "/x", "http://bob:secret@127.0.0.1:bad/x", "http://bob:x/secret@127.0.0.1/x",
	} {
		for _, err := range []error{Download(context.Background(), u, root, "f"), Upload(context.Background(), root, "f", u)} {
			if err == nil || strings.Contains(err.Error(), "secret") {
				t.Errorf("%s: %v", u, err)
			}
		}
	}
}

// The address is what tells the user which URL failed, so only credentials go.
func TestRedactKeepsTheAddress(t *testing.T) {
	for in, want := range map[string]string{
		"https://host/dir/a@b.csv?sig=s":          "https://host/dir/a@b.csv",
		"https://bob:secret@host/dir/a@b.csv":     "https://host/dir/a@b.csv",
		"https://bob:sec/ret@host/dir/model.pt":   "https://host/dir/model.pt",
		"https://bob:secret@host:bad/x?sig=s":     "https://host:bad/x",
		"https://host/dir/with%20space.csv?a=b@c": "https://host/dir/with%20space.csv",
	} {
		if got := Redact(in); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
}
