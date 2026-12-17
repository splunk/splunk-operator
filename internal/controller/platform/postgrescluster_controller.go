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
	"log/slog"
	"strings"

	cmapi "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	platformv1alpha1 "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	"github.com/splunk/splunk-operator/pkg/logging"
	majorupgradeadapter "github.com/splunk/splunk-operator/pkg/postgresql/cluster/adapter/major_version_upgrade"
	clustercore "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core"
	majorversionupgradetypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	usecases "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/use_cases"
	majorversionupgrade "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/use_cases/major_version_upgrade/use_case"
	certmanageradapter "github.com/splunk/splunk-operator/pkg/postgresql/cluster/infrastructure/certmanager"
	cnpgadapter "github.com/splunk/splunk-operator/pkg/postgresql/cluster/infrastructure/cnpg"
	clusterk8s "github.com/splunk/splunk-operator/pkg/postgresql/cluster/infrastructure/k8s"
	tlsport "github.com/splunk/splunk-operator/pkg/postgresql/cluster/ports/tls"
	dbadapter "github.com/splunk/splunk-operator/pkg/postgresql/database/adapter"
	identityadapter "github.com/splunk/splunk-operator/pkg/postgresql/shared/adapter/identity"
	"github.com/splunk/splunk-operator/pkg/postgresql/shared/ports"
	"github.com/splunk/splunk-operator/pkg/postgresql/shared/predicates"
	sharedreconcile "github.com/splunk/splunk-operator/pkg/postgresql/shared/reconcile"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	ClusterTotalWorker int = 2

	// indexExternalSuperuserSecret maps a PostgresCluster CR by the external
	// Secret name it references via spec.passwordConfig.superuserExternalSecretRef.
	// Used by enqueueClustersForExternalSecret to find clusters that care about
	// a given Secret when that Secret is not owned by the cluster.
	indexExternalSuperuserSecret = "spec.passwordConfig.superuserExternalSecretRef.name"
)

// PostgresClusterReconciler reconciles PostgresCluster resources.
type PostgresClusterReconciler struct {
	client.Client
	// APIReader supplies uncached state for lifecycle decisions.
	APIReader client.Reader
	Scheme    *runtime.Scheme
	Recorder  record.EventRecorder
	Metrics   ports.Recorder
	// IdentityResolver is shared with the PostgresDatabase reconciler so both
	// controllers resolve the same PostgresCluster identity contract.
	IdentityResolver *identityadapter.IdentityResolver
	CNPGAvailability cnpgDependency
}

// +kubebuilder:rbac:groups=platform.splunk.com,resources=postgresclusters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.splunk.com,resources=postgresclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.splunk.com,resources=postgresclusters/finalizers,verbs=update
// +kubebuilder:rbac:groups=platform.splunk.com,resources=postgresclusterclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups=platform.splunk.com,resources=postgresdatabases,verbs=get;list;watch
// +kubebuilder:rbac:groups=platform.splunk.com,resources=postgresdatabases/status,verbs=get;list;watch
// +kubebuilder:rbac:groups=postgresql.cnpg.io,resources=clusters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=postgresql.cnpg.io,resources=clusters/status,verbs=get
// +kubebuilder:rbac:groups=postgresql.cnpg.io,resources=poolers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=postgresql.cnpg.io,resources=poolers/status,verbs=get
// +kubebuilder:rbac:groups=postgresql.cnpg.io,resources=scheduledbackups,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=postgresql.cnpg.io,resources=scheduledbackups/status,verbs=get
// +kubebuilder:rbac:groups=postgresql.cnpg.io,resources=backups,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=postgresql.cnpg.io,resources=backups/status,verbs=get
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots,verbs=get;list;patch
// +kubebuilder:rbac:groups=postgresql.cnpg.io,resources=publications,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=postgresql.cnpg.io,resources=publications/status,verbs=get
// +kubebuilder:rbac:groups=postgresql.cnpg.io,resources=subscriptions,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=postgresql.cnpg.io,resources=subscriptions/status,verbs=get
// +kubebuilder:rbac:groups=core,resources=events,verbs=get;create;patch
// +kubebuilder:rbac:groups=core,resources=configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cert-manager.io,resources=certificates,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cert-manager.io,resources=issuers;clusterissuers,verbs=get;list;watch
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch

