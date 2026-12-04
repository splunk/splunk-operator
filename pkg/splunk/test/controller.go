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

package test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	enterpriseApiV3 "github.com/splunk/splunk-operator/api/enterprise/v3"
	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	servicesApi "github.com/splunk/splunk-operator/api/services/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"sigs.k8s.io/controller-runtime/pkg/client"

	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
)

func init() {
	MockObjectCopiers = append(MockObjectCopiers, coreObjectCopier, appsObjectCopier, policyObjectCopier, enterpriseObjCopier)
	MockObjectListCopiers = append(MockObjectListCopiers, coreObjectListCopier, enterpriseObjListCopier)
}

// MockObjectCopiers is a slice of MockObjectCopier methods that MockClient uses to copy client.Objects
var MockObjectCopiers []MockObjectCopier

// MockObjectCopier is a method used to perform the typed copy of a client.Object from src to dst.
// It returns true if the client.Object was copied, or false if the type is unknown.
type MockObjectCopier func(dst, src *client.Object) bool

// enterpriseObjCopier is used to copy enterprise client.Objects
func enterpriseObjCopier(dst, src *client.Object) bool {
	dstP := *dst
	srcP := *src
	switch srcP.(type) {
	case *enterpriseApi.ClusterManager:
		*dstP.(*enterpriseApi.ClusterManager) = *srcP.(*enterpriseApi.ClusterManager)
	case *enterpriseApiV3.ClusterMaster:
		*dstP.(*enterpriseApiV3.ClusterMaster) = *srcP.(*enterpriseApiV3.ClusterMaster)
	case *enterpriseApi.IndexerCluster:
		*dstP.(*enterpriseApi.IndexerCluster) = *srcP.(*enterpriseApi.IndexerCluster)
	case *enterpriseApi.IngestorCluster:
		*dstP.(*enterpriseApi.IngestorCluster) = *srcP.(*enterpriseApi.IngestorCluster)
	case *enterpriseApi.Queue:
		*dstP.(*enterpriseApi.Queue) = *srcP.(*enterpriseApi.Queue)
	case *enterpriseApi.ObjectStorage:
		*dstP.(*enterpriseApi.ObjectStorage) = *srcP.(*enterpriseApi.ObjectStorage)
	case *enterpriseApi.LicenseManager:
		*dstP.(*enterpriseApi.LicenseManager) = *srcP.(*enterpriseApi.LicenseManager)
	case *enterpriseApiV3.LicenseMaster:
		*dstP.(*enterpriseApiV3.LicenseMaster) = *srcP.(*enterpriseApiV3.LicenseMaster)
	case *enterpriseApi.Standalone:
		*dstP.(*enterpriseApi.Standalone) = *srcP.(*enterpriseApi.Standalone)
	case *enterpriseApi.SearchHeadCluster:
		*dstP.(*enterpriseApi.SearchHeadCluster) = *srcP.(*enterpriseApi.SearchHeadCluster)
	case *enterpriseApi.MonitoringConsole:
		*dstP.(*enterpriseApi.MonitoringConsole) = *srcP.(*enterpriseApi.MonitoringConsole)
	case *enterpriseApi.NoahCluster:
		*dstP.(*enterpriseApi.NoahCluster) = *srcP.(*enterpriseApi.NoahCluster)
	case *servicesApi.KVService:
		*dstP.(*servicesApi.KVService) = *srcP.(*servicesApi.KVService)
	default:
		return false
	}
	return true
}

// coreObjectCopier is used to copy corev1 client.Objects
func coreObjectCopier(dst, src *client.Object) bool {
	dstP := *dst
	srcP := *src
	if reflect.TypeOf(dstP).String() == reflect.TypeOf(*src).String() {
		switch (srcP).(type) {
		case *corev1.Namespace:
			*dstP.(*corev1.Namespace) = *srcP.(*corev1.Namespace)
		case *corev1.ConfigMap:
			*dstP.(*corev1.ConfigMap) = *srcP.(*corev1.ConfigMap)
		case *corev1.Secret:
			*dstP.(*corev1.Secret) = *srcP.(*corev1.Secret)
		case *corev1.PersistentVolumeClaim:
			*dstP.(*corev1.PersistentVolumeClaim) = *srcP.(*corev1.PersistentVolumeClaim)
		case *corev1.Service:
			*dstP.(*corev1.Service) = *srcP.(*corev1.Service)
		case *corev1.Pod:
			*dstP.(*corev1.Pod) = *srcP.(*corev1.Pod)
		case *corev1.ServiceAccount:
			*dstP.(*corev1.ServiceAccount) = *srcP.(*corev1.ServiceAccount)
		default:
			return false
		}
	}
	return true
}

// MockObjectListCopiers is a slice of MockObjectListCopier methods that MockClient uses to copy client.ObjectList
var MockObjectListCopiers []MockObjectListCopier

// MockObjectListCopier is a method used to perform the typed copy of a client.ObjectList from src to dst.
// It returns true if the client.ObjectList was copied, or false if the type is unknown.
type MockObjectListCopier func(dst, src *client.ObjectList) bool

