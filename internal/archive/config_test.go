package archive

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"
)

func configTemp(t *testing.T) string {
	t.Helper()
	p, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func writeConfigFixture(t *testing.T, file, body string) {
	t.Helper()
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestConfigDefaultPathsAreReadOnly(t *testing.T) {
	base := configTemp(t)
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("TMPDIR", base)
	c, err := LoadConfig("")
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(base, "project-archive-"+strconv.Itoa(os.Geteuid()))
	if c.ProjectsRoot != filepath.Join(base, "Project") || c.WorkDir != work || c.Remote != "" || c.Exclusions == nil || len(c.Exclusions) != 0 {
		t.Fatalf("default tidak cocok: %+v", c)
	}
	if _, err := os.Lstat(work); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LoadConfig tidak boleh membuat workspace: %v", err)
	}
	if _, err := LoadConfig(filepath.Join(base, "missing.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("config eksplisit yang hilang harus ditolak: %v", err)
	}
}

func TestConfigCanonicalPathsAndExclusions(t *testing.T) {
	base := configTemp(t)
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", base)
	canonical := filepath.Join(base, "real")
	if err := os.Mkdir(canonical, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(canonical, filepath.Join(base, "alias")); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(base, "project-archive")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeConfigFixture(t, filepath.Join(dir, "config.json"), `{
		"projects_root":"~/alias/projects", "work_dir":"~/alias/new/work",
		"remote":"Drive arsip:", "exclusions":["z/", "a/b", "z/", "a/file name"]
	}`)
	c, err := LoadConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if c.ProjectsRoot != filepath.Join(canonical, "projects") || c.WorkDir != filepath.Join(canonical, "new", "work") || c.Remote != "Drive arsip:" || !reflect.DeepEqual(c.Exclusions, []string{"a/b", "a/file name", "z/"}) {
		t.Fatalf("config tidak dinormalisasi: %+v", c)
	}
	if _, err := os.Lstat(filepath.Join(canonical, "new")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LoadConfig mengubah parent workspace: %v", err)
	}
}

func TestConfigRejectsInvalidInputs(t *testing.T) {
	base := configTemp(t)
	t.Setenv("HOME", base)
	t.Setenv("TMPDIR", base)
	for name, body := range map[string]string{
		"unknown field":       `{"other":true}`,
		"duplicate field":     `{"remote":"drive:","remote":"s3:"}`,
		"trailing value":      `{} {}`,
		"null document":       `null`,
		"null value":          `{"work_dir":null}`,
		"relative projects":   `{"projects_root":"projects"}`,
		"relative workspace":  `{"work_dir":"work"}`,
		"unnamed remote":      `{"remote":"remote"}`,
		"inline backend":      `{"remote":":local:archives"}`,
		"inline parameters":   `{"remote":"drive,root_folder_id=other:archive"}`,
		"absolute local":      `{"remote":"/tmp/archive"}`,
		"absolute named path": `{"remote":"drive:/tmp/archive"}`,
		"remote parent":       `{"remote":"drive:bucket/../other"}`,
		"remote dot":          `{"remote":"drive:bucket/./other"}`,
		"remote option":       `{"remote":"--bad:path"}`,
		"remote control":      `{"remote":"drive:bad\u0000path"}`,
		"exclusion glob":      `{"exclusions":["*.tmp"]}`,
		"exclusion parent":    `{"exclusions":["src/../file"]}`,
		"exclusion empty":     `{"exclusions":[""]}`,
		"exclusion absolute":  `{"exclusions":["/src"]}`,
		"exclusion separator": `{"exclusions":["src//file"]}`,
		"exclusion null":      `{"exclusions":[null]}`,
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(configTemp(t), "config.json")
			writeConfigFixture(t, file, body)
			if c, err := LoadConfig(file); err == nil {
				t.Fatalf("config tak valid diterima: %+v", c)
			}
		})
	}
}

func TestConfigRejectsWorkspaceWithinSource(t *testing.T) {
	base := configTemp(t)
	projects := filepath.Join(base, "projects")
	if err := os.Mkdir(projects, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(projects, alias); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(base, "config.json")
	for _, work := range []string{projects, filepath.Join(projects, "src", "work"), filepath.Join(alias, "src", "work")} {
		body, err := json.Marshal(map[string]string{"projects_root": projects, "work_dir": work})
		if err != nil {
			t.Fatal(err)
		}
		writeConfigFixture(t, file, string(body))
		if _, err := LoadConfig(file); err == nil {
			t.Fatalf("workspace dalam projects root diterima: %q", work)
		}
	}
	c := Config{ProjectsRoot: filepath.Join(base, "other"), WorkDir: filepath.Join(projects, "src", "work")}
	if err := c.workspaceOutside(alias); err == nil {
		t.Fatal("workspace di dalam root legacy via alias diterima")
	}
	if _, err := os.Lstat(filepath.Join(projects, "src")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cek containment menulis ke sumber: %v", err)
	}
}

func TestConfigLockSerializesRemoteAliases(t *testing.T) {
	base := configTemp(t)
	c := Config{ProjectsRoot: filepath.Join(base, "projects"), WorkDir: filepath.Join(base, "new", "work"), Remote: "drive:archives"}
	unlock, err := c.lock()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(unlock)
	for _, p := range []string{filepath.Dir(c.WorkDir), c.WorkDir} {
		info, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		if !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("workspace tidak privat: %s %v", p, info.Mode())
		}
	}
	alias := c
	alias.Remote = "drive-alias:archives"
	if again, err := alias.lock(); !errors.Is(err, unix.EWOULDBLOCK) {
		if again != nil {
			again()
		}
		t.Fatalf("mutasi kedua tidak diblokir: %v", err)
	}
	unlock()
	again, err := alias.lock()
	if err != nil {
		t.Fatal(err)
	}
	again()
}

func TestConfigLockRejectsUnsafeWorkspace(t *testing.T) {
	for _, kind := range []string{"public", "read-only", "symlink", "dangling", "substituted parent", "file", "symlink lock", "hardlink lock", "fifo lock", "public lock"} {
		t.Run(kind, func(t *testing.T) {
			base := configTemp(t)
			target := filepath.Join(base, "target")
			if err := os.Mkdir(target, 0o700); err != nil {
				t.Fatal(err)
			}
			c := Config{ProjectsRoot: filepath.Join(base, "projects"), WorkDir: filepath.Join(base, "work")}
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			switch kind {
			case "public":
				must(os.Mkdir(c.WorkDir, 0o700))
				must(os.Chmod(c.WorkDir, 0o750))
			case "read-only":
				must(os.Mkdir(c.WorkDir, 0o700))
				must(os.Chmod(c.WorkDir, 0o500))
				t.Cleanup(func() { must(os.Chmod(c.WorkDir, 0o700)) })
			case "file":
				must(os.WriteFile(c.WorkDir, nil, 0o600))
			case "symlink":
				must(os.Symlink(target, c.WorkDir))
			case "dangling":
				must(os.Symlink(filepath.Join(base, "missing"), c.WorkDir))
			case "substituted parent":
				parent := filepath.Join(base, "parent")
				must(os.Symlink(target, parent))
				c.WorkDir = filepath.Join(parent, "work")
			default:
				must(os.Mkdir(c.WorkDir, 0o700))
				lock := filepath.Join(c.WorkDir, "mutation.lock")
				if kind == "fifo lock" {
					must(unix.Mkfifo(lock, 0o600))
					break
				}
				original := filepath.Join(target, "sentinel")
				must(os.WriteFile(original, []byte("jangan ubah"), 0o600))
				switch kind {
				case "symlink lock":
					must(os.Symlink(original, lock))
				case "hardlink lock":
					must(os.Link(original, lock))
				case "public lock":
					must(os.WriteFile(lock, nil, 0o600))
					must(os.Chmod(lock, 0o644))
				}
			}
			if release, err := c.lock(); err == nil {
				release()
				t.Fatalf("lock menerima %s", kind)
			}
			if _, err := os.Lstat(filepath.Join(target, "mutation.lock")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("lock menulis menembus symlink: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(target, "work")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("workspace dibuat menembus symlink: %v", err)
			}
		})
	}
}
