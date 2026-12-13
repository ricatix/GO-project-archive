package archive

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeleteRetry(t *testing.T) {
	s, a := integrationArchive(t, false)
	ctx := context.Background()
	base := strings.TrimPrefix(s.Config.Remote, "poc:")
	item := filepath.Join(base, a.ID)
	if _, e := s.Delete(ctx, a.ID, false); e == nil {
		t.Fatal("unconfirmed delete")
	}
	extra := filepath.Join(item, "not-owned")
	if e := os.WriteFile(extra, nil, 0600); e != nil {
		t.Fatal(e)
	}
	if _, e := s.Delete(ctx, a.ID, true); ErrorCode(e) != "remote_conflict" {
		t.Fatal(e)
	}
	if e := os.Remove(extra); e != nil {
		t.Fatal(e)
	}
	if e := os.Remove(filepath.Join(item, payloadName)); e != nil {
		t.Fatal(e)
	}
	other := filepath.Join(base, randomID())
	if e := os.Mkdir(other, 0700); e != nil {
		t.Fatal(e)
	}
	sentinel := filepath.Join(other, payloadName)
	if e := os.WriteFile(sentinel, []byte("keep"), 0600); e != nil {
		t.Fatal(e)
	}
	r, e := s.Delete(ctx, a.ID, true)
	if e != nil || r.Stage != "deleted" {
		t.Fatal(r, e)
	}
	if _, e = os.Stat(filepath.Join(item, manifestName)); !os.IsNotExist(e) {
		t.Fatal("manifest still present")
	}
	if b, e := os.ReadFile(sentinel); e != nil || string(b) != "keep" {
		t.Fatal("unrelated object changed")
	}
}