// enterpriseObjListCopier is used to copy enterprise client.Objects
func enterpriseObjListCopier(dst, src *client.ObjectList) bool {
	dstP := *dst
	srcP := *src
	switch srcP.(type) {
	case *enterpriseApi.IndexerClusterList:
		*dstP.(*enterpriseApi.IndexerClusterList) = *srcP.(*enterpriseApi.IndexerClusterList)
	case *enterpriseApi.IngestorClusterList:
		*dstP.(*enterpriseApi.IngestorClusterList) = *srcP.(*enterpriseApi.IngestorClusterList)
	case *enterpriseApi.LicenseManagerList:
		*dstP.(*enterpriseApi.LicenseManagerList) = *srcP.(*enterpriseApi.LicenseManagerList)
	case *enterpriseApiV3.LicenseMasterList:
		*dstP.(*enterpriseApiV3.LicenseMasterList) = *srcP.(*enterpriseApiV3.LicenseMasterList)
	case *enterpriseApi.SearchHeadClusterList:
		*dstP.(*enterpriseApi.SearchHeadClusterList) = *srcP.(*enterpriseApi.SearchHeadClusterList)
	case *enterpriseApi.ClusterManagerList:
		*dstP.(*enterpriseApi.ClusterManagerList) = *srcP.(*enterpriseApi.ClusterManagerList)
	case *enterpriseApiV3.ClusterMasterList:
		*dstP.(*enterpriseApiV3.ClusterMasterList) = *srcP.(*enterpriseApiV3.ClusterMasterList)
	case *enterpriseApi.StandaloneList:
		*dstP.(*enterpriseApi.StandaloneList) = *srcP.(*enterpriseApi.StandaloneList)
	case *enterpriseApi.MonitoringConsoleList:
		*dstP.(*enterpriseApi.MonitoringConsoleList) = *srcP.(*enterpriseApi.MonitoringConsoleList)
	case *servicesApi.KVServiceList:
		*dstP.(*servicesApi.KVServiceList) = *srcP.(*servicesApi.KVServiceList)
	default:
		return false
	}
	return true
}

// coreObjectListCopier is used to copy corev1 client.ObjectList
func coreObjectListCopier(dst, src *client.ObjectList) bool {
	dstP := *dst
	srcP := *src
	if reflect.TypeOf(dstP).String() == reflect.TypeOf(*src).String() {
		switch (srcP).(type) {
		case *corev1.PersistentVolumeClaimList:
			*dstP.(*corev1.PersistentVolumeClaimList) = *srcP.(*corev1.PersistentVolumeClaimList)
		case *corev1.SecretList:
			*dstP.(*corev1.SecretList) = *srcP.(*corev1.SecretList)
		default:
			return false
		}
	}
	return true
}

// policyObjectCopier is used to copy policyv1 client.Objects
func policyObjectCopier(dst, src *client.Object) bool {
	srcP := *src
	dstP := *dst
	switch srcP.(type) {
	case *policyv1.PodDisruptionBudget:
		*dstP.(*policyv1.PodDisruptionBudget) = *srcP.(*policyv1.PodDisruptionBudget)
	default:
		return false
	}
	return true
}

// appsObjectCopier is used to copy appsv1 client.Objects
func appsObjectCopier(dst, src *client.Object) bool {
	srcP := *src
	dstP := *dst
	switch srcP.(type) {
	case *appsv1.Deployment:
		*dstP.(*appsv1.Deployment) = *srcP.(*appsv1.Deployment)
	case *appsv1.StatefulSet:
		*dstP.(*appsv1.StatefulSet) = *srcP.(*appsv1.StatefulSet)
	default:
		return false
	}
	return true
}

// copyMockObject uses the global MockObjectCopiers to perform the typed copy of a client.Object from src to dst
func copyMockObject(dst, src *client.Object) {
	for n := range MockObjectCopiers {
		if MockObjectCopiers[n](dst, src) {
			return
		}
	}
	//FIXME
	//srcP := *src
	// default if no types match
	//*dst = srcP.DeepCopyObject()
	// Set GVK if missing
	srcObj := *src
	gvk := srcObj.GetObjectKind().GroupVersionKind()
	if gvk.Empty() {
		gvk = schema.GroupVersionKind{
			Group:   "enterprise.splunk.com", // Replace with your default group
			Version: "v4",
			Kind:    reflect.TypeOf(srcObj).Elem().Name(),
		}
		srcObj.GetObjectKind().SetGroupVersionKind(gvk)
	}

	*dst = srcObj.DeepCopyObject().(client.Object)
}

// copyMockObjectList uses the global MockObjectCopiers to perform the typed copy of a client.Object from src to dst
func copyMockObjectList(dst, src *client.ObjectList) {
	for n := range MockObjectListCopiers {
		if MockObjectListCopiers[n](dst, src) {
			return
		}
	}
	//FIXME
	//srcP := *src
	// default if no types match
	//*dst = srcP.DeepCopyObject()
}

