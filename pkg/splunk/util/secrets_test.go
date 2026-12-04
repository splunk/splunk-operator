// Copyright (c) 2018-2022 Splunk Inc. All rights reserved.

//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// 	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package util

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	spltest "github.com/splunk/splunk-operator/pkg/splunk/test"
)

func TestGetSpecificSecretTokenFromPod(t *testing.T) {
	c := spltest.NewMockClient()
	ctx := context.TODO()

	wantData := []byte{'1'}
	// Create secret
	current := corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-secret",
			Namespace: "test",
		},
		Data: map[string][]byte{
			"key1": wantData,
		},
	}
	err := CreateResource(ctx, c, &current)
	if err != nil {
		t.Errorf("Failed to create secret %s", current.GetName())
	}

	// Create pod
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "splunk-stack1-0",
			Namespace: "test",
			Labels: map[string]string{
				"controller-revision-hash": "v0",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					VolumeMounts: []corev1.VolumeMount{
						{
							MountPath: "/mnt/splunk-secrets",
							Name:      "mnt-splunk-secrets",
						},
					},
				},
			},
			Volumes: []corev1.Volume{
				{
					Name: "mnt-splunk-secrets",
					VolumeSource: corev1.VolumeSource{
						Secret: &corev1.SecretVolumeSource{
							SecretName: "test-secret",
						},
					},
				},
			},
		},
	}
	err = CreateResource(ctx, c, pod)
	if err != nil {
		t.Errorf("Failed to create secret %s", current.GetName())
	}

	// Retrieve secret data from Pod
	gotData, err := GetSpecificSecretTokenFromPod(ctx, c, pod.GetName(), "test", "key1")
	if err != nil {
		t.Errorf("Couldn't get secret data from pod %s", pod.GetName())
	}

	// Check data
	if !reflect.DeepEqual(gotData, string(wantData)) {
		t.Errorf("Incorrect secret data from pod %s got %+v want %+v", pod.GetName(), gotData, current.Data)
	}

	// Retrieve secret data with empty secret token
	_, err = GetSpecificSecretTokenFromPod(ctx, c, pod.GetName(), "test", "")
	if err.Error() != emptySecretTokenError {
		t.Errorf("Didn't recognize empty secret token")
	}

	// Retrieve secret data with invalid secret token
	_, err = GetSpecificSecretTokenFromPod(ctx, c, pod.GetName(), "test", "random")
	if err.Error() != invalidSecretDataError {
		t.Errorf("Didn't recognize invalid secret token")
	}

	// Empty data - Negative testing
	current.Data = nil
	err = UpdateResource(ctx, c, &current)
	if err != nil {
		t.Errorf("Couldn't update secret %s", current.GetName())
	}

	// Retrieve secret data from non-existing pod
	_, err = GetSpecificSecretTokenFromPod(ctx, c, pod.GetName(), "test", "key1")
	if err.Error() != invalidSecretDataError {
		t.Errorf("Didn't recognize nil secret data")
	}

	// Update pod to remove pod spec volumes
	pod = &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "splunk-stack1-0",
			Namespace: "test",
			Labels: map[string]string{
				"controller-revision-hash": "v0",
			},
		},
	}

	// Update pod spec to remove the volume mount
	err = UpdateResource(ctx, c, pod)
	if err != nil {
		t.Errorf("Failed to update pod %s", pod.GetName())
	}

	// Retrieve secret data from non-existing pod
	_, err = GetSpecificSecretTokenFromPod(ctx, c, pod.GetName(), "test", "key1")
	if err.Error() != emptyPodSpecVolumes {
		t.Errorf("Didn't recognize empty pod spec volumes")
	}
}

func TestGetSecretFromPod(t *testing.T) {
	c := spltest.NewMockClient()
	ctx := context.TODO()

	// Create secret
	current := corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-secret",
			Namespace: "test",
		},
		Data: map[string][]byte{
			"key1": {'1', '2', '3'},
		},
	}
	err := CreateResource(ctx, c, &current)
	if err != nil {
		t.Errorf("Failed to create secret %s", current.GetName())
	}

	// Create pod
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "splunk-stack1-0",
			Namespace: "test",
			Labels: map[string]string{
				"controller-revision-hash": "v0",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					VolumeMounts: []corev1.VolumeMount{
						{
							MountPath: "/mnt/splunk-secrets",
							Name:      "mnt-splunk-secrets",
						},
					},
				},
			},
			Volumes: []corev1.Volume{
				{
					Name: "mnt-splunk-secrets",
					VolumeSource: corev1.VolumeSource{
						Secret: &corev1.SecretVolumeSource{
							SecretName: "test-secret",
						},
					},
				},
			},
		},
	}
	err = CreateResource(ctx, c, pod)
	if err != nil {
		t.Errorf("Failed to create pod %s", pod.GetName())
	}

	// Retrieve secret data from Pod
	gotSecret, err := GetSecretFromPod(ctx, c, pod.GetName(), "test")
	if err != nil {
		t.Errorf("Couldn't get secret data from pod %s", pod.GetName())
	}

	// Check data
	if !reflect.DeepEqual(gotSecret.Data, current.Data) {
		t.Errorf("Incorrect secret data from pod %s got %+v want %+v", pod.GetName(), gotSecret.Data, current.Data)
	}

	// Retrieve secret data from non-existing pod
	_, err = GetSecretFromPod(ctx, c, "random", "test")
	if err.Error() != splcommon.PodNotFoundError {
		t.Errorf("Didn't recognize non-existing pod %s", "random")
	}

	// Delete secret
	err = DeleteResource(ctx, c, &current)
	if err != nil {
		t.Errorf("Couldn't delete secret %s", current.GetName())
	}

	// Non-existing secret data from non-existing pod
	_, err = GetSecretFromPod(ctx, c, pod.GetName(), "test")
	if err.Error() != splcommon.SecretNotFoundError {
		t.Errorf("Didn't recognize non-existing secret %s", "test")
	}

	// Update pod to remove pod spec volumes
	pod = &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "splunk-stack1-0",
			Namespace: "test",
			Labels: map[string]string{
				"controller-revision-hash": "v0",
			},
		},
	}

	// Update pod spec to remove the volume mount
	err = UpdateResource(ctx, c, pod)
	if err != nil {
		t.Errorf("Failed to update pod %s", pod.GetName())
	}

	// Retrieve secret data from Pod
	_, err = GetSecretFromPod(ctx, c, pod.GetName(), "test")
	if err.Error() != emptyPodSpecVolumes {
		t.Errorf("Couldn't recognize empty pod spec volumes")
	}

	// Update pod spec to add volume mount but not a secret
	pod = &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "splunk-stack1-0",
			Namespace: "test",
			Labels: map[string]string{
				"controller-revision-hash": "v0",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					VolumeMounts: []corev1.VolumeMount{
						{
							MountPath: "/mnt/splunk-secrets",
							Name:      "mnt-splunk-secrets",
						},
					},
				},
			},
			Volumes: []corev1.Volume{
				{
					Name: "mnt-splunk-secrets",
				},
			},
		},
	}

	// Update pod spec to remove the volume mount
	err = UpdateResource(ctx, c, pod)
	if err != nil {
		t.Errorf("Failed to update pod %s", pod.GetName())
	}

	// Retrieve secret data from Pod
	_, err = GetSecretFromPod(ctx, c, pod.GetName(), "test")
	if err.Error() != emptySecretVolumeSource {
		t.Errorf("Couldn't recognize empty pod spec volumes")
	}

}

