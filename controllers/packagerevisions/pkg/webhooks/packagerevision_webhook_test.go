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

package webhooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/kptdev/porch/api/porch/v1alpha2"
	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	"github.com/kptdev/porch/pkg/lifecycle"
	"github.com/kptdev/porch/pkg/subpackages"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	admissionv1 "k8s.io/api/admission/v1"
)

// TestUnmarshalPackageRevisionEdgeCases tests JSON unmarshaling with edge cases.
func TestUnmarshalPackageRevisionEdgeCases(t *testing.T) {
	tests := []struct {
		name     string
		rawBytes []byte
		wantErr  bool
	}{
		{
			name:     "valid object",
			rawBytes: []byte(`{"apiVersion":"porch.kpt.dev/v1alpha2","kind":"PackageRevision","metadata":{"name":"test"}}`),
			wantErr:  false,
		},
		{
			name:     "empty bytes",
			rawBytes: []byte{},
			wantErr:  true,
		},
		{
			name:     "nil bytes",
			rawBytes: nil,
			wantErr:  true,
		},
		{
			name:     "malformed JSON",
			rawBytes: []byte(`{invalid json}`),
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pr := &v1alpha2.PackageRevision{}
			err := json.Unmarshal(tt.rawBytes, pr)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestSourceEqual tests source equality comparisons.
func TestSourceEqual(t *testing.T) {
	tests := []struct {
		name  string
		s1    *v1alpha2.PackageSource
		s2    *v1alpha2.PackageSource
		equal bool
	}{
		{
			name:  "both nil",
			s1:    nil,
			s2:    nil,
			equal: true,
		},
		{
			name:  "one nil one not",
			s1:    nil,
			s2:    &v1alpha2.PackageSource{},
			equal: false,
		},
		{
			name: "identical Init",
			s1: &v1alpha2.PackageSource{
				Init: &v1alpha2.PackageInitSpec{Description: "test", Keywords: []string{"a", "b"}, Site: "site"},
			},
			s2: &v1alpha2.PackageSource{
				Init: &v1alpha2.PackageInitSpec{Description: "test", Keywords: []string{"a", "b"}, Site: "site"},
			},
			equal: true,
		},
		{
			name: "different Init description",
			s1: &v1alpha2.PackageSource{
				Init: &v1alpha2.PackageInitSpec{Description: "test1"},
			},
			s2: &v1alpha2.PackageSource{
				Init: &v1alpha2.PackageInitSpec{Description: "test2"},
			},
			equal: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := sourceEqual(tt.s1, tt.s2)
			assert.Equal(t, tt.equal, result)
		})
	}
}

// TestContainsLifecycle tests lifecycle containment check.
func TestContainsLifecycle(t *testing.T) {
	tests := []struct {
		name       string
		lifecycles []v1alpha2.PackageRevisionLifecycle
		target     v1alpha2.PackageRevisionLifecycle
		contains   bool
	}{
		{
			name:       "empty list",
			lifecycles: []v1alpha2.PackageRevisionLifecycle{},
			target:     v1alpha2.PackageRevisionLifecycleDraft,
			contains:   false,
		},
		{
			name:       "target present",
			lifecycles: []v1alpha2.PackageRevisionLifecycle{v1alpha2.PackageRevisionLifecycleDraft},
			target:     v1alpha2.PackageRevisionLifecycleDraft,
			contains:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := containsLifecycle(tt.lifecycles, tt.target)
			assert.Equal(t, tt.contains, result)
		})
	}
}

// TestValidateRepositoryAnnotation tests repository annotation validation.
func TestValidateRepositoryAnnotation(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	tests := []struct {
		name    string
		setup   func() (client.Reader, *v1alpha2.PackageRevision)
		wantErr bool
	}{
		{
			name: "valid repository with annotation",
			setup: func() (client.Reader, *v1alpha2.PackageRevision) {
				repo := &configapi.Repository{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-repo",
						Namespace: "default",
						Annotations: map[string]string{
							configapi.AnnotationKeyV1Alpha2Migration: configapi.AnnotationValueMigrationEnabled,
						},
					},
				}
				client := newFakeClientBuilder().WithScheme(scheme).WithObjects(repo).Build()
				pr := &v1alpha2.PackageRevision{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
					Spec:       v1alpha2.PackageRevisionSpec{RepositoryName: "test-repo"},
				}
				return client, pr
			},
			wantErr: false,
		},
		{
			name: "repository not found",
			setup: func() (client.Reader, *v1alpha2.PackageRevision) {
				client := newFakeClientBuilder().WithScheme(scheme).Build()
				pr := &v1alpha2.PackageRevision{
					ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
					Spec:       v1alpha2.PackageRevisionSpec{RepositoryName: "nonexistent"},
				}
				return client, pr
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, pr := tt.setup()
			validator := NewPackageRevisionValidator(client, lifecycle.Options{AllowDirectPublicationFromDraft: true})
			err := validator.validateRepositoryAnnotation(context.Background(), pr)

			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestValidateLifecycleTransition tests lifecycle transition validation.
func TestValidateLifecycleTransition(t *testing.T) {
	tests := []struct {
		name    string
		policy  lifecycle.Options
		from    v1alpha2.PackageRevisionLifecycle
		to      v1alpha2.PackageRevisionLifecycle
		wantErr bool
	}{
		{
			name:    "Draft to Proposed - valid",
			policy:  lifecycle.Options{},
			from:    v1alpha2.PackageRevisionLifecycleDraft,
			to:      v1alpha2.PackageRevisionLifecycleProposed,
			wantErr: false,
		},
		{
			name:    "Draft to Published - valid when enabled",
			policy:  lifecycle.Options{AllowDirectPublicationFromDraft: true},
			from:    v1alpha2.PackageRevisionLifecycleDraft,
			to:      v1alpha2.PackageRevisionLifecyclePublished,
			wantErr: false,
		},
		{
			name:    "Draft to Published - invalid when disabled",
			policy:  lifecycle.Options{},
			from:    v1alpha2.PackageRevisionLifecycleDraft,
			to:      v1alpha2.PackageRevisionLifecyclePublished,
			wantErr: true,
		},
		{
			name:    "Proposed to Published - valid",
			policy:  lifecycle.Options{},
			from:    v1alpha2.PackageRevisionLifecycleProposed,
			to:      v1alpha2.PackageRevisionLifecyclePublished,
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			validator := NewPackageRevisionValidator(nil, tt.policy)
			err := validator.validateLifecycleTransition(tt.from, tt.to)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestValidateRenderRacePrevention tests render race prevention.
func TestValidateRenderRacePrevention(t *testing.T) {
	validator := NewPackageRevisionValidator(nil, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	tests := []struct {
		name    string
		pr      *v1alpha2.PackageRevision
		wantErr bool
	}{
		{
			name: "rendering in progress",
			pr: &v1alpha2.PackageRevision{
				Status: v1alpha2.PackageRevisionStatus{
					RenderingPrrResourceVersion: "v1",
				},
			},
			wantErr: true,
		},
		{
			name: "render complete",
			pr: &v1alpha2.PackageRevision{
				Status: v1alpha2.PackageRevisionStatus{
					ObservedPrrResourceVersion: "v1",
				},
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						v1alpha2.AnnotationRenderRequest: "v1",
					},
				},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validator.validateRenderRacePrevention(tt.pr)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestValidateImmutableFields tests immutable field validation.
func TestValidateImmutableFields(t *testing.T) {
	validator := NewPackageRevisionValidator(nil, lifecycle.Options{AllowDirectPublicationFromDraft: true})
	basePR := &v1alpha2.PackageRevision{
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
		},
	}

	tests := []struct {
		name    string
		oldPR   *v1alpha2.PackageRevision
		newPR   *v1alpha2.PackageRevision
		wantErr bool
	}{
		{
			name:    "no changes",
			oldPR:   basePR,
			newPR:   basePR,
			wantErr: false,
		},
		{
			name:  "repository changed",
			oldPR: basePR,
			newPR: &v1alpha2.PackageRevision{
				Spec: v1alpha2.PackageRevisionSpec{
					RepositoryName: "repo2",
					PackageName:    "pkg",
					WorkspaceName:  "ws",
				},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validator.validateImmutableFields(tt.oldPR, tt.newPR)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestHandlePackageRevisionWebhookCreate tests CREATE operation handling.
func TestHandlePackageRevisionWebhookCreate(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "default",
			Annotations: map[string]string{
				configapi.AnnotationKeyV1Alpha2Migration: configapi.AnnotationValueMigrationEnabled,
			},
		},
	}
	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(repo).Build()
	validator := NewPackageRevisionValidator(client, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}
	rawBytes, _ := json.Marshal(pr)

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.True(t, resp.Allowed, "expected CREATE to be allowed: %s", resp.Result.Message)
}

// TestHandlePackageRevisionWebhookCreateMissingRepository tests CREATE rejection when repo not found.
func TestHandlePackageRevisionWebhookCreateMissingRepository(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	client := newFakeClientBuilder().WithScheme(scheme).Build()
	validator := NewPackageRevisionValidator(client, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "nonexistent",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}
	rawBytes, _ := json.Marshal(pr)

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, "not found")
}

// TestHandlePackageRevisionWebhookUpdate tests UPDATE operation handling.
func TestHandlePackageRevisionWebhookUpdate(t *testing.T) {
	oldPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	newPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleProposed,
		},
	}

	oldBytes, _ := json.Marshal(oldPR)
	newBytes, _ := json.Marshal(newPR)

	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), lifecycle.Options{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Update,
			OldObject: runtime.RawExtension{Raw: oldBytes},
			Object:    runtime.RawExtension{Raw: newBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.True(t, resp.Allowed, "expected UPDATE to be allowed: %s", resp.Result.Message)
}

// TestHandlePackageRevisionWebhookDelete tests DELETE operation handling.
func TestHandlePackageRevisionWebhookDelete(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)

	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default", UID: "uid-123"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	rawBytes, _ := json.Marshal(pr)
	validator := NewPackageRevisionValidator(newFakeClientBuilder().WithScheme(scheme).Build(), lifecycle.Options{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Delete,
			OldObject: runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.True(t, resp.Allowed)
}

// TestHandlePackageRevisionWebhookDeleteWithReference tests DELETE rejection when referenced by other packages.
func TestHandlePackageRevisionWebhookDeleteWithReference(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	prToDelete := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "upstream-pr", Namespace: "default", UID: "uid-upstream"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "upstream",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	// A downstream that clones the target by upstream reference DOES block its
	// deletion.
	dependentPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "downstream-pr", Namespace: "default", UID: "uid-downstream"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "downstream",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
			Source: &v1alpha2.PackageSource{
				CloneFrom: &v1alpha2.UpstreamPackage{
					UpstreamRef: &v1alpha2.PackageRevisionRef{Name: "upstream-pr"},
				},
			},
		},
	}

	rawBytes, _ := json.Marshal(prToDelete)

	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(dependentPR).Build()
	validator := NewPackageRevisionValidator(client, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Delete,
			OldObject: runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, "referenced")
}

// TestHandlePackageRevisionWebhookDeleteWithCopyFromDoesNotBlock verifies that a
// CopyFrom reference does NOT block deletion of the source. A copy produces a new
// revision of the same package rather than a downstream dependency, so copy
// references are not tracked.
func TestHandlePackageRevisionWebhookDeleteWithCopyFromDoesNotBlock(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	// The target is Draft so the only thing that could block deletion is a
	// reference; this isolates the CopyFrom behavior.
	prToDelete := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "upstream-pr", Namespace: "default", UID: "uid-upstream"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "upstream",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	copyPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "copy-pr", Namespace: "default", UID: "uid-copy"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "upstream",
			WorkspaceName:  "ws2",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
			Source: &v1alpha2.PackageSource{
				CopyFrom: &v1alpha2.PackageRevisionRef{Name: "upstream-pr"},
			},
		},
	}

	rawBytes, _ := json.Marshal(prToDelete)

	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(copyPR).Build()
	validator := NewPackageRevisionValidator(client, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Delete,
			OldObject: runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.True(t, resp.Allowed, "CopyFrom reference must not block deletion of the source")
}

// TestInitEqual tests PackageInitSpec equality.
func TestInitEqual(t *testing.T) {
	tests := []struct {
		name  string
		i1    *v1alpha2.PackageInitSpec
		i2    *v1alpha2.PackageInitSpec
		equal bool
	}{
		{
			name:  "both nil",
			i1:    nil,
			i2:    nil,
			equal: true,
		},
		{
			name:  "one nil one not",
			i1:    nil,
			i2:    &v1alpha2.PackageInitSpec{},
			equal: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := initEqual(tt.i1, tt.i2)
			assert.Equal(t, tt.equal, result)
		})
	}
}

// TestCloneFromEqual tests UpstreamPackage equality for CloneFrom.
func TestCloneFromEqual(t *testing.T) {
	tests := []struct {
		name  string
		c1    *v1alpha2.UpstreamPackage
		c2    *v1alpha2.UpstreamPackage
		equal bool
	}{
		{
			name:  "both nil",
			c1:    nil,
			c2:    nil,
			equal: true,
		},
		{
			name:  "one nil one not",
			c1:    nil,
			c2:    &v1alpha2.UpstreamPackage{},
			equal: false,
		},
		{
			name:  "identical UpstreamRef",
			c1:    &v1alpha2.UpstreamPackage{UpstreamRef: &v1alpha2.PackageRevisionRef{Name: "upstream"}},
			c2:    &v1alpha2.UpstreamPackage{UpstreamRef: &v1alpha2.PackageRevisionRef{Name: "upstream"}},
			equal: true,
		},
		{
			name:  "different UpstreamRef names",
			c1:    &v1alpha2.UpstreamPackage{UpstreamRef: &v1alpha2.PackageRevisionRef{Name: "upstream1"}},
			c2:    &v1alpha2.UpstreamPackage{UpstreamRef: &v1alpha2.PackageRevisionRef{Name: "upstream2"}},
			equal: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := cloneFromEqual(tt.c1, tt.c2)
			assert.Equal(t, tt.equal, result)
		})
	}
}

// TestUpgradeEqual tests PackageUpgradeSpec equality.
func TestUpgradeEqual(t *testing.T) {
	tests := []struct {
		name  string
		u1    *v1alpha2.PackageUpgradeSpec
		u2    *v1alpha2.PackageUpgradeSpec
		equal bool
	}{
		{
			name:  "both nil",
			u1:    nil,
			u2:    nil,
			equal: true,
		},
		{
			name:  "one nil one not",
			u1:    nil,
			u2:    &v1alpha2.PackageUpgradeSpec{},
			equal: false,
		},
		{
			name: "identical specs",
			u1: &v1alpha2.PackageUpgradeSpec{
				OldUpstream:    v1alpha2.PackageRevisionRef{Name: "old"},
				NewUpstream:    v1alpha2.PackageRevisionRef{Name: "new"},
				CurrentPackage: v1alpha2.PackageRevisionRef{Name: "current"},
				Strategy:       "fast-forward",
			},
			u2: &v1alpha2.PackageUpgradeSpec{
				OldUpstream:    v1alpha2.PackageRevisionRef{Name: "old"},
				NewUpstream:    v1alpha2.PackageRevisionRef{Name: "new"},
				CurrentPackage: v1alpha2.PackageRevisionRef{Name: "current"},
				Strategy:       "fast-forward",
			},
			equal: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := upgradeEqual(tt.u1, tt.u2)
			assert.Equal(t, tt.equal, result)
		})
	}
}

// TestHandleCreate tests Handle method with CREATE operation.
func TestHandleCreate(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "default",
			Annotations: map[string]string{
				configapi.AnnotationKeyV1Alpha2Migration: configapi.AnnotationValueMigrationEnabled,
			},
		},
	}
	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(repo).Build()
	validator := NewPackageRevisionValidator(client, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}
	rawBytes, _ := json.Marshal(pr)

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.True(t, resp.Allowed)
}

// TestHandleCreateEmptyObject tests Handle rejects empty CREATE object.
func TestHandleCreateEmptyObject(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), lifecycle.Options{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: []byte{}},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, "empty")
}

