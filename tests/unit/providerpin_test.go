package unit

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caylent-solutions/terraform-terratest-framework/internal/providerpin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	pinCutoff    = "2026-12-05T00:00:00Z"
	pinAddress   = "hashicorp/local"
	pinVersion   = "2.9.1"
	pinLate      = "2.9.2"
	pinTableName = "provider-checksums.json"
)

var pinPlatforms = []string{"linux_amd64", "linux_arm64", "darwin_arm64", "darwin_amd64", "windows_amd64"}

// pinZips returns one distinct, syntactically valid digest per official zip of a version.
func pinZips(version string, start int) map[string]string {
	zips := map[string]string{}
	for i, platform := range pinPlatforms {
		zips[fmt.Sprintf("terraform-provider-local_%s_%s.zip", version, platform)] = fmt.Sprintf("%064x", start+i)
	}
	return zips
}

func pinTable() providerpin.Table {
	return providerpin.Table{
		Cutoff: pinCutoff,
		Providers: map[string]map[string]providerpin.Entry{
			pinAddress: {
				pinVersion: {PublishedAt: "2026-09-10T15:54:56Z", SHA256SumsURL: "https://example.test/s", SHA256Sums: pinZips(pinVersion, 1)},
				pinLate:    {PublishedAt: "2026-12-06T10:00:00Z", SHA256SumsURL: "https://example.test/s", SHA256Sums: pinZips(pinLate, 101)},
			},
		},
	}
}

func pinRequiredZH(version string, start int) []string {
	var hashes []string
	for filename, digest := range pinZips(version, start) {
		if !strings.Contains(filename, "windows") {
			hashes = append(hashes, "zh:"+digest)
		}
	}
	return hashes
}

func pinH1() []string { return []string{"h1:a=", "h1:b=", "h1:c=", "h1:d="} }

func pinLock(version string, hashes []string) string {
	var quoted []string
	for _, h := range hashes {
		quoted = append(quoted, fmt.Sprintf("    %q,", h))
	}
	return fmt.Sprintf("provider \"registry.terraform.io/hashicorp/local\" {\n  version     = %q\n  constraints = %q\n  hashes = [\n%s\n  ]\n}\n", version, version, strings.Join(quoted, "\n"))
}

func pinTF(constraint string) string {
	return fmt.Sprintf("terraform {\n  required_providers {\n    local = {\n      source  = \"hashicorp/local\"\n      version = %q\n    }\n  }\n}\n", constraint)
}

func lockFor(version string, start int) string {
	return pinLock(version, append(pinH1(), pinRequiredZH(version, start)...))
}

type pinTree struct {
	t     *testing.T
	root  string
	table string
}

func writeTreeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

// newPinTree builds a compliant tree: one root with an exact pin and lock, one bounded module.
func newPinTree(t *testing.T) *pinTree {
	t.Helper()
	root := t.TempDir()
	tree := &pinTree{t: t, root: root, table: filepath.Join(root, "tests", pinTableName)}
	raw, err := json.Marshal(pinTable())
	require.NoError(t, err)
	writeTreeFile(t, tree.table, string(raw))
	hashes := append(pinH1(), pinRequiredZH(pinVersion, 1)...)
	writeTreeFile(t, filepath.Join(root, "example", "examples", "basic", "versions.tf"), pinTF("= "+pinVersion))
	writeTreeFile(t, filepath.Join(root, "example", "examples", "basic", providerpin.LockName), pinLock(pinVersion, hashes))
	writeTreeFile(t, filepath.Join(root, "example", "versions.tf"), pinTF(">= 2.0.0, <= "+pinVersion))
	return tree
}

func (p *pinTree) write(rel, content string) { writeTreeFile(p.t, filepath.Join(p.root, rel), content) }

func (p *pinTree) check() []string {
	p.t.Helper()
	violations, err := providerpin.Check(p.root, p.table)
	require.NoError(p.t, err)
	return violations
}

func (p *pinTree) assertViolation(fragment string) {
	p.t.Helper()
	violations := p.check()
	for _, v := range violations {
		if strings.Contains(v, fragment) {
			return
		}
	}
	p.t.Fatalf("no violation contains %q; got %v", fragment, violations)
}