func TestGetSecretLabels(t *testing.T) {
	gotLables := GetSecretLabels()
	wantLables := map[string]string{
		"app.kubernetes.io/managed-by": "splunk-operator",
		"app.kubernetes.io/component":  "versionedSecrets",
	}

	if !reflect.DeepEqual(gotLables, wantLables) {
		t.Errorf("Incorrect labels got %s want %s", gotLables, wantLables)
	}
}

func TestSetSecretOwnerRef(t *testing.T) {
	ctx := context.TODO()
	cr := TestResource{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "stack1",
			Namespace: "test",
		},
	}

	c := spltest.NewMockClient()
	current := corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-secret",
			Namespace: "test",
		},
		Data: map[string][]byte{
			"key1": {'1', '2', '3'},
		},
	}

	// Negative testing non-existent secret
	err := SetSecretOwnerRef(ctx, c, current.GetName(), &cr)
	if !k8serrors.IsNotFound(err) {
		t.Errorf("Couldn't detect missing secret %s", current.GetName())
	}

	// Create secret
	err = CreateResource(ctx, c, &current)
	if err != nil {
		t.Errorf("Failed to create secret %s", current.GetName())
	}

	// Test adding secret owner reference
	err = SetSecretOwnerRef(ctx, c, current.GetName(), &cr)
	if err != nil {
		t.Errorf("Couldn't set owner ref for secret %s", current.GetName())
	}

	// Test existing secret owner reference
	err = SetSecretOwnerRef(ctx, c, current.GetName(), &cr)
	if err != nil {
		t.Errorf("Couldn't bail out once owner ref for secret %s is already set", current.GetName())
	}

	removedReferralCount, err := RemoveSecretOwnerRef(ctx, c, current.GetName(), &cr)

	if removedReferralCount == 0 || err != nil {
		t.Errorf("Didn't remove owner reference properly. %v", err)
	}
}

func TestRemoveSecretOwnerRef(t *testing.T) {
	ctx := context.TODO()
	c := spltest.NewMockClient()
	cr := TestResource{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "stack1",
			Namespace: "test",
		},
	}
	// Test secret not found error condition
	_, err := RemoveSecretOwnerRef(ctx, c, "testSecretName", &cr)
	if !k8serrors.IsNotFound(err) {
		t.Errorf("Couldn't find secret not found error")
	}

	// Negative testing
	current := corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "stack1",
			Namespace:       "test",
			OwnerReferences: []metav1.OwnerReference{splcommon.AsOwner(&cr, false)},
		},
	}
	c.Create(ctx, &current)
	c.InduceErrorKind[splcommon.MockClientInduceErrorUpdate] = errors.New(splcommon.Rerr)
	_, err = RemoveSecretOwnerRef(ctx, c, current.GetName(), &cr)
	if err == nil {
		t.Errorf("Expected error")
	}
}
func TestRemoveUnwantedSecrets(t *testing.T) {
	var current corev1.Secret
	var err error
	var secretList corev1.SecretList

	ctx := context.TODO()
	versionedSecretIdentifier := "vsi"
	c := spltest.NewMockClient()
	for i := 1; i <= splcommon.MinimumVersionedSecrets; i++ {
		current = corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      splcommon.GetVersionedSecretName(versionedSecretIdentifier, strconv.Itoa(i)),
				Namespace: "test",
			},
			Data: make(map[string][]byte),
		}

		err = CreateResource(ctx, c, &current)
		if err != nil {
			t.Errorf("Failed to create secret %s", current.GetName())
		}

		// Add to secret list to provide to mock client
		secretList.Items = append(secretList.Items, current)
	}

	// List objects for mock client to pick up
	c.ListObj = &secretList

	// Remove unwanted secrets(length <= MinimumVersionedSecrets), no-op
	err = RemoveUnwantedSecrets(ctx, c, versionedSecretIdentifier, "test")
	if err != nil {
		t.Errorf("Failed to remove unwanted secrets")
	}

	// Check that no secret is deleted
	for i := 1; i <= splcommon.MinimumVersionedSecrets; i++ {
		secretName := splcommon.GetVersionedSecretName(versionedSecretIdentifier, strconv.Itoa(i))
		namespacedName := types.NamespacedName{Namespace: "test", Name: secretName}
		err := c.Get(ctx, namespacedName, &current)
		if err != nil {
			t.Errorf("Didn't find secret %s, deleted incorrectly", secretName)
		}
	}

	// Add secret of version MinimumVersionedSecrets+1 to enforce delete
	current = corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      splcommon.GetVersionedSecretName(versionedSecretIdentifier, strconv.Itoa(splcommon.MinimumVersionedSecrets+1)),
			Namespace: "test",
		},
		Data: make(map[string][]byte),
	}

	err = CreateResource(ctx, c, &current)
	if err != nil {
		t.Errorf("Failed to create secret %s", current.GetName())
	}
	secretList.Items = append(secretList.Items, current)

	// Add an invalid secret to test error leg
	current = corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      splcommon.GetVersionedSecretName(versionedSecretIdentifier, "-1"),
			Namespace: "test",
		},
		Data: make(map[string][]byte),
	}

	err = CreateResource(ctx, c, &current)
	if err != nil {
		t.Errorf("Failed to create secret %s", current.GetName())
	}
	secretList.Items = append(secretList.Items, current)

	// Remove unwanted secrets, removes v1
	err = RemoveUnwantedSecrets(ctx, c, versionedSecretIdentifier, "test")
	if err != nil {
		t.Errorf("Failed to remove unwanted secrets")
	}

	// Check that v1 is deleted & rest are intact. Ignores invalid object
	for i := 1; i <= splcommon.MinimumVersionedSecrets+1; i++ {
		secretName := splcommon.GetVersionedSecretName(versionedSecretIdentifier, strconv.Itoa(i))
		namespacedName := types.NamespacedName{Namespace: "test", Name: secretName}
		err := c.Get(ctx, namespacedName, &current)
		if i == 1 {
			if err == nil {
				t.Errorf("Found secret %s, didn't delete unwanted secret", secretName)
			}
		} else if err != nil {
			t.Errorf("Didn't find secret %s, deleted incorrectly", secretName)
		}
	}

	// Negative testing
	c.InduceErrorKind[splcommon.MockClientInduceErrorDelete] = errors.New(splcommon.Rerr)
	err = RemoveUnwantedSecrets(ctx, c, versionedSecretIdentifier, "test")
	if err == nil {
		t.Errorf("Expected error")
	}
}