// TestHandleCreateMalformedJSON tests Handle rejects malformed CREATE JSON.
func TestHandleCreateMalformedJSON(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), lifecycle.Options{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: []byte(`{invalid}`)},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, "unmarshal")
}

// TestHandleUpdate tests Handle method with UPDATE operation.
func TestHandleUpdate(t *testing.T) {
	oldPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	newPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleProposed,
		},
	}

	oldBytes, _ := json.Marshal(oldPR)
	newBytes, _ := json.Marshal(newPR)

	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), lifecycle.Options{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Update,
			OldObject: runtime.RawExtension{Raw: oldBytes},
			Object:    runtime.RawExtension{Raw: newBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.True(t, resp.Allowed)
}

// TestHandleUpdateEmptyNewObject tests Handle rejects empty UPDATE new object.
func TestHandleUpdateEmptyNewObject(t *testing.T) {
	oldPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
	}
	oldBytes, _ := json.Marshal(oldPR)

	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), lifecycle.Options{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Update,
			OldObject: runtime.RawExtension{Raw: oldBytes},
			Object:    runtime.RawExtension{Raw: []byte{}},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, "empty")
}

// TestHandleUpdateValidTransition tests Handle allows valid UPDATE transition.
func TestHandleUpdateValidTransition(t *testing.T) {
	oldPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}
	newPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleProposed,
		},
	}
	oldBytes, _ := json.Marshal(oldPR)
	newBytes, _ := json.Marshal(newPR)

	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), lifecycle.Options{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Update,
			OldObject: runtime.RawExtension{Raw: oldBytes},
			Object:    runtime.RawExtension{Raw: newBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.True(t, resp.Allowed)
}

// TestHandleDelete tests Handle method with DELETE operation.
func TestHandleDelete(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)

	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default", UID: "uid-123"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	rawBytes, _ := json.Marshal(pr)
	validator := NewPackageRevisionValidator(newFakeClientBuilder().WithScheme(scheme).Build(), lifecycle.Options{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Delete,
			OldObject: runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.True(t, resp.Allowed)
}

// TestHandleDeleteEmptyObject tests Handle rejects empty DELETE object.
func TestHandleDeleteEmptyObject(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), lifecycle.Options{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Delete,
			OldObject: runtime.RawExtension{Raw: []byte{}},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, "empty")
}

// TestHandleUnknownOperation tests Handle allows unknown operations.
func TestHandleUnknownOperation(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), lifecycle.Options{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Connect,
			Object:    runtime.RawExtension{Raw: []byte(`{}`)},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.True(t, resp.Allowed)
}

// TestValidateCreateInvalidLifecycle tests ValidateCreate rejects invalid lifecycle for user-created packages.
func TestValidateCreateInvalidLifecycle(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), lifecycle.Options{AllowDirectPublicationFromDraft: true})

	// User-created package (has Source) with invalid lifecycle
	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecyclePublished,
			Source: &v1alpha2.PackageSource{
				Init: &v1alpha2.PackageInitSpec{Description: "test"},
			},
		},
	}

	_, err := validator.ValidateCreate(context.Background(), pr)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "Draft or Proposed")
}

