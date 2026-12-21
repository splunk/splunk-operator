/*
Copyright (c) 2018-2022 Splunk Inc. All rights reserved.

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

package main

import (
	"crypto/fips140"
	"crypto/tls"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/pflag"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/splunk/splunk-operator/pkg/config"
	"github.com/splunk/splunk-operator/pkg/logging"
	splclient "github.com/splunk/splunk-operator/pkg/splunk/client/splunk"
	splcommon "github.com/splunk/splunk-operator/pkg/splunk/common"
	"github.com/splunk/splunk-operator/pkg/splunk/validation"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	cmapi "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	"go.uber.org/zap/zapcore"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	_ "k8s.io/client-go/plugin/pkg/client/auth/azure"
	_ "k8s.io/client-go/plugin/pkg/client/auth/gcp"
	_ "k8s.io/client-go/plugin/pkg/client/auth/oidc"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	appsv1alpha1 "github.com/splunk/splunk-operator/api/apps/v1alpha1"
	enterpriseApiV3 "github.com/splunk/splunk-operator/api/enterprise/v3"
	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	platformApi "github.com/splunk/splunk-operator/api/platform/v1alpha1"
	servicesApi "github.com/splunk/splunk-operator/api/services/v1"
	enterpriseController "github.com/splunk/splunk-operator/internal/controller/enterprise"
	platformController "github.com/splunk/splunk-operator/internal/controller/platform"
	pgprometheus "github.com/splunk/splunk-operator/pkg/postgresql/shared/adapter/prometheus"
	//+kubebuilder:scaffold:imports
	//extapi "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

const (
	defaultPprofBindAddress  = "127.0.0.1:6060"
	disabledPprofBindAddress = "0"
)

// webhookCertDir is where the webhook server expects tls.crt and tls.key.
const webhookCertDir = "/tmp/k8s-webhook-server/serving-certs"

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(enterpriseApi.AddToScheme(scheme))
	utilruntime.Must(servicesApi.AddToScheme(scheme))
	utilruntime.Must(enterpriseApiV3.AddToScheme(scheme))
	utilruntime.Must(platformApi.AddToScheme(scheme))
	utilruntime.Must(cnpgv1.AddToScheme(scheme))
	utilruntime.Must(snapshotv1.AddToScheme(scheme))
	utilruntime.Must(cmapi.AddToScheme(scheme))
	utilruntime.Must(appsv1alpha1.AddToScheme(scheme))
	//+kubebuilder:scaffold:scheme
	//utilruntime.Must(extapi.AddToScheme(scheme))
}

func main() {
	var metricsAddr string
	var secureMetrics bool
	var enableLeaderElection bool
	var probeAddr string
	var pprofActive bool
	var pprofAddr string

	// Structured logging flags
	var logLevel string
	var logFormat string
	var logAddSource bool

	var leaseDuration time.Duration
	var renewDeadline time.Duration
	var leaseDurationSecond int
	var renewDeadlineSecond int

	var tlsOpts []func(*tls.Config)

	// TLS certificate configuration for metrics
	var metricsCertPath, metricsCertName, metricsCertKey string

	pflag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	pflag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	pflag.BoolVar(&pprofActive, "pprof", false, "Enable the pprof endpoint on a dedicated listener.")
	pflag.StringVar(&pprofAddr, "pprof-bind-address", defaultPprofBindAddress,
		"The address the pprof endpoint binds to when --pprof is enabled. Defaults to loopback; a non-loopback address overrides the secure default and requires access controls.")

	// Structured logging flags (can also be set via LOG_LEVEL, LOG_FORMAT, LOG_ADD_SOURCE env vars)
	pflag.StringVar(&logLevel, "log-level", "", "log level: debug, info, warn, error (overrides LOG_LEVEL env var)")
	pflag.StringVar(&logFormat, "log-format", "", "log output format: json, text (overrides LOG_FORMAT env var)")
	pflag.BoolVar(&logAddSource, "log-add-source", false, "add source file:line to log output (overrides LOG_ADD_SOURCE env var)")
	pflag.IntVar(&leaseDurationSecond, "lease-duration", leaseDurationSecond, "manager lease duration in seconds")
	pflag.IntVar(&renewDeadlineSecond, "renew-duration", renewDeadlineSecond, "manager renew duration in seconds")
	pflag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	pflag.BoolVar(&secureMetrics, "metrics-secure", false,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")

	// TLS certificate flags for metrics server
	pflag.StringVar(&metricsCertPath, "metrics-cert-path", "", "The directory that contains the metrics server certificate.")
	pflag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	pflag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")

	config.DefaultMutableFeatureGate.AddFlag(pflag.CommandLine)
	if err := config.ApplyFeatureGatesEnv(config.DefaultMutableFeatureGate); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	opts := zap.Options{
		Development: true,
		TimeEncoder: zapcore.RFC3339NanoTimeEncoder,
	}
	opts.BindFlags(flag.CommandLine)
	pflag.CommandLine.AddGoFlagSet(flag.CommandLine)
	pflag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	if allGates := config.DefaultMutableFeatureGate.GetAll(); len(allGates) > 0 {
		effectiveStates := make(map[string]bool, len(allGates))
		for gate := range allGates {
			effectiveStates[string(gate)] = config.DefaultMutableFeatureGate.Enabled(gate)
		}
		setupLog.Info("Feature gates initialized", "gates", effectiveStates)
	}

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'.
	// Use resource-based auth to support namespaced reader grants without also granting access
	// to the API server's /metrics endpoint.
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		// TODO(user): TLSOpts is used to allow configuring the TLS config used for the server. If certificates are
		// not provided, self-signed certificates will be generated by default. This option is not recommended for
		// production environments as self-signed certificates do not offer the same level of trust and security
		// as certificates issued by a trusted Certificate Authority (CA). The primary risk is potentially allowing
		// unauthorized access to sensitive metrics data. Consider replacing with CertDir, CertName, and KeyName
		// to provide certificates, ensuring the server communicates using trusted and secure certificates.
		TLSOpts:        tlsOpts,
		FilterProvider: config.MetricsAuthFilterProvider,
	}

	// see https://github.com/operator-framework/operator-sdk/issues/1813
	if leaseDurationSecond < 30 {
		leaseDuration = 30 * time.Second
	} else {
		leaseDuration = time.Duration(leaseDurationSecond) * time.Second
	}

	if renewDeadlineSecond < 20 {
		renewDeadline = 20 * time.Second
	} else {
		renewDeadline = time.Duration(renewDeadlineSecond) * time.Second
	}

	// Configure metrics certificate watcher if metrics certs are provided
	var metricsCertWatcher *certwatcher.CertWatcher
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		var err error
		metricsCertWatcher, err = certwatcher.New(
			filepath.Join(metricsCertPath, metricsCertName),
			filepath.Join(metricsCertPath, metricsCertKey),
		)
		if err != nil {
			setupLog.Error(err, "Failed to initialize metrics certificate watcher")
			os.Exit(1)
		}

		metricsServerOptions.TLSOpts = append(metricsServerOptions.TLSOpts, func(config *tls.Config) {
			config.GetCertificate = metricsCertWatcher.GetCertificate
		})
	}

	// Initialize structured logging infrastructure
	// Flags take precedence over environment variables
	var addSourcePtr *bool
	if logAddSource {
		addSourcePtr = &logAddSource
	}
	logCfg := logging.LoadConfigWithFlags(logLevel, logFormat, addSourcePtr)
	_ = logging.SetupLogger(logCfg)

	// Log startup information using slog
	slog.Info("Splunk Operator starting",
		slog.String("log_level", logging.LevelToString(logCfg.Level)),
		slog.String("log_format", logCfg.Format),
		slog.Bool("log_add_source", logCfg.AddSource))
	// Report the Go FIPS 140-3 Cryptographic Module status. When the binary is
	// built with GOFIPS140=v1.0.0, fips140.Enabled() is true and the module
	// performs its integrity and known-answer self-tests at init. Logging it here
	// provides runtime evidence that the FIPS-validated crypto path is active.
	slog.Info("Go Cryptographic Module FIPS 140-3 status",
		slog.Bool("fips140_enabled", fips140.Enabled()),
		slog.Bool("fips140_enforced", fips140.Enforced()),
		slog.String("fips140_module_version", fips140.Version()))

	baseOptions := ctrl.Options{
		Metrics:                metricsServerOptions,
		Scheme:                 scheme,
		HealthProbeBindAddress: probeAddr,
		PprofBindAddress:       resolvePprofBindAddress(pprofActive, pprofAddr),
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "270bec8c.splunk.com",
		LeaseDuration:          &leaseDuration,
		RenewDeadline:          &renewDeadline,
		// Only started if mgr.GetWebhookServer() is called. The port and cert dir must match the manifests.
		WebhookServer: webhook.NewServer(webhook.Options{
			Port:    9443,
			CertDir: webhookCertDir,
		}),
	}

	// Apply namespace-specific configuration
	managerOptions := config.ManagerOptionsWithNamespaces(setupLog, baseOptions)

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), managerOptions)
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	var versionPolicy splcommon.SplunkVersionPolicy
	if err = (&enterpriseController.ClusterManagerReconciler{
		SplunkVersionPolicy: versionPolicy,
		Client:              mgr.GetClient(),
		Scheme:              mgr.GetScheme(),
		Recorder:            mgr.GetEventRecorderFor("clustermanager-controller"),
	}).SetupWithManager(mgr); err != nil {
		fmt.Printf(" error - %v", err)
		setupLog.Error(err, "unable to create controller", "controller", "ClusterManager ")
		os.Exit(1)
	}
	fmt.Printf("%v", err)
	if err = (&enterpriseController.ClusterMasterReconciler{
		SplunkVersionPolicy: versionPolicy,
		Client:              mgr.GetClient(),
		Scheme:              mgr.GetScheme(),
		Recorder:            mgr.GetEventRecorderFor("clustermaster-controller"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ClusterMaster")
		os.Exit(1)
	}
	if err = (&enterpriseController.IndexerClusterReconciler{
		SplunkVersionPolicy: versionPolicy,
		Client:              mgr.GetClient(),
		Scheme:              mgr.GetScheme(),
		Recorder:            mgr.GetEventRecorderFor("indexercluster-controller"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "IndexerCluster")
		os.Exit(1)
	}
	if err = (&enterpriseController.LicenseMasterReconciler{
		SplunkVersionPolicy: versionPolicy,
		Client:              mgr.GetClient(),
		Scheme:              mgr.GetScheme(),
		Recorder:            mgr.GetEventRecorderFor("licensemaster-controller"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "LicenseMaster")
		os.Exit(1)
	}
	if err = (&enterpriseController.LicenseManagerReconciler{
		SplunkVersionPolicy: versionPolicy,
		Client:              mgr.GetClient(),
		Scheme:              mgr.GetScheme(),
		Recorder:            mgr.GetEventRecorderFor("licensemanager-controller"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "LicenseManager")
		os.Exit(1)
	}
	if err = (&enterpriseController.MonitoringConsoleReconciler{
		SplunkVersionPolicy: versionPolicy,
		Client:              mgr.GetClient(),
		Scheme:              mgr.GetScheme(),
		Recorder:            mgr.GetEventRecorderFor("monitoringconsole-controller"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "MonitoringConsole")
		os.Exit(1)
	}
	observationHTTPClient := splclient.NewSearchHeadObservationHTTPClient()
	if err = (&enterpriseController.SearchHeadClusterReconciler{
		SplunkVersionPolicy:  versionPolicy,
		Client:               mgr.GetClient(),
		Scheme:               mgr.GetScheme(),
		Recorder:             mgr.GetEventRecorderFor("searchheadcluster-controller"),
		NewObservationClient: splclient.NewSearchHeadObservationClientFactory(observationHTTPClient),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "SearchHeadCluster")
		os.Exit(1)
	}
	if err = (&enterpriseController.StandaloneReconciler{
		SplunkVersionPolicy: versionPolicy,
		Client:              mgr.GetClient(),
		Scheme:              mgr.GetScheme(),
		Recorder:            mgr.GetEventRecorderFor("standalone-controller"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Standalone")
		os.Exit(1)
	}
	if config.DefaultMutableFeatureGate.Enabled(config.KVService) {
		if err = (&enterpriseController.KVServiceReconciler{
			Client:   mgr.GetClient(),
			Scheme:   mgr.GetScheme(),
			Recorder: mgr.GetEventRecorder("kvservice-controller"),
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "KVService")
			os.Exit(1)
		}
	}
	if err := (&enterpriseController.IngestorClusterReconciler{
		SplunkVersionPolicy: versionPolicy,
		Client:              mgr.GetClient(),
		Scheme:              mgr.GetScheme(),
		Recorder:            mgr.GetEventRecorderFor("ingestorcluster-controller"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "IngestorCluster")
		os.Exit(1)
	}
	if err = (&enterpriseController.TelemetryReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Telemetry")
		os.Exit(1)
	}
	pgMetricsRecorder := pgprometheus.NewPrometheusRecorder()
	if err := pgprometheus.Register(crmetrics.Registry); err != nil {
		setupLog.Error(err, "unable to register PostgreSQL metrics")
		os.Exit(1)
	}

	if config.DefaultMutableFeatureGate.Enabled(config.PostgresController) {
		if err := platformController.SetupPostgresControllers(mgr, pgMetricsRecorder); err != nil {
			setupLog.Error(err, "unable to register PostgreSQL controllers")
			os.Exit(1)
		}
	}

	if _, ok := os.LookupEnv("ENABLE_VALIDATION_WEBHOOK"); ok {
		setupLog.Info("DEPRECATED: ENABLE_VALIDATION_WEBHOOK env var is deprecated and will be removed in a future release; use --feature-gates=ValidationWebhook=true instead")
	}

	if !config.DefaultMutableFeatureGate.Enabled(config.CrossVersionFieldProtection) {
		slog.Warn("CrossVersionFieldProtection is disabled; writes through an older CRD version (enterprise.splunk.com/v3) can silently drop fields only a newer version supports", "featureGate", string(config.CrossVersionFieldProtection))
	}

	if config.DefaultMutableFeatureGate.Enabled(config.ValidationWebhook) || config.DefaultMutableFeatureGate.Enabled(config.CrossVersionFieldProtection) {
		validator := validation.NewWebhookServer(validation.WebhookServerOptions{
			ValidatorLayers: []validation.ValidatorLayer{
				validation.DefaultValidators,
				validation.NewVersionPolicyValidators(versionPolicy),
			},
			Client:            validation.NewDirectReadClient(mgr.GetClient(), mgr.GetAPIReader()),
			CrossVersionGuard: validation.NewCrossVersionFieldGuard(mgr.GetAPIReader()),
		})

		webhookServer := mgr.GetWebhookServer()
		webhookServer.Register("/validate", http.HandlerFunc(validator.HandleValidate))
		if err := mgr.AddReadyzCheck("webhook-server", webhookServer.StartedChecker()); err != nil {
			setupLog.Error(err, "unable to set up webhook server ready check")
			os.Exit(1)
		}
		setupLog.Info("Validation webhook enabled")
	} else {
		setupLog.Info("Validation webhook disabled (set --feature-gates=ValidationWebhook=true or CrossVersionFieldProtection=true to enable)")
	}
	//+kubebuilder:scaffold:builder

	// Register certificate watchers with the manager
	if metricsCertWatcher != nil {
		setupLog.Info("Adding metrics certificate watcher to manager")
		if err := mgr.Add(metricsCertWatcher); err != nil {
			setupLog.Error(err, "Unable to add metrics certificate watcher to manager")
			os.Exit(1)
		}
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

func resolvePprofBindAddress(enabled bool, bindAddress string) string {
	if !enabled {
		return disabledPprofBindAddress
	}

	return bindAddress
}
