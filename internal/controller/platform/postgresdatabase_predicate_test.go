/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller

import (
	"testing"
	"time"

	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestPostgresDatabasePredicator(t *testing.T) {
	t.Parallel()
	pred := postgresDatabasePredicator()

	base := &platformv1alpha1.PostgresDatabase{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "db1",
			Namespace:  "default",
			Generation: 1,
			Finalizers: []string{postgresDatabaseFinalizer},
		},
	}

	deletionTime := metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	cases := []struct {
		name   string
		mutate func(c *platformv1alpha1.PostgresDatabase)
		want   bool
	}{
		{name: "no change", mutate: func(c *platformv1alpha1.PostgresDatabase) {}, want: false},
		{name: "generation change", mutate: func(c *platformv1alpha1.PostgresDatabase) { c.Generation = 2 }, want: true},
		{name: "deletion timestamp change", mutate: func(c *platformv1alpha1.PostgresDatabase) { c.DeletionTimestamp = &deletionTime }, want: true},
		{name: "finalizer change", mutate: func(c *platformv1alpha1.PostgresDatabase) { c.Finalizers = nil }, want: true},
		{name: "annotation change", mutate: func(c *platformv1alpha1.PostgresDatabase) {
			c.Annotations = map[string]string{"some-annotation": "new"}
		}, want: false},
		{name: "label change", mutate: func(c *platformv1alpha1.PostgresDatabase) { c.Labels = map[string]string{"app": "database"} }, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			oldObj := base.DeepCopy()
			newObj := base.DeepCopy()
			tc.mutate(newObj)

			got := pred.Update(event.UpdateEvent{ObjectOld: oldObj, ObjectNew: newObj})
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestPostgresDatabasePredicatorIgnoresUnchangedWrongType(t *testing.T) {
	t.Parallel()
	pred := postgresDatabasePredicator()

	got := pred.Update(event.UpdateEvent{
		ObjectOld: &corev1.ConfigMap{},
		ObjectNew: &corev1.ConfigMap{},
	})

	assert.False(t, got)
}

func TestDatabaseSecretPredicator(t *testing.T) {
	t.Parallel()
	pred := databaseSecretPredicator()

	assert.False(t, pred.Create(event.CreateEvent{Object: &corev1.Secret{}}))
	assert.False(t, pred.Update(event.UpdateEvent{
		ObjectOld: &corev1.Secret{ObjectMeta: metav1.ObjectMeta{ResourceVersion: "1"}},
		ObjectNew: &corev1.Secret{ObjectMeta: metav1.ObjectMeta{ResourceVersion: "2"}},
	}))
	assert.True(t, pred.Delete(event.DeleteEvent{Object: &corev1.Secret{}}))
	old := &corev1.Secret{ResourceVersion: "1"}
	deleting := old.DeepCopy()
	deleting.ResourceVersion, deleting.DeletionTimestamp = "2", new(metav1.Now())
	assert.True(t, pred.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: deleting}), "deletion starts with an update while a finalizer retains the Secret")
	unchanged := deleting.DeepCopy()
	unchanged.ResourceVersion = "3"
	assert.False(t, pred.Update(event.UpdateEvent{ObjectOld: deleting, ObjectNew: unchanged}))
	assert.False(t, pred.Update(event.UpdateEvent{}))
}

func TestDatabaseSecretPredicatorControllerOwnership(t *testing.T) {
	controller := metav1.OwnerReference{APIVersion: "platform.splunk.com/v1alpha1", Kind: "PostgresDatabase", Name: "primary", UID: "database-uid", Controller: new(true)}
	original := &corev1.Secret{OwnerReferences: []metav1.OwnerReference{controller}}
	for _, test := range []struct {
		name   string
		change func(*corev1.Secret)
		want   bool
	}{
		{name: "unchanged", change: func(*corev1.Secret) {}},
		{name: "controller removed", change: func(secret *corev1.Secret) { secret.OwnerReferences = nil }, want: true},
		{name: "controller UID", change: func(secret *corev1.Secret) { secret.OwnerReferences[0].UID = "replacement" }, want: true},
		{name: "controller name", change: func(secret *corev1.Secret) { secret.OwnerReferences[0].Name = "other" }, want: true},
		{name: "controller kind", change: func(secret *corev1.Secret) { secret.OwnerReferences[0].Kind = "ConfigMap" }, want: true},
		{name: "controller disabled", change: func(secret *corev1.Secret) { secret.OwnerReferences[0].Controller = new(false) }, want: true},
		{name: "non-controller owner", change: func(secret *corev1.Secret) {
			secret.OwnerReferences = append(secret.OwnerReferences, metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "audit", UID: "audit-uid"})
		}},
		{name: "data", change: func(secret *corev1.Secret) { secret.Data = map[string][]byte{"password": []byte("updated")} }},
		{name: "labels", change: func(secret *corev1.Secret) { secret.Labels = map[string]string{"example.com/note": "updated"} }},
		{name: "annotations", change: func(secret *corev1.Secret) { secret.Annotations = map[string]string{"example.com/note": "updated"} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			updated := original.DeepCopy()
			test.change(updated)
			pred := databaseSecretPredicator()
			assert.Equal(t, test.want, pred.Update(event.UpdateEvent{ObjectOld: original, ObjectNew: updated}))
			assert.Equal(t, test.want, pred.Update(event.UpdateEvent{ObjectOld: updated, ObjectNew: original}), "ownership restoration must trigger too")
		})
	}
}
