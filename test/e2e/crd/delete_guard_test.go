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

package crd

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Upstream delete guard. A subpackage cloned from a published in-cluster PackageRevision records
// that upstream on the dependent's status. A whole-package dependent references it by name in the
// spec, or by its root upstream lock (copies, main, discovered packages, git URL clones).
// Deleting the upstream is refused while a live dependent still references it. The guard reads
// the dependents from the controller cache, so a deleted dependent never blocks.
var _ = Describe("Upstream delete guard", Ordered, Label("lifecycle", "delete-guard"), func() {
	var env *testEnv

	BeforeAll(func() {
		env = sharedEnv()
	})

	It("records a subpackage dependency on the dependent's status", func() {
		const (
			repo = "dg-bidir"
			dir  = "network"
		)
		guardSetupRepo(env, repo)

		upstream := guardPublishedUpstream(env, repo, "vendor-a", "v1")
		parent := createSubpkgPR(env, repo, "consumer-a", "v1")
		DeferCleanup(deletePackageIfPresent, env.Ctx, parent)

		By("cloning the published upstream into a subpackage")
		Expect(cloneSubpackage(env.Ctx, parent, upstream.Name, dir)).To(Succeed())
		waitForReady(env.Ctx, parent)

		By("recording the upstream on the dependent's status")
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(parent), parent)).To(Succeed())
			g.Expect(parent.Status.Subpackages).To(ContainElement(SatisfyAll(
				HaveField("Path", dir),
				HaveField("UpstreamName", upstream.Name),
			)))
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

	})

	It("blocks deleting an upstream that a subpackage still uses", func() {
		const (
			repo = "dg-blocks"
			dir  = "network"
		)
		guardSetupRepo(env, repo)

		upstream := guardPublishedUpstream(env, repo, "vendor-b", "v1")
		parent := createSubpkgPR(env, repo, "consumer-b", "v1")
		DeferCleanup(deletePackageIfPresent, env.Ctx, parent)

		Expect(cloneSubpackage(env.Ctx, parent, upstream.Name, dir)).To(Succeed())
		waitForReady(env.Ctx, parent)
		guardWaitForUse(env, upstream.Name, parent.Name, dir)

		By("attempting to delete the upstream")
		err := guardAttemptDelete(env.Ctx, upstream)
		Expect(err).To(HaveOccurred(), "deleting a referenced upstream must be refused")
		Expect(err.Error()).To(ContainSubstring("referenced by"))
		Expect(err.Error()).To(ContainSubstring(parent.Name))

		By("confirming the upstream still exists")
		Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(upstream), upstream)).To(Succeed())
	})

	It("allows deleting the upstream once the dependent is deleted", func() {
		const (
			repo = "dg-clears"
			dir  = "network"
		)
		guardSetupRepo(env, repo)

		upstream := guardPublishedUpstream(env, repo, "vendor-c", "v1")
		parent := createSubpkgPR(env, repo, "consumer-c", "v1")
		DeferCleanup(deletePackageIfPresent, env.Ctx, parent)

		Expect(cloneSubpackage(env.Ctx, parent, upstream.Name, dir)).To(Succeed())
		waitForReady(env.Ctx, parent)
		guardWaitForUse(env, upstream.Name, parent.Name, dir)

		By("deleting the dependent")
		deletePackage(env.Ctx, parent)

		By("deleting the upstream; the deleted dependent must not block")
		guardDeleteWhenFree(env.Ctx, upstream)
	})

	It("moves the dependency to the new upstream when a subpackage is upgraded", func() {
		const (
			repo = "dg-upgrade"
			dir  = "network"
		)
		guardSetupRepo(env, repo)

		v1 := guardPublishedUpstream(env, repo, "vendor-d", "v1")
		v2 := guardPublishedUpstream(env, repo, "vendor-d", "v2")
		parent := createSubpkgPR(env, repo, "consumer-d", "v1")
		DeferCleanup(deletePackageIfPresent, env.Ctx, parent)

		Expect(cloneSubpackage(env.Ctx, parent, v1.Name, dir)).To(Succeed())
		waitForReady(env.Ctx, parent)
		guardWaitForUse(env, v1.Name, parent.Name, dir)

		By("upgrading the subpackage from v1 to v2")
		Expect(upgradeSubpackage(env.Ctx, parent, v1.Name, v2.Name, dir)).To(Succeed())
		waitForReady(env.Ctx, parent)

		By("the dependent now records v2 and no longer v1")
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(parent), parent)).To(Succeed())
			g.Expect(parent.Status.Subpackages).To(ContainElement(SatisfyAll(
				HaveField("Path", dir),
				HaveField("UpstreamName", v2.Name),
			)))
			g.Expect(parent.Status.Subpackages).NotTo(ContainElement(HaveField("UpstreamName", v1.Name)))
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

		By("v1 is deletable once the dependent no longer records it")
		guardDeleteWhenFree(env.Ctx, v1)

		By("v2 is blocked by the dependent")
		guardWaitForUse(env, v2.Name, parent.Name, dir)
		err := guardAttemptDelete(env.Ctx, v2)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("referenced by"))
	})

	It("stays blocked until every dependent is gone", func() {
		const (
			repo = "dg-multi"
		)
		guardSetupRepo(env, repo)

		upstream := guardPublishedUpstream(env, repo, "vendor-e", "v1")
		first := createSubpkgPR(env, repo, "consumer-e1", "v1")
		DeferCleanup(deletePackageIfPresent, env.Ctx, first)
		second := createSubpkgPR(env, repo, "consumer-e2", "v1")
		DeferCleanup(deletePackageIfPresent, env.Ctx, second)

		Expect(cloneSubpackage(env.Ctx, first, upstream.Name, "a")).To(Succeed())
		waitForReady(env.Ctx, first)
		Expect(cloneSubpackage(env.Ctx, second, upstream.Name, "b")).To(Succeed())
		waitForReady(env.Ctx, second)
		guardWaitForUse(env, upstream.Name, first.Name, "a")
		guardWaitForUse(env, upstream.Name, second.Name, "b")

		By("deleting the first dependent")
		deletePackage(env.Ctx, first)

		By("the upstream stays blocked, and the remaining dependent is named")
		err := guardAttemptDelete(env.Ctx, upstream)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(second.Name))

		By("deleting the second dependent")
		deletePackage(env.Ctx, second)

		By("the upstream is now deletable")
		guardDeleteWhenFree(env.Ctx, upstream)
	})
})

