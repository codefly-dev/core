package python

// Dependency-file knowledge for the PYTHON ecosystem — which project files
// declare/pin dependencies, and which to read first when healing an
// environment block. This is PLUGIN knowledge: the Mind brain calls
// DependencyConfigCandidates with a file listing and never hardcodes Python
// file names itself (it used to, which meant Go/TS repos got no evidence and
// the heal edit-gate silently degraded).

import (
	"path"
	"sort"
	"strings"
)

// DependencyConfigCandidates filters a repo file listing down to the python
// dependency/config files a heal should read as evidence, best-first.
func DependencyConfigCandidates(paths []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range paths {
		clean := strings.Trim(path.Clean(strings.ReplaceAll(p, "\\", "/")), "/")
		if clean == "" || clean == "." || seen[clean] || !IsDependencyConfigPath(clean) {
			continue
		}
		seen[clean] = true
		out = append(out, clean)
	}
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := dependencyFileRank(out[i]), dependencyFileRank(out[j])
		if ri != rj {
			return ri < rj
		}
		return out[i] < out[j]
	})
	return out
}

// IsDependencyConfigPath reports whether p declares/pins python dependencies.
func IsDependencyConfigPath(p string) bool {
	base := strings.ToLower(path.Base(p))
	if path.Dir(p) == "." {
		switch {
		case base == "pyproject.toml",
			base == "uv.lock",
			base == "setup.cfg",
			base == "setup.py",
			base == "tox.ini",
			base == "pipfile":
			return true
		}
	}
	return false
}

func dependencyFileRank(p string) int {
	switch strings.ToLower(path.Base(p)) {
	case "pyproject.toml":
		return 0
	case "uv.lock":
		return 1
	case "setup.cfg":
		return 2
	case "setup.py":
		return 3
	case "tox.ini":
		return 4
	}
	return 5
}