func TestGetNamespaceScopedSecret(t *testing.T) {
	ctx := context.TODO()
	// Create namespace scoped secret
	c := spltest.NewMockClient()

	// Create namespace scoped secret
	namespacescopedsecret, err := ApplyNamespaceScopedSecretObject(ctx, c, "test")
	if err != nil {
		t.Error(err.Error())
	}

	// Reconcile tester
	funcCalls := []spltest.MockFuncCall{
		{MetaName: "*v1.Secret-test-splunk-test-secret"},
	}
	createCalls := map[string][]spltest.MockFuncCall{"Get": funcCalls}
	updateCalls := map[string][]spltest.MockFuncCall{"Get": funcCalls}

	reconcile := func(c *spltest.MockClient, cr interface{}) error {
		_, err := GetNamespaceScopedSecret(ctx, c, "test")
		return err
	}
	spltest.ReconcileTester(t, "TestGetNamespaceScopedSecret", nil, nil, createCalls, updateCalls, reconcile, false, namespacescopedsecret)

	// Look for secret in "test" namespace
	retrievedSecret, err := GetNamespaceScopedSecret(ctx, c, "test")
	if err != nil {
		t.Errorf("Failed to retrieve secret")
	}

	if !reflect.DeepEqual(namespacescopedsecret, retrievedSecret) {
		t.Errorf("retrieved secret %+v is different from the namespace scoped secret %+v \n", retrievedSecret, retrievedSecret)
	}

	// Negative testing - look for secret in "random" namespace(doesn't exist)
	_, err = GetNamespaceScopedSecret(ctx, c, "random")
	if !k8serrors.IsNotFound(err) {
		t.Errorf("Failed to detect secret in random namespace")
	}
}

func TestGetVersionedSecretVersion(t *testing.T) {
	var versionedSecretIdentifier, testSecretName string
	versionedSecretIdentifier = "splunk-test"

	for testVersion := 1; testVersion < 10; testVersion++ {
		testSecretName = splcommon.GetVersionedSecretName(versionedSecretIdentifier, strconv.Itoa(testVersion))
		version, err := GetVersionedSecretVersion(testSecretName, versionedSecretIdentifier)
		if err != nil {
			t.Errorf("Failed to get versioned Secret for secret %s versionedSecretIdentifier %s", testSecretName, versionedSecretIdentifier)
		}

		if version != testVersion {
			t.Errorf("Incorrect version, got %d, want %d", version, testVersion)
		}
	}

	// Negative testing with version <= 0
	for testVersion := -10; testVersion < 0; testVersion++ {
		testSecretName = splcommon.GetVersionedSecretName(versionedSecretIdentifier, strconv.Itoa(testVersion))
		_, err := GetVersionedSecretVersion(testSecretName, versionedSecretIdentifier)
		if err.Error() != lessThanOrEqualToZeroVersionError {
			t.Errorf("Failed to detect incorrect versioning")
		}
	}

	// Negative testing with non-integer version
	for testVersion := 0; testVersion < 10; testVersion++ {
		testSecretName = splcommon.GetVersionedSecretName(versionedSecretIdentifier, string(rune('A'-1+testVersion)))
		_, err := GetVersionedSecretVersion(testSecretName, versionedSecretIdentifier)
		if err.Error() != nonIntegerVersionError {
			t.Errorf("Failed to detect incorrect versioning")
		}
	}

	// Negative testing for non-matching string
	testSecretName = "random_string"
	_, err := GetVersionedSecretVersion(testSecretName, versionedSecretIdentifier)
	if err.Error() != fmt.Sprintf(nonMatchingStringError, testSecretName, versionedSecretIdentifier) {
		t.Errorf("Failed to detect non matching string")
	}
}