// guardSetupRepo registers a dedicated gitea repo and its Repository, cleaned up after the test.
func guardSetupRepo(env *testEnv, repo string) {
	createGiteaRepo(repo)
	registerV1Alpha2Repo(env.Ctx, env.Namespace, repo)
	DeferCleanup(func() {
		cleanupRepo(env.Ctx, env.Namespace, repo)
		deleteGiteaRepo(repo)
	})
}

// guardPublishedUpstream creates an init'd package and publishes it, so it can be cloned from.
func guardPublishedUpstream(env *testEnv, repo, pkg, ws string) *porchv1alpha2.PackageRevision {
	pr := createSubpkgPR(env, repo, pkg, ws)
	DeferCleanup(deletePackageIfPresent, env.Ctx, pr)
	publishPackage(env.Ctx, pr)
	return pr
}

// guardAttemptDelete makes one attempt to delete a package, proposing deletion first when
// it is Published. It returns the first error from the webhook, or nil on success.
func guardAttemptDelete(ctx context.Context, pr *porchv1alpha2.PackageRevision) error {
	current := &porchv1alpha2.PackageRevision{}
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pr), current); err != nil {
		return err
	}
	if current.Spec.Lifecycle == porchv1alpha2.PackageRevisionLifecyclePublished {
		current.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecycleDeletionProposed
		if err := k8sClient.Update(ctx, current); err != nil {
			return err
		}
	}
	return k8sClient.Delete(ctx, current)
}

// guardDeleteWhenFree retries deletion until the webhook allows it, then waits for the object to go.
func guardDeleteWhenFree(ctx context.Context, pr *porchv1alpha2.PackageRevision) {
	Eventually(func(g Gomega) {
		g.Expect(guardAttemptDelete(ctx, pr)).To(Succeed())
	}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

	Eventually(func() bool {
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pr), pr)
		return apierrors.IsNotFound(err)
	}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(BeTrue())
}

// guardWaitForUse waits until the dependent records the upstream at path, so the delete guard sees it.
// A whole-package clone (empty path) is in the spec, so the guard sees it as soon as it is cached.
func guardWaitForUse(env *testEnv, upstreamName, dependentName, path string) {
	if path == "" {
		return
	}
	Eventually(func(g Gomega) {
		dep := &porchv1alpha2.PackageRevision{}
		g.Expect(k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: env.Namespace, Name: dependentName}, dep)).To(Succeed())
		g.Expect(dep.Status.Subpackages).To(ContainElement(SatisfyAll(
			HaveField("Path", path),
			HaveField("UpstreamName", upstreamName),
		)))
	}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
}