// TestValidateCreateMissingLifecycle tests ValidateCreate rejects missing lifecycle for user-created packages.
func TestValidateCreateMissingLifecycle(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), lifecycle.Options{AllowDirectPublicationFromDraft: true})

	// User-created package (has Source) without lifecycle
	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Source: &v1alpha2.PackageSource{
				Init: &v1alpha2.PackageInitSpec{Description: "test"},
			},
		},
	}

	_, err := validator.ValidateCreate(context.Background(), pr)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "lifecycle is required")
}

// TestValidateCreateRepoDiscoveredPublished tests ValidateCreate allows Published for repo-discovered packages.
func TestValidateCreateRepoDiscoveredPublished(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "default",
			Annotations: map[string]string{
				configapi.AnnotationKeyV1Alpha2Migration: configapi.AnnotationValueMigrationEnabled,
			},
		},
	}
	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(repo).Build()
	validator := NewPackageRevisionValidator(client, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	// Repo-discovered package (Source=nil) with Published lifecycle
	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecyclePublished,
			// Source is nil - repo-discovered
		},
	}

	_, err := validator.ValidateCreate(context.Background(), pr)
	assert.NoError(t, err)
}

// TestValidateCreateRepoDiscoveredDeletionProposed tests ValidateCreate allows DeletionProposed for repo-discovered packages.
func TestValidateCreateRepoDiscoveredDeletionProposed(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "default",
			Annotations: map[string]string{
				configapi.AnnotationKeyV1Alpha2Migration: configapi.AnnotationValueMigrationEnabled,
			},
		},
	}
	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(repo).Build()
	validator := NewPackageRevisionValidator(client, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	// Repo-discovered package (Source=nil) with DeletionProposed lifecycle
	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDeletionProposed,
			// Source is nil - repo-discovered
		},
	}

	_, err := validator.ValidateCreate(context.Background(), pr)
	assert.NoError(t, err)
}

// TestValidateCreateUserCreatedDraft tests ValidateCreate accepts Draft for user-created packages.
func TestValidateCreateUserCreatedDraft(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "default",
			Annotations: map[string]string{
				configapi.AnnotationKeyV1Alpha2Migration: configapi.AnnotationValueMigrationEnabled,
			},
		},
	}
	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(repo).Build()
	validator := NewPackageRevisionValidator(client, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	// User-created package (has Source) with Draft lifecycle
	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws1",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
			Source: &v1alpha2.PackageSource{
				Init: &v1alpha2.PackageInitSpec{Description: "test"},
			},
		},
	}

	_, err := validator.ValidateCreate(context.Background(), pr)
	assert.NoError(t, err)
}

// TestValidateCreateUserCreatedProposed tests ValidateCreate accepts Proposed for user-created packages.
func TestValidateCreateUserCreatedProposed(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "default",
			Annotations: map[string]string{
				configapi.AnnotationKeyV1Alpha2Migration: configapi.AnnotationValueMigrationEnabled,
			},
		},
	}
	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(repo).Build()
	validator := NewPackageRevisionValidator(client, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	// User-created package (has Source) with Proposed lifecycle
	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws2",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleProposed,
			Source: &v1alpha2.PackageSource{
				Init: &v1alpha2.PackageInitSpec{Description: "test"},
			},
		},
	}

	_, err := validator.ValidateCreate(context.Background(), pr)
	assert.NoError(t, err)
}

// TestValidateCreateUserCreatedMissingRepository tests ValidateCreate rejects missing repository for user-created packages.
func TestValidateCreateUserCreatedMissingRepository(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	client := newFakeClientBuilder().WithScheme(scheme).Build()
	validator := NewPackageRevisionValidator(client, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	// User-created package with missing repository
	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "nonexistent",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
			Source: &v1alpha2.PackageSource{
				Init: &v1alpha2.PackageInitSpec{Description: "test"},
			},
		},
	}

	_, err := validator.ValidateCreate(context.Background(), pr)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "repository validation failed")
}

// TestValidateUpdateInvalidTransition tests ValidateUpdate rejects invalid lifecycle transition.
func TestValidateUpdateInvalidTransition(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), lifecycle.Options{AllowDirectPublicationFromDraft: true})

	oldPR := &v1alpha2.PackageRevision{
		Spec: v1alpha2.PackageRevisionSpec{Lifecycle: v1alpha2.PackageRevisionLifecyclePublished},
	}
	newPR := &v1alpha2.PackageRevision{
		Spec: v1alpha2.PackageRevisionSpec{Lifecycle: v1alpha2.PackageRevisionLifecycleDraft},
	}

	_, err := validator.ValidateUpdate(context.Background(), oldPR, newPR)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid transition")
}

// TestValidateUpdateNoLifecycleChange tests ValidateUpdate allows when lifecycle unchanged.
func TestValidateUpdateNoLifecycleChange(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), lifecycle.Options{AllowDirectPublicationFromDraft: true})

	oldPR := &v1alpha2.PackageRevision{
		Spec: v1alpha2.PackageRevisionSpec{Lifecycle: v1alpha2.PackageRevisionLifecycleDraft},
	}
	newPR := &v1alpha2.PackageRevision{
		Spec: v1alpha2.PackageRevisionSpec{Lifecycle: v1alpha2.PackageRevisionLifecycleDraft},
	}

	_, err := validator.ValidateUpdate(context.Background(), oldPR, newPR)
	assert.NoError(t, err)
}

// TestValidateWorkspaceUniqueness tests workspace uniqueness validation.
func TestValidateWorkspaceUniqueness(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)

	existingPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "existing-pr",
			Namespace: "default",
			Labels: map[string]string{
				v1alpha2.RepositoryLabelKey: "test-repo",
			},
		},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
		},
	}

	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(existingPR).Build()
	validator := NewPackageRevisionValidator(client, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	newPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
		},
	}

	err := validator.validateWorkspaceUniqueness(context.Background(), newPR)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "workspace")
}

// TestUnmarshalInto tests the unmarshalInto helper method.
func TestUnmarshalInto(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), lifecycle.Options{AllowDirectPublicationFromDraft: true})

	tests := []struct {
		name      string
		raw       []byte
		target    any
		fieldName string
		wantErr   bool
		errMsg    string
	}{
		{
			name:      "valid unmarshaling",
			raw:       []byte(`{"apiVersion":"porch.kpt.dev/v1alpha2","kind":"PackageRevision"}`),
			target:    &v1alpha2.PackageRevision{},
			fieldName: "test",
			wantErr:   false,
		},
		{
			name:      "empty bytes",
			raw:       []byte{},
			target:    &v1alpha2.PackageRevision{},
			fieldName: "test",
			wantErr:   true,
			errMsg:    "is empty",
		},
		{
			name:      "malformed JSON",
			raw:       []byte(`{invalid}`),
			target:    &v1alpha2.PackageRevision{},
			fieldName: "test",
			wantErr:   true,
			errMsg:    "failed to unmarshal",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := validator.unmarshalInto(tt.raw, tt.target, tt.fieldName)
			if tt.wantErr {
				require.NotNil(t, resp)
				assert.Contains(t, resp.Result.Message, tt.errMsg)
			} else {
				assert.Nil(t, resp)
			}
		})
	}
}

// TestUnmarshalPackageRevision tests the unmarshalPackageRevision helper method.
func TestUnmarshalPackageRevision(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), lifecycle.Options{AllowDirectPublicationFromDraft: true})

	tests := []struct {
		name      string
		raw       []byte
		fieldName string
		wantErr   bool
	}{
		{
			name:      "valid object",
			raw:       []byte(`{"apiVersion":"porch.kpt.dev/v1alpha2","kind":"PackageRevision","metadata":{"name":"test"}}`),
			fieldName: "test",
			wantErr:   false,
		},
		{
			name:      "empty bytes",
			raw:       []byte{},
			fieldName: "test",
			wantErr:   true,
		},
		{
			name:      "malformed JSON",
			raw:       []byte(`{invalid}`),
			fieldName: "test",
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pr, errResp := validator.unmarshalPackageRevision(tt.raw, tt.fieldName)
			if tt.wantErr {
				require.NotNil(t, errResp)
				assert.Nil(t, pr)
			} else {
				assert.Nil(t, errResp)
				require.NotNil(t, pr)
			}
		})
	}
}

