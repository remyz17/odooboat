package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/moby/moby/client"
	"github.com/remyz17/odooboat/internal/runtime"
)

// removeTimeout bounds the removal of a container whose files failed, which
// a cancelled caller waits for.
const removeTimeout = 30 * time.Second

// placeFiles copies files into the created container id, one archive per
// directory. CopyUIDGID gives them to the container's user, who can then
// read a file of mode 0640.
func (e *Engine) placeFiles(ctx context.Context, id string, files []runtime.File) error {
	var dirs []string
	byDir := map[string][]runtime.File{}
	for _, f := range files {
		if _, ok := byDir[f.Dir]; !ok {
			dirs = append(dirs, f.Dir)
		}
		byDir[f.Dir] = append(byDir[f.Dir], f)
	}
	for _, dir := range dirs {
		archive, err := archiveFiles(byDir[dir])
		if err != nil {
			return err
		}
		if _, err := e.client.CopyToContainer(ctx, id, client.CopyToContainerOptions{DestinationPath: dir, Content: archive, CopyUIDGID: true}); err != nil {
			return classify(err, "copy into container %s at %s", id, dir)
		}
	}
	return nil
}

func archiveFiles(files []runtime.File) (*bytes.Buffer, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: f.Name, Mode: f.Mode, Size: int64(len(f.Content)), Typeflag: tar.TypeReg, Format: tar.FormatPAX}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(f.Content); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return &buf, nil
}

// discard removes the container name, created without its files because of
// cause, and returns cause. It goes on when ctx is cancelled.
func (e *Engine) discard(ctx context.Context, id, name string, cause error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), removeTimeout)
	defer cancel()
	if err := e.RemoveContainer(ctx, id); err != nil && !errors.Is(err, runtime.ErrNotFound) {
		return fmt.Errorf("%w (container %s could not be removed: %v)", cause, name, err)
	}
	return cause
}
