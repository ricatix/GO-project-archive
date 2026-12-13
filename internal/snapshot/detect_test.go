package snapshot

import (
	"archive/tar"
	"path"
	"slices"
	"strings"
	"testing"
)

func TestDetectArtifactsByEcosystem(t *testing.T) {
	for _, tc := range []struct {
		name, entries, excluded, kept string
	}{
		{"legacy Node", "nested/node_modules/ nested/.next/cache/ node_modules@ .next/static/", "nested/node_modules nested/.next/cache", ""},
		{"Node project", "package.json node_modules/ lib/node_modules/ .next/cache/ .next/static/ dist/", "node_modules lib/node_modules .next/cache", "dist"},
		{"Next project", "web/next.config.ts web/.next/cache/ web/.next/standalone/", "web/.next/cache", ""},
		{"Python project", "pyproject.toml src/feature/__pycache__/ .pytest_cache/ custom-env/pyvenv.cfg .venv/pyvenv.cfg@", "src/feature/__pycache__ .pytest_cache custom-env", ".venv"},
		{"Python without evidence", "__pycache__/ .pytest_cache/ .venv/pyvenv.cfg/", "", "__pycache__ .pytest_cache .venv"},
		{"reserved metadata", "pyproject.toml .git/pyvenv.cfg .git/node_modules/ .next/pyvenv.cfg .next/cache/", ".next/cache", ""},
		{"Cargo cache", "crates/cli/Cargo.toml crates/cli/target/CACHEDIR.TAG crates/lib/Cargo.toml crates/lib/target/CACHEDIR.TAG@", "crates/cli/target", "crates/lib/target"},
		{"Gradle cache", "settings.gradle.kts .gradle/buildOutputCleanup/ .gradle/8.10/fileHashes/ .gradle/8.10/local/ .gradle/custom/fileHashes/ build/libs/", ".gradle/buildOutputCleanup .gradle/8.10/fileHashes", ".gradle build"},
		{"Gradle without cache structure", "build.gradle .gradle/private/", "", ".gradle"},
		{"Maven outputs", "pom.xml target/maven-status/ target/classes/ target/generated-sources/ target/publish/ target/release.jar", "target/maven-status target/classes target/generated-sources", "target"},
		{"Maven with fake marker", "pom.xml target/maven-status@ target/classes/", "", "target"},
		{".NET NuGet outputs", "app/App.csproj app/obj/project.assets.json app/obj/project.nuget.cache app/obj/App.csproj.nuget.g.props app/obj/Other.csproj.nuget.g.props app/obj/Release/publish/ app/bin/", "app/obj/project.assets.json app/obj/project.nuget.cache app/obj/App.csproj.nuget.g.props", "app/bin app/obj"},
		{".NET with weak evidence", "App.csproj obj/project.assets.json@ obj/App.csproj.nuget.g.props", "", "obj"},
		{"Dart tooling cache", "pubspec.yaml .dart_tool/package_config.json", ".dart_tool", ""},
		{"Dart with symlink marker", "pubspec.yaml@ .dart_tool/package_config.json", "", ".dart_tool"},
		{"Composer dependencies", "composer.json vendor/composer/installed.json modules/sandbox/vendor/", "vendor", "modules/sandbox/vendor"},
		{"Composer without installed manifest", "composer.json vendor/composer/installed.json/", "", "vendor"},
		{"Go vendor", "go.mod vendor/composer/installed.json", "", "vendor"},
		{"Go and Composer share vendor", "go.mod composer.json vendor/composer/installed.json", "", "vendor"},
		{"Unmarked paths", "vendor/ target/ obj/ dist/ build/", "", "vendor target obj dist build"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertArtifactPaths(t, detectArtifacts(artifactEntries(tc.entries)), tc.excluded, tc.kept)
		})
	}
}

func TestDetectArtifactsInMixedProjects(t *testing.T) {
	entries := artifactEntries(`
		package.json node_modules/pkg/Cargo.toml node_modules/pkg/target/CACHEDIR.TAG
		web/package.json web/node_modules/ web/.next/cache/
		api/pyproject.toml api/node_modules/ api/.next/cache/ api/src/__pycache__/
		api/src/samples/go.mod api/src/samples/__pycache__/ api/src/samples/vendor/
		mixed/Cargo.toml mixed/pom.xml mixed/target/CACHEDIR.TAG mixed/target/maven-status/ mixed/target/classes/ mixed/target/publish/
		.git/example/pubspec.yaml .git/example/.dart_tool/package_config.json
		dist/example/composer.json dist/example/vendor/composer/installed.json
	`)
	findings := detectArtifacts(entries)
	assertArtifactPaths(t, findings,
		"node_modules web/node_modules web/.next/cache api/node_modules api/.next/cache api/src/__pycache__ mixed/target/maven-status mixed/target/classes",
		"api/src/samples/__pycache__ api/src/samples/vendor mixed/target dist")
	for _, f := range findings {
		switch f.Path {
		case "web/.next/cache":
			if f.Subproject != "web" || f.Ecosystem != "next" || !strings.Contains(f.Evidence, "web/package.json") {
				t.Errorf("Next finding has wrong scope or evidence: %+v", f)
			}
		case "api/src/samples/vendor":
			if f.Subproject != "api/src/samples" || f.Ecosystem != "go" || !strings.Contains(f.Evidence, "api/src/samples/go.mod") {
				t.Errorf("Go finding has wrong scope or evidence: %+v", f)
			}
		}
	}
	slices.Reverse(entries)
	if got := detectArtifacts(entries); !slices.Equal(got, findings) {
		t.Fatalf("finding order depends on entry traversal: %v vs %v", got, findings)
	}
}

func assertArtifactPaths(t *testing.T, findings []Finding, exclude, keep string) {
	t.Helper()
	want := make(map[string]string)
	for _, p := range strings.Fields(exclude) {
		want[p] = "exclude"
	}
	for _, p := range strings.Fields(keep) {
		want[p] = "keep"
	}
	for _, f := range findings {
		if decision, ok := want[f.Path]; !ok || f.Decision != decision {
			t.Errorf("unexpected finding %s: %s (wanted %s)", f.Path, f.Decision, decision)
		}
		if f.RuleID == "" || f.Evidence == "" || f.Reason == "" {
			t.Errorf("finding does not explain the decision: %+v", f)
		}
		delete(want, f.Path)
	}
	if len(want) != 0 {
		t.Errorf("missing findings: %v", want)
	}
}

func artifactEntries(spec string) []Entry {
	entries := []Entry{{Path: ".", Kind: tar.TypeDir}}
	seen := map[string]bool{".": true}
	for _, p := range strings.Fields(spec) {
		kind := byte(tar.TypeReg)
		switch {
		case strings.HasSuffix(p, "/"):
			p, kind = strings.TrimSuffix(p, "/"), tar.TypeDir
		case strings.HasSuffix(p, "@"):
			p, kind = strings.TrimSuffix(p, "@"), tar.TypeSymlink
		}
		for parent := path.Dir(p); !seen[parent]; parent = path.Dir(parent) {
			entries = append(entries, Entry{Path: parent, Kind: tar.TypeDir})
			seen[parent] = true
		}
		entries = append(entries, Entry{Path: p, Kind: kind})
		seen[p] = true
	}
	return entries
}