var _ = Describe("Upstream delete guard lifecycle edges", Ordered, Label("lifecycle", "delete-guard"), func() {
	var env *testEnv

	BeforeAll(func() {
		env = sharedEnv()
	})

	It("refuses to propose deletion of a referenced upstream, leaving it Published", func() {
		const (
			repo = "dg-propose"
			dir  = "network"
		)
		guardSetupRepo(env, repo)

		upstream := guardPublishedUpstream(env, repo, "vendor-f", "v1")
		parent := createSubpkgPR(env, repo, "consumer-f", "v1")
		DeferCleanup(deletePackageIfPresent, env.Ctx, parent)

		Expect(cloneSubpackage(env.Ctx, parent, upstream.Name, dir)).To(Succeed())
		waitForReady(env.Ctx, parent)
		guardWaitForUse(env, upstream.Name, parent.Name, dir)

		By("proposing deletion of the upstream on its own")
		current := &porchv1alpha2.PackageRevision{}
		Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(upstream), current)).To(Succeed())
		current.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecycleDeletionProposed
		err := k8sClient.Update(env.Ctx, current)
		Expect(err).To(HaveOccurred(), "proposing deletion of a referenced upstream must be refused")
		Expect(err.Error()).To(ContainSubstring("referenced by"))

		By("confirming the upstream is still Published")
		Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(upstream), current)).To(Succeed())
		Expect(current.Spec.Lifecycle).To(Equal(porchv1alpha2.PackageRevisionLifecyclePublished))
	})

	It("releases the upstream when its repository is removed along with the dependent", func() {
		const (
			repo = "dg-cascade"
			dir  = "network"
		)
		guardSetupRepo(env, repo)

		upstream := guardPublishedUpstream(env, repo, "vendor-g", "v1")
		parent := createSubpkgPR(env, repo, "consumer-g", "v1")
		DeferCleanup(deletePackageIfPresent, env.Ctx, parent)

		Expect(cloneSubpackage(env.Ctx, parent, upstream.Name, dir)).To(Succeed())
		waitForReady(env.Ctx, parent)
		guardWaitForUse(env, upstream.Name, parent.Name, dir)

		By("removing the repository, which removes its packages")
		cleanupRepo(env.Ctx, env.Namespace, repo)

		By("waiting for the dependent and then the upstream to be gone")
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(parent), parent))
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(BeTrue())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(upstream), upstream))
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(BeTrue())
	})

	It("records an external git dependency by locator on the dependent's status", func() {
		const (
			repo        = "dg-external"
			externalReg = "dg-external-src"
			dir         = "external-subpackage"
		)
		guardSetupRepo(env, repo)

		// The external upstream lives in its own registered repo, published via the normal flow.
		createGiteaRepo(externalReg)
		registerV1Alpha2Repo(env.Ctx, env.Namespace, externalReg)
		DeferCleanup(func() {
			cleanupRepo(env.Ctx, env.Namespace, externalReg)
			deleteGiteaRepo(externalReg)
		})
		externalPR := createSubpkgPR(env, externalReg, "ext-pkg", "v1")
		publishPackage(env.Ctx, externalPR)
		DeferCleanup(deletePackageIfPresent, env.Ctx, externalPR)

		parent := createSubpkgPR(env, repo, "consumer-h", "v1")
		DeferCleanup(deletePackageIfPresent, env.Ctx, parent)

		By("cloning the subpackage from the external git source by ref and directory")
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(parent), parent); err != nil {
				return err
			}
			parent.Spec.SubpackageOperation = &porchv1alpha2.SubpackageOperation{
				SubpackageDir: dir,
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					Type: porchv1alpha2.RepositoryTypeGit,
					Git: &porchv1alpha2.GitPackage{
						Repo:      giteaBaseURL() + "/porch/" + externalReg + ".git",
						Ref:       "ext-pkg/v1",
						Directory: "/ext-pkg",
					},
				},
			}
			return k8sClient.Update(env.Ctx, parent)
		})).To(Succeed())
		waitForReady(env.Ctx, parent)

		By("finding the locator recorded for the subpackage")
		var locator *porchv1alpha2.Locator
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(parent), parent)).To(Succeed())
			for _, up := range parent.Status.Subpackages {
				if up.Path == dir && up.UpstreamName == "" && up.UpstreamLock != nil {
					locator = up.UpstreamLock
				}
			}
			g.Expect(locator).NotTo(BeNil())
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

	})
})

