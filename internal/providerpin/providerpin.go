// Package providerpin enforces the Terraform provider pin policy.
//
// Policy (HCSEC-2026-64, owner decision 2026-12-11): every Terraform provider the
// repository initialises is pinned to a version published before the cutoff recorded in the
// checksum table, until the owner lifts the pin.
//
// Directories under an "examples" directory and the test fixtures under
// "terraform-module-test-fixtures" are roots: each is initialised by the framework's tests.
// Every other directory with .tf files is a reusable module consumed by those roots.
//
// Check runs offline against a committed table of the official SHA256SUMS entries (and
// registry publish times) of every pinned provider version. It reports a violation when:
//
//   - a required_providers entry in a root is not an exact "= X.Y.Z" pin;
//   - a module provider constraint has no "<= X.Y.Z" upper bound, the bound exceeds the
//     highest root pin, a module declares no provider constraint, or a module provider has
//     no root pin;
//   - a root has no .terraform.lock.hcl;
//   - a lock file records a version the table does not list, one published on or after the
//     cutoff, or one that differs from the root's exact pin;
//   - a zh: hash in a lock file is absent from the official checksums for that version, the
//     lock lacks zh: hashes for linux_amd64, linux_arm64, darwin_arm64 and darwin_amd64, or it
//     carries fewer than four h1: hashes (h1: values are counted, not verified: the table
//     holds no h1: data).
package providerpin

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// LockName is the dependency lock file Terraform writes next to a root.
const LockName = ".terraform.lock.hcl"

// MinH1Hashes is the number of h1: hashes a lock must carry (one per required platform).
const MinH1Hashes = 4

var (
	// RequiredPlatforms are the platforms every lock must carry a zh: hash for.
	RequiredPlatforms = []string{"linux_amd64", "linux_arm64", "darwin_arm64", "darwin_amd64"}
	// rootDirNames mark a directory (or any of its descendants) as a root.
	rootDirNames = map[string]bool{"examples": true, "terraform-module-test-fixtures": true}
	// skipDirs are VCS metadata and tool caches; any other directory name is scanned so that a root
	// cannot hide behind a name such as bin or tmp.
	skipDirs = map[string]bool{".git": true, ".terraform": true, ".terragrunt-cache": true, "node_modules": true}

	exactPin    = regexp.MustCompile(`^=\s*(\d+\.\d+\.\d+)$`)
	upperBound  = regexp.MustCompile(`<=\s*(\d+\.\d+\.\d+)`)
	lockBlock   = regexp.MustCompile(`(?ms)^provider\s+"([^"]+)"\s*\{(.*?)^\}`)
	lockVersion = regexp.MustCompile(`(?m)^\s*version\s*=\s*"([^"]+)"`)
	lockHash    = regexp.MustCompile(`"((?:h1|zh):[^"]+)"`)
	addrFormat  = regexp.MustCompile(`^[a-z0-9-]+/[a-z0-9-]+$`)
	verFormat   = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
)

// Entry is the table record of one provider version.
type Entry struct {
	PublishedAt   string            `json:"published_at"`
	SHA256SumsURL string            `json:"sha256sums_url"`
	SHA256Sums    map[string]string `json:"sha256sums"`
}

// Table is the committed record of official checksums and publish times.
type Table struct {
	Cutoff    string                      `json:"cutoff"`
	Providers map[string]map[string]Entry `json:"providers"`
}

// LoadTable reads and validates the checksum table, returning the table and its parsed cutoff.
func LoadTable(path string) (Table, time.Time, error) {
	var table Table
	raw, err := os.ReadFile(path)
	if err != nil {
		return table, time.Time{}, fmt.Errorf("cannot read checksum table %s: %w", path, err)
	}
	if err := json.Unmarshal(raw, &table); err != nil {
		return table, time.Time{}, fmt.Errorf("cannot parse checksum table %s: %w", path, err)
	}
	cutoff, err := time.Parse(time.RFC3339, table.Cutoff)
	if err != nil {
		return table, time.Time{}, fmt.Errorf("checksum table %s needs an RFC 3339 cutoff with a timezone: %w", path, err)
	}
	if table.Providers == nil {
		return table, time.Time{}, fmt.Errorf("checksum table %s needs a providers map", path)
	}
	for address, versions := range table.Providers {
		for version, entry := range versions {
			if _, err := time.Parse(time.RFC3339, entry.PublishedAt); err != nil {
				return table, time.Time{}, fmt.Errorf("checksum table %s: %s %s needs an RFC 3339 published_at: %w", path, address, version, err)
			}
			if len(entry.SHA256Sums) == 0 {
				return table, time.Time{}, fmt.Errorf("checksum table %s: %s %s has no sha256sums", path, address, version)
			}
		}
	}
	return table, cutoff, nil
}