func TestGetExistingLatestVersionedSecret(t *testing.T) {
	var secretData map[string][]byte
	versionedSecretIdentifier := "splunk-test"

	ctx := context.TODO()

	c := spltest.NewMockClient()

	// Get newer version
	newversion, err := (strconv.Atoi(splcommon.FirstVersion))
	if err != nil {
		t.Error(err.Error())
	}
	newversion++

	// Create secret version v1
	secretv1 := corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      splcommon.GetVersionedSecretName(versionedSecretIdentifier, splcommon.FirstVersion),
			Namespace: "test",
		},
		Data: secretData,
	}
	err = CreateResource(ctx, c, &secretv1)
	if err != nil {
		t.Error(err.Error())
	}

	// Create secret v2
	secretv2 := corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      splcommon.GetVersionedSecretName(versionedSecretIdentifier, strconv.Itoa(newversion)),
			Namespace: "test",
		},
		Data: secretData,
	}
	err = CreateResource(ctx, c, &secretv2)
	if err != nil {
		t.Error(err.Error())
	}

	// List objects for mock client to pick up
	c.ListObj = &corev1.SecretList{
		Items: []corev1.Secret{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:      splcommon.GetVersionedSecretName(versionedSecretIdentifier, splcommon.FirstVersion),
					Namespace: "test",
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:      splcommon.GetVersionedSecretName(versionedSecretIdentifier, strconv.Itoa(newversion)),
					Namespace: "test",
				},
			},
			{
				// Negative testing - mismatched versionedSecretIdentifier
				ObjectMeta: metav1.ObjectMeta{
					Name:      "random-secret",
					Namespace: "test",
				},
			},
		},
	}

	latestVersionSecret, latestVersion, _ := GetExistingLatestVersionedSecret(ctx, c, "test", versionedSecretIdentifier, false)
	if latestVersion == -1 {
		t.Errorf("Didn't find secret correctly %d", latestVersion)
	}

	if latestVersion != newversion {
		t.Errorf("Latest version not found correctly got %d want 2", latestVersion)
	}

	if !reflect.DeepEqual(latestVersionSecret, &secretv2) {
		t.Errorf("Retrieve secret not matching latest secret")
	}

	// Negative testing - no secrets in namespace
	newc := spltest.NewMockClient()
	latestVersionSecret, latestVersion, _ = GetExistingLatestVersionedSecret(ctx, newc, "test", versionedSecretIdentifier, false)
	if latestVersion != -1 || latestVersionSecret != nil {
		t.Errorf("Didn't detect zero secrets in namespace condition")
	}
}

func TestGetLatestVersionedSecret(t *testing.T) {
	versionedSecretIdentifier := "splunk-test"

	ctx := context.TODO()
	c := spltest.NewMockClient()

	// Get newer version
	newversion, err := (strconv.Atoi(splcommon.FirstVersion))
	if err != nil {
		t.Error(err.Error())
	}
	newversion++

	// Create namespace scoped secret
	namespacescopedsecret, err := ApplyNamespaceScopedSecretObject(ctx, c, "test")
	if err != nil {
		t.Error(err.Error())
	}

	// Creates v1
	v1Secret, err := GetLatestVersionedSecret(ctx, c, nil, "test", versionedSecretIdentifier)
	if err != nil {
		t.Error(err.Error())
	}

	if v1Secret.GetName() != "splunk-test-secret-v1" {
		t.Errorf("Wrong version secret, got %s want %s", v1Secret.GetName(), "splunk-test-secret-v1")
	}

	// List objects for mock client
	c.ListObj = &corev1.SecretList{
		Items: []corev1.Secret{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:      splcommon.GetVersionedSecretName(versionedSecretIdentifier, splcommon.FirstVersion),
					Namespace: "test",
				},
				Data: v1Secret.Data,
			},
		},
	}

	// Retrieves v1 as there is no change in namespace scoped secret data
	v1SecretRetr, err := GetLatestVersionedSecret(ctx, c, nil, "test", versionedSecretIdentifier)
	if err != nil {
		t.Error(err.Error())
	}

	if v1SecretRetr.GetName() != "splunk-test-secret-v1" {
		t.Errorf("Incorrect version secret retrieved got %s want %s", v1Secret.GetName(), "splunk-test-secret-v1")
	}

	if !reflect.DeepEqual(v1SecretRetr.Data, v1Secret.Data) {
		t.Errorf("Incorrect data in secret got %+v want %+v", v1SecretRetr.Data, v1Secret.Data)
	}

	// Update namespace scoped secret with new admin password
	namespacescopedsecret.Data["password"] = splcommon.GenerateSecret(splcommon.SecretBytes, 24)
	err = UpdateResource(context.TODO(), c, namespacescopedsecret)
	if err != nil {
		t.Error(err.Error())
	}

	// Creates v2, due to change in namespace scoped secret data
	v2Secret, err := GetLatestVersionedSecret(ctx, c, nil, "test", versionedSecretIdentifier)
	if err != nil {
		t.Error(err.Error())
	}

	if v2Secret.GetName() != "splunk-test-secret-v2" {
		t.Errorf("Wrong version secret got %s want %s", v1Secret.GetName(), "splunk-test-secret-v2")
	}

	// Negative testing
	cr := TestResource{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "stack1",
			Namespace: "test",
		},
	}
	_, err = GetLatestVersionedSecret(ctx, c, &cr, "test", versionedSecretIdentifier)
	if err != nil {
		t.Errorf("Eror not expected")
	}

	c.InduceErrorKind[splcommon.MockClientInduceErrorGet] = errors.New(splcommon.Rerr)
	_, err = GetLatestVersionedSecret(ctx, c, &cr, "test", versionedSecretIdentifier)
	if err == nil {
		t.Errorf("Expected error")
	}

}