var _ = Describe("Upstream delete guard under contention and rehoming", Ordered, Label("lifecycle", "delete-guard"), func() {
	var env *testEnv

	BeforeAll(func() {
		env = sharedEnv()
	})

	It("blocks the upstream with every concurrently cloned dependent and names them all", func() {
		const (
			repo      = "dg-concurrent"
			dependent = 6
		)
		guardSetupRepo(env, repo)

		upstream := guardPublishedUpstream(env, repo, "vendor-i", "v1")

		parents := make([]*porchv1alpha2.PackageRevision, dependent)
		for i := range parents {
			parents[i] = createSubpkgPR(env, repo, fmt.Sprintf("consumer-i%d", i), "v1")
			DeferCleanup(deletePackageIfPresent, env.Ctx, parents[i])
		}

		By("cloning the upstream into every dependent at the same time")
		errs := make(chan error, dependent)
		var wg sync.WaitGroup
		for i, parent := range parents {
			wg.Add(1)
			go func(i int, parent *porchv1alpha2.PackageRevision) {
				defer wg.Done()
				errs <- cloneSubpackage(env.Ctx, parent, upstream.Name, fmt.Sprintf("dir-%d", i))
			}(i, parent)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			Expect(err).NotTo(HaveOccurred())
		}

		By("waiting for every dependent to reference the upstream")
		for i, parent := range parents {
			waitForReady(env.Ctx, parent)
			guardWaitForUse(env, upstream.Name, parent.Name, fmt.Sprintf("dir-%d", i))
		}

		By("refusing the delete and naming every dependent")
		err := guardAttemptDelete(env.Ctx, upstream)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(fmt.Sprintf("referenced by %d downstream package(s)", dependent)))
		for _, parent := range parents {
			Expect(err.Error()).To(ContainSubstring(parent.Name))
		}
	})

	It("keeps the upstream blocked after its repository is rehomed", func() {
		const (
			repo      = "dg-rehome"
			divergent = "dg-rehome-div"
			dir       = "network"
		)
		guardSetupRepo(env, repo)

		upstream := guardPublishedUpstream(env, repo, "vendor-j", "v1")
		parent := createSubpkgPR(env, repo, "consumer-j", "v1")
		DeferCleanup(deletePackageIfPresent, env.Ctx, parent)

		Expect(cloneSubpackage(env.Ctx, parent, upstream.Name, dir)).To(Succeed())
		waitForReady(env.Ctx, parent)
		guardWaitForUse(env, upstream.Name, parent.Name, dir)

		By("creating an unrelated repository to rehome to")
		createGiteaRepo(divergent)
		DeferCleanup(deleteGiteaRepo, divergent)

		By("rehoming the repository to it; the commit hash check fails, but the CRD change sticks")
		rehomeRepo(env.Ctx, env.Namespace, repo, giteaRepoURL(divergent))
		waitForRepoError(env.Ctx, env.Namespace, repo, "not present in the history")

		By("confirming the upstream is still refused deletion, because identity is by name")
		err := guardAttemptDelete(env.Ctx, upstream)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("referenced by"))
	})
})

var _ = Describe("Upstream delete guard with an unparseable subpackage Kptfile", Ordered, Label("lifecycle", "delete-guard"), func() {
	var env *testEnv

	BeforeAll(func() {
		env = sharedEnv()
	})

	It("keeps the upstream blocked while the dependent's subpackage Kptfile is unparseable", func() {
		const (
			repo = "dg-badkptfile"
			dir  = "network"
		)
		guardSetupRepo(env, repo)

		upstream := guardPublishedUpstream(env, repo, "vendor-k", "v1")
		parent := createSubpkgPR(env, repo, "consumer-k", "v1")
		DeferCleanup(deletePackageIfPresent, env.Ctx, parent)

		Expect(cloneSubpackage(env.Ctx, parent, upstream.Name, dir)).To(Succeed())
		waitForReady(env.Ctx, parent)
		guardWaitForUse(env, upstream.Name, parent.Name, dir)

		By("breaking the subpackage Kptfile so it no longer parses")
		updatePRRResources(env.Ctx, env.Namespace, parent.Name, map[string]string{
			dir + "/Kptfile": "kind: [unterminated",
		})

		By("confirming the upstream is still refused deletion")
		Eventually(func(g Gomega) {
			err := guardAttemptDelete(env.Ctx, upstream)
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring("referenced by"))
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
	})
})

// The main placeholder tracks the git HEAD of the branch, so a subpackage cloned
// into a later revision stays in main's content after that revision is deleted.
// Publishing must refresh main's dependencies, or the upstream becomes deletable.
var _ = Describe("Upstream delete guard via the main placeholder", Ordered, Label("lifecycle", "delete-guard"), func() {
	var env *testEnv

	BeforeAll(func() {
		env = sharedEnv()
	})

	It("keeps the upstream blocked after the revision that cloned it is deleted", func() {
		const (
			repo = "dg-main"
			pkg  = "consumer-main"
			dir  = "network"
		)
		guardSetupRepo(env, repo)

		// The upstream is cleaned up with the repository: main keeps referencing it
		// until the repository, and with it the main placeholder, is removed.
		upstream := createSubpkgPR(env, repo, "vendor-main", "v1")
		publishPackage(env.Ctx, upstream)

		parent := createSubpkgPR(env, repo, pkg, "v1")
		DeferCleanup(deletePackageIfPresent, env.Ctx, parent)
		publishPackage(env.Ctx, parent)

		By("copying the parent to a second revision that clones the upstream")
		rev2 := createSubpkgCopy(env, repo, parent, "v2")
		DeferCleanup(deletePackageIfPresent, env.Ctx, rev2)
		waitForReady(env.Ctx, rev2)
		Expect(cloneSubpackage(env.Ctx, rev2, upstream.Name, dir)).To(Succeed())
		waitForReady(env.Ctx, rev2)
		waitForRendered(env.Ctx, rev2)

		By("publishing the second revision")
		publishPackage(env.Ctx, rev2)

		mainName := fmt.Sprintf("%s.%s.main", repo, pkg)
		By("waiting for the main placeholder to record the cloned upstream")
		main := &porchv1alpha2.PackageRevision{}
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: env.Namespace, Name: mainName}, main)).To(Succeed())
			g.Expect(main.Status.Subpackages).To(ContainElement(HaveField("UpstreamName", upstream.Name)))
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
		guardWaitForUse(env, upstream.Name, mainName, dir)

		By("deleting the second revision")
		deletePackage(env.Ctx, rev2)

		By("attempting to delete the upstream; main's content still clones it")
		err := guardAttemptDelete(env.Ctx, upstream)
		Expect(err).To(HaveOccurred(), "deleting an upstream still cloned by main must be refused")
		Expect(err.Error()).To(ContainSubstring("referenced by"))
		Expect(err.Error()).To(ContainSubstring(mainName))

		By("confirming the upstream still exists")
		Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(upstream), upstream)).To(Succeed())
	})
})