// versionLess reports whether dotted numeric version a sorts before b.
func versionLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		na, _ := strconv.Atoi(pa[i])
		nb, _ := strconv.Atoi(pb[i])
		if na != nb {
			return na < nb
		}
	}
	return len(pa) < len(pb)
}

// walkDirs returns every directory under root, skipping tool caches and VCS metadata.
func walkDirs(root string) ([]string, error) {
	var dirs []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			dirs = append(dirs, path)
		}
		return nil
	})
	sort.Strings(dirs)
	return dirs, err
}

func hasTerraformFiles(dir string) (bool, error) {
	matches, err := filepath.Glob(filepath.Join(dir, "*.tf"))
	return len(matches) > 0, err
}

// isRoot reports whether a directory (relative to the repository root) is a root.
func isRoot(rel string) bool {
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if rootDirNames[part] {
			return true
		}
	}
	return false
}

// declared parses every .tf file of a directory into provider address -> constraint.
func declared(dir string) (map[string]requirement, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.tf"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	out := map[string]requirement{}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		providers, err := parseRequiredProviders(string(raw))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		for name, req := range providers {
			out[providerAddress(name, req.Source)] = req
		}
	}
	return out, nil
}

type lockEntry struct {
	version string
	hashes  []string
}

func parseLock(text string) (map[string]lockEntry, error) {
	entries := map[string]lockEntry{}
	for _, block := range lockBlock.FindAllStringSubmatch(text, -1) {
		parts := strings.Split(block[1], "/")
		if len(parts) < 2 {
			return nil, fmt.Errorf("lock entry %q is not a provider address (namespace/name)", block[1])
		}
		address := strings.Join(parts[len(parts)-2:], "/")
		version := lockVersion.FindStringSubmatch(block[2])
		if version == nil {
			return nil, fmt.Errorf("lock entry %q has no version", block[1])
		}
		var hashes []string
		for _, h := range lockHash.FindAllStringSubmatch(block[2], -1) {
			hashes = append(hashes, h[1])
		}
		entries[address] = lockEntry{version: version[1], hashes: hashes}
	}
	return entries, nil
}

