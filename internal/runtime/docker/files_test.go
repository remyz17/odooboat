package docker

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/client"
	"github.com/remyz17/odooboat/internal/runtime"
)

// fakeDaemon answers the calls of CreateContainer, and of other, and
// records them.
type fakeDaemon struct {
	mu    sync.Mutex
	calls []string
	// copied is "dir/name mode uid:gid content" per file, in order.
	copied []string
	// copyFails, removeFails are the status of these calls, 0 for a success.
	copyFails, removeFails int
	// onCopy, when set, runs when a copy arrives, which then never ends
	// before the client gives up.
	onCopy func()
	// other, when set, answers the calls CreateContainer does not make, and
	// returns whether it did.
	other func(w http.ResponseWriter, method, path string) bool
}

func (d *fakeDaemon) record(call string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, call)
}

func (d *fakeDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/") // the API version
	w.Header().Set("Content-Type", "application/json")
	fail := func(status int) {
		w.WriteHeader(status)
		fmt.Fprint(w, `{"message":"injected"}`)
	}
	switch {
	case d.other != nil && d.other(w, r.Method, path):
	case r.Method == http.MethodGet && strings.HasPrefix(path, "images/"):
		fmt.Fprint(w, `{"Id":"sha256:image"}`)
	case r.Method == http.MethodPost && path == "containers/create":
		d.record("create")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"Id":"c1"}`)
	case r.Method == http.MethodPut && path == "containers/c1/archive":
		dir := r.URL.Query().Get("path")
		d.record("copy " + dir + " copyUIDGID=" + r.URL.Query().Get("copyUIDGID"))
		if d.onCopy != nil {
			_, _ = io.Copy(io.Discard, r.Body)
			d.onCopy()
			<-r.Context().Done()
			return
		}
		if d.copyFails != 0 {
			fail(d.copyFails)
			return
		}
		tr := tar.NewReader(r.Body)
		for {
			h, err := tr.Next()
			if err != nil {
				break
			}
			content, _ := io.ReadAll(tr)
			d.copied = append(d.copied, fmt.Sprintf("%s/%s %o %d:%d %s", dir, h.Name, h.Mode, h.Uid, h.Gid, content))
		}
	case r.Method == http.MethodDelete && path == "containers/c1":
		d.record("remove")
		if d.removeFails != 0 {
			fail(d.removeFails)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		fail(http.StatusNotImplemented)
	}
}

func (d *fakeDaemon) engine(t *testing.T) *Engine {
	t.Helper()
	server := httptest.NewServer(d)
	t.Cleanup(server.Close)
	cli, err := client.New(client.WithHost("tcp://"+server.Listener.Addr().String()), client.WithAPIVersion("1.51"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return &Engine{client: cli}
}

var specWithFiles = runtime.ContainerSpec{Name: "job", Image: "sha256:image", Files: []runtime.File{
	{Dir: "/run", Name: "odoo.conf", Mode: 0o640, Content: []byte("conf")},
	{Dir: "/etc/other", Name: "a", Mode: 0o600, Content: []byte("other")},
	{Dir: "/run", Name: "request.json", Mode: 0o640, Content: []byte("{}")},
}}

func TestCreateContainerPlacesItsFiles(t *testing.T) {
	d := &fakeDaemon{}
	id, err := d.engine(t).CreateContainer(context.Background(), specWithFiles)
	if err != nil || id != "c1" {
		t.Fatalf("id = %q, %v", id, err)
	}
	// Root owns them in the archive: copyUIDGID gives them to the user.
	if want := []string{"create", "copy /run copyUIDGID=true", "copy /etc/other copyUIDGID=true"}; !slices.Equal(d.calls, want) {
		t.Errorf("calls = %q, want %q", d.calls, want)
	}
	if want := []string{"/run/odoo.conf 640 0:0 conf", "/run/request.json 640 0:0 {}", "/etc/other/a 600 0:0 other"}; !slices.Equal(d.copied, want) {
		t.Errorf("copied = %q, want %q", d.copied, want)
	}
}

func TestCreateContainerWithoutFilesCopiesNothing(t *testing.T) {
	d := &fakeDaemon{}
	spec := specWithFiles
	spec.Files = nil
	if _, err := d.engine(t).CreateContainer(context.Background(), spec); err != nil || !slices.Equal(d.calls, []string{"create"}) {
		t.Fatalf("calls = %q, %v", d.calls, err)
	}
}

func TestCreateContainerLeavesNothingWhenItsFilesFail(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		d := &fakeDaemon{copyFails: http.StatusInternalServerError}
		id, err := d.engine(t).CreateContainer(context.Background(), specWithFiles)
		if err == nil || id != "" || !strings.Contains(err.Error(), "injected") || !strings.Contains(err.Error(), "/run") {
			t.Fatalf("id = %q, %v", id, err)
		}
		if want := []string{"create", "copy /run copyUIDGID=true", "remove"}; !slices.Equal(d.calls, want) {
			t.Errorf("calls = %q, want %q", d.calls, want)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		d := &fakeDaemon{onCopy: cancel}
		if _, err := d.engine(t).CreateContainer(ctx, specWithFiles); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want the cancellation", err)
		}
		if want := []string{"create", "copy /run copyUIDGID=true", "remove"}; !slices.Equal(d.calls, want) {
			t.Errorf("calls = %q, want %q", d.calls, want)
		}
	})
	t.Run("not removed", func(t *testing.T) {
		d := &fakeDaemon{copyFails: http.StatusNotFound, removeFails: http.StatusInternalServerError}
		_, err := d.engine(t).CreateContainer(context.Background(), specWithFiles)
		if !errors.Is(err, runtime.ErrNotFound) || !strings.Contains(err.Error(), "job could not be removed") {
			t.Fatalf("err = %v", err)
		}
	})
}