// Releasing an upstream from the main placeholder: once a later publish no longer
// clones it and the revisions that did are gone, main stops recording it.
var _ = Describe("Upstream delete guard release via the main placeholder", Ordered, Label("lifecycle", "delete-guard"), func() {
	var env *testEnv

	BeforeAll(func() {
		env = sharedEnv()
	})

	It("releases an upstream once a later publish upgrades the subpackage away from it", func() {
		const (
			repo = "dg-main-release"
			pkg  = "consumer-release"
			dir  = "network"
		)
		guardSetupRepo(env, repo)

		// The upstreams have no cleanup of their own: main keeps referencing upstream B
		// until the repository, and with it the main placeholder, is removed.
		upA := createSubpkgPR(env, repo, "vendor-ra", "v1")
		publishPackage(env.Ctx, upA)
		upB := createSubpkgPR(env, repo, "vendor-rb", "v1")
		publishPackage(env.Ctx, upB)

		parent := createSubpkgPR(env, repo, pkg, "v1")
		DeferCleanup(deletePackageIfPresent, env.Ctx, parent)
		publishPackage(env.Ctx, parent)

		mainName := fmt.Sprintf("%s.%s.main", repo, pkg)

		By("publishing a second revision that clones upstream A")
		rev2 := createSubpkgCopy(env, repo, parent, "v2")
		DeferCleanup(deletePackageIfPresent, env.Ctx, rev2)
		waitForReady(env.Ctx, rev2)
		Expect(cloneSubpackage(env.Ctx, rev2, upA.Name, dir)).To(Succeed())
		waitForReady(env.Ctx, rev2)
		waitForRendered(env.Ctx, rev2)
		publishPackage(env.Ctx, rev2)
		guardWaitForUse(env, upA.Name, mainName, dir)

		By("publishing a third revision that upgrades the subpackage to upstream B")
		rev3 := createSubpkgCopy(env, repo, rev2, "v3")
		DeferCleanup(deletePackageIfPresent, env.Ctx, rev3)
		waitForReady(env.Ctx, rev3)
		Expect(upgradeSubpackage(env.Ctx, rev3, upA.Name, upB.Name, dir)).To(Succeed())
		waitForReady(env.Ctx, rev3)
		waitForRendered(env.Ctx, rev3)
		publishPackage(env.Ctx, rev3)

		By("deleting the second revision, which still clones upstream A")
		deletePackage(env.Ctx, rev2)

		By("waiting for main to stop recording upstream A and record upstream B")
		Eventually(func(g Gomega) {
			main := &porchv1alpha2.PackageRevision{}
			g.Expect(k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: env.Namespace, Name: mainName}, main)).To(Succeed())
			g.Expect(main.Status.Subpackages).NotTo(ContainElement(HaveField("UpstreamName", upA.Name)))
			g.Expect(main.Status.Subpackages).To(ContainElement(HaveField("UpstreamName", upB.Name)))
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

		By("deleting upstream A, which no live package or main references")
		guardDeleteWhenFree(env.Ctx, upA)

		By("upstream B stays blocked by the third revision and main")
		guardWaitForUse(env, upB.Name, mainName, dir)
		err := guardAttemptDelete(env.Ctx, upB)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("referenced by"))
	})
})