// TestHandleCreateValid tests handleCreate with valid object.
func TestHandleCreateValid(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "default",
			Annotations: map[string]string{
				configapi.AnnotationKeyV1Alpha2Migration: configapi.AnnotationValueMigrationEnabled,
			},
		},
	}
	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(repo).Build()
	validator := NewPackageRevisionValidator(client, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}
	rawBytes, _ := json.Marshal(pr)

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.handleCreate(context.Background(), req)
	assert.True(t, resp.Allowed)
}

// TestHandleCreateValidationFails tests handleCreate when validation fails.
func TestHandleCreateValidationFails(t *testing.T) {
	client := newFakeClientBuilder().Build()
	validator := NewPackageRevisionValidator(client, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "nonexistent",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}
	rawBytes, _ := json.Marshal(pr)

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.handleCreate(context.Background(), req)
	assert.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, "not found")
}

// TestHandleUpdateValid tests handleUpdate with valid objects and transition.
func TestHandleUpdateValid(t *testing.T) {
	oldPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}
	newPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleProposed,
		},
	}

	oldBytes, _ := json.Marshal(oldPR)
	newBytes, _ := json.Marshal(newPR)

	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), lifecycle.Options{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Update,
			OldObject: runtime.RawExtension{Raw: oldBytes},
			Object:    runtime.RawExtension{Raw: newBytes},
		},
	}

	resp := validator.handleUpdate(context.Background(), req)
	assert.True(t, resp.Allowed)
}

// TestHandleUpdateImmutableFieldFails tests handleUpdate when immutable field changes.
func TestHandleUpdateImmutableFieldFails(t *testing.T) {
	oldPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}
	newPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "different-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	oldBytes, _ := json.Marshal(oldPR)
	newBytes, _ := json.Marshal(newPR)

	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), lifecycle.Options{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Update,
			OldObject: runtime.RawExtension{Raw: oldBytes},
			Object:    runtime.RawExtension{Raw: newBytes},
		},
	}

	resp := validator.handleUpdate(context.Background(), req)
	assert.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, "immutable")
}

// TestHandleDeleteValid tests handleDelete with valid object.
func TestHandleDeleteValid(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)

	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default", UID: "uid-123"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
		},
	}
	rawBytes, _ := json.Marshal(pr)

	validator := NewPackageRevisionValidator(newFakeClientBuilder().WithScheme(scheme).Build(), lifecycle.Options{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Delete,
			OldObject: runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.handleDelete(context.Background(), req)
	assert.True(t, resp.Allowed)
}

// TestHandleDeleteWithReference tests handleDelete rejects when referenced.
func TestHandleDeleteWithReference(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)

	prToDelete := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "upstream-pr", Namespace: "default", UID: "uid-upstream"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "upstream",
			WorkspaceName:  "ws",
		},
	}

	dependentPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "downstream-pr", Namespace: "default", UID: "uid-downstream"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "downstream",
			WorkspaceName:  "ws",
			Source: &v1alpha2.PackageSource{
				CloneFrom: &v1alpha2.UpstreamPackage{
					UpstreamRef: &v1alpha2.PackageRevisionRef{Name: "upstream-pr"},
				},
			},
		},
	}

	rawBytes, _ := json.Marshal(prToDelete)

	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(dependentPR).Build()
	validator := NewPackageRevisionValidator(client, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Delete,
			OldObject: runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.handleDelete(context.Background(), req)
	assert.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, "referenced")
}

// TestValidateCreateWithInvalidSourceReference tests that CREATE succeeds even with
// non-existent source references (source validation is deferred to controller).
func TestValidateCreateWithInvalidSourceReference(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "default",
			Annotations: map[string]string{
				configapi.AnnotationKeyV1Alpha2Migration: configapi.AnnotationValueMigrationEnabled,
			},
		},
	}
	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(repo).Build()
	validator := NewPackageRevisionValidator(client, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
			Source: &v1alpha2.PackageSource{
				CopyFrom: &v1alpha2.PackageRevisionRef{Name: "nonexistent-upstream"},
			},
		},
	}

	// Webhook allows CREATE (source validation is in controller, not webhook)
	_, err := validator.ValidateCreate(context.Background(), pr)
	assert.NoError(t, err)
}

// TestValidateUpdateBlocksProposedDuringRender prevents propose when render in progress.
func TestValidateUpdateBlocksProposedDuringRender(t *testing.T) {
	validator := NewPackageRevisionValidator(nil, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	oldPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			Lifecycle: v1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	newPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			Lifecycle: v1alpha2.PackageRevisionLifecycleProposed,
		},
		Status: v1alpha2.PackageRevisionStatus{
			RenderingPrrResourceVersion: "v1", // Render in progress
		},
	}

	_, err := validator.ValidateUpdate(context.Background(), oldPR, newPR)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "render race prevention")
}

// TestValidateUpdateBlocksPublishWhenVersionsMismatch blocks publish when render not observed.
func TestValidateUpdateBlocksPublishWhenVersionsMismatch(t *testing.T) {
	validator := NewPackageRevisionValidator(nil, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	oldPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			Lifecycle: v1alpha2.PackageRevisionLifecycleProposed,
		},
	}

	newPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			Annotations: map[string]string{
				v1alpha2.AnnotationRenderRequest: "v2",
			},
		},
		Spec: v1alpha2.PackageRevisionSpec{
			Lifecycle: v1alpha2.PackageRevisionLifecyclePublished,
		},
		Status: v1alpha2.PackageRevisionStatus{
			ObservedPrrResourceVersion: "v1", // Versions don't match - render not observed
		},
	}

	_, err := validator.ValidateUpdate(context.Background(), oldPR, newPR)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "render race prevention")
}

// TestValidateUpdateAllowsPublishWhenNoRenderInProgress allows publish when render not in progress.
func TestValidateUpdateAllowsPublishWhenNoRenderInProgress(t *testing.T) {
	validator := NewPackageRevisionValidator(nil, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	oldPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			Lifecycle: v1alpha2.PackageRevisionLifecycleProposed,
		},
	}

	newPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			Annotations: map[string]string{
				v1alpha2.AnnotationRenderRequest: "54321",
			},
		},
		Spec: v1alpha2.PackageRevisionSpec{
			Lifecycle: v1alpha2.PackageRevisionLifecyclePublished,
		},
		Status: v1alpha2.PackageRevisionStatus{
			RenderingPrrResourceVersion: "",      // No render in progress
			ObservedPrrResourceVersion:  "54321", // Matches annotation - render observed
		},
	}

	_, err := validator.ValidateUpdate(context.Background(), oldPR, newPR)
	assert.NoError(t, err)
}

// TestValidateUpdateSkipsRenderCheckForDraftTransitions skips render guard for draft.
func TestValidateUpdateSkipsRenderCheckForDraftTransitions(t *testing.T) {
	validator := NewPackageRevisionValidator(nil, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	oldPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			Lifecycle: v1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	newPR := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			Lifecycle: v1alpha2.PackageRevisionLifecycleDraft,
		},
		Status: v1alpha2.PackageRevisionStatus{
			RenderingPrrResourceVersion: "v1", // Even with render in progress
		},
	}

	_, err := validator.ValidateUpdate(context.Background(), oldPR, newPR)
	assert.NoError(t, err)
}

// TestValidateDeleteAllowsAllOnDeletionTimestamp tests ValidateDelete allows all deletes when marked for GC.
func TestValidateDeleteAllowsAllOnDeletionTimestamp(t *testing.T) {
	validator := NewPackageRevisionValidator(newFakeClientBuilder().Build(), lifecycle.Options{AllowDirectPublicationFromDraft: true})

	now := metav1.Now()

	lifecycles := []v1alpha2.PackageRevisionLifecycle{
		v1alpha2.PackageRevisionLifecycleDraft,
		v1alpha2.PackageRevisionLifecycleProposed,
		v1alpha2.PackageRevisionLifecyclePublished,
		v1alpha2.PackageRevisionLifecycleDeletionProposed,
	}

	for _, lc := range lifecycles {
		t.Run(string(lc), func(t *testing.T) {
			pr := &v1alpha2.PackageRevision{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "test-pr",
					Namespace:         "default",
					DeletionTimestamp: &now,
				},
				Spec: v1alpha2.PackageRevisionSpec{
					RepositoryName: "test-repo",
					PackageName:    "pkg",
					WorkspaceName:  "ws",
					Lifecycle:      lc,
				},
			}

			_, err := validator.ValidateDelete(context.Background(), pr)
			assert.NoError(t, err, "should allow deletion of %s when deletionTimestamp is set", lc)
		})
	}
}

