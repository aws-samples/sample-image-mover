/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	imagemoverv1alpha1 "github.com/jicowan/image-mover/api/v1alpha1"
)

func TestKubePlanner_LoadSourceAuth_Basic(t *testing.T) {
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "creds-basic", Namespace: "default"},
		Data: map[string][]byte{
			"username": []byte("alice"),
			"password": []byte("hunter2"),
		},
	}
	require.NoError(t, k8sClient.Create(testCtx, sec))
	t.Cleanup(func() { _ = k8sClient.Delete(testCtx, sec) })

	p := &kubePlanner{client: k8sClient}
	auth, err := p.loadSourceAuth(testCtx, imagemoverv1alpha1.SecretRef{Name: "creds-basic", Namespace: "default"})
	require.NoError(t, err)

	basic, ok := auth.(*authn.Basic)
	require.True(t, ok)
	assert.Equal(t, "alice", basic.Username)
	assert.Equal(t, "hunter2", basic.Password)
}

func TestKubePlanner_LoadSourceAuth_Bearer(t *testing.T) {
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "creds-bearer", Namespace: "default"},
		Data:       map[string][]byte{"token": []byte("xyz.123\n")},
	}
	require.NoError(t, k8sClient.Create(testCtx, sec))
	t.Cleanup(func() { _ = k8sClient.Delete(testCtx, sec) })

	p := &kubePlanner{client: k8sClient}
	auth, err := p.loadSourceAuth(testCtx, imagemoverv1alpha1.SecretRef{Name: "creds-bearer", Namespace: "default"})
	require.NoError(t, err)
	bearer, ok := auth.(*authn.Bearer)
	require.True(t, ok)
	assert.Equal(t, "xyz.123", bearer.Token)
}

func TestKubePlanner_LoadSourceAuth_MissingKeys(t *testing.T) {
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "creds-empty", Namespace: "default"},
		Data:       map[string][]byte{"unrelated": []byte("x")},
	}
	require.NoError(t, k8sClient.Create(testCtx, sec))
	t.Cleanup(func() { _ = k8sClient.Delete(testCtx, sec) })

	p := &kubePlanner{client: k8sClient}
	_, err := p.loadSourceAuth(testCtx, imagemoverv1alpha1.SecretRef{Name: "creds-empty", Namespace: "default"})
	require.Error(t, err)
}

func TestKubePlanner_LoadRoutesConfigMap(t *testing.T) {
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "routes-ok", Namespace: "default"},
		Data: map[string]string{
			"routes.yaml": "default:\n  account: \"111111111111\"\n  region: \"us-west-2\"\n",
		},
	}
	require.NoError(t, k8sClient.Create(testCtx, cm))
	t.Cleanup(func() { _ = k8sClient.Delete(testCtx, cm) })

	p := &kubePlanner{client: k8sClient}
	body, err := p.loadRoutesConfigMap(testCtx, imagemoverv1alpha1.ConfigMapRef{Name: "routes-ok", Namespace: "default"})
	require.NoError(t, err)
	assert.Contains(t, string(body), "111111111111")
}

func TestKubePlanner_LoadRoutesConfigMap_NoKnownKey(t *testing.T) {
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "routes-bad", Namespace: "default"},
		Data:       map[string]string{"other": "x"},
	}
	require.NoError(t, k8sClient.Create(testCtx, cm))
	t.Cleanup(func() { _ = k8sClient.Delete(testCtx, cm) })

	p := &kubePlanner{client: k8sClient}
	_, err := p.loadRoutesConfigMap(testCtx, imagemoverv1alpha1.ConfigMapRef{Name: "routes-bad", Namespace: "default"})
	require.Error(t, err)
}