func (r *PostgresClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := slog.Default().With("controller", "PostgresCluster", "name", req.Name, "namespace", req.Namespace, "reconcileID", controller.ReconcileIDFromContext(ctx))
	ctx = logging.WithLogger(ctx, logger)
	dependencyResult, blocked, dependencyErr := checkCNPGDependency(ctx, r.Client, r.CNPGAvailability, req.NamespacedName, &platformv1alpha1.PostgresCluster{})
	if blocked {
		return dependencyResult, dependencyErr
	}
	rc := &clustercore.ReconcileContext{
		Finalizer:               majorupgradeadapter.NewClusterFinalizer(r.Client, r.APIReader, r.Recorder),
		Client:                  r.Client,
		APIReader:               r.APIReader,
		Scheme:                  r.Scheme,
		Recorder:                r.Recorder,
		Metrics:                 r.Metrics,
		UseCaseRegistryProvider: r.useCaseRegistry,
		ClusterCardResolver:     r.IdentityResolver,
		EnvironmentNamer:        r.IdentityResolver,
		ClusterInputFactory:     identityadapter.ClusterInputFromPostgresCluster,
		ServerTLSManager:        certmanageradapter.NewManager(r.Client),
	}
	result, err := clustercore.PostgresClusterService(ctx, rc, req, dbadapter.NewRoleSweeper,
		cnpgadapter.NewBackupBackend(r.Client, r.Scheme),
		newCustomMetricsFactory(r.Client, r.Scheme), cnpgadapter.NewRecoveryBackend())
	err = combineCNPGDependencyError(dependencyErr, err)
	if sharedreconcile.IsPureConflict(err) {
		return ctrl.Result{Requeue: true}, nil
	}
	return result, err
}

// useCaseRegistry decides which use cases may run this reconcile pass and
// returns a dumb factory for each. Relevance is decided HERE, at registry-build
// time, where the live cluster spec is in hand: a use case whose feature is
// switched off is simply omitted from the map — never constructed, never
// scheduled — so the steady-state cost of an inactive feature is one cheap
// check here, not adapter construction or status reads. The factories
// themselves contain no decision logic; they only build. Adding a use case
// means adding one relevance check + factory here, not growing a shared ports
// aggregate built up front.
func (r *PostgresClusterReconciler) useCaseRegistry(key types.NamespacedName, cluster *platformv1alpha1.PostgresCluster, mergedConfig *clustercore.MergedConfig) map[string]usecases.Factory {
	return map[string]usecases.Factory{
		majorversionupgradetypes.UseCaseName: r.newMajorUpgradeUseCase(key, cluster, mergedConfig),
	}
}