// TestValidateDeleteDeletionProposedPackage tests ValidateDelete allows deletion of DeletionProposed packages.
func TestValidateDeleteDeletionProposedPackage(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	validator := NewPackageRevisionValidator(newFakeClientBuilder().WithScheme(scheme).Build(), lifecycle.Options{AllowDirectPublicationFromDraft: true})

	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDeletionProposed,
		},
	}

	_, err := validator.ValidateDelete(context.Background(), pr)
	assert.NoError(t, err)
}

// TestValidateDeleteDraftPackage tests ValidateDelete allows deletion of Draft packages.
func TestValidateDeleteDraftPackage(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	validator := NewPackageRevisionValidator(newFakeClientBuilder().WithScheme(scheme).Build(), lifecycle.Options{AllowDirectPublicationFromDraft: true})

	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	_, err := validator.ValidateDelete(context.Background(), pr)
	assert.NoError(t, err)
}

// TestValidateDeletePublishedPackageManualDelete tests ValidateDelete blocks manual deletion of Published packages.
// Published packages must transition to DeletionProposed first (lifecycle protection).
func TestValidateDeletePublishedPackageManualDelete(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "default",
		},
	}
	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(repo).Build()
	validator := NewPackageRevisionValidator(client, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	// Published package without DeletionTimestamp - direct delete should be rejected
	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecyclePublished,
		},
	}

	_, err := validator.ValidateDelete(context.Background(), pr)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "DeletionProposed")
}

// TestValidateDeletePublishedPackageCascadeDelete tests ValidateDelete allows cascade deletion of Published packages.
// When the owning Repository is being deleted, lifecycle protection is bypassed.
func TestValidateDeletePublishedPackageCascadeDelete(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	// Repository IS being deleted (has DeletionTimestamp and finalizer for fake client validation)
	now := metav1.Now()
	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-repo",
			Namespace:         "default",
			DeletionTimestamp: &now,
			Finalizers:        []string{"test.finalizer"}, // Required for fake client with DeletionTimestamp
		},
	}
	client := newFakeClientBuilder().WithScheme(scheme).WithObjects(repo).Build()
	validator := NewPackageRevisionValidator(client, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	// Published package — should be allowed because the owner repo is being deleted (cascade)
	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pr",
			Namespace: "default",
		},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecyclePublished,
		},
	}

	_, err := validator.ValidateDelete(context.Background(), pr)
	assert.NoError(t, err)
}

// TestValidateDeletePublishedPackageRepoGone tests ValidateDelete allows deletion when the owner repo is already gone.
func TestValidateDeletePublishedPackageRepoGone(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	// No repo object in the fake client — simulates repo already deleted
	client := newFakeClientBuilder().WithScheme(scheme).Build()
	validator := NewPackageRevisionValidator(client, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	// Published package whose repo no longer exists — should be allowed (orphan cleanup)
	pr := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pr",
			Namespace: "default",
		},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecyclePublished,
		},
	}

	_, err := validator.ValidateDelete(context.Background(), pr)
	assert.NoError(t, err)
}

// newFakeClientBuilder returns a fake client builder with the upstream name
// index registered, matching the cache index the controller sets up.
func newFakeClientBuilder() *fake.ClientBuilder {
	// WithIndex resolves the object's GVK against the default fake scheme, so the
	// porch types must be registered there first.
	_ = v1alpha2.AddToScheme(clientgoscheme.Scheme)
	// Same key functions as the controller's indexes.
	return fake.NewClientBuilder().
		WithIndex(&v1alpha2.PackageRevision{}, SubpackageUpstreamNameIndex, func(o client.Object) []string {
			return SubpackageUpstreamKeys(o.(*v1alpha2.PackageRevision))
		}).
		WithIndex(&v1alpha2.PackageRevision{}, UpstreamNameIndex, func(o client.Object) []string {
			return UpstreamKeys(o.(*v1alpha2.PackageRevision))
		})
}

func TestUpstreamKeys(t *testing.T) {
	lock := &v1alpha2.Locator{Git: &v1alpha2.GitLock{Repo: "http://gitea/blueprints.git", Directory: "/vendor", Ref: "vendor/v1"}}
	lockID := subpackages.GitIdentity("http://gitea/blueprints.git", "/vendor", "vendor/v1")

	tests := []struct {
		name string
		pr   *v1alpha2.PackageRevision
		want []string
	}{
		{name: "no source or lock", pr: &v1alpha2.PackageRevision{}, want: nil},
		{
			name: "clone by name",
			pr: &v1alpha2.PackageRevision{Spec: v1alpha2.PackageRevisionSpec{Source: &v1alpha2.PackageSource{
				CloneFrom: &v1alpha2.UpstreamPackage{UpstreamRef: &v1alpha2.PackageRevisionRef{Name: "vendor.v1"}},
			}}},
			want: []string{"vendor.v1"},
		},
		{
			name: "upgrade keys the new upstream only",
			pr: &v1alpha2.PackageRevision{Spec: v1alpha2.PackageRevisionSpec{Source: &v1alpha2.PackageSource{
				Upgrade: &v1alpha2.PackageUpgradeSpec{
					OldUpstream: v1alpha2.PackageRevisionRef{Name: "vendor.v1"},
					NewUpstream: v1alpha2.PackageRevisionRef{Name: "vendor.v2"},
				},
			}}},
			want: []string{"vendor.v2"},
		},
		{
			name: "copy without a lock has no key",
			pr: &v1alpha2.PackageRevision{Spec: v1alpha2.PackageRevisionSpec{Source: &v1alpha2.PackageSource{
				CopyFrom: &v1alpha2.PackageRevisionRef{Name: "source.v1"},
			}}},
			want: nil,
		},
		{
			name: "copy, main or discovered package keyed by its lock",
			pr:   &v1alpha2.PackageRevision{Status: v1alpha2.PackageRevisionStatus{UpstreamLock: lock}},
			want: []string{lockID},
		},
		{
			name: "clone by name keyed by name and lock",
			pr: &v1alpha2.PackageRevision{
				Spec: v1alpha2.PackageRevisionSpec{Source: &v1alpha2.PackageSource{
					CloneFrom: &v1alpha2.UpstreamPackage{UpstreamRef: &v1alpha2.PackageRevisionRef{Name: "vendor.v1"}},
				}},
				Status: v1alpha2.PackageRevisionStatus{UpstreamLock: lock},
			},
			want: []string{"vendor.v1", lockID},
		},
		{
			name: "lock without git has no key",
			pr:   &v1alpha2.PackageRevision{Status: v1alpha2.PackageRevisionStatus{UpstreamLock: &v1alpha2.Locator{}}},
			want: nil,
		},
		{
			name: "main placeholder has no key",
			pr:   &v1alpha2.PackageRevision{Status: v1alpha2.PackageRevisionStatus{Revision: -1, UpstreamLock: lock}},
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, UpstreamKeys(tt.pr))
		})
	}
}

func TestSubpackageUpstreamKeysSkipsMain(t *testing.T) {
	status := v1alpha2.PackageRevisionStatus{
		Subpackages:     []v1alpha2.Subpackage{{Path: "network", UpstreamName: "vendor.v1"}},
		SubpackageCount: 2,
	}
	pr := &v1alpha2.PackageRevision{Status: status}
	assert.Equal(t, []string{"vendor.v1", subpackages.TruncatedKey}, SubpackageUpstreamKeys(pr))

	pr.Status.Revision = -1
	assert.Nil(t, SubpackageUpstreamKeys(pr))
}

// TestHandlePackageRevisionWebhookDeleteWithUpgradeReference verifies that a package
// upgraded to the target as its new upstream blocks deletion of the target.
func TestHandlePackageRevisionWebhookDeleteWithUpgradeReference(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	target := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "upstream-v2", Namespace: "default", UID: "uid-target"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "upstream",
			WorkspaceName:  "v2",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}
	dependent := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "downstream-pr", Namespace: "default", UID: "uid-downstream"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "downstream",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
			Source: &v1alpha2.PackageSource{
				Upgrade: &v1alpha2.PackageUpgradeSpec{
					OldUpstream: v1alpha2.PackageRevisionRef{Name: "upstream-v1"},
					NewUpstream: v1alpha2.PackageRevisionRef{Name: "upstream-v2"},
				},
			},
		},
	}

	rawBytes, _ := json.Marshal(target)
	base := newFakeClientBuilder().WithScheme(scheme).WithObjects(dependent).Build()
	validator := NewPackageRevisionValidator(base, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Delete,
			OldObject: runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, "downstream-pr")
}

