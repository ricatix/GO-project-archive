package rclone

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var (
	ErrDirMissing        = errors.New("remote_missing: direktori tidak ditemukan")
	ErrFileMissing       = errors.New("remote_missing: file tidak ditemukan")
	ErrRemoteUnavailable = errors.New("remote_unavailable: rclone atau remote tidak dapat diakses")
	ErrTransferFailed    = errors.New("transfer_failed: operasi rclone gagal")
	ErrAmbiguous         = errors.New("remote_ambiguous: path remote tidak unik atau bukan direktori")
)

type Client struct{ Remote string }

type Object struct {
	Path  string
	Size  int64
	IsDir bool
}

var (
	archiveID   = regexp.MustCompile(`^[0-9a-f]{32}$`)
	remoteName  = regexp.MustCompile(`^[\w\p{L}\p{N}.+@]+(?:[ -]+[\w\p{L}\p{N}.+@-]+)*$`)
	globEscaper = strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`, `]`, `\]`, `{`, `\{`, `}`, `\}`)
)

func objectName(name string) bool { return name == "snapshot.tar.zst" || name == "manifest.json" }

func (c Client) Objects(ctx context.Context, id string) ([]Object, error) {
	if id != "" && !archiveID.MatchString(id) {
		return nil, ErrTransferFailed
	}
	present, err := c.rootExists(ctx)
	if err != nil || !present {
		return nil, err
	}
	if id == "" {
		ids := "/" + strings.Repeat("[0-9a-f]", 32)
		files := ids + "/{manifest.json,snapshot.tar.zst}"
		// ListR can walk below max-depth before filtering. Retain duplicate rows for catalog warnings.
		objects, err := list(ctx, c.Remote, func(obj Object) bool {
			first, child, split := strings.Cut(obj.Path, "/")
			return archiveID.MatchString(first) && (!split || objectName(child))
		}, "--recursive", "--max-depth", "2", "--fast-list=false",
			"--filter", "+ "+ids, "--filter", "+ "+ids+"/",
			"--filter", "+ "+files, "--filter", "+ "+files+"/", "--filter", "- /**")
		if errors.Is(err, ErrDirMissing) {
			return nil, ErrRemoteUnavailable
		}
		return objects, err
	}
	// A direct lsjson of a Drive folder can silently resolve one of several same-named entries.
	parent, exists, err := findDir(ctx, c.Remote, id)
	if errors.Is(err, ErrDirMissing) {
		return nil, ErrRemoteUnavailable
	}
	if err != nil || !exists {
		return nil, err
	}
	children, err := list(ctx, remoteJoin(c.Remote, id), nil, "--max-depth", "1")
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(children))
	for i := range children {
		name := children[i].Path
		if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
			return nil, ErrRemoteUnavailable
		}
		if _, ok := seen[name]; ok {
			return nil, ErrAmbiguous
		}
		seen[name] = struct{}{}
		children[i].Path = id + "/" + name
	}
	return append(children, parent), nil
}

func (c Client) rootExists(ctx context.Context) (bool, error) {
	base, prefix, ok := splitRemote(c.Remote)
	if !ok {
		return false, ErrRemoteUnavailable
	}
	if prefix == "" {
		return true, nil
	}
	if strings.HasPrefix(prefix, "/") {
		return absoluteRootExists(ctx, c.Remote, base)
	}
	for i, part := range strings.Split(prefix, "/") {
		_, exists, err := findDir(ctx, base, part)
		// Bucket credentials may permit access to one bucket but not listing them all.
		if i == 0 && !exists && !errors.Is(err, ErrAmbiguous) && ctx.Err() == nil {
			bucketBackend, probeErr := isBucketBackend(ctx, base)
			if probeErr != nil {
				return false, probeErr
			}
			if bucketBackend {
				_, err = list(ctx, remoteJoin(base, part), func(Object) bool { return false }, "--max-depth", "1", "--filter", "- /**")
				if errors.Is(err, ErrDirMissing) {
					return false, ErrRemoteUnavailable
				}
				exists = err == nil
			}
		}
		if err != nil {
			if errors.Is(err, ErrDirMissing) {
				err = ErrRemoteUnavailable
			}
			return false, err
		}
		if !exists {
			return false, nil
		}
		base = remoteJoin(base, part)
	}
	return true, nil
}

func absoluteRootExists(ctx context.Context, remote, base string) (bool, error) {
	// Absolute paths are used by the named local fixture, not user configuration.
	for target := remote; ; {
		_, err := list(ctx, target, func(Object) bool { return false }, "--max-depth", "1", "--filter", "- /**")
		if !errors.Is(err, ErrDirMissing) {
			return target == remote && err == nil, err
		}
		if target == base+"/" {
			return false, ErrRemoteUnavailable
		}
		target = target[:max(len(base)+1, strings.LastIndexByte(target, '/'))]
	}
}

func splitRemote(remote string) (base, prefix string, ok bool) {
	name, prefix, ok := strings.Cut(remote, ":")
	if !ok || !remoteName.MatchString(name) || strings.ContainsAny(prefix, "\\\x00\r\n") {
		return "", "", false
	}
	if prefix != "" && prefix != "/" {
		for part := range strings.SplitSeq(strings.TrimPrefix(prefix, "/"), "/") {
			if part == "" || part == "." || part == ".." {
				return "", "", false
			}
		}
	}
	return name + ":", prefix, true
}

func remoteJoin(remote, key string) string {
	if strings.HasSuffix(remote, "/") || strings.HasSuffix(remote, ":") && strings.Count(remote, ":") == 1 {
		return remote + key
	}
	return remote + "/" + key
}

func findDir(ctx context.Context, parent, name string) (Object, bool, error) {
	literal := "/" + globEscaper.Replace(name)
	objects, err := list(ctx, parent, func(obj Object) bool { return obj.Path == name },
		"--max-depth", "1", "--filter", "+ "+literal, "--filter", "+ "+literal+"/", "--filter", "- /**")
	if err != nil || len(objects) == 0 {
		return Object{}, false, err
	}
	if len(objects) != 1 || !objects[0].IsDir {
		return Object{}, false, ErrAmbiguous
	}
	return objects[0], true, nil
}

func isBucketBackend(ctx context.Context, base string) (bool, error) {
	var info struct {
		Features struct{ BucketBased *bool }
	}
	err := readCommand(ctx, command(ctx, "backend", "features", base), 0, func(dec *json.Decoder) error {
		return dec.Decode(&info)
	})
	if err != nil {
		return false, err
	}
	if info.Features.BucketBased == nil {
		return false, ErrRemoteUnavailable
	}
	return *info.Features.BucketBased, nil
}

func list(ctx context.Context, target string, keep func(Object) bool, flags ...string) ([]Object, error) {
	args := append([]string{"lsjson", target, "--no-modtime", "--no-mimetype"}, flags...)
	var objects []Object
	err := readCommand(ctx, command(ctx, args...), 3, func(dec *json.Decoder) error {
		if token, err := dec.Token(); err != nil || token != json.Delim('[') {
			return ErrRemoteUnavailable
		}
		for dec.More() {
			var obj Object
			if err := dec.Decode(&obj); err != nil || obj.Path == "" {
				return ErrRemoteUnavailable
			}
			if keep == nil || keep(obj) {
				objects = append(objects, obj)
			}
		}
		_, err := dec.Token()
		return err
	})
	if err != nil {
		return nil, err
	}
	return objects, nil
}

func readCommand(ctx context.Context, cmd *exec.Cmd, missingStatus int, read func(*json.Decoder) error) error {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return ErrRemoteUnavailable
	}
	if err := cmd.Start(); err != nil {
		return status(ctx, err, ErrRemoteUnavailable, missingStatus)
	}
	dec := json.NewDecoder(stdout)
	decodeErr := read(dec)
	if decodeErr == nil {
		if _, err := dec.Token(); err != io.EOF {
			decodeErr = ErrRemoteUnavailable
		}
	}
	if decodeErr != nil {
		_, _ = io.Copy(io.Discard, stdout)
	}
	if err := status(ctx, cmd.Wait(), ErrRemoteUnavailable, missingStatus); err != nil {
		return err
	}
	if decodeErr != nil {
		return ErrRemoteUnavailable
	}
	return nil
}

func (c Client) Cat(ctx context.Context, key string, dst io.Writer) error {
	target, id, err := c.objectTarget(key)
	if err != nil {
		return err
	}
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	w := &transferWriter{dst: dst, cancel: cancel}
	cmd := command(streamCtx, "cat", target)
	cmd.Stdout = w
	runErr := cmd.Run()
	if err := ctx.Err(); err != nil {
		return err
	}
	if w.err != nil {
		return w.err
	}
	var exit *exec.ExitError
	if errors.As(runErr, &exit) && exit.ExitCode() == 3 {
		// cat tries the file as a directory when it is missing on some backends.
		objects, err := c.Objects(ctx, id)
		if err != nil {
			return err
		}
		for _, obj := range objects {
			if obj.Path == key {
				return ErrTransferFailed
			}
		}
		return ErrFileMissing
	}
	return status(ctx, runErr, ErrTransferFailed, 4)
}

func (c Client) Put(ctx context.Context, local, key string, progress func(int64)) error {
	target, _, err := c.objectTarget(key)
	if err != nil {
		return err
	}
	local, err = filepath.Abs(local)
	if err != nil {
		return ErrTransferFailed
	}
	args := []string{"copyto", "--immutable"}
	if progress != nil {
		args = append(args, "--use-json-log", "--stats", "500ms", "--stats-log-level", "NOTICE")
	}
	cmd := command(ctx, append(args, "--", local, target)...)
	if progress != nil {
		cmd.Stderr = &statsWriter{progress: progress}
	}
	return status(ctx, cmd.Run(), ErrTransferFailed, 0)
}

func (c Client) DeleteFile(ctx context.Context, key string) error {
	target, _, err := c.objectTarget(key)
	if err != nil {
		return err
	}
	return status(ctx, command(ctx, "deletefile", target).Run(), ErrTransferFailed, 4)
}

func (c Client) objectTarget(key string) (target, id string, err error) {
	if _, _, ok := splitRemote(c.Remote); !ok {
		return "", "", ErrRemoteUnavailable
	}
	id, name, _ := strings.Cut(key, "/")
	if !archiveID.MatchString(id) || !objectName(name) {
		return "", "", ErrTransferFailed
	}
	return remoteJoin(c.Remote, key), id, nil
}

func command(ctx context.Context, args ...string) *exec.Cmd {
	global := []string{"--contimeout", "15s", "--timeout", "1m", "--retries", "1", "--drive-skip-shortcuts", "--log-file", "", "--progress=false"}
	// Keep command/name ahead of the global flags; a copyto operand may require --.
	stop := len(args)
	for i, arg := range args {
		if arg == "--" {
			stop = i
			break
		}
	}
	argv := make([]string, 0, len(args)+len(global))
	argv = append(argv, args[:stop]...)
	argv = append(argv, global...)
	argv = append(argv, args[stop:]...)
	cmd := exec.CommandContext(ctx, "rclone", argv...)
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

func status(ctx context.Context, err, fallback error, missingStatus int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err == nil {
		return nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		if errors.Is(err, exec.ErrNotFound) {
			return ErrRemoteUnavailable
		}
		return fallback
	}
	code := exit.ExitCode()
	if code == missingStatus {
		if code == 3 {
			return ErrDirMissing
		}
		if code == 4 {
			return ErrFileMissing
		}
	}
	return fmt.Errorf("%w (exit %d)", fallback, code)
}

type transferWriter struct {
	dst    io.Writer
	cancel context.CancelFunc
	err    error
}

func (w *transferWriter) Write(p []byte) (int, error) {
	n, err := w.dst.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		w.err = err
		w.cancel()
	}
	return n, err
}