func TestVersionedSecretPermissionErrors(t *testing.T) {
	resource := schema.GroupResource{Resource: "secrets"}
	for _, tc := range []struct {
		name      string
		operation string
	}{
		{name: "list", operation: splcommon.MockClientInduceErrorList},
		{name: "first create", operation: splcommon.MockClientInduceErrorCreate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			c := spltest.NewMockClient()
			if _, err := ApplyNamespaceScopedSecretObject(ctx, c, "test"); err != nil {
				t.Fatal(err)
			}
			c.ResetCalls()
			denied := k8serrors.NewForbidden(resource, "workload", errors.New("operation denied"))
			c.InduceErrorKind[tc.operation] = denied

			secret, err := GetLatestVersionedSecret(ctx, c, nil, "test", "workload")
			if secret != nil || !errors.Is(err, denied) {
				t.Fatalf("expected no Secret and original denial, got presence=%t, error=%v", secret != nil, err)
			}
			if tc.operation == splcommon.MockClientInduceErrorList {
				if len(c.Calls["Create"]) != 0 {
					t.Error("attempted to create a Secret after a denied list")
				}
				if err := RemoveUnwantedSecrets(ctx, c, "workload", "test"); !errors.Is(err, denied) {
					t.Errorf("expected the cleanup to return the list denial, got %v", err)
				}
			}
		})
	}
}

func TestApplySplunkSecretDoesNotCreateAfterDeniedGet(t *testing.T) {
	c := spltest.NewMockClient()
	denied := k8serrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "workload", errors.New("get denied"))
	c.InduceErrorKind[splcommon.MockClientInduceErrorGet] = denied

	secret, err := ApplySplunkSecret(t.Context(), c, nil, map[string][]byte{}, "workload", "test")
	if secret != nil || !errors.Is(err, denied) {
		t.Fatalf("expected no Secret and original denial, got presence=%t, error=%v", secret != nil, err)
	}
	if len(c.Calls["Create"]) != 0 {
		t.Error("attempted to create a Secret after a denied read")
	}
}

func TestGetSplunkReadableNamespaceScopedSecretData(t *testing.T) {
	ctx := context.TODO()
	c := spltest.NewMockClient()

	// Create a fully filled namespace scoped secrets object
	namespacescopedsecret, err := ApplyNamespaceScopedSecretObject(ctx, c, "test")
	if err != nil {
		t.Error(err.Error())
	}

	splunkReadableData, err := GetSplunkReadableNamespaceScopedSecretData(ctx, c, "test")
	if err != nil {
		t.Error(err.Error())
	}

	for _, tokenType := range splcommon.GetSplunkSecretTokenTypes() {
		if !reflect.DeepEqual(splunkReadableData[tokenType], namespacescopedsecret.Data[tokenType]) {
			t.Errorf("Incorrect data for tokenType %s, got %s, want %s", tokenType, splunkReadableData[tokenType], namespacescopedsecret.Data[tokenType])
		}
	}

	// Verify that default.yml contains splunk_secret only if it exists in the secret data
	defaultYml := string(splunkReadableData["default.yml"])
	if _, exists := namespacescopedsecret.Data["splunk_secret"]; exists {
		if !strings.Contains(defaultYml, "splunk_secret") {
			t.Errorf("default.yml should contain splunk_secret key when it exists in secret data")
		}
	} else {
		if strings.Contains(defaultYml, "splunk_secret") {
			t.Errorf("default.yml should not contain splunk_secret key when it doesn't exist in secret data")
		}
	}

	// Re-concile tester
	funcCalls := []spltest.MockFuncCall{
		{MetaName: "*v1.Secret-test-splunk-test-secret"},
	}
	createCalls := map[string][]spltest.MockFuncCall{"Get": funcCalls}
	updateCalls := map[string][]spltest.MockFuncCall{"Get": funcCalls}

	reconcile := func(c *spltest.MockClient, cr interface{}) error {
		_, err := GetSplunkReadableNamespaceScopedSecretData(ctx, c, "test")
		return err
	}

	spltest.ReconcileTester(t, "TestGetSplunkReadableNamespaceScopedSecretData", nil, nil, createCalls, updateCalls, reconcile, false, namespacescopedsecret)

	// Test case: Update namespace scoped secrets object with splunk_secret
	c = spltest.NewMockClient()
	namespacescopedsecret, err = ApplyNamespaceScopedSecretObject(ctx, c, "test")
	if err != nil {
		t.Error(err.Error())
	}

	// Add splunk_secret to the secret data
	namespacescopedsecret.Data["splunk_secret"] = splcommon.GenerateSecret(splcommon.SecretBytes, 24)
	err = UpdateResource(ctx, c, namespacescopedsecret)
	if err != nil {
		t.Errorf("Failed to update namespace scoped secret")
	}

	splunkReadableData, err = GetSplunkReadableNamespaceScopedSecretData(ctx, c, "test")
	if err != nil {
		t.Error(err.Error())
	}

	// Verify that default.yml now contains splunk_secret since it was added
	defaultYml = string(splunkReadableData["default.yml"])
	if !strings.Contains(defaultYml, "splunk_secret") {
		t.Errorf("default.yml should contain splunk_secret key when splunk_secret exists")
	}

	// Negative testing - Update namespace scoped secrets object with data which has hec_token missing
	c = spltest.NewMockClient()
	namespacescopedsecret, err = ApplyNamespaceScopedSecretObject(ctx, c, "test")
	if err != nil {
		t.Error(err.Error())
	}

	secretData := make(map[string][]byte)
	for _, tokenType := range splcommon.GetSplunkSecretTokenTypes() {
		if tokenType != "hec_token" {
			secretData[tokenType] = splcommon.GenerateSecret(splcommon.SecretBytes, 24)
		}
	}

	namespacescopedsecret.Data = secretData
	err = UpdateResource(context.TODO(), c, namespacescopedsecret)
	if err != nil {
		t.Errorf("Failed to create namespace scoped secret")
	}
}