// TestHandlePackageRevisionWebhookDeleteSelfReferenceAllowed verifies that a package
// that names itself as its own upstream does not block its own deletion.
func TestHandlePackageRevisionWebhookDeleteSelfReferenceAllowed(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	self := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "self-pr", Namespace: "default", UID: "uid-self"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "self",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
			Source: &v1alpha2.PackageSource{
				CloneFrom: &v1alpha2.UpstreamPackage{
					UpstreamRef: &v1alpha2.PackageRevisionRef{Name: "self-pr"},
				},
			},
		},
	}

	rawBytes, _ := json.Marshal(self)
	base := newFakeClientBuilder().WithScheme(scheme).WithObjects(self).Build()
	validator := NewPackageRevisionValidator(base, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Delete,
			OldObject: runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.True(t, resp.Allowed)
}

// TestHandlePackageRevisionWebhookDeleteFailsClosedOnListError verifies that the
// delete is rejected when the dependents cannot be listed.
func TestHandlePackageRevisionWebhookDeleteFailsClosedOnListError(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	target := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "upstream-pr", Namespace: "default", UID: "uid-target"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "upstream",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	rawBytes, _ := json.Marshal(target)
	base := newFakeClientBuilder().WithScheme(scheme).Build()
	failing := interceptor.NewClient(base, interceptor.Funcs{
		List: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
			return errors.New("list unavailable")
		},
	})
	validator := NewPackageRevisionValidator(failing, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Delete,
			OldObject: runtime.RawExtension{Raw: rawBytes},
		},
	}

	resp := validator.Handle(context.Background(), req)
	assert.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, "cannot verify upstream references")
}

// TestValidateUpdateDeletionProposedBlockedByReference verifies that moving a
// referenced package to DeletionProposed is rejected before the destructive step.
func TestValidateUpdateDeletionProposedBlockedByReference(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	base := v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "upstream-pr", Namespace: "default", UID: "uid-upstream"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "upstream",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecyclePublished,
		},
	}
	proposed := base
	proposed.Spec.Lifecycle = v1alpha2.PackageRevisionLifecycleDeletionProposed

	dependent := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "downstream-pr", Namespace: "default", UID: "uid-downstream"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "downstream",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecycleDraft,
			Source: &v1alpha2.PackageSource{
				CloneFrom: &v1alpha2.UpstreamPackage{
					UpstreamRef: &v1alpha2.PackageRevisionRef{Name: "upstream-pr"},
				},
			},
		},
	}

	c := newFakeClientBuilder().WithScheme(scheme).WithObjects(dependent).Build()
	validator := NewPackageRevisionValidator(c, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	_, err := validator.ValidateUpdate(context.Background(), &base, &proposed)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot propose deletion")
	assert.Contains(t, err.Error(), "downstream-pr")
}

// TestValidateUpdateDeletionProposedAllowedWithoutReference verifies that a
// package with no dependents can still move to DeletionProposed.
func TestValidateUpdateDeletionProposedAllowedWithoutReference(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha2.AddToScheme(scheme)
	configapi.AddToScheme(scheme)

	base := v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "lonely-pr", Namespace: "default", UID: "uid-lonely"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo",
			PackageName:    "lonely",
			WorkspaceName:  "ws",
			Lifecycle:      v1alpha2.PackageRevisionLifecyclePublished,
		},
	}
	proposed := base
	proposed.Spec.Lifecycle = v1alpha2.PackageRevisionLifecycleDeletionProposed

	c := newFakeClientBuilder().WithScheme(scheme).WithObjects(&base).Build()
	validator := NewPackageRevisionValidator(c, lifecycle.Options{AllowDirectPublicationFromDraft: true})

	_, err := validator.ValidateUpdate(context.Background(), &base, &proposed)
	assert.NoError(t, err)
}

// TestFormatBlockersCapsList verifies that long blocker lists are capped with an overflow count.
func TestFormatBlockersCapsList(t *testing.T) {
	var all []string
	for i := 0; i < maxBlockersListed+5; i++ {
		all = append(all, "ns/pkg-"+strconv.Itoa(i))
	}
	got := formatBlockers(all, false)
	assert.Contains(t, got, "ns/pkg-0, ")
	assert.Contains(t, got, "ns/pkg-19")
	assert.NotContains(t, got, "ns/pkg-20")
	assert.Contains(t, got, "... (5 more)")

	assert.Equal(t, "ns/a, ns/b", formatBlockers([]string{"ns/a", "ns/b"}, false))

	capped := formatBlockers(all, true)
	assert.Contains(t, capped, "ns/pkg-19, ...")
	assert.NotContains(t, capped, "ns/pkg-20")
	assert.NotContains(t, capped, "more)", "a capped lookup has no exact overflow count")
	assert.Equal(t, "ns/a, ...", formatBlockers([]string{"ns/a"}, true))
}

// TestDeleteVerifiesSubpackageDependents checks the subpackage deletion guard against the
// subpackage upstreams recorded in each revision's status.
func TestDeleteVerifiesSubpackageDependents(t *testing.T) {
	const ns = "default"
	upstream := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "vendor.v1", Namespace: ns, UID: "uid-vendor"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo", PackageName: "vendor", WorkspaceName: "v1",
			Lifecycle: v1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	dependentWith := func(name string, ups ...v1alpha2.Subpackage) *v1alpha2.PackageRevision {
		return &v1alpha2.PackageRevision{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID("uid-" + name)},
			Spec: v1alpha2.PackageRevisionSpec{
				RepositoryName: "test-repo", PackageName: name, WorkspaceName: "ws",
				Lifecycle: v1alpha2.PackageRevisionLifecycleDraft,
			},
			Status: v1alpha2.PackageRevisionStatus{Subpackages: ups},
		}
	}
	network := func(name string) v1alpha2.Subpackage {
		return v1alpha2.Subpackage{Path: "network", UpstreamName: name}
	}
	vendorLock := &v1alpha2.Locator{Git: &v1alpha2.GitLock{Repo: "https://x", Directory: "vendor", Ref: "v1"}}

	tests := []struct {
		name    string
		objs    []client.Object
		wantErr string
	}{
		{
			name:    "live dependent references the upstream",
			objs:    []client.Object{upstream, dependentWith("custom-a", network("vendor.v1"))},
			wantErr: "custom-a (subpackage network)",
		},
		{
			name:    "dependent moved to another upstream is allowed",
			objs:    []client.Object{upstream, dependentWith("custom-a", network("vendor.v2"))},
			wantErr: "",
		},
		{
			name:    "no dependents",
			objs:    []client.Object{upstream},
			wantErr: "",
		},
		{
			name: "truncated dependent fails closed",
			objs: []client.Object{upstream, func() client.Object {
				d := dependentWith("custom-a", network("other"))
				d.Status.SubpackageCount = len(d.Status.Subpackages) + 1
				return d
			}()},
			wantErr: "custom-a",
		},
		{
			name:    "dependent referencing the upstream on another path is blocked",
			objs:    []client.Object{upstream, dependentWith("custom-a", v1alpha2.Subpackage{Path: "other", UpstreamName: "vendor.v1"})},
			wantErr: "custom-a (subpackage other)",
		},
		{
			name: "a local subpackage blocks nothing, and does not hide a real upstream",
			objs: []client.Object{upstream, dependentWith("custom-a",
				v1alpha2.Subpackage{Path: "local"}, network("vendor.v1"))},
			wantErr: "custom-a (subpackage network)",
		},
		{
			name:    "a dependent with only local subpackages is allowed",
			objs:    []client.Object{upstream, dependentWith("custom-a", v1alpha2.Subpackage{Path: "local"})},
			wantErr: "",
		},
		{
			name:    "unnamed dependent without a locator does not match",
			objs:    []client.Object{upstream, dependentWith("custom-a", v1alpha2.Subpackage{Path: "network"})},
			wantErr: "",
		},
		{
			name: "locator-recorded dependent matches the upstream's selfLock",
			objs: []client.Object{
				func() client.Object {
					u := upstream.DeepCopy()
					u.Status.SelfLock = vendorLock
					return u
				}(),
				dependentWith("custom-a", v1alpha2.Subpackage{Path: "network", UpstreamLock: vendorLock}),
			},
			wantErr: "custom-a (subpackage network)",
		},
		{
			name: "locator-recorded dependent for another repository is allowed",
			objs: []client.Object{
				func() client.Object {
					u := upstream.DeepCopy()
					u.Status.SelfLock = vendorLock
					return u
				}(),
				dependentWith("custom-a", v1alpha2.Subpackage{Path: "network",
					UpstreamLock: &v1alpha2.Locator{Git: &v1alpha2.GitLock{Repo: "https://other", Directory: "vendor", Ref: "v1"}}}),
			},
			wantErr: "",
		},
		{
			name: "a revision's own subpackage entry does not block its own delete",
			objs: []client.Object{
				func() client.Object {
					u := upstream.DeepCopy()
					u.Status.Subpackages = []v1alpha2.Subpackage{{Path: "network", UpstreamName: "vendor.v1"}}
					return u
				}(),
			},
			wantErr: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, v1alpha2.AddToScheme(scheme))
			c := newFakeClientBuilder().WithScheme(scheme).WithObjects(tt.objs...).Build()
			validator := NewPackageRevisionValidator(c, lifecycle.Options{})

			// Delete the upstream as it is stored in this test's fixtures, so its selfLock is
			// the one the check sees.
			target := upstream.DeepCopy()
			for _, o := range tt.objs {
				if pr, ok := o.(*v1alpha2.PackageRevision); ok && pr.Name == upstream.Name {
					target = pr.DeepCopy()
				}
			}
			_, err := validator.ValidateDelete(context.Background(), target)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

// TestDeleteVerifiesUpstreamLockDependents checks that whole-package dependents found by their
// root upstream lock block the delete, and are counted once when the name also matches.
func TestDeleteVerifiesUpstreamLockDependents(t *testing.T) {
	const ns = "default"
	vendorLock := &v1alpha2.Locator{Git: &v1alpha2.GitLock{Repo: "https://x", Directory: "vendor", Ref: "vendor/v1"}}
	otherLock := &v1alpha2.Locator{Git: &v1alpha2.GitLock{Repo: "https://other", Directory: "vendor", Ref: "vendor/v1"}}
	upstream := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "vendor.v1", Namespace: ns, UID: "uid-vendor"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo", PackageName: "vendor", WorkspaceName: "v1",
			Lifecycle: v1alpha2.PackageRevisionLifecycleDraft,
		},
		Status: v1alpha2.PackageRevisionStatus{SelfLock: vendorLock},
	}
	dependent := func(name string, src *v1alpha2.PackageSource, lock *v1alpha2.Locator) *v1alpha2.PackageRevision {
		return &v1alpha2.PackageRevision{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID("uid-" + name)},
			Spec: v1alpha2.PackageRevisionSpec{
				RepositoryName: "downstream", PackageName: name, WorkspaceName: "ws",
				Lifecycle: v1alpha2.PackageRevisionLifecycleDraft, Source: src,
			},
			Status: v1alpha2.PackageRevisionStatus{UpstreamLock: lock},
		}
	}
	cloneByName := &v1alpha2.PackageSource{CloneFrom: &v1alpha2.UpstreamPackage{
		UpstreamRef: &v1alpha2.PackageRevisionRef{Name: "vendor.v1"}}}

	tests := []struct {
		name      string
		target    *v1alpha2.PackageRevision
		objs      []client.Object
		wantErr   string
		wantCount string
	}{
		{
			name:    "discovered dependent blocks by lock",
			target:  upstream,
			objs:    []client.Object{dependent("discovered-pkg", nil, vendorLock)},
			wantErr: "default/discovered-pkg",
		},
		{
			name:   "main placeholder does not block",
			target: upstream,
			objs: []client.Object{func() client.Object {
				m := dependent("main-pkg", nil, vendorLock)
				m.Status.Revision = -1
				m.Status.Subpackages = []v1alpha2.Subpackage{{Path: "network", UpstreamName: "vendor.v1"}}
				return m
			}()},
		},
		{
			name:   "copy blocks by lock",
			target: upstream,
			objs: []client.Object{dependent("copy-pkg",
				&v1alpha2.PackageSource{CopyFrom: &v1alpha2.PackageRevisionRef{Name: "clone-pkg"}}, vendorLock)},
			wantErr: "default/copy-pkg",
		},
		{
			name:      "name and lock match is counted once",
			target:    upstream,
			objs:      []client.Object{dependent("clone-pkg", cloneByName, vendorLock)},
			wantErr:   "default/clone-pkg.",
			wantCount: "referenced by 1 downstream",
		},
		{
			name:   "lock for another repository is allowed",
			target: upstream,
			objs:   []client.Object{dependent("other-pkg", nil, otherLock)},
		},
		{
			name: "target without selfLock is only checked by name",
			target: func() *v1alpha2.PackageRevision {
				u := upstream.DeepCopy()
				u.Status.SelfLock = nil
				return u
			}(),
			objs: []client.Object{dependent("discovered-pkg", nil, vendorLock)},
		},
		{
			name: "a revision's own lock does not block its own delete",
			target: func() *v1alpha2.PackageRevision {
				u := upstream.DeepCopy()
				u.Status.UpstreamLock = vendorLock
				return u
			}(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, v1alpha2.AddToScheme(scheme))
			objs := append([]client.Object{tt.target.DeepCopy()}, tt.objs...)
			c := newFakeClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
			validator := NewPackageRevisionValidator(c, lifecycle.Options{})

			_, err := validator.ValidateDelete(context.Background(), tt.target)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			if tt.wantCount != "" {
				assert.Contains(t, err.Error(), tt.wantCount)
			}
		})
	}
}

