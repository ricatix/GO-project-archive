package fsops

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

func renameExclusive(oldFD int, oldName string, newFD int, newName string) error {
	return unix.Renameat2(oldFD, oldName, newFD, newName, unix.RENAME_NOREPLACE)
}

func mountsUnder(abs string) (bool, error) {
	dir, err := OpenDir(abs)
	if err != nil {
		return false, err
	}
	defer dir.Close()
	// Use the kernel's spelling, including on case-insensitive filesystems.
	resolved, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", dir.Fd()))
	if err != nil {
		return false, err
	}
	if !cleanAbsolute(resolved) {
		return false, fmt.Errorf("invalid directory path from procfs")
	}
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return false, err
	}
	defer f.Close()
	return mountInfoUnder(f, resolved)
}

func mountInfoUnder(r io.Reader, abs string) (bool, error) {
	// Bind mounts can share the parent's device number, so use the mount point field.
	s := bufio.NewScanner(r)
	s.Buffer(nil, 1<<20)
	line := 0
	for s.Scan() {
		line++
		fields, after, ok := strings.Cut(s.Text(), " - ")
		if !ok || strings.Count(after, " ") < 2 {
			return false, fmt.Errorf("invalid mountinfo record at line %d", line)
		}
		for range 4 {
			var field string
			field, fields, ok = strings.Cut(fields, " ")
			if !ok || field == "" {
				return false, fmt.Errorf("invalid mountinfo record at line %d", line)
			}
		}
		field, _, ok := strings.Cut(fields, " ")
		mount, valid := decodeMountPoint(field)
		if !ok || !valid || !cleanAbsolute(mount) {
			return false, fmt.Errorf("invalid mount point at mountinfo line %d", line)
		}
		if withinMountPath(abs, mount) {
			return true, nil
		}
	}
	if err := s.Err(); err != nil {
		return false, fmt.Errorf("read mountinfo: %w", err)
	}
	if line == 0 {
		return false, fmt.Errorf("empty mountinfo")
	}
	return false, nil
}

func decodeMountPoint(field string) (string, bool) {
	if !strings.ContainsRune(field, '\\') {
		return field, true
	}
	var dst strings.Builder
	dst.Grow(len(field))
	for {
		prefix, rest, escaped := strings.Cut(field, "\\")
		dst.WriteString(prefix)
		if !escaped {
			return dst.String(), true
		}
		if len(rest) < 3 {
			return "", false
		}
		switch rest[:3] {
		case "040":
			dst.WriteByte(' ')
		case "011":
			dst.WriteByte('\t')
		case "012":
			dst.WriteByte('\n')
		case "134":
			dst.WriteByte('\\')
		default:
			return "", false
		}
		field = rest[3:]
	}
}