func TestProviderPinCompliantTreePasses(t *testing.T) {
	assert.Empty(t, newPinTree(t).check())
}

func TestProviderPinCommentsDoNotHideOrInventProviders(t *testing.T) {
	tree := newPinTree(t)
	tree.write("example/versions.tf", "// local = { source = \"hashicorp/local\", version = \">= 1\" }\n# local = { source = \"hashicorp/local\", version = \">= 1\" }\n"+pinTF(">= 2.0.0, <= "+pinVersion)+"/* version = \">= 2\" */\n")
	assert.Empty(t, tree.check())
}

func TestProviderPinNonExactRootConstraintFails(t *testing.T) {
	for _, constraint := range []string{"~> 2.0", ">= 2.0.0", pinVersion, ">= 2.0.0, <= " + pinVersion, "= 2.9", "= " + pinVersion + ", < 3", "= " + pinVersion + "-beta"} {
		t.Run(constraint, func(t *testing.T) {
			tree := newPinTree(t)
			tree.write("example/examples/basic/versions.tf", pinTF(constraint))
			tree.assertViolation(fmt.Sprintf("constraint %q is not an exact '= X.Y.Z' pin", constraint))
		})
	}
}

func TestProviderPinRootProviderWithoutVersionFails(t *testing.T) {
	tree := newPinTree(t)
	tree.write("example/examples/basic/versions.tf", "terraform {\n  required_providers {\n    local = {\n      source = \"hashicorp/local\"\n    }\n  }\n}\n")
	tree.assertViolation("is not an exact '= X.Y.Z' pin")
}

func TestProviderPinLegacyStringConstraintFails(t *testing.T) {
	tree := newPinTree(t)
	tree.write("example/examples/basic/versions.tf", "terraform {\n  required_providers {\n    local = \"~> 2.0\"\n  }\n}\n")
	tree.assertViolation("provider hashicorp/local constraint \"~> 2.0\" is not an exact")
}

func TestProviderPinCommentInsideABlockDoesNotMaskALooseConstraint(t *testing.T) {
	tree := newPinTree(t)
	tree.write("example/examples/basic/versions.tf", "terraform {\n  required_providers {\n    local = {\n      source  = \"hashicorp/local\"\n      version = \">= 2.0\"\n      # version = \"= "+pinVersion+"\"\n      /* version = \"= "+pinVersion+"\" */\n    }\n  }\n}\n")
	tree.assertViolation("constraint \">= 2.0\" is not an exact '= X.Y.Z' pin")
}

func runPinCLI(t *testing.T, root, table string, extra ...string) (string, error) {
	t.Helper()
	repo, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)
	args := append([]string{"run", "./scripts/provider-pin-check", "-root", root, "-table", table}, extra...)
	cmd := exec.Command("go", args...)
	cmd.Dir = repo
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestProviderPinCLIExitsZeroOnACompliantTree(t *testing.T) {
	tree := newPinTree(t)
	out, err := runPinCLI(t, tree.root, tree.table)
	require.NoError(t, err, out)
}

func TestProviderPinCLIExitsNonZeroAndNamesTheViolation(t *testing.T) {
	tree := newPinTree(t)
	tree.write("example/examples/basic/versions.tf", pinTF("~> 2.0"))
	out, err := runPinCLI(t, tree.root, tree.table)
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, out)
	assert.Equal(t, 1, exitErr.ExitCode())
	assert.Contains(t, out, "ERROR: example/examples/basic: provider hashicorp/local constraint \"~> 2.0\" is not an exact")
}

func TestProviderPinCLIRejectsANonPositiveTimeout(t *testing.T) {
	tree := newPinTree(t)
	out, err := runPinCLI(t, tree.root, tree.table, "-refresh", "-timeout", "0s")
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, out)
	assert.Contains(t, out, "-timeout must be positive")
}

func TestProviderPinCLIFailsOnAMissingTable(t *testing.T) {
	tree := newPinTree(t)
	out, err := runPinCLI(t, tree.root, filepath.Join(tree.root, "missing.json"))
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, out)
	assert.Contains(t, out, "cannot read checksum table")
}