// TestDeleteTruncatesLockLookup checks that a capped lookup by lock reports a lower bound.
func TestDeleteTruncatesLockLookup(t *testing.T) {
	const ns = "default"
	lock := &v1alpha2.Locator{Git: &v1alpha2.GitLock{Repo: "https://x", Directory: "vendor", Ref: "vendor/v1"}}
	upstream := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "vendor.v1", Namespace: ns, UID: "uid-vendor"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo", PackageName: "vendor", WorkspaceName: "v1",
			Lifecycle: v1alpha2.PackageRevisionLifecycleDraft,
		},
		Status: v1alpha2.PackageRevisionStatus{SelfLock: lock},
	}
	objs := []client.Object{upstream.DeepCopy()}
	for i := range blockerLookupLimit {
		name := fmt.Sprintf("discovered-%02d", i)
		objs = append(objs, &v1alpha2.PackageRevision{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID("uid-" + name)},
			Spec: v1alpha2.PackageRevisionSpec{
				RepositoryName: "downstream", PackageName: name, WorkspaceName: "ws",
				Lifecycle: v1alpha2.PackageRevisionLifecycleDraft,
			},
			Status: v1alpha2.PackageRevisionStatus{UpstreamLock: lock},
		})
	}
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha2.AddToScheme(scheme))
	c := newFakeClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()

	_, err := NewPackageRevisionValidator(c, lifecycle.Options{}).ValidateDelete(context.Background(), upstream)
	require.Error(t, err)
	assert.Contains(t, err.Error(), fmt.Sprintf("more than %d", maxBlockersListed))
}

// TestDeleteListsEveryBlocker verifies that a blocked delete names every whole-package and subpackage
// dependent, counts each dependent once, and gives a remedy for both kinds.
func TestDeleteListsEveryBlocker(t *testing.T) {
	const ns = "default"
	upstream := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "vendor.v1", Namespace: ns, UID: "uid-vendor"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo", PackageName: "vendor", WorkspaceName: "v1",
			Lifecycle: v1alpha2.PackageRevisionLifecycleDraft,
		},
	}
	dependent := func(name string, clone bool, ups ...v1alpha2.Subpackage) *v1alpha2.PackageRevision {
		pr := &v1alpha2.PackageRevision{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID("uid-" + name)},
			Spec: v1alpha2.PackageRevisionSpec{
				RepositoryName: "test-repo", PackageName: name, WorkspaceName: "ws",
				Lifecycle: v1alpha2.PackageRevisionLifecycleDraft,
			},
			Status: v1alpha2.PackageRevisionStatus{Subpackages: ups},
		}
		if clone {
			pr.Spec.Source = &v1alpha2.PackageSource{CloneFrom: &v1alpha2.UpstreamPackage{
				UpstreamRef: &v1alpha2.PackageRevisionRef{Name: upstream.Name}}}
		}
		return pr
	}
	network := v1alpha2.Subpackage{Path: "network", UpstreamName: upstream.Name}

	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha2.AddToScheme(scheme))
	c := newFakeClientBuilder().WithScheme(scheme).WithObjects(
		upstream,
		dependent("whole", true),
		dependent("both", true, network),
		dependent("sub-a", false, network),
		dependent("sub-b", false, network),
	).Build()
	validator := NewPackageRevisionValidator(c, lifecycle.Options{})

	_, err := validator.ValidateDelete(context.Background(), upstream)

	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, "referenced by 4 downstream package(s)", "a dependent of both kinds counts once")
	assert.Contains(t, msg, "default/whole")
	assert.Contains(t, msg, "default/sub-a (subpackage network)")
	assert.Contains(t, msg, "default/sub-b (subpackage network)")
	assert.NotContains(t, msg, "default/both (subpackage", "a whole-package dependent is not listed again")
	assert.Contains(t, msg, "or that upgrades the subpackage to another upstream")
}

// TestDeleteGuardLookupsAreCappedAndCopied verifies that every guard lookup is capped, so a delete
// check copies a fixed number of objects, and that none reads shared cache objects without a copy.
func TestDeleteGuardLookupsAreCappedAndCopied(t *testing.T) {
	upstream := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "vendor.v1", Namespace: "default", UID: "uid-vendor"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo", PackageName: "vendor", WorkspaceName: "v1",
			Lifecycle: v1alpha2.PackageRevisionLifecycleDraft,
		},
	}
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha2.AddToScheme(scheme))
	lists, capped, unsafe := 0, 0, 0
	c := interceptor.NewClient(newFakeClientBuilder().WithScheme(scheme).WithObjects(upstream).Build(),
		interceptor.Funcs{List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			lists++
			lo := &client.ListOptions{}
			lo.ApplyOptions(opts)
			if lo.Limit == blockerLookupLimit {
				capped++
			}
			if lo.UnsafeDisableDeepCopy != nil && *lo.UnsafeDisableDeepCopy {
				unsafe++
			}
			return cl.List(ctx, list, opts...)
		}})

	_, err := NewPackageRevisionValidator(c, lifecycle.Options{}).ValidateDelete(context.Background(), upstream)

	require.NoError(t, err)
	assert.Positive(t, lists)
	assert.Equal(t, lists, capped, "every guard lookup must be capped")
	assert.Zero(t, unsafe, "no guard lookup may read cache objects without a copy")
}