// newMajorUpgradeUseCase is the dumb factory for the major-version upgrade use
// case: it closes over the per-reconcile runtime state and wires the three
// adapters when invoked, with no relevance logic of its own (useCaseRegistry
// already decided this use case is relevant before registering it).
func (r *PostgresClusterReconciler) newMajorUpgradeUseCase(key types.NamespacedName, cluster *platformv1alpha1.PostgresCluster, mergedConfig *clustercore.MergedConfig) usecases.Factory {
	return func() (usecases.UseCase, error) {
		if majorversionupgradetypes.ClusterCleanupPending(cluster) {
			stateStore, err := clusterk8s.NewClusterStateStoreWithReader(r.Client, r.APIReader, key)
			if err != nil {
				return nil, fmt.Errorf("construct cleanup state store: %w", err)
			}
			cleaner, err := majorupgradeadapter.NewBlueGreenCleanup(r.Client, r.APIReader, key, cluster)
			if err != nil {
				return nil, err
			}
			notifier := majorupgradeadapter.NewUpgradeNotifier(&recorderEventEmitter{r.Recorder}, cluster)
			return majorversionupgrade.NewCleanupUseCase(majorupgradeadapter.NewMajorUpgradeStateStore(stateStore), cleaner, notifier), nil
		}
		targetImage, err := clustercore.EffectivePostgresImage(mergedConfig)
		recovery := activeCutoverStage(cluster).OwnsRecovery()
		if cluster != nil && len(cluster.Status.PostgresMajorUpgradeStatus) > 0 {
			latest := majorversionupgradetypes.LatestAttempt(cluster.Status.PostgresMajorUpgradeStatus)
			recovery = recovery || majorversionupgradetypes.BlueGreenCancellationPending(&cluster.Spec, *latest) ||
				majorversionupgradetypes.MonitorRestoredSource(latest)
		}
		if err != nil && !recovery {
			return nil, fmt.Errorf("resolve major-upgrade target image: %w", err)
		}
		targetVersion := ""
		if mergedConfig != nil && mergedConfig.Spec != nil && mergedConfig.Spec.PostgresVersion != nil {
			targetVersion = *mergedConfig.Spec.PostgresVersion
		}
		if targetVersion == "" && cluster != nil && len(cluster.Status.PostgresMajorUpgradeStatus) > 0 {
			entry := cluster.Status.PostgresMajorUpgradeStatus[len(cluster.Status.PostgresMajorUpgradeStatus)-1]
			if entry.BlueGreen != nil && entry.TargetPgVersion != nil {
				// Recovery cannot depend on a class that disappeared after fencing.
				targetVersion = *entry.TargetPgVersion
			}
		}
		backupMethod, backupPluginName, providerConfigured := clustercore.EffectiveBackupProvider(mergedConfig)
		reader := r.APIReader
		stateStore, err := clusterk8s.NewClusterStateStoreWithReader(r.Client, reader, key)
		if err != nil {
			return nil, fmt.Errorf("construct major-upgrade state store: %w", err)
		}
		infoStore := majorupgradeadapter.NewMajorUpgradeStateStoreWithTarget(stateStore, targetVersion)
		blueGreenPlan, blueGreenCandidatePlan := blueGreenUpgradePlans(mergedConfig, targetImage)
		driver := majorupgradeadapter.NewPgUpgradeDriver(r.Client, key, targetVersion, targetImage)
		if mergedConfig != nil && mergedConfig.Spec != nil && mergedConfig.Spec.Images != nil {
			driver.WithImagePullSecrets(cnpgadapter.ImagePullSecrets(mergedConfig.Spec.Images.ImagePullSecrets))
		}
		switchover, err := majorupgradeadapter.NewBlueGreenSwitchover(r.Client, reader, key, cluster, blueGreenCandidatePlan)
		if err != nil {
			return nil, fmt.Errorf("construct blue/green switchover: %w", err)
		}
		cancellation, err := majorupgradeadapter.NewBlueGreenCancellation(r.Client, reader, key, cluster, switchover)
		if err != nil {
			return nil, fmt.Errorf("construct blue/green cancellation: %w", err)
		}
		completion, err := majorupgradeadapter.NewBlueGreenCompletion(switchover, cancellation.BlueGreenReplicationTeardown, mergedConfig)
		if err != nil {
			return nil, fmt.Errorf("construct blue/green completion: %w", err)
		}
		switchover.WithBackupHandoff(completion)
		var notifier *majorupgradeadapter.UpgradeNotifier
		if cluster != nil {
			notifier = majorupgradeadapter.NewUpgradeNotifier(&recorderEventEmitter{r.Recorder}, cluster)
		}
		preparer := majorupgradeadapter.NewBlueGreenPreparer(r.Client, key, cluster, r.IdentityResolver, blueGreenPlan)
		candidate := majorupgradeadapter.NewBlueGreenCandidatePreparerWithReader(r.Client, reader, key, cluster, blueGreenCandidatePlan)
		if !providerConfigured {
			return majorversionupgrade.NewMajorUpgradeUseCase(infoStore, nil, driver, notifier, preparer, candidate, switchover).
				WithBlueGreenCanceller(cancellation).WithBlueGreenCompletion(completion), nil
		}
		rollback := majorupgradeadapter.NewRollbackCapabilityAdapter(r.Client, r.Scheme, key, backupMethod, backupPluginName)
		return majorversionupgrade.NewMajorUpgradeUseCase(infoStore, rollback, driver, notifier, preparer, candidate, switchover).
			WithBlueGreenCanceller(cancellation).WithBlueGreenCompletion(completion), nil
	}
}