// MockFuncCall is used to record a function call to MockClient methods
type MockFuncCall struct {
	CTX      context.Context
	Key      client.ObjectKey
	ListOpts []client.ListOption
	Obj      client.Object
	ObjList  client.ObjectList
	MetaName string
}

// MockStatusWriter is used to mock methods for the Kubernetes controller-runtime client
type MockStatusWriter struct {
	// Err is the error code that will be returned by function calls
	Err error

	// Calls is a record of all MockStatusWriter Update() calls
	Calls []MockFuncCall
}

// Update returns status writer's Err field
func (c MockStatusWriter) Create(ctx context.Context, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
	return nil
}

// Update returns status writer's Err field
func (c MockStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	c.Calls = append(c.Calls, MockFuncCall{
		CTX: ctx,
		Obj: obj,
	})
	return c.Err
}

// Patch returns status writer's Err field
func (c MockStatusWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	c.Calls = append(c.Calls, MockFuncCall{
		CTX: ctx,
		Obj: obj,
	})
	return c.Err
}

// Apply returns status writer's Err field
func (c MockStatusWriter) Apply(ctx context.Context, applyConfig runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
	c.Calls = append(c.Calls, MockFuncCall{
		CTX: ctx,
	})
	return c.Err
}

// blank assignment to verify that MockSubResourceWriter implements client.SubResourceWriter
var _ client.SubResourceReader = &MockSubResourceReader{}

type MockSubResourceReader struct {
}

func (c MockSubResourceReader) Get(ctx context.Context, obj client.Object, subResource client.Object, opts ...client.SubResourceGetOption) error {
	return nil
}

// blank assignment to verify that MockSubResourceWriter implements client.SubResourceWriter
var _ client.SubResourceWriter = &MockSubResourceWriter{}

type MockSubResourceWriter struct {
	CreateErr error
}

func (c MockSubResourceWriter) Create(ctx context.Context, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
	return c.CreateErr
}

func (c MockSubResourceWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	return nil
}

func (c MockSubResourceWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	return nil
}

func (c MockSubResourceWriter) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
	return nil
}

type MockSubResourceClient struct {
	client.SubResourceReader
	client.SubResourceWriter
}

// blank assignment to verify that MockClient implements client.Client
var _ client.Client = &MockClient{}

// MockClient is used to mock methods for the Kubernetes controller-runtime client
type MockClient struct {
	// StatusWriter is a StatusWriter mock client returned by Status()
	StatusWriter MockStatusWriter

	// ListObj is used to assign obj parameter for List() calls
	ListObj client.ObjectList

	// State is used to maintain a simple state of objects in the cluster, where key = <type>-<namespace>-<name>
	State map[string]interface{}

	// Calls is a record of all MockClient function Calls
	Calls map[string][]MockFuncCall

	// error returned when an object is not found
	NotFoundError error

	// SubResourceCreateErr is returned by SubResource("eviction").Create() when set
	SubResourceCreateErr error

	// induceError is used to induce an error whenever required
	InduceErrorKind map[string]error
}

func (c MockClient) GroupVersionKindFor(obj runtime.Object) (schema.GroupVersionKind, error) {
	return schema.GroupVersionKind{}, nil
}

func (c MockClient) IsObjectNamespaced(obj runtime.Object) (bool, error) {
	return true, nil
}

// RESTMapper wrapper for REST Client
// FIXME
func (c MockClient) RESTMapper() meta.RESTMapper {
	ne := meta.NewDefaultRESTMapper([]schema.GroupVersion{
		{Group: "enterprise.splunk.com", Version: "v1"}})
	return ne
}

// Scheme Wrapper for Scheme client object
// FIXME
func (c MockClient) Scheme() *runtime.Scheme {
	sc := &runtime.Scheme{}
	setupScheme(sc)
	return sc
}

// Get returns mock client's Err field
func (c MockClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	// Check for induced errors
	if value, ok := c.InduceErrorKind[splcommon.MockClientInduceErrorGet]; ok && value != nil {
		return value
	}
	c.Calls["Get"] = append(c.Calls["Get"], MockFuncCall{
		CTX: ctx,
		Key: key,
		Obj: obj,
	})
	getObj := c.State[getStateKeyWithKey(key, obj)]

	if getObj != nil {
		srcObj := getObj.(client.Object)
		copyMockObject(&obj, &srcObj)
		return nil
	}

	gvk := obj.GetObjectKind().GroupVersionKind()
	if gvk.Empty() {
		// Infer GVK from object type
		typeName := reflect.TypeOf(obj).Elem().Name()
		// Determine group based on type
		var group, version string
		switch obj.(type) {
		case *corev1.Namespace, *corev1.Pod, *corev1.Service, *corev1.ConfigMap, *corev1.Secret:
			group, version = "", "v1"
		case *appsv1.StatefulSet, *appsv1.Deployment:
			group, version = "apps", "v1"
		default:
			group, version = "enterprise.splunk.com", "v4"
		}
		gvk = schema.GroupVersionKind{
			Group:   group,
			Version: version,
			Kind:    typeName,
		}
	}

	dummySchemaResource := schema.GroupResource{
		Group:    gvk.Group,
		Resource: gvk.Kind,
	}
	c.NotFoundError = k8serrors.NewNotFound(dummySchemaResource, key.Name)
	return c.NotFoundError
}