func TestProviderPinMissingLockFails(t *testing.T) {
	tree := newPinTree(t)
	require.NoError(t, os.Remove(filepath.Join(tree.root, "example", "examples", "basic", providerpin.LockName)))
	tree.assertViolation("missing " + providerpin.LockName)
}

func TestProviderPinLockWithoutEntryForPinnedProviderFails(t *testing.T) {
	tree := newPinTree(t)
	tree.write("example/examples/basic/"+providerpin.LockName, "provider \"registry.terraform.io/hashicorp/random\" {\n  version = \"3.0.0\"\n}\n")
	tree.assertViolation("lock file has no entry for hashicorp/local (pinned " + pinVersion + ")")
}

func TestProviderPinRequiredPlatformsAreTheSpecifiedFour(t *testing.T) {
	assert.Equal(t, []string{"linux_amd64", "linux_arm64", "darwin_arm64", "darwin_amd64"}, providerpin.RequiredPlatforms)
}

func TestProviderPinLockEntryForAProviderTheRootDoesNotPinFails(t *testing.T) {
	tree := newPinTree(t)
	table := pinTable()
	table.Providers["hashicorp/random"] = map[string]providerpin.Entry{"3.0.0": {PublishedAt: "2026-01-01T00:00:00Z", SHA256SumsURL: "https://example.test/s", SHA256Sums: pinZips("3.0.0", 301)}}
	raw, err := json.Marshal(table)
	require.NoError(t, err)
	tree.write("tests/"+pinTableName, string(raw))
	extra := "provider \"registry.terraform.io/hashicorp/random\" {\n  version = \"3.0.0\"\n  hashes = []\n}\n"
	tree.write("example/examples/basic/"+providerpin.LockName, lockFor(pinVersion, 1)+extra)
	tree.assertViolation("lock hashicorp/random 3.0.0 is not pinned in the root")
}

func TestProviderPinLockVersionDifferingFromPinFails(t *testing.T) {
	tree := newPinTree(t)
	tree.write("example/examples/basic/versions.tf", pinTF("= 2.8.0"))
	tree.assertViolation("differs from the exact pin 2.8.0")
}

func TestProviderPinLockVersionPublishedAfterCutoffFails(t *testing.T) {
	tree := newPinTree(t)
	hashes := append(pinH1(), pinRequiredZH(pinLate, 101)...)
	tree.write("example/examples/basic/versions.tf", pinTF("= "+pinLate))
	tree.write("example/examples/basic/"+providerpin.LockName, pinLock(pinLate, hashes))
	tree.assertViolation("was published 2026-12-06T10:00:00Z, on or after the cutoff")
}

func TestProviderPinVersionPublishedExactlyAtCutoffFails(t *testing.T) {
	tree := newPinTree(t)
	table := pinTable()
	entry := table.Providers[pinAddress][pinVersion]
	entry.PublishedAt = pinCutoff
	table.Providers[pinAddress][pinVersion] = entry
	raw, err := json.Marshal(table)
	require.NoError(t, err)
	tree.write("tests/"+pinTableName, string(raw))
	tree.assertViolation("on or after the cutoff")
}

func TestProviderPinLockVersionMissingFromTableFails(t *testing.T) {
	tree := newPinTree(t)
	hashes := append(pinH1(), pinRequiredZH(pinVersion, 1)...)
	tree.write("example/examples/basic/versions.tf", pinTF("= 2.0.0"))
	tree.write("example/examples/basic/"+providerpin.LockName, pinLock("2.0.0", hashes))
	tree.assertViolation("is not in the checksum table")
}

func TestProviderPinUnofficialZhHashFails(t *testing.T) {
	tree := newPinTree(t)
	forged := strings.Repeat("f", 64)
	hashes := append(append(pinH1(), pinRequiredZH(pinVersion, 1)...), "zh:"+forged)
	tree.write("example/examples/basic/"+providerpin.LockName, pinLock(pinVersion, hashes))
	tree.assertViolation("zh:" + forged + " is not in the official SHA256SUMS")
}