func activeCutoverStage(cluster *platformv1alpha1.PostgresCluster) majorversionupgradetypes.CutoverStage {
	if cluster == nil || len(cluster.Status.PostgresMajorUpgradeStatus) == 0 {
		return majorversionupgradetypes.CutoverNone
	}
	return majorversionupgradetypes.CutoverStageOf(cluster.Status.PostgresMajorUpgradeStatus[len(cluster.Status.PostgresMajorUpgradeStatus)-1])
}

func blueGreenUpgradePlans(mergedConfig *clustercore.MergedConfig, targetImage string) (majorupgradeadapter.BlueGreenPreflightPlan, majorupgradeadapter.BlueGreenCandidatePlan) {
	preflight := majorupgradeadapter.BlueGreenPreflightPlan{}
	candidate := majorupgradeadapter.BlueGreenCandidatePlan{}
	if mergedConfig == nil || mergedConfig.Spec == nil {
		return preflight, candidate
	}
	preflight.TargetConfiguration, preflight.TargetImage = mergedConfig.Spec.DeepCopy(), targetImage
	preflight.WALArchiveConfigured = mergedConfig.CNPG != nil && mergedConfig.CNPG.Backup != nil && mergedConfig.CNPG.Backup.BarmanObjectStore != nil
	candidate.TargetConfiguration, candidate.TargetImage = mergedConfig.Spec.DeepCopy(), targetImage
	if mergedConfig.CNPG != nil {
		candidate.TargetCNPG = mergedConfig.CNPG.DeepCopy()
	}
	if mergedConfig.Spec.Instances != nil {
		candidate.TargetInstances = int(*mergedConfig.Spec.Instances)
	}
	if mergedConfig.Spec.Storage != nil {
		storage := mergedConfig.Spec.Storage.DeepCopy()
		candidate.TargetStorage = &storage
	}
	return preflight, candidate
}

// SetupWithManager registers the controller, owned resource watches, and an
// external-secret watch that closes the observability gap for Secrets
// referenced via spec.passwordConfig but not owned by the PostgresCluster.
func (r *PostgresClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.APIReader = mgr.GetAPIReader()
	if err := mgr.GetFieldIndexer().IndexField(
		context.Background(),
		&platformv1alpha1.PostgresCluster{},
		indexExternalSuperuserSecret,
		extractExternalSuperuserSecretName,
	); err != nil {
		return err
	}
	if err := mgr.GetFieldIndexer().IndexField(
		context.Background(),
		&platformv1alpha1.PostgresCluster{},
		indexClusterCustomQueryConfigMaps,
		extractClusterCustomQueryConfigMapNames,
	); err != nil {
		return err
	}

	if err := mgr.GetFieldIndexer().IndexField(
		context.Background(),
		&platformv1alpha1.PostgresDatabase{},
		indexDatabaseCustomQueryConfigMaps,
		extractDatabaseCustomQueryConfigMapNames,
	); err != nil {
		return err
	}

	ctrlBuilder := ctrl.NewControllerManagedBy(mgr).
		WithEventFilter(predicate.Funcs{GenericFunc: func(event.GenericEvent) bool { return false }}).
		For(&platformv1alpha1.PostgresCluster{}, builder.WithPredicates(postgresClusterPredicator())).
		Owns(&cnpgv1.Cluster{}, builder.WithPredicates(cnpgClusterPredicator())).
		Owns(&cnpgv1.Pooler{}, builder.WithPredicates(cnpgPoolerPredicator())).
		Owns(&cnpgv1.ScheduledBackup{}, builder.WithPredicates(scheduledBackupPredicator())).
		Owns(&cnpgv1.Publication{}).
		Owns(&cnpgv1.Subscription{}).
		Owns(&corev1.Secret{}, builder.WithPredicates(secretPredicator())).
		Owns(&corev1.ConfigMap{}, builder.WithPredicates(configMapPredicator())).
		Watches(&platformv1alpha1.PostgresDatabase{},
			handler.EnqueueRequestsFromMapFunc(mapDatabaseToCluster),
			builder.WithPredicates(postgresDatabaseForClusterPredicator())).
		Watches(&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueClustersForExternalSecret),
			builder.WithPredicates(predicates.ExternalSecret())).
		Watches(&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueClustersForTLSSecret),
			builder.WithPredicates(tlsSecretPredicate())).
		Watches(&corev1.ConfigMap{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueClustersForCustomMetricsConfigMap),
			builder.WithPredicates(customMetricsConfigMapPredicate()))

	dependencyEvents, err := watchCNPGAvailability(mgr, r.CNPGAvailability, &platformv1alpha1.PostgresClusterList{})
	if err != nil {
		return err
	}
	if dependencyEvents != nil {
		ctrlBuilder = ctrlBuilder.WatchesRawSource(dependencyEvents)
	}

	// The barman-cloud ObjectStore CRD is optional. Only register an owner watch when
	// the CRD is installed — Owns() on an unregistered GVK would fail informer startup.
	// When present, this re-enqueues the owning PostgresCluster on out-of-band edits or
	// deletion of the operator-managed ObjectStore so drift is repaired promptly.
	installed, err := objectStoreCRDInstalled(mgr)
	if err != nil {
		// A discovery error other than "CRD absent" (e.g. a transient failure during
		// startup) must not silently disable the watch for the controller's lifetime —
		// surface it so manager startup fails and is retried.
		return fmt.Errorf("probing barman-cloud ObjectStore CRD presence: %w", err)
	}
	if installed {
		objectStore := &unstructured.Unstructured{}
		objectStore.SetGroupVersionKind(clustercore.ObjectStoreGVK)
		ctrlBuilder = ctrlBuilder.Owns(objectStore, builder.WithPredicates(objectStorePredicator()))
	} else {
		slog.Info("barman-cloud ObjectStore CRD not installed; skipping ObjectStore owner watch",
			"controller", "postgresCluster")
	}

	certManagerInstalled, err := certManagerCertificateCRDInstalled(mgr)
	if err != nil {
		return fmt.Errorf("probing cert-manager Certificate CRD presence: %w", err)
	}
	if certManagerInstalled {
		ctrlBuilder = ctrlBuilder.Owns(&cmapi.Certificate{}, builder.WithPredicates(certificatePredicate()))
	} else {
		slog.Info("cert-manager Certificate CRD not installed; skipping Certificate owner watch", "controller", "postgresCluster")
	}

	return ctrlBuilder.
		Named(ports.ControllerCluster).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: ClusterTotalWorker,
		}).
		Complete(r)
}

