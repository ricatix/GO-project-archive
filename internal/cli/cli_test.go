package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode"

	"project-archive/internal/archive"
)

func TestCLIContract(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	projects, source := filepath.Join(root, "projects"), filepath.Join(root, "projects", "contoh")
	work := filepath.Join(root, "work")
	if err := os.MkdirAll(filepath.Join(source, "node_modules"), 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(source, "file.txt"), "isi fixture")
	write(filepath.Join(source, "node_modules", "cache.txt"), "dibuat ulang")
	write(filepath.Join(root, "rclone.conf"), "[fixture]\ntype = local\n")
	t.Setenv("RCLONE_CONFIG", filepath.Join(root, "rclone.conf"))
	t.Chdir(root)
	config := func(name, workspace, remote string) string {
		t.Helper()
		b, err := json.Marshal(map[string]string{"projects_root": projects, "work_dir": workspace, "remote": remote})
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(root, name)
		write(p, string(b))
		return p
	}
	cfg := config("config.json", work, "fixture:remote")
	missingConfig := filepath.Join(root, "tidak-ada.json")

	run := func(ctx context.Context, interactive bool, input string, want int, args ...string) (string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		if got := Run(ctx, args, strings.NewReader(input), &out, &errOut, interactive); got != want {
			t.Fatalf("%q: exit = %d, ingin %d\nstdout: %q\nstderr: %q", args, got, want, &out, &errOut)
		}
		return out.String(), errOut.String()
	}
	ctx := context.Background()
	decode := func(stdout, stderr string, wantOK bool) (json.RawMessage, string) {
		t.Helper()
		var env struct {
			OK     *bool           `json:"ok"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		d := json.NewDecoder(strings.NewReader(stdout))
		if err := d.Decode(&env); err != nil {
			t.Fatalf("envelope %q: %v", stdout, err)
		}
		if d.Decode(new(any)) != io.EOF || stderr != "" || env.OK == nil || *env.OK != wantOK || len(env.Result) == 0 || len(env.Error) == 0 {
			t.Fatalf("envelope/stream tidak valid: %q / %q", stdout, stderr)
		}
		if wantOK {
			if string(env.Error) != "null" {
				t.Fatalf("error pada hasil sukses: %s", env.Error)
			}
			return env.Result, ""
		}
		var failure struct{ Code, Message string }
		if err := json.Unmarshal(env.Error, &failure); err != nil || failure.Code == "" || failure.Message == "" {
			t.Fatalf("error envelope tidak valid: %s", env.Error)
		}
		return env.Result, failure.Code
	}
	assertMissing := func(p string) {
		t.Helper()
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatalf("%q seharusnya belum dibuat: %v", p, err)
		}
	}
	assertContents := func(path, want string) {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil || string(b) != want {
			t.Fatalf("isi %q = %q, ingin %q: %v", path, b, want, err)
		}
	}
	checkFields := func(data json.RawMessage, expect map[string]any) {
		t.Helper()
		var fields map[string]any
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		for key, want := range expect {
			if got, ok := fields[key]; !ok || got != want {
				t.Errorf("field %s = %v, ingin %v: %s", key, got, want, data)
			}
		}
	}

	t.Run("usage dan konfigurasi", func(t *testing.T) {
		if out, stderr := run(ctx, false, "", 2); out != "" || !strings.Contains(stderr, "Penggunaan:") {
			t.Fatalf("usage: stdout=%q stderr=%q", out, stderr)
		}
		if out, stderr := run(ctx, false, "", 0, "--config", missingConfig, "help"); !strings.Contains(out, "import-legacy") || stderr != "" {
			t.Fatalf("help: stdout=%q stderr=%q", out, stderr)
		}
		for _, args := range [][]string{
			{"--bogus", "list"}, {"--json", "list"}, {"list", "extra"}, {"restore", "id", "--to"},
			{"archive", source, "--yes", "--keep-source"}, {"archive", source, "--resume", strings.Repeat("a", 32)},
			{"--yes", "plan", source}, {"--config", cfg, "list"}, {"import-legacy", "root", "--id", ""},
			{"restore", "id", "--to", "-unknown"}, {"plan", ""},
		} {
			out, stderr := run(ctx, false, "", 2, append(args, "--json", "--config="+missingConfig)...)
			if _, code := decode(out, stderr, false); code != "usage" {
				t.Errorf("%q: code = %q", args, code)
			}
		}
		out, stderr := run(ctx, false, "", 2, "list", "--config", missingConfig, "--json")
		if _, code := decode(out, stderr, false); code != "config" {
			t.Fatalf("kode config: %q", code)
		}
	})

	t.Run("plan tidak menulis", func(t *testing.T) {
		out, stderr := run(ctx, false, "", 0, "--json", "plan", "--config="+cfg, "--", filepath.Join("projects", "contoh"))
		data, _ := decode(out, stderr, true)
		checkFields(data, map[string]any{"source": source, "remote": "fixture:remote", "source_bytes": float64(23), "estimated_pack_bytes": float64(11)})
		if !bytes.Contains(data, []byte(`"excluded":["node_modules"]`)) {
			t.Fatalf("path yang dikecualikan tidak terlihat: %s", data)
		}
		var plan struct {
			PolicyVersion int `json:"policy_version"`
			Findings      []struct {
				Path          string `json:"path"`
				Decision      string `json:"decision"`
				ExcludedBytes int64  `json:"excluded_bytes"`
			} `json:"findings"`
		}
		if err := json.Unmarshal(data, &plan); err != nil || plan.PolicyVersion < 1 || len(plan.Findings) != 1 ||
			plan.Findings[0].Path != "node_modules" || plan.Findings[0].Decision != "exclude" || plan.Findings[0].ExcludedBytes != 12 {
			t.Fatalf("keputusan plan JSON: %s (%v)", data, err)
		}
		assertMissing(work)
		assertMissing(filepath.Join(root, "remote"))

		out, stderr = run(ctx, true, "yes\n", 2, "archive", source, "--json", "--config", cfg)
		failureData, code := decode(out, stderr, false)
		var result struct {
			Preview json.RawMessage `json:"preview"`
		}
		if err := json.Unmarshal(failureData, &result); err != nil || code != "confirmation_required" || !bytes.Equal(result.Preview, data) {
			t.Fatalf("archive --json tanpa --yes tidak menyertakan plan yang sama: %s / %s (%v)", code, failureData, err)
		}
		assertMissing(work)
		assertMissing(filepath.Join(root, "remote"))
		assertContents(filepath.Join(source, "file.txt"), "isi fixture")

		out, stderr = run(ctx, false, "", 1, "archive", projects, "--yes", "--json", "--config", cfg)
		data, code = decode(out, stderr, false)
		if code != "blocked" || !bytes.Contains(data, []byte(`"archive_status":"not_ready"`)) || !bytes.Contains(data, []byte(`"source_status":"kept"`)) {
			t.Fatalf("--yes melewati blocker sumber: %s / %s", code, data)
		}
		assertMissing(work)
		assertMissing(filepath.Join(root, "remote"))

		out, stderr = run(ctx, true, "y\n", 130, "archive", source, "--config", cfg)
		if !strings.Contains(stderr, "Ketik yes") || !strings.Contains(stderr, source) || !strings.Contains(stderr, "fixture:remote") || !strings.Contains(stderr, "node_modules") || !strings.Contains(out, "kept") {
			t.Fatalf("preview, prompt atau status sumber hilang: %q / %q", out, stderr)
		}
		planOut, _ := run(ctx, false, "", 0, "plan", source, "--config", cfg)
		if !strings.Contains(planOut, fmt.Sprintf("Kebijakan otomatis (v%d)", plan.PolicyVersion)) ||
			!strings.Contains(planOut, "Dikecualikan: node_modules") || !strings.Contains(planOut, "Total yang tidak masuk arsip (logis sebelum kompresi): 12 B") ||
			!strings.Contains(stderr, planOut) {
			t.Fatalf("keputusan plan dan preview arsip berbeda: %q / %q", planOut, stderr)
		}
		assertMissing(work)
	})

	t.Run("plan JSON dengan override dan literal", func(t *testing.T) {
		demo := filepath.Join(projects, "mixed")
		cache := filepath.Join(demo, "node_modules")
		if err := os.MkdirAll(cache, 0700); err != nil {
			t.Fatal(err)
		}
		write(filepath.Join(demo, "package.json"), "{}")
		write(filepath.Join(demo, "scratch.txt"), "literal")
		write(filepath.Join(cache, "manual.js"), "keep")
		write(filepath.Join(cache, "generated.js"), "exclude me")
		data, err := json.Marshal(archive.Config{
			ProjectsRoot: projects, WorkDir: work, Remote: "fixture:remote",
			Exclusions: []string{"scratch.txt"}, AlwaysKeep: []string{"node_modules/manual.js"},
		})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, "mixed.json")
		write(path, string(data))
		out, stderr := run(ctx, false, "", 0, "plan", demo, "--json", "--config", path)
		data, _ = decode(out, stderr, true)
		var result struct {
			Findings       []archive.Finding `json:"findings"`
			AlwaysKeep     []string          `json:"always_keep"`
			UserExclusions []string          `json:"user_exclusions"`
			Excluded       []string          `json:"excluded"`
		}
		if err := json.Unmarshal(data, &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Findings) != 1 || result.Findings[0].Decision != "partial" || result.Findings[0].Path != "node_modules" ||
			result.Findings[0].ExcludedBytes != 10 || result.Findings[0].ProtectedEntries != 2 ||
			!slices.Equal(result.AlwaysKeep, []string{"node_modules/manual.js"}) || !slices.Equal(result.UserExclusions, []string{"scratch.txt"}) ||
			!slices.Equal(result.Excluded, []string{"node_modules/generated.js", "scratch.txt"}) {
			t.Fatalf("override atau literal tidak tercermin di plan: %s", data)
		}
		assertMissing(work)
	})

	t.Run("kontrol terminal dan pembatalan", func(t *testing.T) {
		name := "proyek\x1b]8;;\x07\n\u009b\u202e"
		if err := os.Mkdir(filepath.Join(projects, name), 0700); err != nil {
			t.Fatal(err)
		}
		out, stderr := run(ctx, false, "", 0, "plan", filepath.Join(projects, name), "--config", cfg)
		for _, r := range out + stderr {
			if (unicode.IsControl(r) && r != '\n') || r == '\u202e' {
				t.Fatalf("kontrol terminal mentah di output: %q / %q", out, stderr)
			}
		}
		if strings.Contains(out, ";;\n") || !strings.Contains(out, "proyek") {
			t.Fatalf("path tidak diperlihatkan secara aman: %q", out)
		}
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		out, stderr = run(cancelled, false, "", 130, "--json", "plan", source, "--config", cfg)
		if _, code := decode(out, stderr, false); code != "cancelled" {
			t.Fatalf("kode pembatalan: %q", code)
		}
	})

	t.Run("round trip named local", func(t *testing.T) {
		if _, err := exec.LookPath("rclone"); err != nil {
			t.Skip("rclone tidak terpasang")
		}
		const file = "file.txt"
		out, stderr := run(ctx, false, "", 0, "--keep-source", "archive", source, "--config", cfg, "--json")
		data, _ := decode(out, stderr, true)
		checkFields(data, map[string]any{"archive_status": "ready", "source_status": "kept"})
		var archived struct{ ID string }
		if err := json.Unmarshal(data, &archived); err != nil || len(archived.ID) != 32 {
			t.Fatalf("ID hasil archive: %s (%v)", data, err)
		}
		assertContents(filepath.Join(source, file), "isi fixture")
		freshWork := filepath.Join(root, "fresh-work")
		fresh := config("fresh.json", freshWork, "fixture:remote")
		out, stderr = run(ctx, false, "", 0, "list", "--json", "--config", fresh)
		data, _ = decode(out, stderr, true)
		if !bytes.Contains(data, []byte(archived.ID)) || !bytes.Contains(data, []byte(`"warnings":[]`)) {
			t.Fatalf("katalog dari workspace baru: %s", data)
		}
		assertMissing(freshWork)
		dest := filepath.Join(root, "pulih")
		out, stderr = run(ctx, false, "", 0, "restore", "--to", dest, archived.ID, "--json", "--config", fresh)
		data, _ = decode(out, stderr, true)
		checkFields(data, map[string]any{"id": archived.ID, "destination": dest})
		assertContents(filepath.Join(dest, file), "isi fixture")
		assertMissing(filepath.Join(dest, "node_modules"))
		out, stderr = run(ctx, false, "", 1, "restore", archived.ID, "--to", dest, "--json", "--config", fresh)
		if _, code := decode(out, stderr, false); code != "destination_exists" {
			t.Fatalf("kode tujuan sudah ada: %q", code)
		}
		out, stderr = run(ctx, false, "", 2, "delete", archived.ID, "--json", "--config", fresh)
		data, code := decode(out, stderr, false)
		if code != "confirmation_required" {
			t.Fatalf("kode konfirmasi: %q", code)
		}
		checkFields(data, map[string]any{"id": archived.ID, "name": "contoh", "remote": "fixture:remote", "stage": "review"})
		_, stderr = run(ctx, true, "tidak\n", 130, "delete", archived.ID, "--config", fresh)
		if !strings.Contains(stderr, archived.ID) || !strings.Contains(stderr, "contoh") || !strings.Contains(stderr, "fixture:remote") {
			t.Fatalf("preview delete: %q", stderr)
		}
		out, stderr = run(ctx, true, "yes\n", 0, "delete", archived.ID, "--config", fresh)
		if !strings.Contains(out, archived.ID) || !strings.Contains(stderr, "Ketik yes") {
			t.Fatalf("delete terkonfirmasi: %q / %q", out, stderr)
		}
		out, stderr = run(ctx, false, "", 0, "list", "--json", "--config", fresh)
		data, _ = decode(out, stderr, true)
		if !bytes.Contains(data, []byte(`"archives":[]`)) {
			t.Fatalf("katalog setelah delete: %s", data)
		}
		out, stderr = run(ctx, false, "", 1, "--yes", "delete", archived.ID, "--json", "--config", fresh)
		if _, code := decode(out, stderr, false); code != "archive_not_found" {
			t.Fatalf("delete --yes melewati inspect: %q", code)
		}
		badRemote := config("unavailable.json", freshWork, "unconfigured-fixture:remote")
		out, stderr = run(ctx, false, "", 1, "list", "--json", "--config", badRemote)
		if _, code := decode(out, stderr, false); code != "remote_unavailable" {
			t.Fatalf("kode remote tak tersedia: %q", code)
		}
		out, stderr = run(ctx, false, "", 1, "list", "--config", badRemote)
		if out != "" || !strings.Contains(stderr, "remote tidak dapat diakses") {
			t.Fatalf("remote tidak tersedia terlihat seperti katalog kosong: %q / %q", out, stderr)
		}

		legacy := filepath.Join(root, "legacy")
		for _, dir := range []string{"items/lama", "manifests"} {
			if err := os.MkdirAll(filepath.Join(legacy, dir), 0700); err != nil {
				t.Fatal(err)
			}
		}
		legacyManifest := `{"id":"lama","source":"proyek-lama","archived_at":"2021-01-02T03:04:05Z","size_kb":1}`
		write(filepath.Join(legacy, "manifests", "lama.json"), legacyManifest)
		write(filepath.Join(legacy, "items", "lama", file), "arsip lama")
		out, stderr = run(ctx, false, "", 0, "import-legacy", "--id", "lama", legacy, "--json", "--config", fresh)
		data, _ = decode(out, stderr, true)
		if !bytes.Contains(data, []byte(`"status":"imported"`)) {
			t.Fatalf("hasil impor: %s", data)
		}
		assertContents(filepath.Join(legacy, "manifests", "lama.json"), legacyManifest)
		assertContents(filepath.Join(legacy, "items", "lama", file), "arsip lama")
	})
}
