package snapshot

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"path"
	"strings"
)

type policyPaths map[string]bool // true means directory-only

func parsePolicyPaths(rules []string, code string) (policyPaths, error) {
	if len(rules) == 0 {
		return nil, nil
	}
	paths := make(policyPaths, len(rules))
	for _, rule := range rules {
		name, dirOnly := strings.CutSuffix(rule, "/")
		if !validSnapshotPath(name) {
			return nil, fmt.Errorf("%s: %q", code, rule)
		}
		if prev, ok := paths[name]; !ok || prev {
			paths[name] = dirOnly
		}
	}
	return paths, nil
}

func (p policyPaths) matches(name string, dir bool) bool {
	dirOnly, ok := p[name]
	return ok && (!dirOnly || dir)
}

type policyState struct {
	finding             int // 1-based index of the closest automatic finding
	literal, alwaysKeep bool
	inNodeModules       bool
}

type policyDirectory struct {
	state policyState
	index int
}

type findingCoverage struct {
	parent, included int
	excluded         bool
}

func (s *scanner) applyPolicy(literal, alwaysKeep policyPaths, gitProtected map[string]struct{}, findings []Finding) error {
	entries := s.tree.Entries
	candidates := make(map[string]int, len(findings))
	for i, f := range findings {
		previous := candidates[f.Path]
		if previous == 0 || (findings[previous-1].Decision == "exclude" && f.Decision != "exclude") {
			candidates[f.Path] = i + 1
		}
	}

	dirs := make(map[string]policyDirectory)
	coverage := make([]findingCoverage, len(findings)+1)
	order := make([]int, 0, len(findings))
	stateFor := func(name string, dir bool, parent policyState) policyState {
		parent.literal = parent.literal || literal.matches(name, dir)
		parent.alwaysKeep = parent.alwaysKeep || alwaysKeep.matches(name, dir)
		parent.inNodeModules = parent.inNodeModules || (dir && path.Base(name) == "node_modules")
		if own := candidates[name]; own != 0 {
			parent.finding = own
		}
		return parent
	}
	excludes := func(f int) bool {
		return f != 0 && findings[f-1].Decision == "exclude"
	}
	for i := range entries {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		e := &entries[i]
		parent, base := policySplit(e.Path)
		parentState := dirs[parent].state
		dir := e.Kind == tar.TypeDir
		state := stateFor(e.Path, dir, parentState)
		if state.finding != parentState.finding {
			coverage[state.finding].parent = parentState.finding
			order = append(order, state.finding)
		}
		if dir && state != (policyState{}) {
			dirs[e.Path] = policyDirectory{state: state, index: i}
		}
		_, gitKeep := gitProtected[e.Path]
		autoExclude := excludes(state.finding) && !state.alwaysKeep && (dir || !importantProjectFile(base, state.inNodeModules))
		e.Included = e.Path == "." || gitKeep || (!state.literal && !autoExclude)
	}

	// Parents sort before children even when their subtrees are not contiguous.
	if len(dirs) != 0 {
		for i := len(entries) - 1; i > 0; i-- {
			if entries[i].Included {
				parent, _ := policySplit(entries[i].Path)
				if dir, ok := dirs[parent]; ok {
					entries[dir.index].Included = true
				}
			}
		}
	}

	h := sha256.New()
	var field [10]byte
	for i := range entries {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		e := &entries[i]
		parent, _ := policySplit(e.Path)
		dir, hasParent := dirs[parent]
		state := stateFor(e.Path, e.Kind == tar.TypeDir, dir.state)
		if e.Included {
			s.tree.PackBytes += e.Size // Subset of the range-checked source total.
			if state.finding != 0 {
				coverage[state.finding].included++
			}
		} else {
			if !hasParent || entries[dir.index].Included {
				s.tree.Excluded = append(s.tree.Excluded, e.Path)
			}
			if state.finding != 0 {
				coverage[state.finding].excluded = true
				if !state.literal && excludes(state.finding) {
					findings[state.finding-1].ExcludedBytes += e.Size
				}
			}
		}
		binary.BigEndian.PutUint64(field[:8], uint64(len(e.Path)))
		field[8], field[9] = e.Kind, 0
		if e.Included {
			field[9] = 1
		}
		_, _ = h.Write(field[:])
		_, _ = io.WriteString(h, e.Path)
	}
	var sum [sha256.Size]byte
	s.tree.SelectionDigest = hex.EncodeToString(h.Sum(sum[:0]))

	// Fold coverage in descendant-first order; bytes belong to the nearest rule only.
	for i := len(order) - 1; i >= 0; i-- {
		c := coverage[order[i]]
		if c.parent != 0 {
			p := &coverage[c.parent]
			p.included += c.included
			p.excluded = p.excluded || c.excluded
		}
	}
	for i := range findings {
		f := &findings[i]
		if f.Decision != "exclude" {
			f.Decision = "keep"
			continue
		}
		c := coverage[candidates[f.Path]]
		f.ProtectedEntries = c.included
		switch {
		case !c.excluded:
			f.Decision = "keep"
		case c.included != 0:
			f.Decision = "partial"
		}
	}
	s.tree.Findings = findings
	return nil
}

func policySplit(name string) (parent, base string) {
	i := strings.LastIndexByte(name, '/')
	if i < 0 {
		return "", name
	}
	return name[:i], name[i+1:]
}

func importantProjectFile(name string, inNodeModules bool) bool {
	if strings.HasPrefix(name, ".env") {
		return true
	}
	if inNodeModules {
		return false
	}
	if projectMarker(name) != unknownEcosystem {
		return true
	}
	switch name {
	case "package-lock.json", "npm-shrinkwrap.json", "yarn.lock", "pnpm-lock.yaml", "bun.lock", "bun.lockb",
		"Pipfile.lock", "poetry.lock", "pdm.lock", "uv.lock", "pylock.toml", "Cargo.lock", "gradle.lockfile",
		"Directory.Build.props", "Directory.Build.targets", "Directory.Packages.props", "packages.config", "packages.lock.json", "global.json", "NuGet.Config",
		"pubspec.lock", "composer.lock", "go.sum", "go.work", "go.work.sum":
		return true
	}
	switch path.Ext(name) {
	case ".sln", ".slnx", ".lockfile":
		return true
	}
	return false
}
