package snapshot

import (
	"archive/tar"
	"fmt"
	"path"
	"path/filepath"
	"strings"
)

func rewriteLegacyLinks(entries []Entry, original string) error {
	var kinds map[string]byte
	for i := range entries {
		e := &entries[i]
		if !e.Included || e.Kind != tar.TypeSymlink || !strings.HasPrefix(e.Link, "/") {
			continue
		}
		target, ok := strings.CutPrefix(strings.TrimSuffix(e.Link, "/"), filepath.ToSlash(original)+"/")
		if !ok || !validSnapshotPath(target) {
			continue
		}
		if kinds == nil {
			kinds = make(map[string]byte, len(entries))
			for j := range entries {
				if entries[j].Included {
					kinds[entries[j].Path] = entries[j].Kind
				}
			}
		}
		if kind := kinds[target]; kind != tar.TypeDir && (kind != tar.TypeReg || strings.HasSuffix(e.Link, "/")) {
			continue
		}
		safe := true
		for p := snapshotParent(target); p != ""; p = snapshotParent(p) {
			if kinds[p] != tar.TypeDir {
				safe = false
				break
			}
		}
		if !safe {
			continue
		}
		rel, err := filepath.Rel(path.Dir(e.Path), target)
		if err != nil {
			return fmt.Errorf("cannot rebase symlink %q: %w", e.Path, err)
		}
		e.sourceLink, e.Link = e.Link, filepath.ToSlash(rel)
	}
	return nil
}