// List returns mock client's Err field
func (c MockClient) List(ctx context.Context, obj client.ObjectList, opts ...client.ListOption) error {
	// Check for induced errors
	if value, ok := c.InduceErrorKind[splcommon.MockClientInduceErrorList]; ok && value != nil {
		return value
	}
	c.Calls["List"] = append(c.Calls["List"], MockFuncCall{
		CTX:      ctx,
		ListOpts: opts,
		ObjList:  obj,
	})

	// Only handle PodList for this test
	podList, ok := obj.(*corev1.PodList)
	if !ok {
		// fallback to old logic
		listObj := c.ListObj
		if listObj != nil {
			srcObj := listObj
			copyMockObjectList(&obj, &srcObj)
			return nil
		}
		if secretList, ok := obj.(*corev1.SecretList); ok {
			// With no list fixture, the Secret collection is empty.
			secretList.Items = nil
			return nil
		}
		return c.NotFoundError
	}

	// Gather label selector and namespace from opts
	var ns string
	var matchLabels map[string]string
	for _, opt := range opts {
		switch v := opt.(type) {
		case client.InNamespace:
			ns = string(v)
		case client.MatchingLabels:
			matchLabels = v
		}
	}

	// Filter pods in State
	for _, v := range c.State {
		pod, ok := v.(*corev1.Pod)
		if !ok {
			continue
		}
		if ns != "" && pod.Namespace != ns {
			continue
		}
		matches := true
		for k, val := range matchLabels {
			if pod.Labels[k] != val {
				matches = false
				break
			}
		}
		if matches {
			podList.Items = append(podList.Items, *pod)
		}
	}

	return nil
}

// Create returns mock client's Err field
func (c MockClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	// Check for induced errors
	if value, ok := c.InduceErrorKind[splcommon.MockClientInduceErrorCreate]; ok && value != nil {
		return value
	}
	c.Calls["Create"] = append(c.Calls["Create"], MockFuncCall{
		CTX: ctx,
		Obj: obj,
	})
	c.State[getStateKey(obj)] = obj
	return nil
}

// Delete returns mock client's Err field
func (c MockClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	// Check for induced errors
	if value, ok := c.InduceErrorKind[splcommon.MockClientInduceErrorDelete]; ok && value != nil {
		return value
	}
	c.Calls["Delete"] = append(c.Calls["Delete"], MockFuncCall{
		CTX: ctx,
		Obj: obj,
	})
	c.State[getStateKey(obj)] = nil
	return nil
}

// Update returns mock client's Err field
func (c MockClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	// Check for induced errors
	if value, ok := c.InduceErrorKind[splcommon.MockClientInduceErrorUpdate]; ok && value != nil {
		return value
	}
	c.Calls["Update"] = append(c.Calls["Update"], MockFuncCall{
		CTX: ctx,
		Obj: obj,
	})
	c.State[getStateKey(obj)] = obj
	return nil
}

// Patch returns mock client's Err field
func (c MockClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	c.Calls["Patch"] = append(c.Calls["Patch"], MockFuncCall{
		CTX: ctx,
		Obj: obj,
	})
	return nil
}

// DeleteAllOf returns mock client's Err field
func (c MockClient) DeleteAllOf(ctx context.Context, obj client.Object, opts ...client.DeleteAllOfOption) error {
	c.Calls["DeleteAllOf"] = append(c.Calls["DeleteAllOf"], MockFuncCall{
		CTX: ctx,
		Obj: obj,
	})
	return nil
}

// Status returns the mock client's StatusWriter
func (c MockClient) Status() client.StatusWriter {
	return c.StatusWriter
}

// Apply applies the given apply configuration to the mock client's state.
// Required by client.Client in controller-runtime v0.22+ (k8s.io/client-go v0.34+).
func (c MockClient) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
	if value, ok := c.InduceErrorKind[splcommon.MockClientInduceErrorApply]; ok && value != nil {
		return value
	}
	c.Calls["Apply"] = append(c.Calls["Apply"], MockFuncCall{CTX: ctx})
	return nil
}

// ResetCalls resets the function call tracker
func (c *MockClient) ResetCalls() {
	c.Calls = make(map[string][]MockFuncCall)
}

// ResetState resets the state of the MockClient
func (c *MockClient) ResetState() {
	c.State = make(map[string]interface{})
}

// AddObject adds an object to the MockClient's state
func (c *MockClient) AddObject(obj client.Object) {
	c.State[getStateKey(obj)] = obj
}

// AddObjects adds multiple objects to the MockClient's state
func (c *MockClient) AddObjects(objects []client.Object) {
	for _, obj := range objects {
		c.State[getStateKey(obj)] = obj
	}
}