// guardCloneWhole creates a PackageRevision that clones the whole upstream package.
func guardCloneWhole(env *testEnv, repo, pkg, ws, upstreamName string) *porchv1alpha2.PackageRevision {
	pr := newPackageRevision(env.Namespace, repo, pkg, ws, withCloneFromRef(upstreamName))
	Expect(k8sClient.Create(env.Ctx, pr)).To(Succeed())
	DeferCleanup(deletePackageIfPresent, env.Ctx, pr)
	return pr
}

// guardMain returns the main placeholder of pkg once it exists and records an upstream lock.
// It is deleted on cleanup before the upstreams registered earlier, since it blocks them.
func guardMain(env *testEnv, repo, pkg string) *porchv1alpha2.PackageRevision {
	main := &porchv1alpha2.PackageRevision{}
	main.Namespace = env.Namespace
	main.Name = fmt.Sprintf("%s.%s.main", repo, pkg)
	DeferCleanup(deletePackageIfPresent, env.Ctx, main.DeepCopy())
	guardWaitForLock(env, main.Name)
	Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(main), main)).To(Succeed())
	return main
}

// guardWaitForLock waits until the named revision records a root upstream lock, so the delete
// guard can find it by the upstream's locator.
func guardWaitForLock(env *testEnv, name string) {
	Eventually(func(g Gomega) {
		pr := &porchv1alpha2.PackageRevision{}
		g.Expect(k8sClient.Get(env.Ctx, client.ObjectKey{Namespace: env.Namespace, Name: name}, pr)).To(Succeed())
		g.Expect(pr.Status.UpstreamLock).NotTo(BeNil())
		g.Expect(pr.Status.UpstreamLock.Git).NotTo(BeNil())
	}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())
}

