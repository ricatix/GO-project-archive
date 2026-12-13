package archive

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"project-archive/internal/fsops"
)

type Config struct {
	ProjectsRoot string   `json:"projects_root"`
	Remote       string   `json:"remote"`
	WorkDir      string   `json:"work_dir"`
	Exclusions   []string `json:"exclusions"`
	AlwaysKeep   []string `json:"always_keep"`
}

func LoadConfig(path string) (Config, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Config{}, fmt.Errorf("direktori home tidak tersedia: %w", err)
	}
	c := Config{
		ProjectsRoot: filepath.Join(home, "Project"),
		WorkDir:      filepath.Join(os.TempDir(), fmt.Sprintf("project-archive-%d", os.Geteuid())),
		Exclusions:   []string{},
	}
	explicit := path != ""
	if explicit {
		path = expandConfigHome(path, home)
	} else {
		base := os.Getenv("XDG_CONFIG_HOME")
		if !filepath.IsAbs(base) {
			base = filepath.Join(home, ".config")
		}
		path = filepath.Join(base, "project-archive", "config.json")
	}
	if err := readConfig(path, &c); err != nil {
		if explicit || !errors.Is(err, os.ErrNotExist) {
			return Config{}, err
		}
	}

	c.ProjectsRoot, err = canonicalConfigDir(expandConfigHome(c.ProjectsRoot, home))
	if err != nil {
		return Config{}, fmt.Errorf("projects_root: %w", err)
	}
	work := expandConfigHome(c.WorkDir, home)
	if !filepath.IsAbs(work) {
		return Config{}, errors.New("work_dir harus berupa path absolut atau diawali ~/")
	}
	work = filepath.Clean(work)
	parent, err := canonicalConfigDir(filepath.Dir(work))
	if err != nil {
		return Config{}, fmt.Errorf("work_dir: %w", err)
	}
	c.WorkDir = filepath.Join(parent, filepath.Base(work))
	if err := c.workspaceOutside(c.ProjectsRoot); err != nil {
		return Config{}, err
	}
	var st unix.Stat_t
	switch err := unix.Lstat(c.WorkDir, &st); {
	case err == nil:
		if err := checkWorkDir(&st); err != nil {
			return Config{}, err
		}
	case !errors.Is(err, unix.ENOENT):
		return Config{}, fmt.Errorf("work_dir: %w", err)
	}

	c.Remote, err = normalizeConfigRemote(c.Remote)
	if err != nil {
		return Config{}, err
	}
	for _, field := range []struct {
		name  string
		rules *[]string
	}{{"exclusions", &c.Exclusions}, {"always_keep", &c.AlwaysKeep}} {
		for i, rule := range *field.rules {
			if !validConfigRel(strings.TrimSuffix(rule, "/")) || strings.ContainsAny(rule, "*?[]") {
				return Config{}, fmt.Errorf("%s[%d]: gunakan path relatif literal, bukan glob", field.name, i)
			}
		}
		slices.Sort(*field.rules)
		*field.rules = slices.Compact(*field.rules)
	}
	return c, nil
}

func readConfig(path string, c *Config) error {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("membuka config: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("memeriksa config: %w", err)
	}
	if !info.Mode().IsRegular() {
		return errors.New("config harus berupa file reguler")
	}
	return decodeConfig(f, c)
}

func decodeConfig(r io.Reader, c *Config) error {
	d := json.NewDecoder(r)
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return errors.New("config harus berupa satu objek JSON")
	}
	seen := make(map[string]bool, 4)
	for d.More() {
		token, err := d.Token()
		if err != nil {
			return errors.New("field config JSON tidak valid")
		}
		key := token.(string) // Decoder yields only string keys inside a JSON object.
		if seen[key] {
			return errors.New("field config JSON duplikat")
		}
		seen[key] = true

		var dest *string
		switch key {
		case "projects_root":
			dest = &c.ProjectsRoot
		case "remote":
			dest = &c.Remote
		case "work_dir":
			dest = &c.WorkDir
		case "exclusions", "always_keep":
			var rules []*string
			if err := d.Decode(&rules); err != nil || rules == nil {
				return fmt.Errorf("%s harus berupa array string", key)
			}
			paths := make([]string, len(rules))
			for i, rule := range rules {
				if rule == nil {
					return fmt.Errorf("%s[%d] harus berupa string", key, i)
				}
				paths[i] = *rule
			}
			if key == "exclusions" {
				c.Exclusions = paths
			} else {
				c.AlwaysKeep = paths
			}
			continue
		default:
			return errors.New("field config tidak dikenal; gunakan projects_root, remote, work_dir, exclusions, atau always_keep")
		}
		var value *string
		if err := d.Decode(&value); err != nil || value == nil {
			return fmt.Errorf("%s harus berupa string", key)
		}
		*dest = *value
	}
	end, err := d.Token()
	if err != nil || end != json.Delim('}') {
		return errors.New("objek config JSON tidak lengkap")
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return errors.New("config hanya boleh memuat satu objek JSON")
	}
	return nil
}

func expandConfigHome(path, home string) string {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		return filepath.Join(home, rest)
	}
	return path
}

