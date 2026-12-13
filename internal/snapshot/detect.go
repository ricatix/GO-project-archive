package snapshot

import (
	"archive/tar"
	"cmp"
	"path"
	"slices"
	"strings"
)

const PolicyVersion = 3

type Finding struct {
	Subproject       string `json:"subproject"`
	Ecosystem        string `json:"ecosystem"`
	Path             string `json:"path"`
	RuleID           string `json:"rule_id"`
	Evidence         string `json:"evidence"`
	Reason           string `json:"reason"`
	Decision         string `json:"decision"`
	ExcludedBytes    int64  `json:"excluded_bytes"`
	ProtectedEntries int    `json:"protected_entries"`
}

type artifactEcosystem uint8

const (
	unknownEcosystem artifactEcosystem = iota
	nodeEcosystem
	nextEcosystem
	pythonEcosystem
	cargoEcosystem
	gradleEcosystem
	mavenEcosystem
	dotnetEcosystem
	dartEcosystem
	composerEcosystem
	goEcosystem
	ecosystemCount
)

var ecosystemNames = [...]string{
	"unknown", "node", "next", "python", "cargo", "gradle", "maven", "dotnet", "dart", "composer", "go",
}

type artifactProject [ecosystemCount]string

type artifactDetector struct {
	projects map[string]*artifactProject
	evidence map[string]byte
	findings []Finding
}

func detectArtifacts(entries []Entry) []Finding {
	d := artifactDetector{
		projects: make(map[string]*artifactProject),
		evidence: make(map[string]byte),
	}
	type marker struct {
		path string
		kind artifactEcosystem
	}
	var markers []marker
	for i := range entries {
		e := &entries[i]
		base := path.Base(e.Path)
		if e.Kind == tar.TypeDir && base == "maven-status" {
			d.evidence[e.Path] = tar.TypeDir
		}
		if e.Kind != tar.TypeReg {
			continue
		}
		switch base {
		case "pyvenv.cfg", "CACHEDIR.TAG", "project.assets.json", "package_config.json", "installed.json":
			d.evidence[e.Path] = tar.TypeReg
		default:
			if kind := projectMarker(base); kind != unknownEcosystem {
				markers = append(markers, marker{e.Path, kind})
			}
		}
	}
	for _, m := range markers {
		parent := path.Dir(m.path)
		if d.inArtifact(parent) {
			continue
		}
		p := d.projects[parent]
		if p == nil {
			p = &artifactProject{}
			d.projects[parent] = p
		}
		if p[m.kind] == "" || m.path < p[m.kind] {
			p[m.kind] = m.path
		}
		if m.kind == dotnetEcosystem {
			d.evidence[m.path] = tar.TypeReg
		}
	}
	for i := range entries {
		e := &entries[i]
		switch e.Kind {
		case tar.TypeDir:
			if e.Path != "." {
				d.directory(e.Path)
			}
		case tar.TypeReg:
			if parent := path.Dir(e.Path); path.Base(parent) == "obj" {
				d.nuget(parent, e.Path)
			}
		}
	}
	slices.SortFunc(d.findings, func(a, b Finding) int {
		return cmp.Or(cmp.Compare(a.Subproject, b.Subproject), cmp.Compare(a.Ecosystem, b.Ecosystem), cmp.Compare(a.Path, b.Path), cmp.Compare(a.RuleID, b.RuleID))
	})
	return d.findings
}

func projectMarker(base string) artifactEcosystem {
	switch base {
	case "package.json":
		return nodeEcosystem
	case "next.config.js", "next.config.cjs", "next.config.mjs", "next.config.ts":
		return nextEcosystem
	case "pyproject.toml", "setup.py", "setup.cfg", "requirements.txt", "Pipfile":
		return pythonEcosystem
	case "Cargo.toml":
		return cargoEcosystem
	case "settings.gradle", "settings.gradle.kts", "build.gradle", "build.gradle.kts":
		return gradleEcosystem
	case "pom.xml":
		return mavenEcosystem
	case "pubspec.yaml":
		return dartEcosystem
	case "composer.json":
		return composerEcosystem
	case "go.mod":
		return goEcosystem
	}
	switch path.Ext(base) {
	case ".csproj", ".fsproj", ".vbproj":
		return dotnetEcosystem
	}
	return unknownEcosystem
}

func (d *artifactDetector) inArtifact(p string) bool {
	for p != "." {
		switch path.Base(p) {
		case ".git", "node_modules", ".next", "__pycache__", ".pytest_cache", ".venv", "venv", "target", ".gradle", "build", "bin", "obj", ".dart_tool", "vendor", "dist":
			return true
		}
		if d.has(p, "pyvenv.cfg", tar.TypeReg) {
			return true
		}
		p = path.Dir(p)
	}
	return false
}

func (d *artifactDetector) has(parent, name string, kind byte) bool {
	return d.evidence[joinSnapshotPath(parent, name)] == kind
}

func (d *artifactDetector) scope(p string) (string, *artifactProject) {
	for {
		if project := d.projects[p]; project != nil {
			return p, project
		}
		if p == "." {
			return p, nil
		}
		p = path.Dir(p)
	}
}

