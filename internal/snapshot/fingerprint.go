package snapshot

import (
	"archive/tar"
	"context"
	"io"
	"project-archive/internal/fsops"
)

func Fingerprint(ctx context.Context, abs string, tree *Tree) (string, error) {
	f, e := fsops.OpenDir(abs)
	if e != nil {
		return "", e
	}
	defer f.Close()
	w := tar.NewWriter(io.Discard)
	digest, e := packEntries(ctx, f, tree, w, nil)
	if e != nil {
		return "", e
	}
	return digest, w.Close()
}