func TestApplySplunkSecret(t *testing.T) {
	ctx := context.TODO()
	c := spltest.NewMockClient()

	cr := TestResource{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "stack1",
			Namespace: "test",
		},
	}

	versionedSecretIdentifier := "splunk-test"
	secretName := splcommon.GetVersionedSecretName(versionedSecretIdentifier, splcommon.FirstVersion)

	// Create a fully filled namespace scoped secrets object
	namespacescopedsecret, err := ApplyNamespaceScopedSecretObject(ctx, c, "test")
	if err != nil {
		t.Error(err.Error())
	}

	// Get namespaced scoped secret data in splunk readable format
	namespacescopedsecretData, err := GetSplunkReadableNamespaceScopedSecretData(ctx, c, "test")
	if err != nil {
		t.Error(err.Error())
	}

	// Provide secret data
	funcCalls := []spltest.MockFuncCall{
		{MetaName: fmt.Sprintf("*v1.Secret-test-%s", secretName)},
	}
	createCalls := map[string][]spltest.MockFuncCall{"Get": funcCalls, "Create": funcCalls}
	updateCalls := map[string][]spltest.MockFuncCall{"Get": funcCalls}

	reconcile := func(c *spltest.MockClient, cr interface{}) error {
		_, err := ApplySplunkSecret(ctx, c, cr.(*TestResource), namespacescopedsecretData, secretName, "test")
		return err
	}
	spltest.ReconcileTester(t, "TestApplySplunkSecret", &cr, &cr, createCalls, updateCalls, reconcile, false, namespacescopedsecret)

	// Ignore secret data
	funcCalls = []spltest.MockFuncCall{
		{MetaName: "*v1.Secret-test-splunk-test-secret"},
		{MetaName: fmt.Sprintf("*v1.Secret-test-%s", secretName)},
	}
	createCalls = map[string][]spltest.MockFuncCall{"Get": funcCalls, "Create": {funcCalls[1]}}
	updateCalls = map[string][]spltest.MockFuncCall{"Get": funcCalls}
	reconcile = func(c *spltest.MockClient, cr interface{}) error {
		_, err := ApplySplunkSecret(ctx, c, nil, nil, secretName, "test")
		return err
	}
	spltest.ReconcileTester(t, "TestApplySplunkSecret", &cr, &cr, createCalls, updateCalls, reconcile, false, namespacescopedsecret)

	// Avoid secret data, create a v1 secret to test update
	v1Secret := corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: "test",
		},
		Data: make(map[string][]byte),
	}

	funcCalls = []spltest.MockFuncCall{
		{MetaName: "*v1.Secret-test-splunk-test-secret"},
		{MetaName: fmt.Sprintf("*v1.Secret-test-%s", secretName)},
	}
	createCalls = map[string][]spltest.MockFuncCall{"Get": funcCalls, "Update": {funcCalls[1]}}
	updateCalls = map[string][]spltest.MockFuncCall{"Get": funcCalls}
	reconcile = func(c *spltest.MockClient, cr interface{}) error {
		_, err := ApplySplunkSecret(ctx, c, nil, nil, secretName, "test")
		return err
	}
	spltest.ReconcileTester(t, "TestApplySplunkSecret", &cr, &cr, createCalls, updateCalls, reconcile, false, namespacescopedsecret, &v1Secret)

	// Negative testing
	c = spltest.NewMockClient()
	c.InduceErrorKind[splcommon.MockClientInduceErrorGet] = errors.New(splcommon.Rerr)
	_, err = ApplySplunkSecret(ctx, c, &cr, nil, "test", "test")
	if err == nil {
		t.Errorf("Expected error")
	}

	secretDat := make(map[string][]byte)
	secretDat["key"] = []byte{'v'}
	c.InduceErrorKind[splcommon.MockClientInduceErrorGet] = nil
	c.InduceErrorKind[splcommon.MockClientInduceErrorCreate] = errors.New(splcommon.Rerr)
	_, err = ApplySplunkSecret(ctx, c, &cr, secretDat, "test", "test")
	if err == nil {
		t.Errorf("Expected error")
	}

	c.InduceErrorKind[splcommon.MockClientInduceErrorCreate] = nil
	c.InduceErrorKind[splcommon.MockClientInduceErrorUpdate] = errors.New(splcommon.Rerr)
	current := corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "test",
		},
		Data: secretDat,
	}
	c.Create(ctx, &current)

	newSecDat := make(map[string][]byte)
	newSecDat["keyNew"] = []byte{'n'}
	_, err = ApplySplunkSecret(ctx, c, &cr, newSecDat, "test", "test")
	if err == nil {
		t.Errorf("Expected error")
	}

}

