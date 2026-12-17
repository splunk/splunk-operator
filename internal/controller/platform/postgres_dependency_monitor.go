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
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

type cnpgDependencyMonitor struct {
	reader      client.Reader
	dependency  cnpgDependency
	list        client.ObjectList
	events      chan event.GenericEvent
	interval    time.Duration
	initialized bool
	available   bool
}

func (*cnpgDependencyMonitor) NeedLeaderElection() bool { return true }

// poll queues resources on availability transitions; listing and delivery must
// complete before remembering a transition so a transient failure can retry it.
func (m *cnpgDependencyMonitor) poll(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	available := m.dependency.Check(ctx) == nil
	if (m.initialized && available == m.available) || (!m.initialized && available) {
		m.initialized, m.available = true, available
		return nil
	}
	list := m.list.DeepCopyObject().(client.ObjectList)
	if err := m.reader.List(ctx, list); err != nil {
		return err
	}
	objects, err := meta.ExtractList(list)
	if err != nil {
		return err
	}
	for _, item := range objects {
		object, ok := item.(client.Object)
		if !ok {
			return fmt.Errorf("CNPG dependency list contains %T, expected Kubernetes object", item)
		}
		select {
		case m.events <- event.GenericEvent{Object: object}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	m.initialized, m.available = true, available
	return nil
}

func (m *cnpgDependencyMonitor) Start(ctx context.Context) error {
	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()
	for {
		if err := m.poll(ctx); err != nil && ctx.Err() == nil {
			ctrl.Log.WithName("cnpg-availability").Error(err, "unable to queue PostgreSQL resources after CNPG availability change")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func watchCNPGAvailability(mgr ctrl.Manager, dependency cnpgDependency, list client.ObjectList) (source.Source, error) {
	if dependency == nil {
		return nil, nil
	}
	monitor := &cnpgDependencyMonitor{reader: mgr.GetClient(), dependency: dependency, list: list, events: make(chan event.GenericEvent), interval: cnpgDependencyRetry}
	if err := mgr.Add(monitor); err != nil {
		return nil, err
	}
	return source.Channel(monitor.events, &handler.EnqueueRequestForObject{}), nil
}