// CheckCalls verifies that the wanted function calls were performed
func (c *MockClient) CheckCalls(t *testing.T, testname string, wantCalls map[string][]MockFuncCall) {
	notEmptyWantCalls := 0

	for methodName, wantFuncCalls := range wantCalls {
		gotFuncCalls, ok := c.Calls[methodName]

		if len(wantFuncCalls) > 0 {
			if !ok {
				t.Fatalf("%s: MockClient %s() calls = 0; want %d", testname, methodName, len(wantFuncCalls))
			}
			notEmptyWantCalls++
		}

		if len(gotFuncCalls) != len(wantFuncCalls) {
			test := []string{}
			for _, call := range gotFuncCalls {
				test = append(test, call.Key.String())
			}
			t.Fatalf("%s: MockClient %s() calls = %d; want %d, got: %s \n want: %s", testname, methodName, len(gotFuncCalls), len(wantFuncCalls), test, wantFuncCalls)
		}

		for n := range wantFuncCalls {
			if methodName == "List" {
				if !reflect.DeepEqual(gotFuncCalls[n].ListOpts, wantFuncCalls[n].ListOpts) {
					t.Errorf("%s: MockClient %s() call #%d = %v; want %v", testname, methodName, n, gotFuncCalls[n].ListOpts, wantFuncCalls[n].ListOpts)
				}
			} else {
				if wantFuncCalls[n].MetaName != "" {
					var got string
					if methodName == "Get" {
						got = getStateKeyWithKey(gotFuncCalls[n].Key, gotFuncCalls[n].Obj)
					} else {
						got = getStateKey(gotFuncCalls[n].Obj)
					}
					if got != wantFuncCalls[n].MetaName {
						t.Errorf("%s: MockClient %s() call #%d = %s; want %s", testname, methodName, n, got, wantFuncCalls[n].MetaName)
					}
				} else {
					if !reflect.DeepEqual(gotFuncCalls[n], wantFuncCalls[n]) {
						t.Errorf("%s: MockClient %s() call #%d = %v; want %v", testname, methodName, n, gotFuncCalls[n], wantFuncCalls[n])
					}
				}
			}
		}
	}

	if notEmptyWantCalls != len(c.Calls) {
		t.Errorf("%s: MockClient functions called = %d; want %d: calls=%v", testname, len(c.Calls), len(wantCalls), c.Calls)
	}
}

func setupScheme(scheme *runtime.Scheme) {
	enterpriseApi.AddToScheme(scheme)
	servicesApi.AddToScheme(scheme)
	enterpriseApiV3.AddToScheme(scheme)
	appsv1.AddToScheme(scheme)
	corev1.AddToScheme(scheme)
	// Add other necessary APIs
}

func (c *MockClient) SubResource(subResource string) client.SubResourceClient {
	src := MockSubResourceClient{
		SubResourceWriter: MockSubResourceWriter{CreateErr: c.SubResourceCreateErr},
	}
	return &src
}

// NewMockClientWithNamespaces seeds the namespaces required by workload configuration reads.
func NewMockClientWithNamespaces(names ...string) *MockClient {
	c := NewMockClient()
	for _, name := range names {
		c.AddObject(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}})
	}
	return c
}

// NewMockClient is used to create and initialize a new mock client
func NewMockClient() *MockClient {
	c := MockClient{
		State:           make(map[string]interface{}),
		Calls:           make(map[string][]MockFuncCall),
		NotFoundError:   errors.New("NotFound"),
		InduceErrorKind: make(map[string]error),
	}
	return &c
}

// getStateKeyFromObject returns a lookup key for the MockClient's state map
func getStateKey(obj client.Object) string {
	key := client.ObjectKey{
		Name:      obj.(splcommon.MetaObject).GetName(),
		Namespace: obj.(splcommon.MetaObject).GetNamespace(),
	}
	return getStateKeyWithKey(key, obj)
}

// getStateKey returns a lookup key for the MockClient's state map
func getStateKeyWithKey(key client.ObjectKey, obj client.Object) string {
	kind := reflect.TypeOf(obj).String()
	return fmt.Sprintf("%s-%s-%s", kind, key.Namespace, key.Name)
}