// objectStoreCRDInstalled reports whether the barman-cloud ObjectStore CRD is registered
// in the cluster, via the manager's RESTMapper. A no-match (CRD absent) is reported as
// (false, nil) so the operator runs on clusters without the plugin; any other discovery
// error is returned so the caller can fail startup rather than permanently skip the watch.
func objectStoreCRDInstalled(mgr ctrl.Manager) (bool, error) {
	gvk := clustercore.ObjectStoreGVK
	_, err := mgr.GetRESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version)
	if err == nil {
		return true, nil
	}
	if meta.IsNoMatchError(err) {
		return false, nil
	}
	return false, err
}

func certManagerCertificateCRDInstalled(mgr ctrl.Manager) (bool, error) {
	gvk := cmapi.SchemeGroupVersion.WithKind("Certificate")
	_, err := mgr.GetRESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version)
	if err == nil {
		return true, nil
	}
	if meta.IsNoMatchError(err) {
		return false, nil
	}
	return false, err
}

// objectStorePredicator re-enqueues on spec changes and deletion of an owned ObjectStore.
// Status-only updates and creates (the operator just made it) are ignored to avoid churn.
func objectStorePredicator() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			return e.ObjectNew.GetGeneration() != e.ObjectOld.GetGeneration()
		},
		DeleteFunc: func(event.DeleteEvent) bool { return true },
		CreateFunc: func(event.CreateEvent) bool { return false },
	}
}

func mapDatabaseToCluster(_ context.Context, obj client.Object) []reconcile.Request {
	db, ok := obj.(*platformv1alpha1.PostgresDatabase)
	if !ok || db.Spec.ClusterRef.Name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: db.Namespace, Name: db.Spec.ClusterRef.Name}}}
}

