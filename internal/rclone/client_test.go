package rclone

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	testID  = "0123456789abcdef0123456789abcdef"
	otherID = "fedcba9876543210fedcba9876543210"
)

func TestRcloneLocal(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone tidak tersedia")
	}
	root := t.TempDir()
	config := filepath.Join(root, "rclone.conf")
	writeFixture(t, config, "[poc]\ntype = local\n[alias]\ntype = alias\nremote = poc:"+root+"\n")
	t.Setenv("RCLONE_CONFIG", config)
	prefix := filepath.Join(root, "arc [new]{x}+", "second prefix")
	client := Client{Remote: "poc:" + prefix}
	ctx := t.Context()
	for _, id := range []string{"", testID} {
		if objects, err := client.Objects(ctx, id); err != nil || len(objects) != 0 {
			t.Fatalf("missing prefix (id=%q): %v, %v", id, objects, err)
		}
	}
	if _, err := os.Stat(prefix); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("listing created prefix: %v", err)
	}
	key := testID + "/snapshot.tar.zst"
	source := filepath.Join(root, "source ; file")
	writeFixture(t, source, strings.Repeat("x", 1<<16))
	var progress int64
	if err := client.Put(ctx, source, key, func(n int64) { progress = n }); err != nil {
		t.Fatal(err)
	}
	if progress != 1<<16 {
		t.Fatalf("uploaded byte count: %d", progress)
	}
	writeFixture(t, source, "different content")
	if err := client.Put(ctx, source, key, nil); !errors.Is(err, ErrTransferFailed) {
		t.Fatalf("overwrite: %v", err)
	}
	var payload bytes.Buffer
	if err := client.Cat(ctx, key, &payload); err != nil || payload.String() != strings.Repeat("x", 1<<16) {
		t.Fatalf("readback: %d bytes, %v", payload.Len(), err)
	}
	limit := errors.New("oversized")
	if err := client.Cat(ctx, key, rejectingWriter{limit}); !errors.Is(err, limit) {
		t.Fatalf("writer error was lost: %v", err)
	}
	writeFixture(t, filepath.Join(prefix, testID, "other"), "keep")
	writeFixture(t, filepath.Join(prefix, otherID, "nested", "manifest.json"), "ignore")
	writeFixture(t, filepath.Join(prefix, "unrelated", "manifest.json"), "ignore")
	writeFixture(t, filepath.Join(prefix, testID, "manifest.json", "nested"), "directory collision")
	alias := Client{Remote: "alias:arc [new]{x}+/second prefix"}
	objects, err := alias.Objects(ctx, testID)
	if err != nil {
		t.Fatal(err)
	}
	assertObjects(t, objects, []Object{{testID, -1, true}, {testID + "/manifest.json", -1, true}, {testID + "/other", 4, false}, {key, 1 << 16, false}})
	objects, err = client.Objects(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	assertObjects(t, objects, []Object{{testID, -1, true}, {testID + "/manifest.json", -1, true}, {key, 1 << 16, false}, {otherID, -1, true}})
	objects, err = client.Objects(ctx, testID)
	if err != nil {
		t.Fatal(err)
	}
	assertObjects(t, objects, []Object{{testID, -1, true}, {testID + "/manifest.json", -1, true}, {testID + "/other", 4, false}, {key, 1 << 16, false}})
	if err := client.DeleteFile(ctx, key); err != nil {
		t.Fatal(err)
	}
	if err := client.DeleteFile(ctx, key); !errors.Is(err, ErrFileMissing) {
		t.Fatalf("missing delete: %v", err)
	}
	if err := client.Cat(ctx, key, io.Discard); !errors.Is(err, ErrFileMissing) {
		t.Fatalf("missing cat: %v", err)
	}
	if content, err := os.ReadFile(filepath.Join(prefix, testID, "other")); err != nil || string(content) != "keep" {
		t.Fatalf("adjacent file: %q, %v", content, err)
	}
	if _, err := (Client{Remote: "not-configured:"}).Objects(ctx, ""); !errors.Is(err, ErrRemoteUnavailable) {
		t.Fatalf("unknown remote must be unavailable: %v", err)
	}
}

func TestObjectsAmbiguousPrefix(t *testing.T) {
	installCommand(t, `
case "$2" in
  cloud:)
    printf '%s\n' '[{"Path":"duplicate","IsDir":true},{"Path":"duplicate","IsDir":true},{"Path":"unique","IsDir":true}]' ;;
  cloud:unique)
    printf '%s\n' '[{"Path":"0123456789abcdef0123456789abcdef","IsDir":true},{"Path":"0123456789abcdef0123456789abcdef","IsDir":false}]' ;;
  *) exit 9 ;;
esac`)
	if _, err := (Client{Remote: "cloud:duplicate/nested"}).Objects(t.Context(), ""); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("duplicate ancestor: %v", err)
	}
	client := Client{Remote: "cloud:unique"}
	if _, err := client.Objects(t.Context(), testID); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("ID folder collides with object: %v", err)
	}
}