// Check returns every policy violation under root; an empty slice means the policy holds.
func Check(root, tablePath string) ([]string, error) {
	table, cutoff, err := LoadTable(tablePath)
	if err != nil {
		return nil, err
	}
	dirs, err := walkDirs(root)
	if err != nil {
		return nil, err
	}
	var violations []string
	rootPins := map[string]string{}
	var modules []string
	for _, dir := range dirs {
		hasTF, err := hasTerraformFiles(dir)
		if err != nil {
			return nil, err
		}
		if !hasTF {
			continue
		}
		rel, err := filepath.Rel(root, dir)
		if err != nil {
			return nil, err
		}
		if !isRoot(rel) {
			modules = append(modules, dir)
			continue
		}
		reqs, err := declared(dir)
		if err != nil {
			return nil, err
		}
		pins := map[string]string{}
		for _, address := range sortedKeys(reqs) {
			req := reqs[address]
			match := exactPin.FindStringSubmatch(strings.TrimSpace(req.Version))
			if !req.HasVersion || match == nil {
				violations = append(violations, fmt.Sprintf("%s: provider %s constraint %q is not an exact '= X.Y.Z' pin", rel, address, req.Version))
				continue
			}
			pins[address] = match[1]
			if current, ok := rootPins[address]; !ok || versionLess(current, match[1]) {
				rootPins[address] = match[1]
			}
		}
		lockPath := filepath.Join(dir, LockName)
		raw, err := os.ReadFile(lockPath)
		if errors.Is(err, fs.ErrNotExist) {
			violations = append(violations, fmt.Sprintf("%s: missing %s", rel, LockName))
			continue
		}
		if err != nil {
			return nil, err
		}
		locked, err := parseLock(string(raw))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", filepath.Join(rel, LockName), err)
		}
		violations = append(violations, checkLock(rel, locked, pins, cutoff, table)...)
	}
	for _, dir := range modules {
		rel, err := filepath.Rel(root, dir)
		if err != nil {
			return nil, err
		}
		moduleViolations, err := checkModule(dir, rel, rootPins)
		if err != nil {
			return nil, err
		}
		violations = append(violations, moduleViolations...)
	}
	return violations, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func checkModule(dir, rel string, rootPins map[string]string) ([]string, error) {
	reqs, err := declared(dir)
	if err != nil {
		return nil, err
	}
	var violations []string
	if len(reqs) == 0 {
		violations = append(violations, fmt.Sprintf("%s: module declares no provider constraint (needs an upper bound '<= X.Y.Z')", rel))
	}
	for _, address := range sortedKeys(reqs) {
		req := reqs[address]
		bound := upperBound.FindStringSubmatch(req.Version)
		switch {
		case bound == nil:
			violations = append(violations, fmt.Sprintf("%s: provider %s constraint %q has no '<= X.Y.Z' upper bound", rel, address, req.Version))
		case rootPins[address] == "":
			violations = append(violations, fmt.Sprintf("%s: provider %s has no exact pin in any root directory", rel, address))
		case versionLess(rootPins[address], bound[1]):
			violations = append(violations, fmt.Sprintf("%s: provider %s upper bound %s exceeds the root pin %s", rel, address, bound[1], rootPins[address]))
		}
	}
	return violations, nil
}

func checkLock(rel string, locked map[string]lockEntry, pins map[string]string, cutoff time.Time, table Table) []string {
	var violations []string
	for _, address := range sortedKeys(pins) {
		if _, ok := locked[address]; !ok {
			violations = append(violations, fmt.Sprintf("%s: lock file has no entry for %s (pinned %s)", rel, address, pins[address]))
		}
	}
	for _, address := range sortedKeys(locked) {
		entry := locked[address]
		where := fmt.Sprintf("%s: lock %s %s", rel, address, entry.version)
		if pin, ok := pins[address]; !ok {
			violations = append(violations, fmt.Sprintf("%s is not pinned in the root", where))
		} else if pin != entry.version {
			violations = append(violations, fmt.Sprintf("%s differs from the exact pin %s", where, pin))
		}
		record, ok := table.Providers[address][entry.version]
		if !ok {
			violations = append(violations, fmt.Sprintf("%s is not in the checksum table", where))
			continue
		}
		published, _ := time.Parse(time.RFC3339, record.PublishedAt)
		if !published.Before(cutoff) {
			violations = append(violations, fmt.Sprintf("%s was published %s, on or after the cutoff %s", where, record.PublishedAt, table.Cutoff))
		}
		official := map[string]bool{}
		for _, digest := range record.SHA256Sums {
			official[digest] = true
		}
		zh := map[string]bool{}
		h1 := 0
		for _, hash := range entry.hashes {
			switch {
			case strings.HasPrefix(hash, "zh:"):
				digest := strings.TrimPrefix(hash, "zh:")
				zh[digest] = true
				if !official[digest] {
					violations = append(violations, fmt.Sprintf("%s: zh:%s is not in the official SHA256SUMS", where, digest))
				}
			case strings.HasPrefix(hash, "h1:"):
				h1++
			}
		}
		for _, platform := range RequiredPlatforms {
			covered := false
			for filename, digest := range record.SHA256Sums {
				if strings.HasSuffix(filename, "_"+platform+".zip") && zh[digest] {
					covered = true
				}
			}
			if !covered {
				violations = append(violations, fmt.Sprintf("%s: no zh: hash for %s", where, platform))
			}
		}
		if h1 < MinH1Hashes {
			violations = append(violations, fmt.Sprintf("%s: fewer than %d h1: hashes", where, MinH1Hashes))
		}
	}
	return violations
}