func postgresDatabaseForClusterPredicator() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			db, ok := e.Object.(*platformv1alpha1.PostgresDatabase)
			// A newly declared database changes the endpoint-publication inventory
			// before its controller has written any status.
			return ok && db.Spec.ClusterRef.Name != ""
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldDB, oldOK := e.ObjectOld.(*platformv1alpha1.PostgresDatabase)
			newDB, newOK := e.ObjectNew.(*platformv1alpha1.PostgresDatabase)
			if !oldOK || !newOK {
				return false
			}
			if oldDB.Spec.ClusterRef.Name != newDB.Spec.ClusterRef.Name {
				return true
			}
			if oldDB.Generation != newDB.Generation {
				return true
			}
			if !equality.Semantic.DeepEqual(oldDB.GetDeletionTimestamp(), newDB.GetDeletionTimestamp()) {
				return true
			}
			return !equality.Semantic.DeepEqual(oldDB.Status.Databases, newDB.Status.Databases) ||
				!equality.Semantic.DeepEqual(oldDB.Status.EndpointPreparation, newDB.Status.EndpointPreparation) ||
				!equality.Semantic.DeepEqual(oldDB.Status.EndpointPublication, newDB.Status.EndpointPublication) ||
				!equality.Semantic.DeepEqual(oldDB.Status.EnvironmentRetirement, newDB.Status.EnvironmentRetirement) ||
				!equality.Semantic.DeepEqual(
					oldDB.Status.CustomMetricsPublication,
					newDB.Status.CustomMetricsPublication,
				)
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// postgresClusterPredicator triggers on spec changes, deletion, and finalizer transitions.
func postgresClusterPredicator() predicate.Predicate {
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool {
				// DeletionTimestamp set means the object entered the deletion phase.
				if !equality.Semantic.DeepEqual(e.ObjectOld.GetDeletionTimestamp(), e.ObjectNew.GetDeletionTimestamp()) {
					return true
				}
				if retryAnnotationChanged(e.ObjectOld.GetAnnotations(), e.ObjectNew.GetAnnotations()) {
					return true
				}
				// Finalizer list change signals a cleanup lifecycle transition.
				return !equality.Semantic.DeepEqual(e.ObjectOld.GetFinalizers(), e.ObjectNew.GetFinalizers())
			},
		},
	)
}

func retryAnnotationChanged(oldAnnotations, newAnnotations map[string]string) bool {
	return oldAnnotations[majorversionupgradetypes.AnnotationMajorUpgradeRetryAt] !=
		newAnnotations[majorversionupgradetypes.AnnotationMajorUpgradeRetryAt]
}

// cnpgClusterPredicator triggers on spec changes, phase changes, scale progress,
// publisher changes, storage resize progress, managed-roles status changes, or
// metrics ConfigMap revision changes. Generation catches spec drift before
// CNPG reflects it in status. Instance counts and CurrentPrimary are watched
// explicitly because CNPG keeps Phase=Healthy during scale-down; the only
// signal that anything is happening is ReadyInstances ticking down.
// ResizingPVC is watched so the reconciler wakes when PVC expansion
// completes. ManagedRolesStatus is watched so the reconciler wakes as soon as
// CNPG's instance manager confirms a role drop — without it, a cluster that
// is otherwise Ready never requeues and a role drop confirmed only in CNPG
// status is never observed.
func cnpgClusterPredicator() predicate.Predicate {
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool {
				oldObj, ok := e.ObjectOld.(*cnpgv1.Cluster)
				if !ok {
					slog.Error("predicate type assertion failed",
						"predicate", "cnpgClusterPredicator", "field", "ObjectOld",
						"got", fmt.Sprintf("%T", e.ObjectOld))
					return false
				}
				newObj, ok := e.ObjectNew.(*cnpgv1.Cluster)
				if !ok {
					slog.Error("predicate type assertion failed",
						"predicate", "cnpgClusterPredicator", "field", "ObjectNew",
						"got", fmt.Sprintf("%T", e.ObjectNew))
					return false
				}
				return oldObj.Status.Phase != newObj.Status.Phase ||
					oldObj.Status.Instances != newObj.Status.Instances ||
					oldObj.Status.ReadyInstances != newObj.Status.ReadyInstances ||
					oldObj.Status.CurrentPrimary != newObj.Status.CurrentPrimary ||
					majorupgradeadapter.SourcePublisherObservationChanged(oldObj, newObj) ||
					len(oldObj.Status.ResizingPVC) != len(newObj.Status.ResizingPVC) ||
					!equality.Semantic.DeepEqual(oldObj.Status.ManagedRolesStatus, newObj.Status.ManagedRolesStatus) ||
					!equality.Semantic.DeepEqual(
						oldObj.Status.ConfigMapResourceVersion.Metrics,
						newObj.Status.ConfigMapResourceVersion.Metrics,
					)
			},
		},
	)
}