func TestApplyNamespaceScopedSecretObject(t *testing.T) {
	ctx := context.TODO()
	funcCalls := []spltest.MockFuncCall{
		{MetaName: "*v1.Secret-test-splunk-test-secret"},
	}
	// For create case: Get returns NotFound, then Get in polling
	createGetCalls := []spltest.MockFuncCall{
		{MetaName: "*v1.Secret-test-splunk-test-secret"},
		{MetaName: "*v1.Secret-test-splunk-test-secret"},
	}

	reconcile := func(c *spltest.MockClient, cr interface{}) error {
		_, err := ApplyNamespaceScopedSecretObject(ctx, c, "test")
		return err
	}

	// "splunk-secrets" object doesn't exist - Get returns NotFound
	createCalls := map[string][]spltest.MockFuncCall{"Get": createGetCalls, "Create": funcCalls}
	updateCalls := map[string][]spltest.MockFuncCall{"Get": funcCalls}

	spltest.ReconcileTester(t, "TestApplyNamespaceScopedSecretObject", "test", "test", createCalls, updateCalls, reconcile, false)

	// Partially baked "splunk-secrets" object(applies to empty as well)
	// Create phase: Get and Update (missing tokens will be generated)
	createCalls = map[string][]spltest.MockFuncCall{"Get": funcCalls}
	// Update phase: only Get (secret is complete now, no update needed)
	updateCalls = map[string][]spltest.MockFuncCall{"Get": funcCalls}

	secret := corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      splcommon.GetNamespaceScopedSecretName("test"),
			Namespace: "test",
		},
		Data: map[string][]byte{
			"hec_token":    generateHECToken(),
			"password":     splcommon.GenerateSecret(splcommon.SecretBytes, 24),
			"pass4SymmKey": splcommon.GenerateSecret(splcommon.SecretBytes, 24),
			"idxc_secret":  splcommon.GenerateSecret(splcommon.SecretBytes, 24),
			"shc_secret":   splcommon.GenerateSecret(splcommon.SecretBytes, 24)},
	}
	spltest.ReconcileTester(t, "TestApplyNamespaceScopedSecretObject", "test", "test", createCalls, updateCalls, reconcile, false, &secret)

	// Fully baked splunk-secrets object
	createCalls = map[string][]spltest.MockFuncCall{"Get": funcCalls}
	updateCalls = map[string][]spltest.MockFuncCall{"Get": funcCalls}

	secret = corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      splcommon.GetNamespaceScopedSecretName("test"),
			Namespace: "test",
		},
		Data: map[string][]byte{
			"hec_token":     generateHECToken(),
			"password":      splcommon.GenerateSecret(splcommon.SecretBytes, 24),
			"pass4SymmKey":  splcommon.GenerateSecret(splcommon.SecretBytes, 24),
			"splunk_secret": splcommon.GenerateSecret(splcommon.SecretBytes, 24),
			"idxc_secret":   splcommon.GenerateSecret(splcommon.SecretBytes, 24),
			"shc_secret":    splcommon.GenerateSecret(splcommon.SecretBytes, 24),
		},
	}
	spltest.ReconcileTester(t, "TestApplyNamespaceScopedSecretObject", "test", "test", createCalls, updateCalls, reconcile, false, &secret)

	c := spltest.NewMockClient()
	negSecret := corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "splunk-test-secret",
			Namespace: "test",
		},
	}
	c.Create(ctx, &negSecret)
	rerr := errors.New(splcommon.Rerr)
	c.InduceErrorKind[splcommon.MockClientInduceErrorUpdate] = rerr
	_, err := ApplyNamespaceScopedSecretObject(ctx, c, negSecret.GetNamespace())
	if err == nil {
		t.Errorf("Expected error")
	}

	c.Delete(ctx, &negSecret)
	c.InduceErrorKind[splcommon.MockClientInduceErrorCreate] = rerr
	_, err = ApplyNamespaceScopedSecretObject(ctx, c, negSecret.GetNamespace())
	if err == nil {
		t.Errorf("Expected error")
	}

	c.InduceErrorKind[splcommon.MockClientInduceErrorCreate] = nil
	dummySchemaResource := schema.GroupResource{
		Group:    negSecret.GetObjectKind().GroupVersionKind().Group,
		Resource: negSecret.GetObjectKind().GroupVersionKind().Kind,
	}
	c.InduceErrorKind[splcommon.MockClientInduceErrorGet] = k8serrors.NewNotFound(dummySchemaResource, negSecret.GetName())
	_, err = ApplyNamespaceScopedSecretObject(ctx, c, negSecret.GetNamespace())
	if err == nil {
		t.Errorf("Expected error")
	}
}

func TestGetNamespaceScopedSecretByName(t *testing.T) {
	ctx := context.TODO()
	cr := TestResource{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "stack1",
			Namespace: "test",
		},
	}

	c := spltest.NewMockClient()

	_, _ = ApplyNamespaceScopedSecretObject(ctx, c, "test")
	secretName := splcommon.GetNamespaceScopedSecretName("test")

	secret, err := GetSecretByName(ctx, c, cr.GetNamespace(), secretName)
	if secret == nil || err != nil {
		t.Error(err.Error())
	}
}

func TestGetSecretByNameNotFound(t *testing.T) {
	ctx := context.TODO()
	c := spltest.NewMockClient()

	notFoundErr := k8serrors.NewNotFound(
		schema.GroupResource{Group: "", Resource: "secrets"},
		"nonexistent-secret",
	)
	c.InduceErrorKind[splcommon.MockClientInduceErrorGet] = notFoundErr

	secret, err := GetSecretByName(ctx, c, "test", "nonexistent-secret")
	if secret != nil {
		t.Error("Expected nil secret for NotFound error")
	}
	if err == nil {
		t.Fatal("Expected error for NotFound")
	}
	if !k8serrors.IsNotFound(err) {
		t.Errorf("Expected NotFound error, got: %v", err)
	}
}

func TestGetSecretByNameAPIError(t *testing.T) {
	ctx := context.TODO()
	c := spltest.NewMockClient()

	apiErr := errors.New("connection refused")
	c.InduceErrorKind[splcommon.MockClientInduceErrorGet] = apiErr

	secret, err := GetSecretByName(ctx, c, "test", "some-secret")
	if secret != nil {
		t.Error("Expected nil secret for API error")
	}
	if err == nil {
		t.Fatal("Expected error for API failure")
	}
	if k8serrors.IsNotFound(err) {
		t.Error("Expected non-NotFound error")
	}
	if err.Error() != "connection refused" {
		t.Errorf("Expected 'connection refused' error, got: %v", err)
	}
}