// testReconcileForResource is used to test create and update reconcile operations
func testReconcileForResource(t *testing.T, c *MockClient, methodPlus string, resource interface{},
	calls map[string][]MockFuncCall,
	reconcile func(*MockClient, interface{}) error) {

	// Create the CR. Having a CR instance helps to not to retry for the GET failures,
	// that way, predictable number of CRUD function calls to satisfy the test cases.
	switch resource.(type) {
	case *enterpriseApi.Standalone:
		cr := resource.(*enterpriseApi.Standalone)
		gvk := schema.GroupVersionKind{
			Group:   "enterprise.splunk.com",
			Version: "v4",
			Kind:    "Standalone",
		}
		cr.SetGroupVersionKind(gvk)
		c.Create(context.Background(), cr)

	case *enterpriseApiV3.LicenseMaster:
		cr := resource.(*enterpriseApiV3.LicenseMaster)
		gvk := schema.GroupVersionKind{
			Group:   "enterprise.splunk.com",
			Version: "v4",
			Kind:    "LicenseMaster",
		}
		cr.SetGroupVersionKind(gvk)
		c.Create(context.Background(), cr)

	case *enterpriseApi.LicenseManager:
		cr := resource.(*enterpriseApi.LicenseManager)
		gvk := schema.GroupVersionKind{
			Group:   "enterprise.splunk.com",
			Version: "v4",
			Kind:    "LicenseManager",
		}
		cr.SetGroupVersionKind(gvk)
		c.Create(context.Background(), cr)

	case *enterpriseApi.IndexerCluster:
		cr := resource.(*enterpriseApi.IndexerCluster)
		gvk := schema.GroupVersionKind{
			Group:   "enterprise.splunk.com",
			Version: "v4",
			Kind:    "IndexerCluster",
		}
		cr.SetGroupVersionKind(gvk)
		c.Create(context.Background(), cr)

	case *enterpriseApiV3.ClusterMaster:
		cr := resource.(*enterpriseApiV3.ClusterMaster)
		gvk := schema.GroupVersionKind{
			Group:   "enterprise.splunk.com",
			Version: "v4",
			Kind:    "ClusterMaster",
		}
		cr.SetGroupVersionKind(gvk)
		c.Create(context.Background(), cr)

	case *enterpriseApi.ClusterManager:
		cr := resource.(*enterpriseApi.ClusterManager)
		gvk := schema.GroupVersionKind{
			Group:   "enterprise.splunk.com",
			Version: "v4",
			Kind:    "ClusterManager",
		}
		cr.SetGroupVersionKind(gvk)
		c.Create(context.Background(), cr)

	case *enterpriseApi.MonitoringConsole:
		cr := resource.(*enterpriseApi.MonitoringConsole)
		gvk := schema.GroupVersionKind{
			Group:   "enterprise.splunk.com",
			Version: "v4",
			Kind:    "MonitoringConsole",
		}
		cr.SetGroupVersionKind(gvk)
		c.Create(context.Background(), cr)

	case *enterpriseApi.SearchHeadCluster:
		cr := resource.(*enterpriseApi.SearchHeadCluster)
		gvk := schema.GroupVersionKind{
			Group:   "enterprise.splunk.com",
			Version: "v4",
			Kind:    "SearchHeadCluster",
		}
		cr.SetGroupVersionKind(gvk)
		c.Create(context.Background(), cr)

	case *servicesApi.KVService:
		cr := resource.(*servicesApi.KVService)
		gvk := schema.GroupVersionKind{
			Group:   servicesApi.GroupVersion.Group,
			Version: servicesApi.GroupVersion.Version,
			Kind:    "KVService",
		}
		cr.SetGroupVersionKind(gvk)
		c.Create(context.Background(), cr)
	}

	// Workload resources require an existing namespace in Kubernetes.
	if object, ok := resource.(splcommon.MetaObject); ok && object.GetNamespace() != "" {
		c.AddObject(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: object.GetNamespace()}})
	}
	c.ResetCalls()
	err := reconcile(c, resource)
	if err != nil {
		t.Errorf("%s returned %v; want nil", methodPlus, err)
	}
	// Namespace discovery is covered by dedicated client-configuration tests.
	// Preserve these legacy assertions for the remaining resource operations.
	gets := c.Calls["Get"][:0]
	for _, call := range c.Calls["Get"] {
		if _, namespaceRead := call.Obj.(*corev1.Namespace); !namespaceRead {
			gets = append(gets, call)
		}
	}
	if len(gets) > 0 {
		c.Calls["Get"] = gets
	} else {
		delete(c.Calls, "Get")
	}
	c.CheckCalls(t, methodPlus, calls)
}

// ReconcileTester is used to test create and update reconcile operations
func ReconcileTester(t *testing.T, method string,
	current, revised interface{},
	createCalls, updateCalls map[string][]MockFuncCall,
	reconcile func(*MockClient, interface{}) error,
	listInvolved bool,
	initObjects ...client.Object) {

	// initialize client
	c := NewMockClient()
	c.AddObjects(initObjects)

	// test create new
	methodPlus := fmt.Sprintf("%s(create)", method)
	testReconcileForResource(t, c, methodPlus, current, createCalls, reconcile)

	// test no updates required for current
	methodPlus = fmt.Sprintf("%s(update-no-change)", method)
	var updateNoChangecalls map[string][]MockFuncCall
	if listInvolved {
		updateNoChangecalls = map[string][]MockFuncCall{"Get": createCalls["Get"], "List": createCalls["List"]}
	} else {
		updateNoChangecalls = map[string][]MockFuncCall{"Get": createCalls["Get"]}
	}
	if method == "TestApplyConfigMap" && len(updateCalls["Get"]) > 0 {
		updateNoChangecalls["Get"] = updateCalls["Get"]
	} else if method == "TestApplyNamespaceScopedSecretObject" && len(updateCalls["Get"]) > 0 {
		updateNoChangecalls["Get"] = updateCalls["Get"]
	} else if method == "TestApplySecret" && len(updateCalls["Get"]) > 0 {
		updateNoChangecalls["Get"] = updateCalls["Get"]
	}

	testReconcileForResource(t, c, methodPlus, current, updateNoChangecalls, reconcile)

	// test updates required
	methodPlus = fmt.Sprintf("%s(update-with-change)", method)
	testReconcileForResource(t, c, methodPlus, revised, updateCalls, reconcile)
}

