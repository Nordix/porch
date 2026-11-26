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

package packagerevision

import (
	"context"
	"errors"
	"testing"
	"time"

	kptfilev1 "github.com/kptdev/kpt/api/kptfile/v1"
	"github.com/kptdev/porch/api/porch/key"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	mockclient "github.com/kptdev/porch/test/mockery/mocks/external/sigs.k8s.io/controller-runtime/pkg/client"
	mockrepository "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/repository"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TestCreateMainPackageRevision_MetadataErrorIsWrapped checks that a failed
// metadata apply on the refresh path is returned with context, so the caller
// requeues and the status is not refreshed against stale metadata.
func TestCreateMainPackageRevision_MetadataErrorIsWrapped(t *testing.T) {
	ctx := context.Background()
	repoKey := key.RepositoryKey{Namespace: "default", Name: "my-repo"}

	publishedPR := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "pub-pr", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "main",
		},
		Status: porchv1alpha2.PackageRevisionStatus{Revision: 2},
	}

	mockClient := mockclient.NewMockClient(t)
	mockCache := mockrepository.NewMockContentCache(t)
	mockCache.EXPECT().GetMainPackageContent(mock.Anything, repoKey, "my-pkg", "main").
		Return(mockMainContent(t), nil)

	mockClient.EXPECT().Get(mock.Anything, mock.Anything, mock.AnythingOfType("*v1alpha1.Repository")).
		Return(errors.New("no repo")).Maybe()

	existing := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo.my-pkg.main", Namespace: "default"},
		Spec:       porchv1alpha2.PackageRevisionSpec{Lifecycle: porchv1alpha2.PackageRevisionLifecyclePublished},
	}
	mockClient.EXPECT().Get(mock.Anything, types.NamespacedName{Namespace: "default", Name: "my-repo.my-pkg.main"},
		mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *existing
		}).Return(nil)
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"),
		client.Apply, client.FieldOwner(fieldManagerPRControllerMainMeta), client.ForceOwnership).
		Return(errors.New("metadata apply failed"))

	r := newTestReconciler(mockClient, mockCache)
	err := r.createMainPackageRevision(ctx, publishedPR, repoKey)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unable to update main PackageRevision metadata")
	assert.Contains(t, err.Error(), "metadata apply failed")
}

// TestCreateMainPackageRevision_RefreshesSubpackages checks that a publish writes main's subpackages
// from the new branch head, so a subpackage removed by a later revision is dropped.
func TestCreateMainPackageRevision_RefreshesSubpackages(t *testing.T) {
	ctx := context.Background()
	repoKey := key.RepositoryKey{Namespace: "default", Name: "my-repo"}
	publishedPR := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "pub-pr", Namespace: "default"},
		Spec:       porchv1alpha2.PackageRevisionSpec{PackageName: "my-pkg", RepositoryName: "my-repo", WorkspaceName: "v3"},
		Status:     porchv1alpha2.PackageRevisionStatus{Revision: 3},
	}

	mainContent := mockrepository.NewMockPackageContent(t)
	mainContent.EXPECT().Key().Return(key.PackageRevisionKey{
		PkgKey:        key.PackageKey{RepoKey: repoKey, Package: "my-pkg"},
		Revision:      -1,
		WorkspaceName: "main",
	})
	mainContent.EXPECT().GetCommitInfo().Return(time.Time{}, "")
	mainContent.EXPECT().GetLock(mock.Anything).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, nil)
	mainContent.EXPECT().GetUpstreamLock(mock.Anything).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, nil)
	mainContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{
		"Kptfile":         "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: my-pkg\n",
		"network/Kptfile": subpackageKptfile("vendor.v2", "https://example.com/vendor.git", "net", "v2", "ccc"),
	}, nil)
	mockCache := mockrepository.NewMockContentCache(t)
	mockCache.EXPECT().GetMainPackageContent(mock.Anything, repoKey, "my-pkg", "v3").Return(mainContent, nil)

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, mock.Anything, mock.AnythingOfType("*v1alpha1.Repository")).
		Return(errors.New("no repo"))
	// main previously recorded a subpackage that the new head no longer has.
	existing := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo.my-pkg.main", Namespace: "default"},
		Spec:       porchv1alpha2.PackageRevisionSpec{Lifecycle: porchv1alpha2.PackageRevisionLifecyclePublished},
		Status: porchv1alpha2.PackageRevisionStatus{Subpackages: []porchv1alpha2.Subpackage{
			{Path: "old", UpstreamName: "vendor.v1"},
		}, SubpackageCount: 1},
	}
	mockClient.EXPECT().Get(mock.Anything, types.NamespacedName{Namespace: "default", Name: "my-repo.my-pkg.main"},
		mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *existing
		}).Return(nil)
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"),
		client.Apply, client.FieldOwner(fieldManagerPRControllerMainMeta), client.ForceOwnership).Return(nil)
	captured := captureStatusPatch(t, mockClient)

	r := newTestReconciler(mockClient, mockCache)
	require.NoError(t, r.createMainPackageRevision(ctx, publishedPR, repoKey))

	require.Len(t, captured.Subpackages, 1)
	assert.Equal(t, "network", captured.Subpackages[0].Path)
	assert.Equal(t, "vendor.v2", captured.Subpackages[0].UpstreamName)
	assert.Equal(t, 1, captured.SubpackageCount)
}

// TestMainPlaceholderRecordsSubpackages checks that a reconcile of the main placeholder
// (Revision -1) also records its subpackages from its own content.
func TestMainPlaceholderRecordsSubpackages(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	captured := captureStatusPatch(t, mockClient)
	r := &PackageRevisionReconciler{Client: mockClient}

	content := mockrepository.NewMockPackageContent(t)
	content.EXPECT().Key().Return(key.PackageRevisionKey{
		PkgKey:        key.PackageKey{RepoKey: key.RepositoryKey{Namespace: "default", Name: "my-repo"}, Package: "parent-pkg"},
		Revision:      -1,
		WorkspaceName: "main",
	})
	content.EXPECT().Lifecycle(mock.Anything).Return("Published")
	content.EXPECT().GetCommitInfo().Return(time.Time{}, "")
	content.EXPECT().GetLock(mock.Anything).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, nil)
	content.EXPECT().GetUpstreamLock(mock.Anything).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, nil)
	content.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{
		"network/Kptfile": subpackageKptfile("vendor.v1", "https://example.com/vendor.git", "net", "v1", "bbb"),
	}, nil)

	pr := basePR()
	pr.Spec.WorkspaceName = "main"
	pr.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecyclePublished
	pr.Status.Revision = -1

	r.updateStatus(t.Context(), pr, content, "", "")

	require.Len(t, captured.Subpackages, 1)
	assert.Equal(t, "network", captured.Subpackages[0].Path)
	assert.Equal(t, "vendor.v1", captured.Subpackages[0].UpstreamName)
}