func TestValidateNamespaceScopedSecrets(t *testing.T) {
	tests := []struct {
		name      string
		secret    *corev1.Secret
		wantError bool
		errMsg    string
	}{
		{
			name: "secret with nil data",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-secret",
					Namespace: "test",
				},
				Data: nil,
			},
			wantError: false,
		},
		{
			name: "all valid secrets",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-secret",
					Namespace: "test",
				},
				Data: map[string][]byte{
					"hec_token":    []byte("ABCDEF01-2345-6789-ABCD-EF0123456789"),
					"password":     []byte("validPassword123"),
					"pass4SymmKey": []byte("validPass4Symm123"),
					"idxc_secret":  []byte("validIDXCSecret123"),
					"shc_secret":   []byte("validSHCSecret123"),
				},
			},
			wantError: false,
		},
		{
			name: "only password present and valid",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-secret",
					Namespace: "test",
				},
				Data: map[string][]byte{
					"password": []byte("validPassword123"),
				},
			},
			wantError: false,
		},
		{
			name: "hec_token invalid format",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-secret",
					Namespace: "test",
				},
				Data: map[string][]byte{
					"hec_token": []byte("invalid-token-format"),
				},
			},
			wantError: true,
			errMsg:    "validation failed for secret hec_token",
		},
		{
			name: "password empty",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-secret",
					Namespace: "test",
				},
				Data: map[string][]byte{
					"password": []byte(""),
				},
			},
			wantError: true,
			errMsg:    "validation failed for secret password",
		},
		{
			name: "pass4SymmKey too short",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-secret",
					Namespace: "test",
				},
				Data: map[string][]byte{
					"pass4SymmKey": []byte("short"),
				},
			},
			wantError: true,
			errMsg:    "validation failed for secret pass4SymmKey",
		},
		{
			name: "idxc_secret empty",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-secret",
					Namespace: "test",
				},
				Data: map[string][]byte{
					"idxc_secret": []byte(""),
				},
			},
			wantError: true,
			errMsg:    "validation failed for secret idxc_secret",
		},
		{
			name: "shc_secret too short",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-secret",
					Namespace: "test",
				},
				Data: map[string][]byte{
					"shc_secret": []byte("abc"),
				},
			},
			wantError: true,
			errMsg:    "validation failed for secret shc_secret",
		},
		{
			name: "multiple valid secrets plus extra data",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-secret",
					Namespace: "test",
				},
				Data: map[string][]byte{
					"hec_token":   []byte("ABCDEF01-2345-6789-ABCD-EF0123456789"),
					"password":    []byte("validPassword123"),
					"extra_field": []byte("extra_value"),
				},
			},
			wantError: false,
		},
		{
			name: "first secret valid, second secret invalid",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-secret",
					Namespace: "test",
				},
				Data: map[string][]byte{
					"password":     []byte("validPassword123"),
					"pass4SymmKey": []byte("x"),
				},
			},
			wantError: true,
			errMsg:    "validation failed for secret pass4SymmKey",
		},
		{
			name: "empty secret data map",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-secret",
					Namespace: "test",
				},
				Data: map[string][]byte{},
			},
			wantError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateNamespaceScopedSecrets(context.TODO(), tt.secret)

			if (err != nil) != tt.wantError {
				t.Errorf("validateNamespaceScopedSecrets() error = %v, wantError %v", err, tt.wantError)
			}

			if tt.wantError && err != nil && tt.errMsg != "" {
				if !strings.Contains(err.Error(), tt.errMsg) {
					t.Errorf("validateNamespaceScopedSecrets() error message = %v, want to contain %v", err.Error(), tt.errMsg)
				}
			}
		})
	}
}

func TestValidateNamespaceScopedSecretsIgnorePass4SymmKeyLength(t *testing.T) {
	newSecret := func(data map[string][]byte) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-secret",
				Namespace: "test",
			},
			Data: data,
		}
	}
	validHECToken := []byte("01234567-89ab-cdef-0123-456789abcdef")

	tests := []struct {
		name      string
		envValue  string
		secret    *corev1.Secret
		wantError bool
		errMsg    string
	}{
		{
			name:      "short pass4SymmKey rejected when env is unset",
			envValue:  "",
			secret:    newSecret(map[string][]byte{"pass4SymmKey": []byte("short")}),
			wantError: true,
			errMsg:    "pass4SymmKey",
		},
		{
			name:      "short pass4SymmKey rejected when env is false",
			envValue:  "false",
			secret:    newSecret(map[string][]byte{"pass4SymmKey": []byte("short")}),
			wantError: true,
			errMsg:    "pass4SymmKey",
		},
		{
			name:      "short pass4SymmKey rejected when env is not a boolean",
			envValue:  "not-a-bool",
			secret:    newSecret(map[string][]byte{"pass4SymmKey": []byte("short")}),
			wantError: true,
			errMsg:    "pass4SymmKey",
		},
		{
			name:      "short pass4SymmKey accepted when env is true",
			envValue:  "true",
			secret:    newSecret(map[string][]byte{"pass4SymmKey": []byte("short"), "hec_token": validHECToken}),
			wantError: false,
		},
		{
			name:      "empty pass4SymmKey still rejected when env is true",
			envValue:  "true",
			secret:    newSecret(map[string][]byte{"pass4SymmKey": []byte("")}),
			wantError: true,
			errMsg:    "secret is empty",
		},
		{
			name:      "other short secrets still rejected when env is true",
			envValue:  "true",
			secret:    newSecret(map[string][]byte{"pass4SymmKey": []byte("short"), "idxc_secret": []byte("short")}),
			wantError: true,
			errMsg:    "idxc_secret",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(ignorePass4SymmKeyLengthEnv, tt.envValue)
			err := validateNamespaceScopedSecrets(context.TODO(), tt.secret)

			if (err != nil) != tt.wantError {
				t.Errorf("validateNamespaceScopedSecrets() error = %v, wantError %v", err, tt.wantError)
			}

			if tt.wantError && err != nil && tt.errMsg != "" {
				if !strings.Contains(err.Error(), tt.errMsg) {
					t.Errorf("validateNamespaceScopedSecrets() error message = %v, want to contain %v", err.Error(), tt.errMsg)
				}
			}
		})
	}
}