// cnpgPoolerPredicator triggers on spec changes or instance count changes.
// Generation catches spec drift before CNPG reflects it in instance status.
func cnpgPoolerPredicator() predicate.Predicate {
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool {
				oldObj, ok := e.ObjectOld.(*cnpgv1.Pooler)
				if !ok {
					slog.Error("predicate type assertion failed",
						"predicate", "cnpgPoolerPredicator", "field", "ObjectOld",
						"got", fmt.Sprintf("%T", e.ObjectOld))
					return false
				}
				newObj, ok := e.ObjectNew.(*cnpgv1.Pooler)
				if !ok {
					slog.Error("predicate type assertion failed",
						"predicate", "cnpgPoolerPredicator", "field", "ObjectNew",
						"got", fmt.Sprintf("%T", e.ObjectNew))
					return false
				}
				return oldObj.Status.Instances != newObj.Status.Instances
			},
		},
	)
}

// scheduledBackupPredicator triggers on spec changes or schedule time updates.
func scheduledBackupPredicator() predicate.Predicate {
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool {
				oldObj, ok := e.ObjectOld.(*cnpgv1.ScheduledBackup)
				if !ok {
					slog.Error("predicate type assertion failed",
						"predicate", "scheduledBackupPredicator", "field", "ObjectOld",
						"got", fmt.Sprintf("%T", e.ObjectOld))
					return false
				}
				newObj, ok := e.ObjectNew.(*cnpgv1.ScheduledBackup)
				if !ok {
					slog.Error("predicate type assertion failed",
						"predicate", "scheduledBackupPredicator", "field", "ObjectNew",
						"got", fmt.Sprintf("%T", e.ObjectNew))
					return false
				}
				return !oldObj.Status.LastScheduleTime.Equal(newObj.Status.LastScheduleTime) ||
					!oldObj.Status.NextScheduleTime.Equal(newObj.Status.NextScheduleTime)
			},
			DeleteFunc: func(event.DeleteEvent) bool { return true },
		},
	)
}

// secretPredicator triggers only on deletion to recreate missing secrets.
// Updates are suppressed to avoid reconciling on content changes or ownership transitions.
func secretPredicator() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return false },
		UpdateFunc: func(event.UpdateEvent) bool { return false },
	}
}

// tlsSecretPredicate deliberately does not reuse secretPredicator: cert-manager
// rotation changes Secret data without changing generation or owner references.
func tlsSecretPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return isManagedTLSSecret(e.Object) },
		DeleteFunc: func(e event.DeleteEvent) bool { return isManagedTLSSecret(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldSecret, oldOK := e.ObjectOld.(*corev1.Secret)
			newSecret, newOK := e.ObjectNew.(*corev1.Secret)
			return oldOK && newOK && (isManagedTLSSecret(oldSecret) || isManagedTLSSecret(newSecret)) &&
				(!equality.Semantic.DeepEqual(oldSecret.Data, newSecret.Data) || oldSecret.Type != newSecret.Type || !equality.Semantic.DeepEqual(oldSecret.Labels, newSecret.Labels))
		},
	}
}

func isManagedTLSSecret(obj client.Object) bool {
	if obj == nil {
		return false
	}
	labels := obj.GetLabels()
	return labels[tlsport.ClusterNameLabel] != "" &&
		labels[tlsport.ClusterUIDLabel] != "" &&
		labels[tlsport.PurposeLabel] == tlsport.ServerTLSPurpose
}

func certificatePredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return true },
		DeleteFunc: func(event.DeleteEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldCertificate, oldOK := e.ObjectOld.(*cmapi.Certificate)
			newCertificate, newOK := e.ObjectNew.(*cmapi.Certificate)
			return oldOK && newOK && (!equality.Semantic.DeepEqual(oldCertificate.Spec, newCertificate.Spec) || !equality.Semantic.DeepEqual(oldCertificate.Status, newCertificate.Status))
		},
	}
}

