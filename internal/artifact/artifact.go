// Package artifact moves job inputs and outputs over plain HTTP (GET and PUT), so presigned
// MinIO/S3 URLs work and the job never sees credentials.
// ponytail: no S3 client or Secret lookup; the pipeline hands over presigned URLs. Add Secret-based S3 if needed.
package artifact

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

// Download writes src to name under root. An os.Root refuses a name, or a symlink, that leaves it.
func Download(ctx context.Context, src string, root *os.Root, name string) error {
	if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
	if err != nil {
		return clean(err)
	}
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		return clean(err)
	}
	defer r.Body.Close()
	if r.StatusCode/100 != 2 {
		return fmt.Errorf("GET %s: %s", Redact(src), r.Status)
	}
	f, err := root.Create(name)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(f, r.Body)
	return err
}

// Upload sends name under root to dst. The script wrote it and the runner is not in its sandbox:
// root must be opened before the script runs, because the script can replace the directory, and
// only a regular file is sent (O_NONBLOCK: opening a FIFO would wait forever).
func Upload(ctx context.Context, root *os.Root, name, dst string) error {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", name)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, dst, f)
	if err != nil {
		return clean(err)
	}
	req.ContentLength = st.Size()
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		return clean(err)
	}
	defer r.Body.Close()
	if r.StatusCode/100 != 2 {
		return fmt.Errorf("PUT %s: %s", Redact(dst), r.Status)
	}
	return nil
}

// clean redacts the URL inside a transport error, which ends up in status.message.
func clean(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		ue.URL = Redact(ue.URL)
	}
	return err
}

var userinfo = regexp.MustCompile(`//.*@`)

// Redact drops the parts of a URL that carry credentials: the query string (the signature of a
// presigned URL) and user:password@.
func Redact(u string) string {
	s, _, _ := strings.Cut(u, "?")
	if p, err := url.Parse(s); err == nil {
		p.User = nil
		return p.String()
	}
	return userinfo.ReplaceAllString(s, "//") // no telling where the password ends: up to the last @
}