var _ = Describe("Upstream delete guard whole-package coverage", Ordered, Label("lifecycle", "delete-guard"), func() {
	var env *testEnv

	BeforeAll(func() {
		env = sharedEnv()
	})

	It("records the whole-package upstream lock on the dependent", func() {
		const repo = "dg-cov-whole"
		guardSetupRepo(env, repo)

		upstream := guardPublishedUpstream(env, repo, "vendor-w", "v1")
		dep := guardCloneWhole(env, repo, "consumer-w", "v1", upstream.Name)
		waitForReady(env.Ctx, dep)

		By("giving bottom-up the dependent's own upstream lock")
		Expect(dep.Status.UpstreamLock).NotTo(BeNil())
	})

	It("refuses DeletionProposed for a referenced upstream and leaves it Published", func() {
		const repo = "dg-cov-propose"
		guardSetupRepo(env, repo)

		upstream := guardPublishedUpstream(env, repo, "vendor-p", "v1")
		dep := guardCloneWhole(env, repo, "consumer-p", "v1", upstream.Name)
		waitForReady(env.Ctx, dep)
		guardWaitForUse(env, upstream.Name, dep.Name, "")

		By("proposing deletion of the referenced upstream")
		current := &porchv1alpha2.PackageRevision{}
		Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(upstream), current)).To(Succeed())
		current.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecycleDeletionProposed
		err := k8sClient.Update(env.Ctx, current)
		Expect(err).To(HaveOccurred(), "the proposal must be refused before the destructive step")
		Expect(err.Error()).To(ContainSubstring("referenced by"))

		By("the upstream stays Published, so no blocked version is left in DeletionProposed")
		Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(upstream), current)).To(Succeed())
		Expect(current.Spec.Lifecycle).To(Equal(porchv1alpha2.PackageRevisionLifecyclePublished))
	})

	It("blocks deleting a whole-package upstream until the dependent is deleted", func() {
		const repo = "dg-cov-blocks"
		guardSetupRepo(env, repo)

		upstream := guardPublishedUpstream(env, repo, "vendor-b", "v1")
		dep := guardCloneWhole(env, repo, "consumer-b", "v1", upstream.Name)
		waitForReady(env.Ctx, dep)
		guardWaitForUse(env, upstream.Name, dep.Name, "")

		By("refusing the delete and naming the whole-package dependent")
		err := guardAttemptDelete(env.Ctx, upstream)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("referenced by"))
		Expect(err.Error()).To(ContainSubstring(dep.Name))

		By("deleting the dependent")
		deletePackage(env.Ctx, dep)

		By("the upstream is deletable")
		guardDeleteWhenFree(env.Ctx, upstream)
	})

	It("keeps the old upstream blocked until the dependent is gone, and moves the dependency on upgrade", func() {
		const repo = "dg-cov-upgrade"
		guardSetupRepo(env, repo)

		v1 := guardPublishedUpstream(env, repo, "vendor-y", "v1")
		v2 := guardPublishedUpstream(env, repo, "vendor-y", "v2")
		dep := guardCloneWhole(env, repo, "consumer-y", "v1", v1.Name)
		waitForReady(env.Ctx, dep)
		guardWaitForUse(env, v1.Name, dep.Name, "")

		By("publishing the dependent, since an upgrade needs a published current package")
		publishPackage(env.Ctx, dep)
		main := guardMain(env, repo, "consumer-y")

		By("creating an upgrade of the dependent from v1 to v2")
		upgraded := newPackageRevision(env.Namespace, repo, "consumer-y", "v2",
			withUpgrade(v1.Name, v2.Name, dep.Name))
		Expect(k8sClient.Create(env.Ctx, upgraded)).To(Succeed())
		DeferCleanup(deletePackageIfPresent, env.Ctx, upgraded)
		waitForReady(env.Ctx, upgraded)

		By("the upgraded revision is recorded against v2")
		guardWaitForUse(env, v2.Name, upgraded.Name, "")

		By("v1 is still blocked by the original dependent")
		err := guardAttemptDelete(env.Ctx, v1)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(dep.Name))

		By("v2 is blocked by the upgraded revision")
		err = guardAttemptDelete(env.Ctx, v2)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(upgraded.Name))

		By("publishing the upgrade, so main moves to v2")
		publishPackage(env.Ctx, upgraded)
		Eventually(func(g Gomega) {
			err := guardAttemptDelete(env.Ctx, v1)
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).NotTo(ContainSubstring(main.Name))
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

		By("once the original dependent is gone, v1 is deletable")
		deletePackage(env.Ctx, dep)
		guardDeleteWhenFree(env.Ctx, v1)
	})

	It("keeps the upstream blocked by main after the clone revision is deleted", func() {
		const repo = "dg-cov-main"
		guardSetupRepo(env, repo)

		upstream := guardPublishedUpstream(env, repo, "vendor-m", "v1")
		dep := guardCloneWhole(env, repo, "consumer-m", "v1", upstream.Name)
		waitForReady(env.Ctx, dep)
		publishPackage(env.Ctx, dep)
		main := guardMain(env, repo, "consumer-m")

		By("deleting the only clone revision")
		deletePackage(env.Ctx, dep)

		By("main's Kptfile still records the upstream, so the delete is refused")
		err := guardAttemptDelete(env.Ctx, upstream)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(main.Name))

		By("deleting main releases the upstream")
		deletePackage(env.Ctx, main)
		guardDeleteWhenFree(env.Ctx, upstream)
	})

	It("keeps the upstream blocked by a copy of the clone", func() {
		const repo = "dg-cov-copy"
		guardSetupRepo(env, repo)

		upstream := guardPublishedUpstream(env, repo, "vendor-c", "v1")
		dep := guardCloneWhole(env, repo, "consumer-c", "v1", upstream.Name)
		waitForReady(env.Ctx, dep)
		publishPackage(env.Ctx, dep)
		guardMain(env, repo, "consumer-c")

		By("copying the clone to a new revision")
		cp := createSubpkgCopy(env, repo, dep, "v2")
		DeferCleanup(deletePackageIfPresent, env.Ctx, cp)
		guardWaitForLock(env, cp.Name)

		By("deleting the original clone revision")
		deletePackage(env.Ctx, dep)

		By("the copy still blocks the upstream")
		err := guardAttemptDelete(env.Ctx, upstream)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(cp.Name))
	})

	It("blocks an upstream cloned by git URL", func() {
		const repo = "dg-cov-giturl"
		guardSetupRepo(env, repo)

		upstream := guardPublishedUpstream(env, repo, "vendor-u", "v1")
		dep := newPackageRevision(env.Namespace, repo, "consumer-u", "v1")
		dep.Spec.Source = &porchv1alpha2.PackageSource{CloneFrom: &porchv1alpha2.UpstreamPackage{
			Type: porchv1alpha2.RepositoryTypeGit,
			Git: &porchv1alpha2.GitPackage{
				Repo:      giteaRepoURL(repo),
				Ref:       "vendor-u/v1",
				Directory: "/vendor-u",
				SecretRef: porchv1alpha2.SecretRef{Name: repo + "-auth"},
			},
		}}
		Expect(k8sClient.Create(env.Ctx, dep)).To(Succeed())
		DeferCleanup(deletePackageIfPresent, env.Ctx, dep)
		waitForReady(env.Ctx, dep)
		guardWaitForLock(env, dep.Name)

		By("refusing the delete and naming the git URL clone")
		err := guardAttemptDelete(env.Ctx, upstream)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(dep.Name))

		By("deleting the clone releases the upstream")
		deletePackage(env.Ctx, dep)
		guardDeleteWhenFree(env.Ctx, upstream)
	})
})