// ConfigMap has no Generation. Owned data and controller-owner drift are
// relevant; safety metadata also carries the recoverable revision contract.
func configMapPredicator() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldCM := e.ObjectOld.(*corev1.ConfigMap)
			newCM := e.ObjectNew.(*corev1.ConfigMap)
			if !equality.Semantic.DeepEqual(oldCM.Data, newCM.Data) ||
				!equality.Semantic.DeepEqual(oldCM.BinaryData, newCM.BinaryData) ||
				!equality.Semantic.DeepEqual(metav1.GetControllerOf(oldCM), metav1.GetControllerOf(newCM)) {
				return true
			}
			return strings.HasSuffix(newCM.Name, "-metrics-lkg") &&
				!equality.Semantic.DeepEqual(oldCM.Annotations, newCM.Annotations)
		},
	}
}

// extractExternalSuperuserSecretName returns the external Secret name a
// PostgresCluster references via PasswordConfig, or nil when not in external
// mode. Used by the controller-runtime field indexer; called per CR on cache
// hydration and per CR update, so it must be cheap and total (no I/O).
//
// Package-private so unit tests can drive it directly without a fake client.
func extractExternalSuperuserSecretName(obj client.Object) []string {
	pc, ok := obj.(*platformv1alpha1.PostgresCluster)
	if !ok {
		return nil
	}
	if pc.Spec.PasswordConfig == nil {
		return nil
	}
	if name := pc.Spec.PasswordConfig.SuperuserExternalSecretRef.Name; name != "" {
		return []string{name}
	}
	return nil
}

func (r *PostgresClusterReconciler) enqueueClustersForTLSSecret(ctx context.Context, obj client.Object) []reconcile.Request {
	secret, ok := obj.(*corev1.Secret)
	if !ok || !isManagedTLSSecret(secret) {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: secret.Namespace, Name: secret.Labels[tlsport.ClusterNameLabel]}}}
}

// enqueueClustersForExternalSecret maps a Secret event to every PostgresCluster
// in the Secret's namespace whose spec.passwordConfig.superuserExternalSecretRef
// targets it. Owned Secrets are skipped because Owns(&corev1.Secret{}) already
// handles them — feeding both paths would queue duplicate reconciles.
//
// Runs on the event-source goroutine, so the index lookup is the only allowed
// work here; no blocking calls.
func (r *PostgresClusterReconciler) enqueueClustersForExternalSecret(ctx context.Context, obj client.Object) []reconcile.Request {
	secret, ok := obj.(*corev1.Secret)
	if !ok {
		return nil
	}

	if owner := metav1.GetControllerOf(secret); owner != nil &&
		owner.APIVersion == platformv1alpha1.GroupVersion.String() &&
		owner.Kind == "PostgresCluster" {
		return nil
	}

	logger := logging.FromContext(ctx).With(
		"controller", "PostgresCluster",
		"func", "enqueueClustersForExternalSecret",
		"secret", secret.Name,
		"namespace", secret.Namespace,
	)

	var list platformv1alpha1.PostgresClusterList
	if err := r.Client.List(ctx, &list,
		client.InNamespace(secret.Namespace),
		client.MatchingFields{indexExternalSuperuserSecret: secret.Name},
	); err != nil {
		logger.ErrorContext(ctx, "failed to list PostgresClusters for external secret", "error", err)
		return nil
	}

	reqs := make([]reconcile.Request, 0, len(list.Items))
	for _, pc := range list.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&pc)})
		logger.InfoContext(ctx, "enqueuing PostgresCluster for external secret event",
			"postgresCluster", pc.Name)
	}
	return reqs
}

type recorderEventEmitter struct {
	recorder record.EventRecorder
}

func (e *recorderEventEmitter) EmitNormalEvent(obj client.Object, reason, message string) {
	e.recorder.Event(obj, corev1.EventTypeNormal, reason, message)
}

func (e *recorderEventEmitter) EmitWarningEvent(obj client.Object, reason, message string) {
	e.recorder.Event(obj, corev1.EventTypeWarning, reason, message)
}