func TestProviderPinMissingPlatformHashFails(t *testing.T) {
	for _, platform := range providerpin.RequiredPlatforms {
		t.Run(platform, func(t *testing.T) {
			tree := newPinTree(t)
			skip := pinZips(pinVersion, 1)[fmt.Sprintf("terraform-provider-local_%s_%s.zip", pinVersion, platform)]
			var hashes []string
			for _, h := range pinRequiredZH(pinVersion, 1) {
				if h != "zh:"+skip {
					hashes = append(hashes, h)
				}
			}
			tree.write("example/examples/basic/"+providerpin.LockName, pinLock(pinVersion, append(pinH1(), hashes...)))
			tree.assertViolation("no zh: hash for " + platform)
		})
	}
}

func TestProviderPinFewerThanFourH1HashesFails(t *testing.T) {
	tree := newPinTree(t)
	hashes := append(pinH1()[:3], pinRequiredZH(pinVersion, 1)...)
	tree.write("example/examples/basic/"+providerpin.LockName, pinLock(pinVersion, hashes))
	tree.assertViolation("fewer than 4 h1: hashes")
}

func TestProviderPinModuleViolations(t *testing.T) {
	cases := map[string]struct {
		content  string
		fragment string
	}{
		"no upper bound":         {pinTF(">= 2.0.0"), "has no '<= X.Y.Z' upper bound"},
		"bound above the pin":    {pinTF(">= 2.0.0, <= " + pinLate), "upper bound " + pinLate + " exceeds the root pin " + pinVersion},
		"no provider constraint": {"resource \"local_file\" \"x\" {}\n", "module declares no provider constraint"},
		"provider without root pin": {
			"terraform {\n  required_providers {\n    time = {\n      source  = \"hashicorp/time\"\n      version = \"<= 0.14.2\"\n    }\n  }\n}\n",
			"provider hashicorp/time has no exact pin in any root directory",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tree := newPinTree(t)
			tree.write("example/versions.tf", tc.content)
			tree.assertViolation(tc.fragment)
		})
	}
}

func TestProviderPinModuleBoundMayEqualOrSitBelowThePin(t *testing.T) {
	for _, bound := range []string{pinVersion, "2.5.0"} {
		tree := newPinTree(t)
		tree.write("example/versions.tf", pinTF(">= 2.0.0, <= "+bound))
		assert.Empty(t, tree.check(), bound)
	}
}

func TestProviderPinModuleBoundIsComparedWithTheHighestRootPin(t *testing.T) {
	// 2.9.1 sorts after 2.10.0 as text but before it as a version: the numeric comparison must win,
	// whether the higher pin is walked before ("aaa") or after ("zzz") the other root.
	for _, name := range []string{"aaa", "zzz"} {
		t.Run(name, func(t *testing.T) {
			tree := newPinTree(t)
			table := pinTable()
			table.Providers[pinAddress]["2.10.0"] = providerpin.Entry{PublishedAt: "2026-09-10T15:54:56Z", SHA256SumsURL: "https://example.test/s", SHA256Sums: pinZips("2.10.0", 201)}
			raw, err := json.Marshal(table)
			require.NoError(t, err)
			tree.write("tests/"+pinTableName, string(raw))
			hashes := append(pinH1(), pinRequiredZH("2.10.0", 201)...)
			tree.write(name+"/examples/high/versions.tf", pinTF("= 2.10.0"))
			tree.write(name+"/examples/high/"+providerpin.LockName, pinLock("2.10.0", hashes))
			tree.write("example/versions.tf", pinTF(">= 2.0.0, <= 2.10.0"))
			assert.Empty(t, tree.check())
			tree.write("example/versions.tf", pinTF(">= 2.0.0, <= 2.11.0"))
			tree.assertViolation("upper bound 2.11.0 exceeds the root pin 2.10.0")
		})
	}
}

func TestProviderPinSkipsCachesAndEmptyDirectories(t *testing.T) {
	tree := newPinTree(t)
	for _, name := range []string{".terraform", ".terragrunt-cache", "node_modules", ".git"} {
		tree.write("example/examples/basic/"+name+"/dep/main.tf", pinTF(">= 1"))
	}
	tree.write("docs/notes.md", "none")
	assert.Empty(t, tree.check())
}