func (d *artifactDetector) directory(p string) {
	base, parent := path.Base(p), path.Dir(p)
	switch base {
	case ".plugin_symlinks":
		flutter := path.Dir(parent)
		platform := path.Dir(flutter)
		owner := path.Dir(platform)
		if path.Base(parent) == "ephemeral" && path.Base(flutter) == "flutter" && (path.Base(platform) == "linux" || path.Base(platform) == "windows") && !d.inArtifact(owner) {
			if m := d.projects[owner]; m != nil && m[dartEcosystem] != "" {
				d.add(owner, p, dartEcosystem, "flutter.plugin-cache", m[dartEcosystem], "Symlink plugin dihasilkan ulang oleh Flutter.", "exclude")
			}
		}
		return
	case ".git", ".next":
		return
	case "cache":
		if path.Base(parent) != ".next" {
			return
		}
		owner := path.Dir(parent)
		if !d.inArtifact(owner) {
			d.nodeCache(owner, p, nextEcosystem, "next.cache")
		}
		return
	case "maven-status", "classes", "test-classes", "generated-sources", "generated-test-sources":
		if path.Base(parent) == "target" {
			d.mavenOutput(parent, p)
			return
		}
	case "buildOutputCleanup", "configuration-cache", "vcs-1", "checksums", "dependencies-accessors", "executionHistory", "fileChanges", "fileHashes", "vcsMetadata":
		if d.gradleOutput(parent, p) {
			return
		}
	}
	switch base {
	case "node_modules", "__pycache__", ".pytest_cache", "target", ".gradle", "obj", "bin", ".dart_tool", "vendor", "dist", "build", ".venv", "venv":
	default:
		if !d.has(p, "pyvenv.cfg", tar.TypeReg) {
			return
		}
	}
	if d.inArtifact(parent) {
		return
	}
	switch base {
	case "node_modules":
		d.nodeCache(parent, p, nodeEcosystem, "node.dependencies")
	case "__pycache__", ".pytest_cache":
		project, markers := d.scope(parent)
		if markers != nil && markers[pythonEcosystem] != "" {
			d.add(project, p, pythonEcosystem, "python.cache", markers[pythonEcosystem], "Cache Python pada subproyek yang ditandai.", "exclude")
		} else {
			d.add(project, p, pythonEcosystem, "python.cache.unmarked", p, "Tidak ditemukan penanda proyek Python dalam cakupan ini.", "keep")
		}
	case "target":
		d.target(parent, p)
	case ".gradle":
		d.review(parent, p, gradleEcosystem, "gradle.local.review", "Hanya bagian yang dikenali sebagai cache Gradle yang dapat dikecualikan.")
	case "obj":
		d.review(parent, p, dotnetEcosystem, "dotnet.obj.review", "Hanya file NuGet yang dikenali yang dapat dikecualikan; isi obj lainnya tetap disimpan.")
	case "bin":
		if markers := d.projects[parent]; markers != nil && markers[dotnetEcosystem] != "" {
			d.review(parent, p, dotnetEcosystem, "dotnet.bin.review", "Keluaran build atau publikasi dapat berisi data unik.")
		}
	case ".dart_tool":
		d.projectCache(parent, p, dartEcosystem, "dart.tooling", "package_config.json", "Konfigurasi paket Dart dihasilkan oleh pub.")
	case "vendor":
		if project, markers := d.scope(parent); markers != nil && markers[goEcosystem] != "" {
			d.add(project, p, goEcosystem, "go.vendor.keep", markers[goEcosystem], "Vendor Go dapat memuat dependensi privat atau patch lokal.", "keep")
		} else {
			d.projectCache(parent, p, composerEcosystem, "composer.vendor", "composer/installed.json", "Composer mencatat paket terpasang di direktori ini.")
		}
	case "dist", "build":
		d.review(parent, p, unknownEcosystem, "output.review", "Direktori ini dapat memuat hasil publikasi atau berkas yang tidak dapat dibuat ulang.")
	default:
		project, markers := d.scope(parent)
		cfg := joinSnapshotPath(p, "pyvenv.cfg")
		if d.evidence[cfg] == tar.TypeReg {
			if markers == nil || markers[pythonEcosystem] == "" {
				project = parent
			}
			d.add(project, p, pythonEcosystem, "python.venv", cfg, "pyvenv.cfg menandai virtualenv Python.", "exclude")
		} else {
			d.add(project, p, pythonEcosystem, "python.venv.unmarked", p, "Tidak ada penanda pyvenv.cfg reguler.", "keep")
		}
	}
}

func (d *artifactDetector) nodeCache(owner, p string, kind artifactEcosystem, id string) {
	if local := d.projects[owner]; local != nil {
		marker := local[kind]
		if marker == "" {
			if kind == nodeEcosystem {
				marker = local[nextEcosystem]
			} else {
				marker = local[nodeEcosystem]
			}
		}
		if marker != "" {
			d.add(owner, p, kind, id, marker, "Direktori dependensi atau cache pada subproyek Node/Next.", "exclude")
			return
		}
	}
	d.add(owner, p, kind, id+".legacy", p, "Pola path khusus Node/Next dikenali meskipun tidak ada manifest di direktori ini.", "exclude")
}

