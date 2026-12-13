package archive

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPolicyRoundTrip(t *testing.T) {
	c := integrationConfig(t, false)
	c.AlwaysKeep = []string{"web/node_modules/patched/"}
	s := Service{Config: c}
	p := filepath.Join(c.ProjectsRoot, "mixed")
	files := map[string]string{"web/package.json": "{}", "web/node_modules/bulk.js": "skip", "web/node_modules/tracked.js": "local", "web/node_modules/patched/lib.js": "custom", "web/node_modules/.env.local": "fixture", "web/dist/published": "only copy", "api/.gitignore": ".env\n", "api/.env": "fixture", "cli/Cargo.toml": "[workspace]", "cli/target/CACHEDIR.TAG": "Signature: 8a477f597d28d172789f06886806bc55", "cli/target/debug/deps/lib.rlib": "skip", "other/target/report": "keep"}
	for n, b := range files {
		f := filepath.Join(p, n)
		if e := os.MkdirAll(filepath.Dir(f), 0700); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(f, []byte(b), 0600); e != nil {
			t.Fatal(e)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "-f", "web/node_modules/tracked.js"}} {
		cmd := exec.Command("git", append([]string{"-C", p}, args...)...)
		if e := cmd.Run(); e != nil {
			t.Fatal(e)
		}
	}
	ctx := t.Context()
	plan, e := s.Plan(ctx, p)
	if e != nil || len(plan.Blockers) != 0 {
		t.Fatal(plan.Blockers, e)
	}
	if len(plan.Findings) == 0 {
		t.Fatal("no detector findings")
	}
	r, e := s.Archive(ctx, plan, ArchiveOptions{KeepSource: true})
	if e != nil {
		t.Fatal(e)
	}
	info, e := s.Inspect(ctx, r.ID)
	if e != nil || info.Policy == nil || len(info.Policy.Applied) == 0 {
		t.Fatal(info.Policy, e)
	}
	dest := filepath.Join(filepath.Dir(c.ProjectsRoot), "restore")
	if _, e := s.Restore(ctx, r.ID, dest, nil); e != nil {
		t.Fatal(e)
	}
	for n, b := range files {
		original, e := os.ReadFile(filepath.Join(p, n))
		if e != nil || string(original) != b {
			t.Fatalf("source changed %s", n)
		}
		if originalStat, e := os.Stat(filepath.Join(p, n)); e != nil || originalStat.Mode().Perm() != 0600 {
			t.Fatalf("source mode changed %s", n)
		}
		restored, e := os.ReadFile(filepath.Join(dest, n))
		skip := n == "web/node_modules/bulk.js" || n == "cli/target/debug/deps/lib.rlib"
		if skip {
			if !os.IsNotExist(e) {
				t.Fatalf("%s not excluded", n)
			}
		} else if !strings.HasSuffix(n, "CACHEDIR.TAG") && (e != nil || string(restored) != b) {
			t.Fatalf("%s unexpectedly missing or changed: %v", n, e)
		}
	}
	if err := os.Remove(filepath.Join(p, "cli/target/CACHEDIR.TAG")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Archive(ctx, plan, ArchiveOptions{KeepSource: true}); ErrorCode(err) != "plan_changed" {
		t.Fatalf("did not require new review: %v", err)
	}
}
func TestConfigAlwaysKeep(t *testing.T) {
	base := configTemp(t)
	f := filepath.Join(base, "config.json")
	for _, v := range []string{`["/absolute"]`, `null`, `["x/*.go"]`, `["../x"]`} {
		writeConfigFixture(t, f, `{"always_keep":`+v+`}`)
		if _, e := LoadConfig(f); e == nil {
			t.Fatal("accepted", v)
		}
	}
	writeConfigFixture(t, f, `{"always_keep":["app/","app/"]}`)
	c, e := LoadConfig(f)
	if e != nil || len(c.AlwaysKeep) != 1 || c.AlwaysKeep[0] != "app/" {
		t.Fatal(c.AlwaysKeep, e)
	}
}