// ReconcileTesterWithoutRedundantCheck is used to test create and update reconcile operations
func ReconcileTesterWithoutRedundantCheck(t *testing.T, method string,
	current, revised interface{},
	createCalls, updateCalls map[string][]MockFuncCall,
	reconcile func(*MockClient, interface{}) error,
	listInvolved bool,
	initObjects ...client.Object) {

	// initialize client
	c := NewMockClient()
	c.AddObjects(initObjects)

	// test create new
	methodPlus := fmt.Sprintf("%s(create)", method)
	testReconcileForResource(t, c, methodPlus, current, createCalls, reconcile)

	// test updates required
	methodPlus = fmt.Sprintf("%s(update-with-change)", method)
	testReconcileForResource(t, c, methodPlus, revised, updateCalls, reconcile)
}

// PodManagerUpdateTester is used to a single reconcile update using a StatefulSetPodManager
func PodManagerUpdateTester(t *testing.T, method string, mgr splcommon.StatefulSetPodManager,
	desiredReplicas int32, wantPhase enterpriseApi.Phase, statefulSet *appsv1.StatefulSet,
	wantCalls map[string][]MockFuncCall, wantError error, initObjects ...client.Object) {

	// initialize client
	c := NewMockClient()
	c.AddObjects(initObjects)
	ctx := context.TODO()

	// test update
	gotPhase, err := mgr.Update(ctx, c, statefulSet, desiredReplicas)
	if (err == nil && wantError != nil) ||
		(err != nil && wantError == nil) ||
		(err != nil && wantError != nil && errors.Is(err, wantError)) {
		t.Errorf("%s returned error %v; want %v", method, err, wantError)
	}
	if gotPhase != wantPhase {
		t.Errorf("%s returned phase=%s; want %s", method, gotPhase, wantPhase)
	}

	// check calls
	c.CheckCalls(t, method, wantCalls)
}

