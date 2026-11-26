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

// Package subpackages reads the independent subpackages of a package, and their upstreams, from
// package resources. Both API versions use it to decide which upstreams a package revision uses.
package subpackages

import (
	"sort"
	"strings"

	kptfilev1 "github.com/kptdev/kpt/api/kptfile/v1"
	"github.com/kptdev/kpt/pkg/kptfile/kptfileutil"
)

// MaxListed caps the subpackages recorded per package revision. Beyond it the list is incomplete,
// and deletion checks fail closed.
const MaxListed = 100

// TruncatedKey is the lookup key for a package revision whose subpackage list is incomplete. No
// package revision name or git identity can take it.
const TruncatedKey = "*truncated*"

// Subpackage is one independent subpackage.
type Subpackage struct {
	// Path is the subpackage directory within the package.
	Path string
	// UpstreamName is the upstream PackageRevision name, set when the upstream is in the cluster.
	UpstreamName string
	// UpstreamLock is the subpackage's upstream lock, nil for a local subpackage.
	UpstreamLock *kptfilev1.Locator
}

// Key returns the lookup key for s's upstream: its name, or its git identity when it has no name.
// It returns "" for a local subpackage.
func (s Subpackage) Key() string {
	if s.UpstreamName != "" {
		return s.UpstreamName
	}
	if s.UpstreamLock == nil || s.UpstreamLock.Git == nil {
		return ""
	}
	return GitIdentity(s.UpstreamLock.Git.Repo, s.UpstreamLock.Git.Directory, s.UpstreamLock.Git.Ref)
}

// GitIdentity identifies a git upstream as `repo|dir|ref`, commit excluded. It returns "" when
// repo is empty.
func GitIdentity(repo, directory, ref string) string {
	if repo == "" {
		return ""
	}
	return repo + "|" + directory + "|" + ref
}

// Parse returns each subpackage whose Kptfile decodes, with its upstream when it has a git upstream
// lock, and the sorted directories of subpackage Kptfiles that fail to decode.
func Parse(resources map[string]string) (subpackages []Subpackage, unparsed []string) {
	for key, content := range resources {
		// Skip the root Kptfile and any file that is not a Kptfile.
		dir, ok := strings.CutSuffix(key, "/"+kptfilev1.KptFileName)
		if !ok || dir == "" {
			continue
		}
		kf, err := kptfileutil.DecodeKptfile(strings.NewReader(content))
		if err != nil {
			unparsed = append(unparsed, dir)
			continue
		}
		sp := Subpackage{Path: dir}
		// Without a git upstream lock, the subpackage is local.
		if kf.UpstreamLock != nil && kf.UpstreamLock.Git != nil {
			lock := *kf.UpstreamLock
			sp.UpstreamLock = &lock
			if kf.Upstream != nil && kf.Upstream.Ref != nil {
				sp.UpstreamName = kf.Upstream.Ref.Name
			}
		}
		subpackages = append(subpackages, sp)
	}
	sort.Strings(unparsed)
	return subpackages, unparsed
}

// Finalize keeps the previous entry of each unparsed subpackage, sorts by path, and caps the list at
// MaxListed. It returns the capped list and the number of subpackages before the cap. A bad Kptfile
// edit therefore cannot drop a recorded upstream.
func Finalize[T any](parsed, previous []T, unparsed []string, path func(T) string) ([]T, int) {
	out := append([]T(nil), parsed...)
	if len(unparsed) > 0 {
		pending := make(map[string]bool, len(unparsed))
		for _, dir := range unparsed {
			pending[dir] = true
		}
		for _, p := range parsed {
			delete(pending, path(p))
		}
		for _, p := range previous {
			if pending[path(p)] {
				out = append(out, p)
			}
		}
	}
	// Sort before the cap, so the cut always drops the same entries.
	sort.Slice(out, func(i, j int) bool { return path(out[i]) < path(out[j]) })
	total := len(out)
	if total > MaxListed {
		out = out[:MaxListed]
	}
	return out, total
}