// A not-yet-created suffix keeps its spelling after resolving existing ancestors.
func canonicalConfigDir(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("gunakan path absolut atau path yang diawali ~/")
	}
	path = filepath.Clean(path)
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		info, err := os.Stat(resolved)
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", fmt.Errorf("bukan direktori: %s", resolved)
		}
		return resolved, nil
	}
	if !errors.Is(err, os.ErrNotExist) || path == filepath.Dir(path) {
		return "", err
	}
	if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
		return "", err
	}
	parent, err := canonicalConfigDir(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(path)), nil
}

var namedConfigRemote = regexp.MustCompile(`^[\w\p{L}\p{N}.+@]+(?:[ -]+[\w\p{L}\p{N}.+@-]+)*$`)

func normalizeConfigRemote(remote string) (string, error) {
	if remote == "" {
		return "", nil
	}
	name, prefix, ok := strings.Cut(remote, ":")
	if !ok || !namedConfigRemote.MatchString(name) || (prefix != "" && !validConfigRel(strings.TrimSuffix(prefix, "/"))) {
		return "", errors.New("remote harus berupa nama rclone dengan path relatif, misalnya drive:arsip")
	}
	return name + ":" + strings.TrimSuffix(prefix, "/"), nil
}

func validConfigRel(path string) bool {
	if !utf8.ValidString(path) || strings.ContainsRune(path, '\\') || strings.IndexFunc(path, unicode.IsControl) >= 0 {
		return false
	}
	for part := range strings.SplitSeq(path, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func (c Config) workspaceOutside(root string) error {
	if !filepath.IsAbs(c.WorkDir) || filepath.Clean(c.WorkDir) != c.WorkDir {
		return errors.New("work_dir harus berupa path absolut yang sudah dikanonisasi")
	}
	canonical, err := canonicalConfigDir(root)
	if err != nil {
		return fmt.Errorf("memeriksa batas work_dir: %w", err)
	}
	rootInfo, err := os.Stat(canonical)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("memeriksa batas work_dir: %w", err)
	}
	for dir := c.WorkDir; ; dir = filepath.Dir(dir) {
		if dir == canonical {
			return errors.New("work_dir tidak boleh berada di dalam sumber atau projects_root")
		}
		if rootInfo != nil {
			// Identity also catches aliases on case-insensitive filesystems.
			info, err := os.Stat(dir)
			if err == nil && os.SameFile(rootInfo, info) {
				return errors.New("work_dir tidak boleh berada di dalam sumber atau projects_root")
			}
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("memeriksa batas work_dir: %w", err)
			}
		}
		if filepath.Dir(dir) == dir {
			return nil
		}
	}
}

func checkWorkDir(st *unix.Stat_t) error {
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Uid != uint32(os.Geteuid()) || st.Mode&0o7777 != 0o700 {
		return errors.New("work_dir harus berupa direktori privat milik pengguna, bukan symlink (mode 0700)")
	}
	return nil
}

func openWorkDir(path string) (*os.File, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return nil, errors.New("work_dir harus berupa path absolut yang sudah dikanonisasi")
	}
	dir, err := fsops.OpenDir("/")
	if err != nil {
		return nil, err
	}
	for name := range strings.SplitSeq(path[1:], "/") {
		var st unix.Stat_t
		if err := unix.Fstat(int(dir.Fd()), &st); err != nil {
			dir.Close()
			return nil, err
		}
		// A sticky shared temp directory is safe if the traversed child is trusted.
		if (st.Uid != 0 && st.Uid != uint32(os.Geteuid())) || (st.Mode&0o022 != 0 && st.Mode&unix.S_ISVTX == 0) {
			dir.Close()
			return nil, errors.New("parent work_dir tidak aman: gunakan direktori milik pengguna atau root yang tidak dapat ditulis pihak lain")
		}

		child, err := fsops.OpenDirAt(int(dir.Fd()), name)
		if errors.Is(err, unix.ENOENT) {
			err = unix.Mkdirat(int(dir.Fd()), name, 0o700)
			if err == nil || errors.Is(err, unix.EEXIST) {
				child, err = fsops.OpenDirAt(int(dir.Fd()), name)
			}
		}
		dir.Close()
		if err != nil {
			return nil, err
		}
		dir = child
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &st); err != nil {
		dir.Close()
		return nil, err
	}
	if err := checkWorkDir(&st); err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

func (c Config) lock() (func(), error) {
	if c.ProjectsRoot != "" {
		if err := c.workspaceOutside(c.ProjectsRoot); err != nil {
			return nil, err
		}
	}
	dir, err := openWorkDir(c.WorkDir)
	if err != nil {
		return nil, fmt.Errorf("membuka work_dir: %w", err)
	}
	defer dir.Close()

	fd, err := unix.Openat(int(dir.Fd()), "mutation.lock", unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("membuka lock workspace: %w", err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("memeriksa lock workspace: %w", err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Uid != uint32(os.Geteuid()) || st.Mode&0o7077 != 0 || st.Nlink != 1 {
		unix.Close(fd)
		return nil, errors.New("lock workspace harus berupa file reguler privat milik pengguna tanpa hardlink")
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("mengunci workspace untuk mutasi: %w", err)
	}
	if err := pendingRecovery(c.WorkDir); err != nil {
		unix.Close(fd)
		return nil, err
	}
	// Keep the inode in place; unlinking it would let another process lock a different inode.
	return sync.OnceFunc(func() { unix.Close(fd) }), nil
}