var _ = Describe("Upstream delete guard subpackage release", Ordered, Label("lifecycle", "delete-guard"), func() {
	var env *testEnv

	BeforeAll(func() {
		env = sharedEnv()
	})

	It("releases the upstream once the subpackage's files are removed from the dependent", func() {
		const (
			repo = "dg-cov-remove"
			dir  = "network"
		)
		guardSetupRepo(env, repo)

		upstream := guardPublishedUpstream(env, repo, "vendor-r", "v1")
		parent := createSubpkgPR(env, repo, "consumer-r", "v1")
		DeferCleanup(deletePackageIfPresent, env.Ctx, parent)

		Expect(cloneSubpackage(env.Ctx, parent, upstream.Name, dir)).To(Succeed())
		waitForReady(env.Ctx, parent)
		guardWaitForUse(env, upstream.Name, parent.Name, dir)

		By("removing the subpackage's files from the dependent")
		resources := getPRRResources(env.Ctx, env.Namespace, parent.Name)
		kept := map[string]string{}
		for path, content := range resources {
			if !strings.HasPrefix(path, dir+"/") {
				kept[path] = content
			}
		}
		replacePRRResources(env.Ctx, env.Namespace, parent.Name, kept)

		By("the dependent no longer records the subpackage upstream")
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(parent), parent)).To(Succeed())
			g.Expect(parent.Status.Subpackages).To(BeEmpty())
		}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(Succeed())

		By("the upstream is deletable")
		guardDeleteWhenFree(env.Ctx, upstream)
	})
})

// The subpackage delete guard reads the controller's cache index, which can lag the API server. This spec
// measures the gap rather than asserting it: a delete attempted right after a subpackage clone may be
// accepted, and the clone becomes visible to the guard after a short delay. The numbers go to
// GinkgoWriter. Run it with -ginkgo.label-filter=delete-guard-race.
var _ = Describe("Upstream delete guard race window", Ordered, Label("delete-guard-race"), func() {
	var env *testEnv

	BeforeAll(func() {
		if os.Getenv("E2E_RACE") != "1" {
			Skip("race-window measurement is optional; set E2E_RACE=1 to run it")
		}
		env = sharedEnv()
	})

	It("measures how long a fresh subpackage clone takes to reach the delete guard", func() {
		const (
			repo       = "dg-race"
			iterations = 10
		)
		guardSetupRepo(env, repo)

		accepted := 0
		var visible []time.Duration
		for i := range iterations {
			upstream := createSubpkgPR(env, repo, fmt.Sprintf("vendor-r%d", i), "v1")
			publishPackage(env.Ctx, upstream)
			parent := createSubpkgPR(env, repo, fmt.Sprintf("consumer-r%d", i), "v1")

			start := time.Now()
			Expect(cloneSubpackage(env.Ctx, parent, upstream.Name, "network")).To(Succeed())

			// A delete attempted right after the clone is the racing case.
			if err := guardAttemptDelete(env.Ctx, upstream); err == nil {
				// The guard let it through, so the upstream is already going. Wait for it to be gone.
				accepted++
				fmt.Fprintf(GinkgoWriter, "iteration %d: delete accepted inside the window\n", i)
				Eventually(func() bool {
					err := k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(upstream), upstream)
					return apierrors.IsNotFound(err)
				}).WithTimeout(defaultTimeout).WithPolling(defaultInterval).Should(BeTrue())
				deletePackageIfPresent(env.Ctx, parent)
				continue
			}

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(env.Ctx, client.ObjectKeyFromObject(parent), parent)).To(Succeed())
				g.Expect(parent.Status.Subpackages).To(ContainElement(HaveField("UpstreamName", upstream.Name)))
			}).WithTimeout(defaultTimeout).WithPolling(10 * time.Millisecond).Should(Succeed())
			visible = append(visible, time.Since(start))

			deletePackageIfPresent(env.Ctx, parent)
			guardDeleteWhenFree(env.Ctx, upstream)
		}

		sort.Slice(visible, func(a, b int) bool { return visible[a] < visible[b] })
		fmt.Fprintf(GinkgoWriter, "race window: %d of %d immediate deletes accepted\n", accepted, iterations)
		if len(visible) > 0 {
			fmt.Fprintf(GinkgoWriter, "clone to guard-visible: p50=%s max=%s (over %d refused cases)\n",
				visible[len(visible)/2], visible[len(visible)-1], len(visible))
		}
	})
})