func TestProviderPinRootsNamedLikeBuildDirectoriesAreStillScanned(t *testing.T) {
	for _, name := range []string{"bin", "tmp", "vendor"} {
		t.Run(name, func(t *testing.T) {
			tree := newPinTree(t)
			tree.write("example/examples/"+name+"/versions.tf", pinTF(">= 1.0"))
			tree.assertViolation("example/examples/" + name + ": provider hashicorp/local constraint \">= 1.0\" is not an exact")
			tree.assertViolation("example/examples/" + name + ": missing " + providerpin.LockName)
		})
	}
}

func TestProviderPinMalformedLockEntryIsAnError(t *testing.T) {
	cases := map[string]struct{ content, fragment string }{
		"one-part address": {"provider \"foo\" {\n  version = \"1.0.0\"\n}\n", "is not a provider address"},
		"no version":       {"provider \"registry.terraform.io/hashicorp/local\" {\n  hashes = []\n}\n", "has no version"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tree := newPinTree(t)
			tree.write("example/examples/basic/"+providerpin.LockName, tc.content)
			_, err := providerpin.Check(tree.root, tree.table)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.fragment)
			assert.Contains(t, err.Error(), providerpin.LockName)
			require.Error(t, providerpin.Refresh(tree.root, tree.table, fakeRegistry(new([]string))))
		})
	}
}

func TestProviderPinSymlinkedDirectoriesAreNotFollowed(t *testing.T) {
	tree := newPinTree(t)
	outside := t.TempDir()
	writeTreeFile(t, filepath.Join(outside, "versions.tf"), pinTF(">= 1"))
	require.NoError(t, os.Symlink(outside, filepath.Join(tree.root, "example", "examples", "basic", "linked")))
	assert.Empty(t, tree.check())
}

func TestProviderPinThirdPartyProviderUsesItsOwnAddress(t *testing.T) {
	tree := newPinTree(t)
	tree.write("example/examples/basic/versions.tf", "terraform {\n  required_providers {\n    local = {\n      source  = \"registry.terraform.io/hashicorp/local\"\n      version = \"= "+pinVersion+"\"\n    }\n  }\n}\n")
	assert.Empty(t, tree.check())
}

func TestProviderPinTableErrors(t *testing.T) {
	cases := map[string]struct {
		content  string
		fragment string
	}{
		"not json":        {"{", "cannot parse checksum table"},
		"no timezone":     {`{"cutoff": "2026-12-05T00:00:00", "providers": {}}`, "RFC 3339 cutoff"},
		"no providers":    {`{"cutoff": "2026-12-05T00:00:00Z"}`, "needs a providers map"},
		"no published_at": {`{"cutoff": "2026-12-05T00:00:00Z", "providers": {"hashicorp/local": {"2.9.1": {"sha256sums": {"a.zip": "` + strings.Repeat("a", 64) + `"}}}}}`, "RFC 3339 published_at"},
		"no sha256sums":   {`{"cutoff": "2026-12-05T00:00:00Z", "providers": {"hashicorp/local": {"2.9.1": {"published_at": "2026-09-10T15:54:56Z"}}}}`, "has no sha256sums"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tree := newPinTree(t)
			tree.write("tests/"+pinTableName, tc.content)
			_, err := providerpin.Check(tree.root, tree.table)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.fragment)
		})
	}
	t.Run("missing file", func(t *testing.T) {
		tree := newPinTree(t)
		require.NoError(t, os.Remove(tree.table))
		_, err := providerpin.Check(tree.root, tree.table)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot read checksum table")
	})
}

func TestProviderPinUnterminatedBlocksAreErrors(t *testing.T) {
	for name, content := range map[string]string{
		"block":  "terraform {\n  required_providers {\n    local = {\n      source = \"hashicorp/local\"\n",
		"string": "terraform {\n  required_providers {\n    local = \"unterminated\n  }\n}\n",
	} {
		t.Run(name, func(t *testing.T) {
			tree := newPinTree(t)
			tree.write("example/versions.tf", content)
			_, err := providerpin.Check(tree.root, tree.table)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "unterminated")
		})
	}
}

