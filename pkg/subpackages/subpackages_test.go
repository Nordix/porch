// Copyright 2026 The kpt Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package subpackages

import (
	"fmt"
	"testing"

	kptfilev1 "github.com/kptdev/kpt/api/kptfile/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// kptfile returns a subpackage Kptfile with an upstream lock. When refName is set, it also records
// the upstream PackageRevision name.
func kptfile(refName, repo, dir, ref string) string {
	refBlock := ""
	if refName != "" {
		refBlock = fmt.Sprintf("  ref:\n    name: %s\n", refName)
	}
	return fmt.Sprintf(`apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: sub
upstream:
  type: git
  git:
    repo: %s
    directory: %s
    ref: %s
%supstreamLock:
  type: git
  git:
    repo: %s
    directory: %s
    ref: %s
    commit: abc
`, repo, dir, ref, refBlock, repo, dir, ref)
}

const localKptfile = "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: local\n"

func gitLock(repo, dir, ref string) *kptfilev1.Locator {
	return &kptfilev1.Locator{Type: kptfilev1.GitOrigin, Git: &kptfilev1.GitLock{Repo: repo, Directory: dir, Ref: ref}}
}

func TestGitIdentity(t *testing.T) {
	assert.Equal(t, "https://example.com/v.git|net|v1", GitIdentity("https://example.com/v.git", "net", "v1"))
	assert.Empty(t, GitIdentity("", "net", "v1"), "no repository, no identity")
}

func TestKeyPrefersNameThenGitIdentity(t *testing.T) {
	named := Subpackage{UpstreamName: "vendor.v1", UpstreamLock: gitLock("https://example.com/v.git", "net", "v1")}
	assert.Equal(t, "vendor.v1", named.Key())

	byLock := Subpackage{UpstreamLock: gitLock("https://example.com/v.git", "net", "v1")}
	assert.Equal(t, "https://example.com/v.git|net|v1", byLock.Key())

	assert.Empty(t, Subpackage{Path: "local"}.Key(), "a local subpackage has no upstream key")
	assert.Empty(t, Subpackage{UpstreamLock: &kptfilev1.Locator{}}.Key(), "a lock without git has no key")
}

func TestParseReadsSubpackagesOnly(t *testing.T) {
	resources := map[string]string{
		"Kptfile":           kptfile("", "https://example.com/root.git", "root", "main"),
		"network/Kptfile":   kptfile("vendor.v1", "https://example.com/v.git", "net", "v1"),
		"dns/Kptfile":       kptfile("", "https://example.com/v.git", "dns", "v2"),
		"local/Kptfile":     localKptfile,
		"bad/Kptfile":       "kind: [unterminated",
		"/Kptfile":          kptfile("x", "https://example.com/v.git", "x", "v1"),
		"network/cm.yaml":   "apiVersion: v1\nkind: ConfigMap\n",
		"zzz/README.md":     "not a kptfile",
		"also-bad/Kptfile":  "kind: [unterminated",
		"network/x/Kptfile": kptfile("vendor.v3", "https://example.com/v.git", "x", "v3"),
	}

	subs, unparsed := Parse(resources)

	byPath := map[string]Subpackage{}
	for _, s := range subs {
		byPath[s.Path] = s
	}
	require.Len(t, byPath, 4, "every subpackage Kptfile that decodes is listed; the root is not")
	assert.Equal(t, "vendor.v1", byPath["network"].UpstreamName)
	assert.Empty(t, byPath["dns"].UpstreamName)
	assert.Equal(t, "dns", byPath["dns"].UpstreamLock.Git.Directory)
	assert.Equal(t, "vendor.v3", byPath["network/x"].UpstreamName, "nested subpackages are read too")
	assert.Nil(t, byPath["local"].UpstreamLock, "a local subpackage is listed without an upstream")
	assert.Empty(t, byPath["local"].UpstreamName)
	assert.Equal(t, []string{"also-bad", "bad"}, unparsed, "unparsed directories are reported sorted")
}

func TestFinalizeCarriesUnparsedAndDropsRemoved(t *testing.T) {
	path := func(s Subpackage) string { return s.Path }
	previous := []Subpackage{{Path: "bad", UpstreamName: "vendor.v1"}, {Path: "gone", UpstreamName: "vendor.v1"}, {Path: "good", UpstreamName: "vendor.v1"}}
	parsed := []Subpackage{{Path: "good", UpstreamName: "vendor.v2"}}

	out, total := Finalize(parsed, previous, []string{"bad"}, path)

	assert.Equal(t, 2, total)
	assert.Equal(t, []Subpackage{{Path: "bad", UpstreamName: "vendor.v1"}, {Path: "good", UpstreamName: "vendor.v2"}}, out,
		"an unparsed entry is kept, a removed one is dropped, and a parsed one replaces its previous entry")
}

func TestFinalizeCapsInPathOrderAndCountsAll(t *testing.T) {
	path := func(s Subpackage) string { return s.Path }
	var parsed []Subpackage
	for i := MaxListed + 4; i >= 0; i-- {
		parsed = append(parsed, Subpackage{Path: fmt.Sprintf("sub-%03d", i)})
	}

	out, total := Finalize(parsed, nil, nil, path)

	assert.Equal(t, MaxListed+5, total, "the count includes subpackages beyond the cap")
	require.Len(t, out, MaxListed)
	assert.Equal(t, "sub-000", out[0].Path)
	assert.Equal(t, fmt.Sprintf("sub-%03d", MaxListed-1), out[MaxListed-1].Path)
}

func TestFinalizeEmpty(t *testing.T) {
	out, total := Finalize[Subpackage](nil, nil, nil, func(s Subpackage) string { return s.Path })
	assert.Nil(t, out)
	assert.Zero(t, total)
}