func TestObjectsPreservesCatalogDuplicates(t *testing.T) {
	installCommand(t, `
printf '%s\n' '[{"Path":"0123456789abcdef0123456789abcdef","Size":-1,"IsDir":true},{"Path":"0123456789abcdef0123456789abcdef","Size":-1,"IsDir":true},{"Path":"0123456789abcdef0123456789abcdef/manifest.json","Size":1},{"Path":"0123456789abcdef0123456789abcdef/manifest.json","Size":2}]'`)
	objects, err := (Client{Remote: "cloud:"}).Objects(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	want := []Object{{testID, -1, true}, {testID, -1, true}, {testID + "/manifest.json", 1, false}, {testID + "/manifest.json", 2, false}}
	if !slices.Equal(objects, want) {
		t.Fatalf("objects = %+v, want %+v", objects, want)
	}
}

func TestObjectsProvesBucketAccess(t *testing.T) {
	installCommand(t, `
case "$1/$2/$3" in
  backend/features/cloud:) printf '%s\n' '{"Features":{"BucketBased":true}}' ;;
  lsjson/cloud:/*) exit 9 ;;
  lsjson/cloud:bucket/*) printf '%s\n' '[]' ;;
  lsjson/cloud:nonexistent/*) exit 3 ;;
  *) exit 9 ;;
esac`)
	if objects, err := (Client{Remote: "cloud:bucket/new-prefix"}).Objects(t.Context(), testID); err != nil || len(objects) != 0 {
		t.Fatalf("accessible bucket with new prefix: %v, %v", objects, err)
	}
	if _, err := (Client{Remote: "cloud:nonexistent/prefix"}).Objects(t.Context(), ""); !errors.Is(err, ErrRemoteUnavailable) {
		t.Fatalf("missing bucket: %v", err)
	}
}

func TestObjectsDuplicateObjects(t *testing.T) {
	installCommand(t, `
case "$2" in
  cloud:)
    printf '%s\n' '[{"Path":"0123456789abcdef0123456789abcdef","IsDir":true}]' ;;
  cloud:0123456789abcdef0123456789abcdef)
    printf '%s\n' '[{"Path":"manifest.json","Size":1},{"Path":"manifest.json","Size":2}]' ;;
  *) exit 9 ;;
esac`)
	if _, err := (Client{Remote: "cloud:"}).Objects(t.Context(), testID); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("duplicate manifest: %v", err)
	}
}

func TestExitClassification(t *testing.T) {
	installCommand(t, `printf 'private backend credential\n' >&2; exit "$TEST_RCLONE_EXIT"`)
	client := Client{Remote: "cloud:"}
	key := testID + "/manifest.json"
	for _, tt := range []struct {
		status   string
		wantCat  error
		wantList error
	}{
		{"3", ErrRemoteUnavailable, ErrRemoteUnavailable},
		{"4", ErrFileMissing, ErrRemoteUnavailable},
		{"7", ErrTransferFailed, ErrRemoteUnavailable},
	} {
		t.Run(tt.status, func(t *testing.T) {
			t.Setenv("TEST_RCLONE_EXIT", tt.status)
			_, listErr := client.Objects(t.Context(), "")
			for _, result := range []struct{ got, want error }{
				{client.Cat(t.Context(), key, io.Discard), tt.wantCat},
				{listErr, tt.wantList},
			} {
				if !errors.Is(result.got, result.want) || strings.Contains(result.got.Error(), "credential") {
					t.Fatalf("classification: %v, want %v without raw stderr", result.got, result.want)
				}
			}
		})
	}
}

func TestCatDoesNotInferMissingWhenKeyIsVisible(t *testing.T) {
	installCommand(t, `
case "$1/$2" in
  cat/*) exit 3 ;;
  lsjson/cloud:) printf '%s\n' '[{"Path":"0123456789abcdef0123456789abcdef","IsDir":true}]' ;;
  lsjson/cloud:0123456789abcdef0123456789abcdef) printf '%s\n' '[{"Path":"manifest.json","Size":1}]' ;;
  *) exit 9 ;;
esac`)
	client := Client{Remote: "cloud:"}
	if err := client.Cat(t.Context(), testID+"/manifest.json", io.Discard); !errors.Is(err, ErrTransferFailed) {
		t.Fatalf("visible key after ambiguous rclone exit: %v", err)
	}
}

func TestCatStopsOnWriterErrorOrCancellation(t *testing.T) {
	installCommand(t, `printf 'data'; while :; do :; done`)
	client := Client{Remote: "cloud:"}
	key := testID + "/manifest.json"
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	limit := errors.New("oversized")
	if err := client.Cat(ctx, key, rejectingWriter{limit}); !errors.Is(err, limit) {
		t.Fatalf("writer rejection should terminate child: %v", err)
	}
	ctx, cancel = context.WithCancel(ctx)
	defer cancel()
	if err := client.Cat(ctx, key, cancelWriter{cancel}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation should terminate child: %v", err)
	}
}

func TestPutIgnoresMalformedStats(t *testing.T) {
	installCommand(t, `
printf '%s\n' '{"stats":{"bytes":"wrong"}}' '{"stats":{"bytes":17}}' >&2
printf '%070000d\n' 0 >&2
printf '%s\n' '{"other":"private credential"}' '{"stats":{"bytes":23}}' >&2`)
	var progress []int64
	client := Client{Remote: "cloud:"}
	if err := client.Put(t.Context(), filepath.Join(t.TempDir(), "file"), testID+"/manifest.json", func(n int64) { progress = append(progress, n) }); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(progress, []int64{17, 23}) {
		t.Fatalf("progress: %v", progress)
	}
}

func assertObjects(t *testing.T, got, want []Object) {
	t.Helper()
	for i := range got {
		if got[i].IsDir {
			got[i].Size = -1
		}
	}
	order := func(a, b Object) int { return strings.Compare(a.Path, b.Path) }
	slices.SortFunc(got, order)
	slices.SortFunc(want, order)
	if !slices.Equal(got, want) {
		t.Fatalf("objects = %+v, want %+v", got, want)
	}
}

func writeFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func installCommand(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "rclone")
	writeFixture(t, path, "#!/bin/sh\n"+script+"\n")
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

type rejectingWriter struct{ err error }

func (w rejectingWriter) Write([]byte) (int, error) { return 0, w.err }

type cancelWriter struct{ cancel context.CancelFunc }

func (w cancelWriter) Write(p []byte) (int, error) {
	w.cancel()
	return len(p), nil
}