// PodManagerTester is used to test StatefulSetPodManager reconcile operations
func PodManagerTester(t *testing.T, method string, mgr splcommon.StatefulSetPodManager) {
	// test create
	funcCalls := []MockFuncCall{
		{MetaName: "*v1.StatefulSet-test-splunk-stack1"},
		{MetaName: "*v1.Pod-test-splunk-stack1-0"},
	}
	createCalls := map[string][]MockFuncCall{"Get": {funcCalls[0]}, "Create": {funcCalls[0]}}
	var replicas int32 = 1
	current := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "splunk-stack1",
			Namespace: "test",
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas,
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
				{ObjectMeta: metav1.ObjectMeta{Name: "pvc-etc", Namespace: "test"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "pvc-var", Namespace: "test"}},
			},
		},
		Status: appsv1.StatefulSetStatus{
			Replicas:        replicas,
			ReadyReplicas:   replicas,
			UpdatedReplicas: replicas,
			UpdateRevision:  "v1",
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "splunk-stack1-0",
			Namespace: "test",
			Labels: map[string]string{
				"controller-revision-hash": "v0",
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{
				{Ready: true},
			},
		},
	}

	PodManagerUpdateTester(t, method, mgr, 1, enterpriseApi.PhasePending, current, createCalls, nil)

	// test update
	revised := current.DeepCopy()
	revised.Spec.Template.ObjectMeta.Labels = map[string]string{"one": "two"}
	updateCalls := map[string][]MockFuncCall{"Get": {funcCalls[0], funcCalls[0]}, "Update": {funcCalls[0]}}
	methodPlus := fmt.Sprintf("%s(%s)", method, "Update StatefulSet")
	PodManagerUpdateTester(t, methodPlus, mgr, 1, enterpriseApi.PhaseUpdating, revised, updateCalls, nil, current)

	// test scale up (zero ready so far; wait for ready)
	revised = current.DeepCopy()
	current.Status.ReadyReplicas = 0
	scaleUpCalls := map[string][]MockFuncCall{"Get": {funcCalls[0], funcCalls[0]}}
	methodPlus = fmt.Sprintf("%s(%s)", method, "ScalingUp, 0 ready")
	PodManagerUpdateTester(t, methodPlus, mgr, 1, enterpriseApi.PhasePending, revised, scaleUpCalls, nil, current)

	// test scale up (1 ready scaling to 2; wait for ready)
	replicas = 2
	current.Status.Replicas = 2
	current.Status.ReadyReplicas = 1
	methodPlus = fmt.Sprintf("%s(%s)", method, "ScalingUp, 1/2 ready")
	PodManagerUpdateTester(t, methodPlus, mgr, 2, enterpriseApi.PhaseScalingUp, revised, scaleUpCalls, nil, current, pod)

	// test scale up (1 ready scaling to 2)
	replicas = 1
	current.Status.Replicas = 1
	current.Status.ReadyReplicas = 1
	updateCalls = map[string][]MockFuncCall{"Get": {funcCalls[0], funcCalls[0]}, "Update": {funcCalls[0]}}
	methodPlus = fmt.Sprintf("%s(%s)", method, "ScalingUp, Update Replicas 1=>2")
	PodManagerUpdateTester(t, methodPlus, mgr, 2, enterpriseApi.PhaseScalingUp, revised, updateCalls, nil, current, pod)

	// test scale down (2 ready, 1 desired)
	replicas = 1
	current.Status.Replicas = 1
	current.Status.ReadyReplicas = 2
	delete(scaleUpCalls, "Update")
	methodPlus = fmt.Sprintf("%s(%s)", method, "ScalingDown, Ready > Replicas")
	PodManagerUpdateTester(t, methodPlus, mgr, 1, enterpriseApi.PhaseScalingDown, revised, scaleUpCalls, nil, current, pod)

	// test scale down (2 ready scaling down to 1)
	pvcCalls := []MockFuncCall{
		{MetaName: "*v1.PersistentVolumeClaim-test-pvc-etc-splunk-stack1-1"},
		{MetaName: "*v1.PersistentVolumeClaim-test-pvc-var-splunk-stack1-1"},
	}
	scaleDownCalls := map[string][]MockFuncCall{
		"Get":    {funcCalls[0], funcCalls[0], pvcCalls[0], pvcCalls[1]},
		"Update": {funcCalls[0]},
		"Delete": pvcCalls,
	}
	pvcList := []*corev1.PersistentVolumeClaim{
		{ObjectMeta: metav1.ObjectMeta{Name: "pvc-etc-splunk-stack1-1", Namespace: "test"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "pvc-var-splunk-stack1-1", Namespace: "test"}},
	}
	replicas = 2
	current.Status.Replicas = 2
	current.Status.ReadyReplicas = 2
	methodPlus = fmt.Sprintf("%s(%s)", method, "ScalingDown, Update Replicas 2=>1")
	PodManagerUpdateTester(t, methodPlus, mgr, 1, enterpriseApi.PhaseScalingDown, revised, scaleDownCalls, nil, current, pod, pvcList[0], pvcList[1])

	// test pod not found
	replicas = 1
	current.Status.Replicas = 1
	current.Status.ReadyReplicas = 1
	podCalls := []MockFuncCall{funcCalls[0], funcCalls[0], {MetaName: "*v1.Pod-test-splunk-stack1-0"}}
	getPodCalls := map[string][]MockFuncCall{"Get": podCalls}
	//getPodCalls := map[string][]MockFuncCall{}
	methodPlus = fmt.Sprintf("%s(%s)", method, "Pod not found")
	groupResource := schema.GroupResource{
		Group:    "test",
		Resource: "test",
	}
	newNotFoundError := k8serrors.NewNotFound(groupResource, "test")
	PodManagerUpdateTester(t, methodPlus, mgr, 1, enterpriseApi.PhaseError, revised, getPodCalls, newNotFoundError, current)

	labels := map[string]string{
		"app.kubernetes.io/component":  "versionedSecrets",
		"app.kubernetes.io/managed-by": "splunk-operator",
	}
	listOpts := []client.ListOption{
		client.InNamespace("test"),
		client.MatchingLabels(labels),
	}
	listmockCall := []MockFuncCall{
		{ListOpts: listOpts}}

	delCalls := []MockFuncCall{{MetaName: "*v1.Pod-test-splunk-stack1-0"}}
	updatePodCalls := map[string][]MockFuncCall{"Get": podCalls, "Delete": delCalls}
	methodPlus = fmt.Sprintf("%s(%s)", method, "Recycle pod")
	PodManagerUpdateTester(t, methodPlus, mgr, 1, enterpriseApi.PhaseUpdating, revised, updatePodCalls, nil, current, pod)

	// test all pods ready
	pod.ObjectMeta.Labels["controller-revision-hash"] = "v1"
	methodPlus = fmt.Sprintf("%s(%s)", method, "All pods ready")

	getPodCalls["List"] = []MockFuncCall{listmockCall[0]}

	PodManagerUpdateTester(t, methodPlus, mgr, 1, enterpriseApi.PhaseReady, revised, getPodCalls, nil, current, pod)

	// test pod not ready
	pod.Status.Phase = corev1.PodPending
	delete(getPodCalls, "List")
	methodPlus = fmt.Sprintf("%s(%s)", method, "Pod not ready")
	PodManagerUpdateTester(t, methodPlus, mgr, 1, enterpriseApi.PhaseUpdating, revised, getPodCalls, nil, current, pod)
}