func (d *artifactDetector) target(owner, p string) {
	if markers := d.projects[owner]; markers != nil {
		if markers[cargoEcosystem] != "" && markers[mavenEcosystem] == "" && d.has(p, "CACHEDIR.TAG", tar.TypeReg) {
			d.add(owner, p, cargoEcosystem, "cargo.target", markers[cargoEcosystem]+" + "+joinSnapshotPath(p, "CACHEDIR.TAG"), "Cargo menandai target ini sebagai cache.", "exclude")
			return
		}
		if markers[mavenEcosystem] != "" {
			d.review(owner, p, mavenEcosystem, "maven.target.review", "JAR, hasil publikasi, dan isi target lain yang tidak dikenali tetap disimpan.")
			return
		}
		if markers[cargoEcosystem] != "" {
			d.review(owner, p, cargoEcosystem, "cargo.target.unmarked", "target tidak memiliki CACHEDIR.TAG reguler.")
			return
		}
	}
	d.review(owner, p, unknownEcosystem, "target.unmarked", "Nama target saja tidak membuktikan bahwa isinya dapat dibuat ulang.")
}

func (d *artifactDetector) mavenOutput(target, p string) {
	owner := path.Dir(target)
	markers := d.projects[owner]
	if markers != nil && markers[mavenEcosystem] != "" && d.has(target, "maven-status", tar.TypeDir) {
		d.add(owner, p, mavenEcosystem, "maven.generated", markers[mavenEcosystem]+" + "+joinSnapshotPath(target, "maven-status"), "Keluaran kompilasi yang dikenali dalam target Maven.", "exclude")
	}
}

func (d *artifactDetector) gradleOutput(parent, p string) bool {
	cache := parent
	switch path.Base(p) {
	case "buildOutputCleanup", "configuration-cache", "vcs-1":
	default:
		if !gradleVersionDir(path.Base(parent)) {
			return false
		}
		cache = path.Dir(parent)
	}
	if path.Base(cache) != ".gradle" {
		return false
	}
	owner := path.Dir(cache)
	if markers := d.projects[owner]; markers != nil && markers[gradleEcosystem] != "" {
		d.add(owner, p, gradleEcosystem, "gradle.cache", markers[gradleEcosystem]+" + "+p, "Subdirektori ini cocok dengan struktur cache proyek Gradle.", "exclude")
	}
	return true
}

func gradleVersionDir(name string) bool {
	version, _, _ := strings.Cut(name, "-")
	for part := range strings.SplitSeq(version, ".") {
		if part == "" || strings.IndexFunc(part, func(r rune) bool { return r < '0' || r > '9' }) != -1 {
			return false
		}
	}
	return strings.Contains(version, ".")
}

func nugetProjectName(base string) string {
	for _, suffix := range []string{".nuget.g.props", ".nuget.g.targets", ".nuget.dgspec.json"} {
		if name, ok := strings.CutSuffix(base, suffix); ok {
			return name
		}
	}
	return ""
}

func (d *artifactDetector) nuget(obj, p string) {
	owner := path.Dir(obj)
	markers := d.projects[owner]
	if markers == nil || markers[dotnetEcosystem] == "" || !d.has(obj, "project.assets.json", tar.TypeReg) {
		return
	}
	marker := markers[dotnetEcosystem]
	base := path.Base(p)
	if base != "project.assets.json" && base != "project.nuget.cache" {
		name := nugetProjectName(base)
		if projectMarker(name) != dotnetEcosystem || !d.has(owner, name, tar.TypeReg) {
			return
		}
		marker = joinSnapshotPath(owner, name)
	}
	d.add(owner, p, dotnetEcosystem, "dotnet.nuget", marker+" + "+joinSnapshotPath(obj, "project.assets.json"), "NuGet menghasilkan file ini saat memulihkan paket proyek.", "exclude")
}

func (d *artifactDetector) projectCache(owner, p string, kind artifactEcosystem, id, proof, reason string) {
	if markers := d.projects[owner]; markers != nil && markers[kind] != "" && d.has(p, proof, tar.TypeReg) {
		d.add(owner, p, kind, id, markers[kind]+" + "+joinSnapshotPath(p, proof), reason, "exclude")
		return
	}
	d.review(owner, p, kind, id+".unmarked", "Penanda proyek dan bukti struktur artefak tidak lengkap.")
}

func (d *artifactDetector) review(owner, p string, kind artifactEcosystem, id, reason string) {
	project, markers := d.scope(owner)
	evidence := p
	if markers != nil && markers[kind] != "" {
		evidence = markers[kind]
	}
	d.add(project, p, kind, id, evidence, reason, "keep")
}

func (d *artifactDetector) add(project, p string, kind artifactEcosystem, id, evidence, reason, decision string) {
	d.findings = append(d.findings, Finding{
		Subproject: project, Ecosystem: ecosystemNames[kind], Path: p, RuleID: id,
		Evidence: evidence, Reason: reason, Decision: decision,
	})
}