// fakeRegistry answers the registry and SHA256SUMS URLs the refresh asks for.
func fakeRegistry(requested *[]string) providerpin.Fetcher {
	published := map[string]string{pinVersion: "2026-09-10T15:54:56Z"}
	return func(url string) ([]byte, error) {
		*requested = append(*requested, url)
		if strings.Contains(url, "registry.terraform.io") {
			var included []map[string]any
			for version, at := range published {
				included = append(included, map[string]any{"type": "provider-versions", "attributes": map[string]string{"version": version, "published-at": at}})
			}
			return json.Marshal(map[string]any{"included": included})
		}
		var lines []string
		for filename, digest := range pinZips(pinVersion, 1) {
			lines = append(lines, digest+"  "+filename)
		}
		return []byte(strings.Join(lines, "\n") + "\n"), nil
	}
}

func TestProviderPinRefreshRebuildsTheTableFromLocks(t *testing.T) {
	tree := newPinTree(t)
	require.NoError(t, os.Remove(tree.table))
	writeTreeFile(t, tree.table, `{"cutoff": "2026-12-05T00:00:00Z", "providers": {}}`)
	var requested []string
	require.NoError(t, providerpin.Refresh(tree.root, tree.table, fakeRegistry(&requested)))
	var table providerpin.Table
	raw, err := os.ReadFile(tree.table)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &table))
	assert.Equal(t, pinCutoff, table.Cutoff)
	assert.Equal(t, []string{pinVersion}, versionsOf(table.Providers[pinAddress]))
	entry := table.Providers[pinAddress][pinVersion]
	assert.Equal(t, "2026-09-10T15:54:56Z", entry.PublishedAt)
	assert.Equal(t, "https://releases.hashicorp.com/terraform-provider-local/2.9.1/terraform-provider-local_2.9.1_SHA256SUMS", entry.SHA256SumsURL)
	assert.Equal(t, pinZips(pinVersion, 1), entry.SHA256Sums)
	assert.Empty(t, tree.check())
}

func versionsOf(versions map[string]providerpin.Entry) []string {
	var out []string
	for version := range versions {
		out = append(out, version)
	}
	return out
}