// TestDeleteReportsLowerBoundWhenCapped verifies that more blockers than the cap are reported as a
// lower bound, with the first names listed and no exact overflow count.
func TestDeleteReportsLowerBoundWhenCapped(t *testing.T) {
	const ns = "default"
	upstream := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "vendor.v1", Namespace: ns, UID: "uid-vendor"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo", PackageName: "vendor", WorkspaceName: "v1",
			Lifecycle: v1alpha2.PackageRevisionLifecycleDraft,
		},
	}
	objs := []client.Object{upstream}
	for i := 0; i < maxBlockersListed+5; i++ {
		name := fmt.Sprintf("dep-%02d", i)
		objs = append(objs, &v1alpha2.PackageRevision{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID("uid-" + name)},
			Spec: v1alpha2.PackageRevisionSpec{
				RepositoryName: "test-repo", PackageName: name, WorkspaceName: "ws",
				Lifecycle: v1alpha2.PackageRevisionLifecycleDraft,
				Source: &v1alpha2.PackageSource{CloneFrom: &v1alpha2.UpstreamPackage{
					UpstreamRef: &v1alpha2.PackageRevisionRef{Name: upstream.Name}}},
			},
		})
	}
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha2.AddToScheme(scheme))
	c := newFakeClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()

	_, err := NewPackageRevisionValidator(c, lifecycle.Options{}).ValidateDelete(context.Background(), upstream)

	require.Error(t, err)
	assert.Contains(t, err.Error(), fmt.Sprintf("referenced by more than %d downstream package(s)", maxBlockersListed))
	assert.Contains(t, err.Error(), ", ...")
	assert.NotContains(t, err.Error(), "more)")
}

// TestDeleteReportsLowerBoundWhenSubpackageLookupCapped covers the cap on the subpackage lookup.
func TestDeleteReportsLowerBoundWhenSubpackageLookupCapped(t *testing.T) {
	const ns = "default"
	upstream := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "vendor.v1", Namespace: ns, UID: "uid-vendor"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo", PackageName: "vendor", WorkspaceName: "v1",
			Lifecycle: v1alpha2.PackageRevisionLifecycleDraft,
		},
	}
	objs := []client.Object{upstream}
	for i := 0; i < maxBlockersListed+5; i++ {
		name := fmt.Sprintf("sub-%02d", i)
		objs = append(objs, &v1alpha2.PackageRevision{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID("uid-" + name)},
			Spec: v1alpha2.PackageRevisionSpec{
				RepositoryName: "test-repo", PackageName: name, WorkspaceName: "ws",
				Lifecycle: v1alpha2.PackageRevisionLifecycleDraft,
			},
			Status: v1alpha2.PackageRevisionStatus{Subpackages: []v1alpha2.Subpackage{
				{Path: "network", UpstreamName: upstream.Name}}},
		})
	}
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha2.AddToScheme(scheme))
	c := newFakeClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()

	_, err := NewPackageRevisionValidator(c, lifecycle.Options{}).ValidateDelete(context.Background(), upstream)

	require.Error(t, err)
	assert.Contains(t, err.Error(), fmt.Sprintf("referenced by more than %d downstream package(s)", maxBlockersListed))
	assert.Contains(t, err.Error(), "(subpackage network)")
	assert.Contains(t, err.Error(), "or that upgrades the subpackage to another upstream")
}

// TestBlockedMessageRemedyMatchesKind verifies the remedy mentions subpackages only when one blocks.
func TestBlockedMessageRemedyMatchesKind(t *testing.T) {
	whole := blockedMessage([]string{"ns/a"}, false, false)
	assert.Contains(t, whole, "referenced by 1 downstream package(s): ns/a")
	assert.Contains(t, whole, "delete the dependent, or publish a new revision of the dependent that no longer clones this package, then retry")
	assert.NotContains(t, whole, "subpackage")

	sub := blockedMessage([]string{"ns/a (subpackage net)"}, false, true)
	assert.Contains(t, sub, "or that upgrades the subpackage to another upstream, then retry")
}

// TestDeleteFailsClosedOnSubpackageListError verifies that a failed subpackage index lookup blocks.
func TestDeleteFailsClosedOnSubpackageListError(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha2.AddToScheme(scheme))
	upstream := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "vendor.v1", Namespace: "default", UID: "uid-vendor"},
		Spec:       v1alpha2.PackageRevisionSpec{Lifecycle: v1alpha2.PackageRevisionLifecycleDraft},
	}
	base := newFakeClientBuilder().WithScheme(scheme).WithObjects(upstream).Build()

	failing := interceptor.NewClient(base, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			lo := &client.ListOptions{}
			lo.ApplyOptions(opts)
			if lo.FieldSelector != nil && strings.Contains(lo.FieldSelector.String(), SubpackageUpstreamNameIndex) {
				return errors.New("api unavailable")
			}
			return c.List(ctx, list, opts...)
		},
	})
	validator := NewPackageRevisionValidator(failing, lifecycle.Options{})

	_, err := validator.ValidateDelete(context.Background(), upstream)
	require.Error(t, err, "an unreadable subpackage index must block the delete")
	assert.Contains(t, err.Error(), "retry later")
}

// TestDeleteSubpackageBlockNamesRemedy verifies that a block caused by a subpackage tells the user
// how to release it.
func TestDeleteSubpackageBlockNamesRemedy(t *testing.T) {
	const ns = "default"
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha2.AddToScheme(scheme))

	upstream := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "vendor.v1", Namespace: ns, UID: "uid-vendor"},
		Spec:       v1alpha2.PackageRevisionSpec{Lifecycle: v1alpha2.PackageRevisionLifecycleDraft},
	}
	dependent := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "custom-a", Namespace: ns, UID: "uid-custom-a"},
		Spec: v1alpha2.PackageRevisionSpec{
			RepositoryName: "test-repo", PackageName: "custom-a", WorkspaceName: "ws",
			Lifecycle: v1alpha2.PackageRevisionLifecycleDraft,
		},
		Status: v1alpha2.PackageRevisionStatus{
			Subpackages: []v1alpha2.Subpackage{{Path: "network", UpstreamName: "vendor.v1"}},
		},
	}
	c := newFakeClientBuilder().WithScheme(scheme).WithObjects(upstream, dependent).Build()
	validator := NewPackageRevisionValidator(c, lifecycle.Options{})

	_, err := validator.ValidateDelete(context.Background(), upstream)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "custom-a (subpackage network)")
	assert.Contains(t, err.Error(), "publish a new revision of the dependent that no longer clones this package")
}

// TestReferencingPath checks which subpackage of a dependent references the target, by name or locator.
func TestReferencingPath(t *testing.T) {
	lock := &v1alpha2.Locator{Git: &v1alpha2.GitLock{Repo: "https://x", Directory: "vendor", Ref: "v1"}}
	other := &v1alpha2.Locator{Git: &v1alpha2.GitLock{Repo: "https://other", Directory: "vendor", Ref: "v1"}}
	target := &v1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "vendor.v1"},
		Status:     v1alpha2.PackageRevisionStatus{SelfLock: lock},
	}
	dependent := func(truncated bool, ups ...v1alpha2.Subpackage) *v1alpha2.PackageRevision {
		count := len(ups)
		if truncated {
			count++
		}
		return &v1alpha2.PackageRevision{Status: v1alpha2.PackageRevisionStatus{
			Subpackages:     ups,
			SubpackageCount: count,
		}}
	}

	tests := []struct {
		name     string
		dep      *v1alpha2.PackageRevision
		wantPath string
		wantOK   bool
	}{
		{"truncated list always references", dependent(true), "unknown, subpackage list truncated", true},
		{"named upstream matches", dependent(false, v1alpha2.Subpackage{Path: "network", UpstreamName: "vendor.v1"}), "network", true},
		{"named upstream for another package does not", dependent(false, v1alpha2.Subpackage{Path: "network", UpstreamName: "vendor.v2"}), "", false},
		{"locator matches the target's selfLock", dependent(false, v1alpha2.Subpackage{Path: "network", UpstreamLock: lock}), "network", true},
		{"locator for another repository does not", dependent(false, v1alpha2.Subpackage{Path: "network", UpstreamLock: other}), "", false},
		{"unnamed upstream without a locator does not", dependent(false, v1alpha2.Subpackage{Path: "network"}), "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, ok := referencingPath(tt.dep, target)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.wantPath, path)
		})
	}
}