func TestProviderPinRefreshErrors(t *testing.T) {
	t.Run("no lock files", func(t *testing.T) {
		root := t.TempDir()
		table := filepath.Join(root, pinTableName)
		writeTreeFile(t, table, `{"cutoff": "2026-12-05T00:00:00Z", "providers": {}}`)
		err := providerpin.Refresh(root, table, func(string) ([]byte, error) { return nil, nil })
		require.Error(t, err)
		assert.Contains(t, err.Error(), "nothing to refresh")
	})
	t.Run("unreadable table", func(t *testing.T) {
		tree := newPinTree(t)
		err := providerpin.Refresh(tree.root, filepath.Join(tree.root, "missing.json"), fakeRegistry(new([]string)))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot read checksum table")
	})
	t.Run("lock entry that is not a registry address", func(t *testing.T) {
		tree := newPinTree(t)
		tree.write("example/examples/basic/"+providerpin.LockName, "provider \"registry.terraform.io/Bad/Name\" {\n  version = \"1.0.0\"\n}\n")
		err := providerpin.Refresh(tree.root, tree.table, fakeRegistry(new([]string)))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is not a registry address and X.Y.Z version")
	})
	t.Run("registry does not list the version", func(t *testing.T) {
		tree := newPinTree(t)
		err := providerpin.Refresh(tree.root, tree.table, func(url string) ([]byte, error) {
			return []byte(`{"included": []}`), nil
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "registry does not list hashicorp/local 2.9.1")
	})
	t.Run("empty SHA256SUMS", func(t *testing.T) {
		tree := newPinTree(t)
		inner := fakeRegistry(new([]string))
		err := providerpin.Refresh(tree.root, tree.table, func(url string) ([]byte, error) {
			if strings.Contains(url, "registry.terraform.io") {
				return inner(url)
			}
			return []byte("\n"), nil
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "lists no files")
	})
	t.Run("fetch failure", func(t *testing.T) {
		tree := newPinTree(t)
		err := providerpin.Refresh(tree.root, tree.table, func(url string) ([]byte, error) { return nil, fmt.Errorf("boom %s", url) })
		require.Error(t, err)
		assert.Contains(t, err.Error(), "boom")
	})
	t.Run("a failed refresh leaves the table untouched", func(t *testing.T) {
		tree := newPinTree(t)
		before, err := os.ReadFile(tree.table)
		require.NoError(t, err)
		require.Error(t, providerpin.Refresh(tree.root, tree.table, func(string) ([]byte, error) { return nil, fmt.Errorf("boom") }))
		after, err := os.ReadFile(tree.table)
		require.NoError(t, err)
		assert.Equal(t, string(before), string(after))
	})
}

func TestProviderPinSHA256SumsURLs(t *testing.T) {
	assert.Equal(t, "https://releases.hashicorp.com/terraform-provider-aws/6.75.0/terraform-provider-aws_6.75.0_SHA256SUMS", providerpin.SHA256SumsURL("hashicorp/aws", "6.75.0"))
	assert.Equal(t, "https://github.com/integrations/terraform-provider-github/releases/download/v6.0.0/terraform-provider-github_6.0.0_SHA256SUMS", providerpin.SHA256SumsURL("integrations/github", "6.0.0"))
}

func TestProviderPinHTTPSFetcherRefusesPlainHTTP(t *testing.T) {
	_, err := providerpin.HTTPSFetcher(time.Second)("http://127.0.0.1:1/x")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refusing non-HTTPS URL")
}

func TestProviderPinHTTPSFetcherRejectsOversizedBodiesAndEndlessRedirects(t *testing.T) {
	var self string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/big":
			_, _ = w.Write(make([]byte, 9<<20))
		case "/missing":
			http.NotFound(w, r)
		case "/to-http":
			http.Redirect(w, r, "http://127.0.0.1:1/x", http.StatusFound)
		default:
			http.Redirect(w, r, self+r.URL.Path, http.StatusFound)
		}
	}))
	defer server.Close()
	self = server.URL
	fetch := providerpin.HTTPSFetcherWithClient(server.Client())
	_, err := fetch(server.URL + "/big")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "body exceeds")
	_, err = fetch(server.URL + "/loop")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stopped after")
	_, err = fetch(server.URL + "/missing")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "HTTP 404")
	_, err = fetch(server.URL + "/to-http")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refusing redirect to non-HTTPS URL")
}

func TestProviderPinRefreshWritesTheTableAtomically(t *testing.T) {
	tree := newPinTree(t)
	var requested []string
	require.NoError(t, providerpin.Refresh(tree.root, tree.table, fakeRegistry(&requested)))
	entries, err := os.ReadDir(filepath.Dir(tree.table))
	require.NoError(t, err)
	assert.Len(t, entries, 1, "no staging file may remain beside the table")
	info, err := os.Stat(tree.table)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())
}

func TestProviderPinHTTPSFetcherFailsOnClosedPort(t *testing.T) {
	_, err := providerpin.HTTPSFetcher(time.Second)("https://127.0.0.1:1/x")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed")
}

// TestProviderPinRepositoryTree holds the real repository to the policy.
func TestProviderPinRepositoryTree(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)
	violations, err := providerpin.Check(root, filepath.Join(root, "tests", pinTableName))
	require.NoError(t, err)
	assert.Empty(t, violations)
	table, cutoff, err := providerpin.LoadTable(filepath.Join(root, "tests", pinTableName))
	require.NoError(t, err)
	assert.Equal(t, pinCutoff, table.Cutoff, "the cutoff changes only when the owner lifts the pin")
	assert.Equal(t, time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC), cutoff)
	for _, dir := range []string{"example/examples/basic", "example/examples/advanced", "tests/terraform-module-test-fixtures/example-basic", "tests/terraform-module-test-fixtures/example-advanced"} {
		assert.FileExists(t, filepath.Join(root, dir, providerpin.LockName), dir)
	}
}
